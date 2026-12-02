package ops

// Publishing local services on the internet through Cloudflare: one shared
// Cloudflare Tunnel ("berth") run by the berth-cloudflared container, a DNS
// record per published host, and an Access application in front of it.
//
// Cloudflare holds the routes, records and applications; berth keeps a small
// record of what it published (~/.berth/public.json) so status works offline
// and unexpose and destroy know what to remove. Container labels cannot hold
// this: they are fixed when a container is created, and publishing a service
// must not restart it.
//
// Requests arrive at berth-traefik with their public Host header. A router per
// published host (in a dynamic config file inside the proxy) sends them to the
// service's existing Traefik service, without the title prefix middleware the
// local router uses.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/andrewyang/berth/internal/cloudflare"
	"github.com/andrewyang/berth/internal/dockercli"
)

const (
	edgeNetwork      = "berth-edge"
	cloudflaredName  = "berth-cloudflared"
	cloudflaredImage = "cloudflare/cloudflared:2026.11.2"
	proxyDynamicDir  = "/berth-dynamic"
	proxyDynamicFile = "public.yml"
	// The origin cloudflared sends every published host to.
	tunnelOrigin = "http://" + proxyName + ":80"
	// Access sessions last a month, so a phone's home-screen app does not ask
	// to log in all the time.
	accessSession = "730h"
	// AccessPublic publishes a service without an Access application.
	AccessPublic = "public"
)

// newCloudflare is replaced in tests.
// newCloudflare returns a client for the configured token and the account
// chosen with SetCloudflareAccount; it is replaced in tests.
var newCloudflare = func() (*cloudflare.Client, error) {
	c, err := cloudflare.New()
	if err != nil {
		return nil, err
	}
	if rec, err := loadPublic(); err == nil {
		c.Account = rec.AccountID
	}
	return c, nil
}

// CloudflareClient is newCloudflare for the berth CLI.
func CloudflareClient() (*cloudflare.Client, error) { return newCloudflare() }

// SetCloudflareAccount makes berth use this account, after checking that the
// token can list its zones.
func SetCloudflareAccount(ctx context.Context, id string) ([]cloudflare.Zone, error) {
	id = strings.TrimSpace(id)
	c, err := cloudflare.New()
	if err != nil {
		return nil, err
	}
	zones, err := c.Zones(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(zones) == 0 {
		return nil, fmt.Errorf("the API token sees no domain in account %s", id)
	}
	rec, err := loadPublic()
	if err != nil {
		return nil, err
	}
	if rec.AccountID != "" && rec.AccountID != id && (rec.TunnelID != "" || len(rec.Services) > 0) {
		return nil, fmt.Errorf("berth already published services from account %s; unexpose them first", rec.AccountID)
	}
	rec.AccountID = id
	return zones, savePublic(rec)
}

func tunnelName() string {
	if v := strings.TrimSpace(os.Getenv("BERTH_TUNNEL_NAME")); v != "" {
		return v
	}
	return "berth"
}

// ---------------------------------------------------------------- record

// publicRecord is what berth published on Cloudflare.
type publicRecord struct {
	AccountID string          `json:"account_id,omitempty"`
	TunnelID  string          `json:"tunnel_id,omitempty"`
	Services  []publicService `json:"services"`
}

// publicService is one published service.
type publicService struct {
	Project     string `json:"project"`
	Service     string `json:"service"`
	Host        string `json:"host"`
	ZoneID      string `json:"zone_id"`
	DNSRecordID string `json:"dns_record_id,omitempty"`
	// Access is the policy name, "emails" for a policy berth created from a
	// list of emails (PolicyID, deleted with the service), or "public".
	Access      string `json:"access"`
	PolicyID    string `json:"policy_id,omitempty"`
	AccessAppID string `json:"access_app_id,omitempty"`
	AccessAUD   string `json:"access_aud,omitempty"`
	AccessEnv   bool   `json:"access_env,omitempty"` // CF_ACCESS_* were set on the service
	PublishedAt string `json:"published_at"`
	// Mounts are backends this frontend calls, reached under its own host
	// (https://<host>/_berth/<service>), so they share its Access login.
	Mounts []publicMount `json:"mounts,omitempty"`
}

// publicMount is a backend served under a frontend's host at Path.
type publicMount struct {
	Service string `json:"service"`
	Path    string `json:"path"`
}

// mountPrefix is where berth mounts backends under a frontend's host. The
// proxy strips it, so the backend sees its own paths unchanged.
const mountPrefix = "/_berth/"

func mountPath(svc string) string { return mountPrefix + svc }

func stateBase() string {
	if base := os.Getenv("BERTH_STATE_DIR"); base != "" {
		return base
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".berth")
}

func publicRecordPath() string { return filepath.Join(stateBase(), "public.json") }

func loadPublic() (publicRecord, error) {
	var r publicRecord
	b, err := os.ReadFile(publicRecordPath())
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, fmt.Errorf("read %s: %w", publicRecordPath(), err)
	}
	return r, nil
}

func savePublic(r publicRecord) error {
	sort.Slice(r.Services, func(i, j int) bool { return r.Services[i].Host < r.Services[j].Host })
	if err := os.MkdirAll(stateBase(), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(r, "", "  ")
	tmp := publicRecordPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, publicRecordPath())
}

func (r publicRecord) find(project, svc string) (publicService, bool) {
	for _, s := range r.Services {
		if s.Project == project && s.Service == svc {
			return s, true
		}
	}
	return publicService{}, false
}

func (r publicRecord) byHost(host string) (publicService, bool) {
	for _, s := range r.Services {
		if s.Host == host {
			return s, true
		}
	}
	return publicService{}, false
}

func (r *publicRecord) remove(project, svc string) {
	out := r.Services[:0]
	for _, s := range r.Services {
		if s.Project != project || s.Service != svc {
			out = append(out, s)
		}
	}
	r.Services = out
}

// publishedURL is how a service is reached on the internet.
type publishedURL struct {
	URL    string
	Access string
}

// publishedByService maps "project/service" to its internet URL: its own host,
// or else the frontend host it is mounted under.
func publishedByService() map[string]publishedURL {
	r, err := loadPublic()
	if err != nil {
		return nil
	}
	m := make(map[string]publishedURL, len(r.Services))
	for _, s := range r.Services {
		for _, mt := range s.Mounts {
			k := s.Project + "/" + mt.Service
			if _, ok := m[k]; !ok {
				m[k] = publishedURL{"https://" + s.Host + mt.Path, s.Access + ", via " + s.Service}
			}
		}
	}
	for _, s := range r.Services {
		m[s.Project+"/"+s.Service] = publishedURL{"https://" + s.Host, s.Access}
	}
	return m
}

// ---------------------------------------------------------------- names

var hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// zoneForHost picks the zone a host belongs to. The host must be exactly one
// label under the zone: Cloudflare's free certificate covers the zone and one
// level of subdomains, so a.b.example.com would not get HTTPS.
func zoneForHost(host string, zones []cloudflare.Zone) (cloudflare.Zone, error) {
	names := make([]string, 0, len(zones))
	for _, z := range zones {
		names = append(names, z.Name)
		suffix := "." + strings.ToLower(z.Name)
		if !strings.HasSuffix(host, suffix) {
			continue
		}
		label := strings.TrimSuffix(host, suffix)
		if strings.Contains(label, ".") {
			return z, fmt.Errorf("host %s is two levels under %s; Cloudflare's free certificate only covers one level, so use a single name such as %s%s", host, z.Name, strings.ReplaceAll(label, ".", "-"), suffix)
		}
		if !hostLabel.MatchString(label) {
			return z, fmt.Errorf("host %s: %q is not a valid DNS name (lowercase letters, digits and dashes)", host, label)
		}
		return z, nil
	}
	sort.Strings(names)
	return cloudflare.Zone{}, fmt.Errorf("host %s is not under a domain of this Cloudflare account (domains: %s)", host, strings.Join(names, ", "))
}

func berthComment(project, svc string) string { return "berth: " + project + "/" + svc }

// ---------------------------------------------------------------- tunnel ingress

// withRoute returns ingress rules that send host to the proxy, keeping every
// other rule, with the catch-all last.
func withRoute(rules []cloudflare.IngressRule, host string) []cloudflare.IngressRule {
	out := withoutRoute(rules, host)
	rule := cloudflare.IngressRule{Hostname: host, Service: tunnelOrigin}
	n := len(out)
	if n > 0 && out[n-1].Hostname == "" && out[n-1].Path == "" {
		return append(out[:n-1:n-1], rule, out[n-1])
	}
	return append(out, rule, cloudflare.IngressRule{Service: "http_status:404"})
}

// withoutRoute drops the rules for host.
func withoutRoute(rules []cloudflare.IngressRule, host string) []cloudflare.IngressRule {
	out := make([]cloudflare.IngressRule, 0, len(rules))
	for _, r := range rules {
		if !strings.EqualFold(r.Hostname, host) {
			out = append(out, r)
		}
	}
	if len(out) == 0 || out[len(out)-1].Hostname != "" {
		out = append(out, cloudflare.IngressRule{Service: "http_status:404"})
	}
	return out
}

// ---------------------------------------------------------------- proxy routes

// dynamicConfig is the proxy's file-provider config: one router per
// published host, pointing at the service Traefik already knows from the
// container's labels.
func dynamicConfig(services []publicService) string {
	sorted := append([]publicService(nil), services...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Host < sorted[j].Host })
	var b strings.Builder
	b.WriteString("# Written by berth: routes for services published through Cloudflare.\n")
	if len(sorted) == 0 {
		b.WriteString("{}\n")
		return b.String()
	}
	b.WriteString("http:\n  routers:\n")
	var middlewares strings.Builder
	for _, s := range sorted {
		name := routerName(s.Project, s.Service)
		fmt.Fprintf(&b, "    public-%s:\n", name)
		fmt.Fprintf(&b, "      rule: \"Host(`%s`)\"\n", s.Host)
		b.WriteString("      entryPoints: [web]\n")
		fmt.Fprintf(&b, "      service: \"%s@docker\"\n", name)
		// Mounted backends: a longer rule, so Traefik tries it before the
		// frontend's; the prefix is stripped before the request reaches them.
		for _, mt := range s.Mounts {
			mname := "public-" + name + "--" + mt.Service
			fmt.Fprintf(&b, "    %s:\n", mname)
			fmt.Fprintf(&b, "      rule: \"Host(`%s`) && PathPrefix(`%s`)\"\n", s.Host, mt.Path)
			b.WriteString("      entryPoints: [web]\n")
			fmt.Fprintf(&b, "      middlewares: [\"%s\"]\n", mname)
			fmt.Fprintf(&b, "      service: \"%s@docker\"\n", routerName(s.Project, mt.Service))
			fmt.Fprintf(&middlewares, "    %s:\n      stripPrefix:\n        prefixes: [\"%s\"]\n", mname, mt.Path)
		}
	}
	if middlewares.Len() > 0 {
		b.WriteString("  middlewares:\n")
		b.WriteString(middlewares.String())
	}
	return b.String()
}

// writeProxyRoutes copies the routes of every published service into the
// running proxy; Traefik picks the file up by itself.
func writeProxyRoutes(ctx context.Context, services []publicService) error {
	if _, ok, err := dockercli.InspectContainer(ctx, proxyName); err != nil || !ok {
		return err // no proxy: createProxy writes the file when it makes one
	}
	tarball, err := dynamicTar(services)
	if err != nil {
		return err
	}
	_, err = dockercli.Run(ctx, bytes.NewReader(tarball), "cp", "-", proxyName+":/")
	return err
}

func dynamicTar(services []publicService) ([]byte, error) {
	return tarFiles([]string{strings.TrimPrefix(proxyDynamicDir, "/") + "/"},
		[]tarFile{{strings.TrimPrefix(proxyDynamicDir, "/") + "/" + proxyDynamicFile, dynamicConfig(services)}})
}

// ---------------------------------------------------------------- frontends

// localURL matches the local URLs berth gives services, e.g.
// http://api.shop.localhost or http://api.shop.localhost:8080.
func localURLPattern(project string) *regexp.Regexp {
	return regexp.MustCompile(`http://([a-z0-9-]+)\.` + regexp.QuoteMeta(project+"."+Domain()) + `(:[0-9]+)?`)
}

// localRefs lists the other services of project whose local URL appears in env.
func localRefs(env map[string]string, project, self string) []string {
	re := localURLPattern(project)
	seen := map[string]bool{}
	for _, v := range env {
		for _, m := range re.FindAllStringSubmatch(v, -1) {
			if m[1] != self {
				seen[m[1]] = true
			}
		}
	}
	return sortedSet(seen)
}

// toInternet replaces local URLs of services with their internet URLs
// (service -> URL, e.g. https://api.example.com or
// https://app.example.com/_berth/api).
func toInternet(env map[string]string, project string, urls map[string]string) map[string]string {
	re := localURLPattern(project)
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = re.ReplaceAllStringFunc(v, func(m string) string {
			sub := re.FindStringSubmatch(m)
			if u, ok := urls[sub[1]]; ok {
				return u
			}
			return m
		})
	}
	return out
}

// serviceURL is one internet URL of a service.
type serviceURL struct{ Service, URL string }

// longestFirst sorts URLs so that a mount (https://app.example.com/_berth/api)
// is matched before the host it is under (https://app.example.com).
func longestFirst(urls []serviceURL) []serviceURL {
	out := append([]serviceURL(nil), urls...)
	sort.SliceStable(out, func(i, j int) bool { return len(out[i].URL) > len(out[j].URL) })
	return out
}

// projectURLs lists the internet URLs of project's services in rec: published
// hosts and backends mounted under them.
func projectURLs(rec publicRecord, project string) []serviceURL {
	var out []serviceURL
	for _, s := range rec.Services {
		if s.Project != project {
			continue
		}
		out = append(out, serviceURL{s.Service, "https://" + s.Host})
		for _, mt := range s.Mounts {
			out = append(out, serviceURL{mt.Service, "https://" + s.Host + mt.Path})
		}
	}
	return longestFirst(out)
}

// toLocal is the reverse of toInternet: the given internet URLs go back to
// their services' local URLs.
func toLocal(env map[string]string, project string, urls []serviceURL) map[string]string {
	urls = longestFirst(urls)
	out := make(map[string]string, len(env))
	for k, v := range env {
		for _, u := range urls {
			v = strings.ReplaceAll(v, u.URL, ServiceURL(project, u.Service))
		}
		out[k] = v
	}
	return out
}

// internetRefs lists the internet URLs (of project's services in rec) that
// appear in env. A mount URL counts as its backend, not the host it is under.
func internetRefs(env map[string]string, project string, rec publicRecord) []serviceURL {
	urls := projectURLs(rec, project)
	var out []serviceURL
	seen := map[serviceURL]bool{}
	for _, v := range env {
		for _, u := range urls {
			if strings.Contains(v, u.URL) {
				v = strings.ReplaceAll(v, u.URL, "")
				if !seen[u] {
					seen[u] = true
					out = append(out, u)
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Service != out[j].Service {
			return out[i].Service < out[j].Service
		}
		return out[i].URL < out[j].URL
	})
	return out
}

func sortedSet(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func buildEnvOf(st dockercli.ContainerState) map[string]string {
	env, _ := decodeBuildEnv(st.Labels[labelBuildEnv])
	return env
}

// ---------------------------------------------------------------- setup_tunnel

// TunnelResult describes the shared tunnel.
type TunnelResult struct {
	TunnelID   string `json:"tunnel_id"`
	TunnelName string `json:"tunnel_name"`
	Created    bool   `json:"created" jsonschema:"true when the tunnel was created now"`
	Status     string `json:"status" jsonschema:"Cloudflare's view: inactive (never connected), healthy, degraded or down"`
	Connector  string `json:"connector" jsonschema:"state of the berth-cloudflared container"`
}

// SetupTunnel makes sure the shared tunnel exists and berth-cloudflared runs it.
func SetupTunnel(ctx context.Context) (TunnelResult, error) {
	cf, err := newCloudflare()
	if err != nil {
		return TunnelResult{}, err
	}
	rec, err := loadPublic()
	if err != nil {
		return TunnelResult{}, err
	}
	res, err := ensureTunnel(ctx, cf, &rec)
	if err != nil {
		return res, err
	}
	if err := savePublic(rec); err != nil {
		return res, err
	}
	// cloudflared needs a few seconds to connect.
	for i := 0; i < 10; i++ {
		t, err := cf.GetTunnel(ctx, rec.AccountID, rec.TunnelID)
		if err == nil {
			res.Status = t.Status
		}
		if res.Status == "healthy" {
			break
		}
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return res, nil
}

// ensureTunnel finds or creates the tunnel and (re)starts berth-cloudflared
// with its token. It records the account and tunnel in rec.
func ensureTunnel(ctx context.Context, cf *cloudflare.Client, rec *publicRecord) (TunnelResult, error) {
	var res TunnelResult
	acct, err := cf.AccountID(ctx)
	if err != nil {
		return res, err
	}
	rec.AccountID = acct
	var t cloudflare.Tunnel
	if rec.TunnelID != "" {
		t, err = cf.GetTunnel(ctx, acct, rec.TunnelID)
		if cloudflare.NotFound(err) {
			rec.TunnelID, err = "", nil
		} else if err != nil {
			return res, err
		}
	}
	if rec.TunnelID == "" {
		var found bool
		if t, found, err = cf.FindTunnel(ctx, acct, tunnelName()); err != nil {
			return res, err
		}
		if !found {
			if t, err = cf.CreateTunnel(ctx, acct, tunnelName()); err != nil {
				return res, err
			}
			res.Created = true
			if err := cf.PutTunnelConfig(ctx, acct, t.ID, cloudflare.TunnelConfig{
				Ingress: []cloudflare.IngressRule{{Service: "http_status:404"}},
			}); err != nil {
				return res, err
			}
		}
		rec.TunnelID = t.ID
	}
	res.TunnelID, res.TunnelName, res.Status = t.ID, t.Name, t.Status

	token, err := cf.TunnelToken(ctx, acct, t.ID)
	if err != nil {
		return res, err
	}
	if err := ensureConnector(ctx, token); err != nil {
		return res, err
	}
	res.Connector = "running"
	return res, nil
}

// ensureConnector runs berth-cloudflared with the tunnel token in the edge
// network, which the proxy joins too.
func ensureConnector(ctx context.Context, token string) error {
	if err := dockercli.EnsureNetwork(ctx, edgeNetwork, map[string]string{labelKind: "edge"}); err != nil {
		return err
	}
	st, exists, err := dockercli.InspectContainer(ctx, cloudflaredName)
	if err != nil {
		return err
	}
	if exists && dockercli.EnvMap(st.Env)["TUNNEL_TOKEN"] == token && st.Image == cloudflaredImage {
		if st.Status != "running" {
			_, err = dockercli.Run(ctx, nil, "start", cloudflaredName)
		}
		return err
	}
	if err := dockercli.RemoveContainer(ctx, cloudflaredName); err != nil {
		return err
	}
	_, err = dockercli.Run(ctx, nil, "run", "-d", "--name", cloudflaredName,
		"--restart", "unless-stopped", "--network", edgeNetwork,
		"--label", labelKind+"=tunnel",
		"-e", "TUNNEL_TOKEN="+token,
		cloudflaredImage, "tunnel", "--no-autoupdate", "run")
	return err
}

// ---------------------------------------------------------------- expose_service

// ExposeOptions configures Expose.
type ExposeOptions struct {
	Project string
	Service string
	Host    string
	// Access is a reusable Access policy name, or AccessPublic. Exactly one
	// of Access and AccessEmails must be given.
	Access       string
	AccessEmails []string
	// SetAccessEnv sets CF_ACCESS_TEAM_DOMAIN and CF_ACCESS_AUD on the
	// service (and redeploys it), for apps that verify Access tokens.
	SetAccessEnv bool
	// Services this frontend calls (found in its build_env) that are not
	// published yet are mounted under its host at /_berth/<service>, behind
	// the same Access login. BackendHosts publishes some of them on their own
	// host instead: service -> host.
	BackendHosts map[string]string
	// BackendAccess is the access of the BackendHosts backends (policy name
	// or "public").
	BackendAccess string
}

// ExposeResult is the outcome of Expose.
type ExposeResult struct {
	OK          bool            `json:"ok"`
	InternetURL string          `json:"internet_url,omitempty"`
	Access      string          `json:"access,omitempty" jsonschema:"policy name, emails or public"`
	AccessAUD   string          `json:"access_aud,omitempty" jsonschema:"AUD tag of the Access application, for apps that verify Access tokens"`
	TeamDomain  string          `json:"team_domain,omitempty"`
	Tunnel      *TunnelResult   `json:"tunnel,omitempty"`
	Backends    []BackendResult `json:"backends,omitempty" jsonschema:"backends this frontend calls, published with it: mounted under its host at /_berth/<service>, or on their own host (backend_hosts)"`
	Rebuild     *RedeployResult `json:"rebuild,omitempty" jsonschema:"the frontend rebuilt with the backends' internet URLs in its build_env"`
	AlreadyDone bool            `json:"already_done,omitempty"`
	Warnings    []string        `json:"warnings,omitempty"`
	Hint        string          `json:"hint,omitempty"`
	Service     string          `json:"service"`
}

// BackendResult is a backend Expose published for a frontend.
type BackendResult struct {
	Service     string   `json:"service"`
	OK          bool     `json:"ok"`
	InternetURL string   `json:"internet_url,omitempty"`
	Access      string   `json:"access,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
}

// Expose publishes a running app service at https://<host> through the
// shared tunnel, behind Access unless access is "public".
func Expose(ctx context.Context, o ExposeOptions) (ExposeResult, error) {
	res := ExposeResult{Service: o.Project + "/" + o.Service}
	if err := checkNames(o.Project, o.Service); err != nil {
		return res, err
	}
	o.Host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(o.Host), "."))
	if o.Host == "" {
		return res, errors.New("host is required: propose a name to the user (e.g. myapp.example.com) and pass it once they confirm")
	}
	if err := checkAccessChoice(o.Access, o.AccessEmails); err != nil {
		return res, err
	}
	st, err := appContainer(ctx, o.Project, o.Service)
	if err != nil {
		return res, err
	}
	if st.Labels[labelPublic] != "true" {
		return res, fmt.Errorf("%s/%s is not routed by the local proxy; run run_service with public=true first", o.Project, o.Service)
	}

	rec, err := loadPublic()
	if err != nil {
		return res, err
	}
	if cur, ok := rec.find(o.Project, o.Service); ok {
		if cur.Host == o.Host {
			res.OK, res.AlreadyDone, res.InternetURL, res.Access, res.AccessAUD = true, true, "https://"+cur.Host, cur.Access, cur.AccessAUD
			return res, nil
		}
		return res, fmt.Errorf("%s/%s is already published at %s; unexpose_service it first to change the host", o.Project, o.Service, cur.Host)
	}
	if other, ok := rec.byHost(o.Host); ok {
		return res, fmt.Errorf("%s is already used by %s/%s", o.Host, other.Project, other.Service)
	}

	// A frontend that calls other services of the project through their
	// local URLs needs them published too, and rebuilt with their https URLs.
	// By default they are mounted under this frontend's host, so the browser
	// calls them on the same host with the same Access cookie.
	buildEnv := buildEnvOf(st)
	refs := localRefs(buildEnv, o.Project, o.Service)
	var mounts []publicMount
	for b := range o.BackendHosts {
		if !contains(refs, b) {
			return res, fmt.Errorf("backend_hosts: %s/%s's build_env does not call %s (it calls: %s)", o.Project, o.Service, b, strings.Join(refs, ", "))
		}
	}
	for _, b := range refs {
		if _, ok := rec.find(o.Project, b); ok || o.BackendHosts[b] != "" {
			continue
		}
		bst, err := appContainer(ctx, o.Project, b)
		if err != nil {
			return res, fmt.Errorf("%s/%s calls %s: %w", o.Project, o.Service, b, err)
		}
		if bst.Labels[labelPublic] != "true" {
			return res, fmt.Errorf("%s/%s calls %s, which is not routed by the local proxy; run run_service for it with public=true first", o.Project, o.Service, b)
		}
		mounts = append(mounts, publicMount{Service: b, Path: mountPath(b)})
	}
	if len(o.BackendHosts) > 0 {
		if err := checkAccessChoice(o.BackendAccess, nil); err != nil {
			return res, fmt.Errorf("backend_access: %w", err)
		}
	}

	cf, err := newCloudflare()
	if err != nil {
		return res, err
	}
	if rec.AccountID, err = cf.AccountID(ctx); err != nil {
		return res, err
	}
	zones, err := cf.Zones(ctx, rec.AccountID)
	if err != nil {
		return res, err
	}
	zone, err := zoneForHost(o.Host, zones)
	if err != nil {
		return res, err
	}
	existing, err := cf.FindDNSRecords(ctx, zone.ID, o.Host)
	if err != nil {
		return res, err
	}
	if len(existing) > 0 {
		return res, fmt.Errorf("%s already has a DNS record (%s %s); pick another host or remove that record in Cloudflare", o.Host, existing[0].Type, existing[0].Content)
	}

	// Backends first, so the frontend never points at a URL that does not work.
	for _, b := range refs {
		if _, ok := rec.find(o.Project, b); ok || o.BackendHosts[b] == "" {
			continue
		}
		br, err := Expose(ctx, ExposeOptions{Project: o.Project, Service: b, Host: o.BackendHosts[b], Access: o.BackendAccess})
		res.Backends = append(res.Backends, BackendResult{Service: b, OK: br.OK, InternetURL: br.InternetURL, Access: br.Access, Warnings: br.Warnings})
		if err != nil {
			return res, fmt.Errorf("publish backend %s: %w", b, err)
		}
	}
	if len(o.BackendHosts) > 0 && o.BackendAccess != AccessPublic {
		res.Warnings = append(res.Warnings, "The backend_hosts backends are behind Access on their own hosts. A browser call from the frontend to another host carries no Access cookie unless the app sends credentials and Access allows the frontend's origin (CORS settings in the Access application); if the calls fail, publish the API with backend_access=public and rely on the API's own auth, or tell the user.")
	}
	if len(res.Backends) > 0 {
		acct := rec.AccountID
		if rec, err = loadPublic(); err != nil { // the backends were added to it
			return res, err
		}
		rec.AccountID = firstNonEmpty(rec.AccountID, acct)
	}

	// From here on, undo what was done if a later step fails.
	var undo []func()
	fail := func(err error) (ExposeResult, error) {
		for i := len(undo) - 1; i >= 0; i-- {
			undo[i]()
		}
		return res, err
	}

	if len(refs) > 0 {
		urls := map[string]string{}
		for _, s := range rec.Services {
			if s.Project == o.Project {
				urls[s.Service] = "https://" + s.Host
			}
		}
		for _, mt := range mounts {
			urls[mt.Service] = "https://" + o.Host + mt.Path
		}
		rb, err := redeployWithBuildEnv(ctx, o.Project, o.Service, toInternet(buildEnv, o.Project, urls))
		res.Rebuild = &rb
		if err != nil || !rb.OK {
			res.Hint = "Rebuilding the frontend with the backends' internet URLs failed, so it was not published (backends published on their own hosts stay published). Read rebuild.build.log."
			return res, err
		}
		// Rebuilt with internet URLs that will not work if publishing fails.
		undo = append(undo, func() { _, _ = redeployWithBuildEnv(ctx, o.Project, o.Service, buildEnv) })
	}

	tr, err := ensureTunnel(ctx, cf, &rec)
	res.Tunnel = &tr
	if err != nil {
		return fail(err)
	}
	if err := ensureProxy(ctx, o.Project); err != nil {
		return fail(err)
	}

	ps := publicService{Project: o.Project, Service: o.Service, Host: o.Host, ZoneID: zone.ID, PublishedAt: time.Now().UTC().Format(time.RFC3339), Mounts: mounts}

	switch {
	case o.Access == AccessPublic:
		ps.Access = AccessPublic
		res.Warnings = append(res.Warnings, "Published without Access: anyone with the URL can reach it.")
	default:
		var policyID string
		if len(o.AccessEmails) > 0 {
			p, err := cf.CreateEmailPolicy(ctx, rec.AccountID, "berth: "+o.Host, o.AccessEmails)
			if err != nil {
				return fail(err)
			}
			policyID, ps.Access, ps.PolicyID = p.ID, "emails", p.ID
			undo = append(undo, func() { _ = cf.DeleteAccessPolicy(ctx, rec.AccountID, p.ID) })
		} else {
			if policyID, err = policyByName(ctx, cf, rec.AccountID, o.Access); err != nil {
				return fail(err)
			}
			ps.Access = o.Access
		}
		if old, found, err := cf.FindAccessApp(ctx, rec.AccountID, o.Host); err != nil {
			return fail(err)
		} else if found {
			return fail(fmt.Errorf("an Access application (%q) already protects %s; remove it in Cloudflare or pick another host", old.Name, o.Host))
		}
		app, err := cf.CreateAccessApp(ctx, rec.AccountID, "berth: "+o.Project+"/"+o.Service, o.Host, accessSession, []string{policyID})
		if err != nil {
			return fail(err)
		}
		ps.AccessAppID, ps.AccessAUD = app.ID, app.AUD
		undo = append(undo, func() { _ = cf.DeleteAccessApp(ctx, rec.AccountID, app.ID) })
	}

	// The proxy route, then the tunnel route, then DNS: the host only
	// resolves once everything behind it is in place.
	routes := append(append([]publicService(nil), rec.Services...), ps)
	if err := writeProxyRoutes(ctx, routes); err != nil {
		return fail(err)
	}
	undo = append(undo, func() { _ = writeProxyRoutes(ctx, rec.Services) })

	cfg, err := cf.GetTunnelConfig(ctx, rec.AccountID, rec.TunnelID)
	if err != nil {
		return fail(err)
	}
	cfg.Ingress = withRoute(cfg.Ingress, o.Host)
	if err := cf.PutTunnelConfig(ctx, rec.AccountID, rec.TunnelID, cfg); err != nil {
		return fail(err)
	}
	undo = append(undo, func() {
		if c, err := cf.GetTunnelConfig(ctx, rec.AccountID, rec.TunnelID); err == nil {
			c.Ingress = withoutRoute(c.Ingress, o.Host)
			_ = cf.PutTunnelConfig(ctx, rec.AccountID, rec.TunnelID, c)
		}
	})

	dns, err := cf.CreateDNSRecord(ctx, zone.ID, cloudflare.DNSRecord{
		Type: "CNAME", Name: o.Host, Content: rec.TunnelID + ".cfargotunnel.com", Proxied: true,
		Comment: berthComment(o.Project, o.Service),
	})
	if err != nil {
		return fail(err)
	}
	ps.DNSRecordID = dns.ID

	rec.Services = append(rec.Services, ps)
	if err := savePublic(rec); err != nil {
		return res, err
	}
	res.OK, res.InternetURL, res.Access, res.AccessAUD = true, "https://"+o.Host, ps.Access, ps.AccessAUD
	for _, mt := range mounts {
		res.Backends = append(res.Backends, BackendResult{Service: mt.Service, OK: true, InternetURL: "https://" + o.Host + mt.Path, Access: ps.Access + ", via " + o.Service})
	}
	if len(mounts) > 0 {
		res.Warnings = append(res.Warnings, "Backends are reached under this host at "+mountPrefix+"<service> (the prefix is removed before they get the request), so the frontend's build_env URLs now end in that path. This works when the frontend adds paths after the build_env value. If the frontend's API calls fail, for example because it builds URLs with new URL('/path', base) or the backend redirects to its own absolute paths, unexpose the frontend and publish again with backend_hosts.")
	}

	if o.SetAccessEnv && ps.Access != AccessPublic {
		team, err := cf.TeamDomain(ctx, rec.AccountID)
		if err != nil {
			res.Warnings = append(res.Warnings, "could not read the Access team domain, so CF_ACCESS_* were not set: "+err.Error())
			return res, nil
		}
		res.TeamDomain = team
		run, err := RunService(ctx, RunOptions{Project: o.Project, Service: o.Service, Env: map[string]string{
			"CF_ACCESS_TEAM_DOMAIN": team, "CF_ACCESS_AUD": ps.AccessAUD,
		}})
		if err != nil || !run.OK {
			res.Warnings = append(res.Warnings, fmt.Sprintf("published, but restarting it with CF_ACCESS_* failed: %v %s", err, run.HealthCheck))
		} else {
			markAccessEnv(o.Project, o.Service)
		}
	}
	return res, nil
}

func markAccessEnv(project, svc string) {
	rec, err := loadPublic()
	if err != nil {
		return
	}
	for i := range rec.Services {
		if rec.Services[i].Project == project && rec.Services[i].Service == svc {
			rec.Services[i].AccessEnv = true
		}
	}
	_ = savePublic(rec)
}

func checkAccessChoice(access string, emails []string) error {
	access = strings.TrimSpace(access)
	switch {
	case access == "" && len(emails) == 0:
		return errors.New("access is required: a reusable Access policy name, access_emails, or \"public\" (anyone can reach it); ask the user")
	case access != "" && len(emails) > 0:
		return errors.New("pass either access or access_emails, not both")
	}
	for _, e := range emails {
		if !strings.Contains(e, "@") {
			return fmt.Errorf("access_emails: %q is not an email address", e)
		}
	}
	return nil
}

func policyByName(ctx context.Context, cf *cloudflare.Client, account, name string) (string, error) {
	ps, err := cf.AccessPolicies(ctx, account)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(ps))
	for _, p := range ps {
		if p.Name == name {
			return p.ID, nil
		}
		names = append(names, fmt.Sprintf("%q", p.Name))
	}
	return "", fmt.Errorf("no reusable Access policy named %q (policies: %s)", name, strings.Join(names, ", "))
}

func appContainer(ctx context.Context, project, svc string) (dockercli.ContainerState, error) {
	st, exists, err := dockercli.InspectContainer(ctx, containerName(project, svc))
	if err != nil {
		return st, err
	}
	if !exists || !ownedBy(st, project, svc) {
		return st, fmt.Errorf("service %s/%s is not deployed", project, svc)
	}
	if st.Labels[labelKind] != "app" {
		return st, fmt.Errorf("%s/%s is a database; only app services can be published", project, svc)
	}
	return st, nil
}

// ---------------------------------------------------------------- unexpose_service

// UnexposeResult is the outcome of Unexpose.
type UnexposeResult struct {
	OK       bool            `json:"ok"`
	Host     string          `json:"host,omitempty"`
	Removed  []string        `json:"removed" jsonschema:"what was removed on Cloudflare"`
	Rebuild  *RedeployResult `json:"rebuild,omitempty" jsonschema:"the frontend rebuilt with its backends' local URLs again"`
	Warnings []string        `json:"warnings,omitempty"`
}

// Unexpose stops publishing a service: it removes its DNS record, tunnel
// route, Access application (and the policy berth made for it) and proxy
// route. A frontend whose build_env was switched to internet URLs is rebuilt
// with the local URLs again.
func Unexpose(ctx context.Context, project, svc string) (UnexposeResult, error) {
	return unexpose(ctx, project, svc, true)
}

func unexpose(ctx context.Context, project, svc string, restore bool) (UnexposeResult, error) {
	res := UnexposeResult{Removed: []string{}}
	if err := checkNames(project, svc); err != nil {
		return res, err
	}
	rec, err := loadPublic()
	if err != nil {
		return res, err
	}
	ps, ok := rec.find(project, svc)
	if !ok {
		return res, fmt.Errorf("%s/%s is not published", project, svc)
	}
	res.Host = ps.Host

	if restore {
		// Published frontends that call this service would break.
		var users []string
		for _, other := range rec.Services {
			if other.Project != project || other.Service == svc {
				continue
			}
			if st, ok, err := dockercli.InspectContainer(ctx, containerName(project, other.Service)); err == nil && ok {
				for _, r := range internetRefs(buildEnvOf(st), project, rec) {
					if r.URL == "https://"+ps.Host { // its own host, not a mount of it under another frontend
						users = append(users, other.Service)
					}
				}
			}
		}
		if len(users) > 0 {
			return res, fmt.Errorf("published frontends %s call %s at https://%s; unexpose them first", strings.Join(users, ", "), svc, ps.Host)
		}
	}

	cf, err := newCloudflare()
	if err != nil {
		return res, err
	}
	if ps.DNSRecordID != "" {
		if err := cf.DeleteDNSRecord(ctx, ps.ZoneID, ps.DNSRecordID); err != nil {
			return res, err
		}
		res.Removed = append(res.Removed, "dns record "+ps.Host)
	}
	if rec.TunnelID != "" {
		cfg, err := cf.GetTunnelConfig(ctx, rec.AccountID, rec.TunnelID)
		if err != nil && !cloudflare.NotFound(err) {
			return res, err
		}
		if err == nil {
			cfg.Ingress = withoutRoute(cfg.Ingress, ps.Host)
			if err := cf.PutTunnelConfig(ctx, rec.AccountID, rec.TunnelID, cfg); err != nil {
				return res, err
			}
			res.Removed = append(res.Removed, "tunnel route "+ps.Host)
		}
	}
	if ps.AccessAppID != "" {
		if err := cf.DeleteAccessApp(ctx, rec.AccountID, ps.AccessAppID); err != nil {
			return res, err
		}
		res.Removed = append(res.Removed, "access application")
	}
	if ps.PolicyID != "" {
		if err := cf.DeleteAccessPolicy(ctx, rec.AccountID, ps.PolicyID); err != nil {
			res.Warnings = append(res.Warnings, "could not delete the Access policy berth created: "+err.Error())
		} else {
			res.Removed = append(res.Removed, "access policy")
		}
	}
	rec.remove(project, svc)
	if err := savePublic(rec); err != nil {
		return res, err
	}
	if err := writeProxyRoutes(ctx, rec.Services); err != nil {
		res.Warnings = append(res.Warnings, "could not update the proxy routes: "+err.Error())
	}
	res.OK = true

	if !restore {
		return res, nil
	}
	st, ok, err := dockercli.InspectContainer(ctx, containerName(project, svc))
	if err != nil || !ok {
		return res, nil
	}
	if ps.AccessEnv {
		run, err := RunService(ctx, RunOptions{Project: project, Service: svc, UnsetEnv: []string{"CF_ACCESS_TEAM_DOMAIN", "CF_ACCESS_AUD"}})
		if err != nil || !run.OK {
			res.Warnings = append(res.Warnings, fmt.Sprintf("could not remove CF_ACCESS_* from the service: %v %s", err, run.HealthCheck))
		}
	}
	// Switch a frontend back to its backends' local URLs.
	env := buildEnvOf(st)
	all := append(append([]publicService(nil), rec.Services...), ps)
	var refs []serviceURL
	for _, r := range internetRefs(env, project, publicRecord{Services: all}) {
		if r.Service != svc {
			refs = append(refs, r)
		}
	}
	if len(refs) > 0 {
		rb, err := redeployWithBuildEnv(ctx, project, svc, toLocal(env, project, refs))
		res.Rebuild = &rb
		if err != nil || !rb.OK {
			res.Warnings = append(res.Warnings, fmt.Sprintf("unpublished, but rebuilding it with the local backend URLs failed (%v); its build_env still points at the internet URLs", err))
		}
	}
	return res, nil
}

// unexposeProject removes every published service of project (or the one
// service svc) without rebuilding anything; destroy uses it.
func unexposeProject(ctx context.Context, project, svc string) []string {
	rec, err := loadPublic()
	if err != nil {
		return []string{err.Error()}
	}
	var warnings []string
	for _, s := range rec.Services {
		if s.Project != project || (svc != "" && s.Service != svc) {
			continue
		}
		if _, err := unexpose(ctx, s.Project, s.Service, false); err != nil {
			warnings = append(warnings, fmt.Sprintf("could not unpublish %s (https://%s); run unexpose_service later: %v", s.Service, s.Host, err))
		}
	}
	return warnings
}

// ---------------------------------------------------------------- status

// TunnelStatus is the local view of the shared tunnel.
type TunnelStatus struct {
	TunnelID  string `json:"tunnel_id,omitempty"`
	Connector string `json:"connector" jsonschema:"state of the berth-cloudflared container: running, exited, ... or missing"`
	Published int    `json:"published" jsonschema:"number of published services"`
}

// Tunnel reports the shared tunnel's connector, or nil if berth never set one up.
func Tunnel(ctx context.Context) *TunnelStatus {
	rec, _ := loadPublic()
	st, ok, err := dockercli.InspectContainer(ctx, cloudflaredName)
	if rec.TunnelID == "" && (err != nil || !ok) {
		return nil
	}
	ts := &TunnelStatus{TunnelID: rec.TunnelID, Published: len(rec.Services), Connector: "missing"}
	if err == nil && ok {
		ts.Connector = st.Status
	}
	return ts
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
