// berth is a small command line for what people (and apps such as the Herdr
// desktop mod in integrations/herdr-app) need without an AI agent: see what
// berth has deployed, grouped by project, and ship source changes.
//
//	berth status [--project P] [--json]
//	berth redeploy [--detach] [--json] <project> <service>
//	berth token set|account|check|delete
//
// Deploying something new is the MCP server's job (bin/berth-mcp).
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/ZeoXer/berth/internal/cloudflare"
	"github.com/ZeoXer/berth/internal/ops"
)

func usage() {
	fmt.Fprint(os.Stderr, `usage:
  berth status [--project P] [--json]          what berth has deployed, by project
  berth redeploy [--detach] [--json] P S       rebuild service S of project P from its
                                               recorded source and replace its container
  berth token set                              store the Cloudflare API token in the
                                               system keyring (read from stdin)
  berth token account [ID]                     list the accounts the token sees, or pick one
  berth token check                            show which token is used and what it can do
  berth token delete                           remove the token from the keyring
  berth update [--check]                       replace berth, berth-mcp and zbpack-json
                                               with the latest GitHub release
  berth version                                print the version
`)
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "status":
		err = status(os.Args[2:])
	case "redeploy":
		err = redeploy(os.Args[2:])
	case "token":
		err = token(os.Args[2:])
	case "update":
		err = update(os.Args[2:])
	case "version", "--version":
		fmt.Println(version)
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "berth: unknown command %q\n", os.Args[1])
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "berth:", err)
		os.Exit(1)
	}
}

// ---------------------------------------------------------------- status

type project struct {
	Name     string    `json:"name"`
	Services []service `json:"services"`
}

type service struct {
	ops.ServiceStatus
	Redeploy *redeployState `json:"redeploy,omitempty"`
}

func status(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	only := fs.String("project", "", "only this project")
	asJSON := fs.Bool("json", false, "print JSON")
	_ = fs.Parse(args)

	list, err := ops.Status(context.Background(), *only)
	if err != nil {
		return err
	}
	byName := map[string]*project{}
	var projects []*project
	for _, s := range list {
		// Status names services "project/service" when listing every project.
		if _, after, ok := strings.Cut(s.Service, "/"); ok {
			s.Service = after
		}
		p := byName[s.Project]
		if p == nil {
			p = &project{Name: s.Project, Services: []service{}}
			byName[s.Project] = p
			projects = append(projects, p)
		}
		svc := service{ServiceStatus: s}
		if s.Kind == "app" {
			svc.Redeploy = readState(s.Project, s.Service)
		}
		p.Services = append(p.Services, svc)
	}
	sort.Slice(projects, func(i, j int) bool { return projects[i].Name < projects[j].Name })
	for _, p := range projects {
		sort.SliceStable(p.Services, func(i, j int) bool {
			// apps first, then databases; by name within each
			if a, b := p.Services[i].Kind == "app", p.Services[j].Kind == "app"; a != b {
				return a
			}
			return p.Services[i].Service < p.Services[j].Service
		})
	}

	if *asJSON {
		if projects == nil {
			projects = []*project{}
		}
		return printJSON(map[string]any{"projects": projects})
	}
	if len(projects) == 0 {
		fmt.Println("Nothing deployed.")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	for _, p := range projects {
		fmt.Fprintf(w, "%s\n", p.Name)
		for _, s := range p.Services {
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n", s.Service, s.State, sourceText(s), s.PublicURL, internetText(s))
		}
	}
	return w.Flush()
}

func sourceText(s service) string {
	switch {
	case s.Redeploy != nil && s.Redeploy.State == "running":
		return "redeploying"
	case s.Kind != "app":
		return s.DBType
	case s.Source == nil:
		return "source not recorded"
	case s.Source.State == ops.SourceChanged:
		return "source changed"
	case s.Source.State == ops.SourceCurrent:
		return "up to date"
	default:
		return "unknown: " + s.Source.Detail
	}
}

func internetText(s service) string {
	if s.InternetURL == "" {
		return ""
	}
	return s.InternetURL + " (" + s.Access + ")"
}

// ---------------------------------------------------------------- token

func token(args []string) error {
	if len(args) == 0 {
		usage()
	}
	if args[0] == "account" && len(args) <= 2 {
		return tokenAccount(args[1:])
	}
	if len(args) != 1 {
		usage()
	}
	switch args[0] {
	case "set":
		return tokenSet()
	case "check":
		return tokenCheck()
	case "delete":
		if err := cloudflare.DeleteToken(); err != nil {
			return err
		}
		fmt.Println("Removed the Cloudflare API token from the system keyring.")
		return nil
	}
	usage()
	return nil
}

func tokenAccount(args []string) error {
	ctx := context.Background()
	if len(args) == 1 {
		zones, err := ops.SetCloudflareAccount(ctx, args[0])
		if err != nil {
			return err
		}
		names := make([]string, len(zones))
		for i, z := range zones {
			names[i] = z.Name
		}
		fmt.Printf("berth will use account %s (domains: %s)\n", args[0], strings.Join(names, ", "))
		return nil
	}
	c, err := ops.CloudflareClient()
	if err != nil {
		return err
	}
	accts, err := c.Accounts(ctx)
	if err != nil {
		return err
	}
	for _, a := range accts {
		mark := " "
		if a.ID == c.Account {
			mark = "*"
		}
		fmt.Printf("%s %s  %s\n", mark, a.ID, a.Name)
	}
	fmt.Println("pick one with: berth token account <id>")
	return nil
}

func tokenSet() error {
	var tok string
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, "Cloudflare API token (input hidden): ")
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return err
		}
		tok = string(b)
	} else {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return fmt.Errorf("read the token from stdin: %w", err)
		}
		tok = line
	}
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return errors.New("no token given")
	}
	if err := cloudflare.SaveToken(tok); err != nil {
		return fmt.Errorf("save the token in the system keyring: %w", err)
	}
	fmt.Println("Saved the Cloudflare API token in the system keyring. Check it with: berth token check")
	return nil
}

// tokenCheck tries the read side of every API berth uses, so a missing
// permission shows up here rather than halfway through expose_service.
func tokenCheck() error {
	_, source, err := cloudflare.Token()
	if err != nil {
		return err
	}
	fmt.Println("token from:", map[string]string{"env": cloudflare.TokenEnv, "keyring": "system keyring"}[source])
	c, err := ops.CloudflareClient()
	if err != nil {
		return err
	}
	ctx := context.Background()
	acct, err := c.AccountID(ctx)
	if err != nil {
		return err
	}
	fmt.Println("account:   ", acct)
	failed := 0
	check := func(what, perm string, f func() (string, error)) {
		if out, err := f(); err != nil {
			fmt.Printf("✗ %s: %v\n  needs: %s\n", what, err, perm)
			failed++
		} else {
			fmt.Printf("✓ %s: %s\n", what, out)
		}
	}
	check("zones", "Zone Read (and DNS Write on the zone)", func() (string, error) {
		zs, err := c.Zones(ctx, acct)
		names := make([]string, len(zs))
		for i, z := range zs {
			names[i] = z.Name
		}
		return strings.Join(names, ", "), err
	})
	check("tunnels", "Cloudflare Tunnel Write", func() (string, error) {
		_, found, err := c.FindTunnel(ctx, acct, "berth")
		return map[bool]string{true: "tunnel \"berth\" exists", false: "readable"}[found], err
	})
	check("access policies", "Access: Apps and Policies Write", func() (string, error) {
		ps, err := c.AccessPolicies(ctx, acct)
		names := make([]string, len(ps))
		for i, p := range ps {
			names[i] = fmt.Sprintf("%q", p.Name)
		}
		return strings.Join(names, ", "), err
	})
	check("access team domain", "Access: Organizations, Identity Providers, and Groups Read (only for set_access_env)", func() (string, error) {
		return c.TeamDomain(ctx, acct)
	})
	fmt.Println("(write permissions are only tried by expose_service)")
	if failed > 0 {
		os.Exit(1)
	}
	return nil
}

// ---------------------------------------------------------------- redeploy

// redeployState is the progress of the last `berth redeploy` of a service,
// kept in ~/.berth/<project>/<service>.redeploy.json so that whoever started
// it (or anyone else) can follow it after the fact.
type redeployState struct {
	State      string `json:"state"` // running, ok or failed
	PID        int    `json:"pid,omitempty"`
	StartedAt  string `json:"started_at"`
	FinishedAt string `json:"finished_at,omitempty"`
	Error      string `json:"error,omitempty"`
	Hint       string `json:"hint,omitempty"`
	PublicURL  string `json:"public_url,omitempty"`
	Log        string `json:"log,omitempty" jsonschema:"tail of the build log (failed build) or container log"`
}

func statePath(project, svc string) string {
	return filepath.Join(ops.StateDir(project), svc+".redeploy.json")
}

func readState(project, svc string) *redeployState {
	b, err := os.ReadFile(statePath(project, svc))
	if err != nil {
		return nil
	}
	var st redeployState
	if json.Unmarshal(b, &st) != nil {
		return nil
	}
	if st.State == "running" && !alive(st.PID) {
		st.State, st.Error = "failed", "the redeploy was interrupted"
	}
	return &st
}

func writeState(project, svc string, st redeployState) error {
	if err := os.MkdirAll(ops.StateDir(project), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(st, "", "  ")
	tmp := statePath(project, svc) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, statePath(project, svc))
}

func redeploy(args []string) error {
	fs := flag.NewFlagSet("redeploy", flag.ExitOnError)
	detach := fs.Bool("detach", false, "run in the background and return at once; follow it with `berth status`")
	asJSON := fs.Bool("json", false, "print JSON")
	_ = fs.Parse(args)
	if fs.NArg() != 2 {
		usage()
	}
	project, svc := fs.Arg(0), fs.Arg(1)

	// A detached child finds its own pid here: the parent already recorded it.
	if st := readState(project, svc); st != nil && st.State == "running" && st.PID != os.Getpid() {
		return fmt.Errorf("%s/%s is already being redeployed (pid %d)", project, svc, st.PID)
	}
	started := time.Now().UTC().Format(time.RFC3339)

	if *detach {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		cmd := exec.Command(exe, "redeploy", project, svc)
		detachProcess(cmd) // outlives whoever started it
		if err := cmd.Start(); err != nil {
			return err
		}
		// Written here too so the caller sees "running" as soon as we return.
		st := redeployState{State: "running", PID: cmd.Process.Pid, StartedAt: started}
		if err := writeState(project, svc, st); err != nil {
			return err
		}
		_ = cmd.Process.Release()
		if *asJSON {
			return printJSON(st)
		}
		fmt.Printf("Redeploying %s/%s in the background (pid %d). Follow it with: berth status --project %s\n", project, svc, st.PID, project)
		return nil
	}

	if err := writeState(project, svc, redeployState{State: "running", PID: os.Getpid(), StartedAt: started}); err != nil {
		return err
	}
	res, err := ops.Redeploy(context.Background(), project, svc)
	st := redeployState{State: "ok", StartedAt: started, FinishedAt: time.Now().UTC().Format(time.RFC3339)}
	switch {
	case err != nil:
		st.State, st.Error = "failed", err.Error()
	case !res.Build.OK:
		st.State, st.Error, st.Hint = "failed", "the build failed; the running container was left as it was", res.Build.Hint
	case res.Run == nil || !res.Run.OK:
		st.State, st.Error = "failed", "the new container is not healthy"
	}
	if res.Run != nil {
		st.PublicURL, st.Log = res.Run.PublicURL, tail(res.Run.Log, 4000)
		if !res.Run.OK && res.Run.HealthCheck != "" {
			st.Error += ": " + res.Run.HealthCheck
		}
		if res.Run.Hint != "" {
			st.Hint = res.Run.Hint
		}
	} else if res.Build.Log != "" {
		st.Log = tail(res.Build.Log, 4000)
	}
	if werr := writeState(project, svc, st); werr != nil && err == nil {
		err = werr
	}

	if *asJSON {
		if perr := printJSON(st); perr != nil {
			return perr
		}
	} else if st.State == "ok" {
		fmt.Printf("%s/%s redeployed: %s\n", project, svc, st.PublicURL)
	} else {
		fmt.Printf("%s/%s: %s\n%s\n%s\n", project, svc, st.Error, st.Hint, st.Log)
	}
	if st.State != "ok" {
		os.Exit(1)
	}
	return nil
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
