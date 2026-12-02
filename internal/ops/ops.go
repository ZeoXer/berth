// Package ops implements berth's operations on top of the docker CLI.
//
// Docker itself is the source of truth: every container, network and volume
// berth creates carries labels (berth.project, berth.service,
// berth.kind), so status is always read back from Docker instead of a
// separate state file that could drift.
package ops

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/andrewyang/berth/internal/analyze"
	"github.com/andrewyang/berth/internal/dockercli"
	"github.com/andrewyang/berth/internal/titleprefix"
	"github.com/andrewyang/berth/internal/zbpack"
)

const (
	labelProject = "berth.project"
	labelService = "berth.service"
	labelKind    = "berth.kind"
	labelDBType  = "berth.dbtype"

	proxyName  = "berth-traefik"
	proxyImage = "traefik:v3"
	// labelProxyVersion marks the proxy's configuration, so an older proxy
	// is recreated when berth needs a newer one.
	labelProxyVersion = "berth.proxy-version"

	maxLogBytes        = 12 * 1024
	maxDockerfileBytes = 16 * 1024
)

// HTTPPort is the host port the local reverse proxy listens on.
func HTTPPort() int {
	if v := os.Getenv("BERTH_HTTP_PORT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 80
}

// Domain is the suffix used for local service URLs: <service>.<project>.<Domain>.
func Domain() string {
	if v := os.Getenv("BERTH_DOMAIN"); v != "" {
		return strings.Trim(v, ".")
	}
	return "localhost"
}

func stateDir(project string) string {
	base := os.Getenv("BERTH_STATE_DIR")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".berth")
	}
	return filepath.Join(base, project)
}

func networkName(project string) string { return "berth-" + project }

// Names join project and service with "--". Sanitize never lets a name contain
// "--", so different (project, service) pairs can never map to the same name.
func containerName(project, svc string) string { return project + "--" + svc }
func imageTag(project, svc string) string      { return "berth/" + project + "--" + svc + ":latest" }
func volumeName(project, svc, name string) string {
	return volumePrefix(project, svc) + name
}
func volumePrefix(project, svc string) string { return "berth-" + project + "--" + svc + "--" }
func routerName(project, svc string) string   { return project + "--" + svc }

// ServiceURL is the public local URL of a service routed by the proxy.
func ServiceURL(project, svc string) string {
	host := svc + "." + project + "." + Domain()
	if p := HTTPPort(); p != 80 {
		return fmt.Sprintf("http://%s:%d", host, p)
	}
	return "http://" + host
}

// TitlePrefix is put before the page title of public services, so their
// browser tabs stand out from production ones. BERTH_TITLE_PREFIX overrides
// the default "[berth] "; setting it to "" turns the prefix off.
func TitlePrefix() string {
	if v, ok := os.LookupEnv("BERTH_TITLE_PREFIX"); ok {
		return v
	}
	return "[berth] "
}

func checkNames(project, svc string) error {
	if project == "" || analyze.Sanitize(project) != project {
		return fmt.Errorf("invalid project name %q: use lowercase letters, digits and dashes (e.g. %q)", project, analyze.Sanitize(project))
	}
	if svc != "" && analyze.Sanitize(svc) != svc {
		return fmt.Errorf("invalid service name %q: use lowercase letters, digits and dashes (e.g. %q)", svc, analyze.Sanitize(svc))
	}
	return nil
}

func randomSecret(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ---------------------------------------------------------------- databases

// DatabaseInfo describes a database container and how to reach it.
type DatabaseInfo struct {
	Project  string `json:"project"`
	Service  string `json:"service"`
	Type     string `json:"type"`
	Image    string `json:"image"`
	Status   string `json:"status"`
	Host     string `json:"host" jsonschema:"hostname other services in the project use to reach it"`
	Port     int    `json:"port"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
	Database string `json:"database,omitempty"`
	// SuggestedEnv holds the variables to pass to the services that use this
	// database (e.g. DATABASE_URL).
	SuggestedEnv map[string]string `json:"suggested_env"`
	HostPort     int               `json:"host_port,omitempty" jsonschema:"port published on this computer for debugging, if any"`
	Created      bool              `json:"created" jsonschema:"false when an existing database was reused"`
}

type dbSpec struct {
	image     string
	port      int
	dataDir   string
	env       func(user, pass, db string) []string
	ready     func(user, pass string) []string // command for `docker exec`
	defUser   string
	suggested func(host string, port int, user, pass, db string) map[string]string
}

var dbSpecs = map[string]dbSpec{
	"postgres": {
		image: "postgres:17-alpine", port: 5432, dataDir: "/var/lib/postgresql/data", defUser: "postgres",
		env: func(u, p, d string) []string {
			return []string{"POSTGRES_USER=" + u, "POSTGRES_PASSWORD=" + p, "POSTGRES_DB=" + d}
		},
		ready: func(u, _ string) []string { return []string{"pg_isready", "-U", u, "-h", "127.0.0.1"} },
		suggested: func(h string, port int, u, p, d string) map[string]string {
			return map[string]string{
				"DATABASE_URL": fmt.Sprintf("postgres://%s:%s@%s:%d/%s", u, p, h, port, d),
				"PGHOST":       h, "PGPORT": strconv.Itoa(port), "PGUSER": u, "PGPASSWORD": p, "PGDATABASE": d,
			}
		},
	},
	"mysql": {
		image: "mysql:8.4", port: 3306, dataDir: "/var/lib/mysql", defUser: "root",
		env: func(_, p, d string) []string { return []string{"MYSQL_ROOT_PASSWORD=" + p, "MYSQL_DATABASE=" + d} },
		ready: func(_, p string) []string {
			return []string{"mysqladmin", "ping", "-h", "127.0.0.1", "-uroot", "-p" + p, "--silent"}
		},
		suggested: func(h string, port int, u, p, d string) map[string]string {
			return map[string]string{
				"DATABASE_URL": fmt.Sprintf("mysql://%s:%s@%s:%d/%s", u, p, h, port, d),
				"MYSQL_HOST":   h, "MYSQL_PORT": strconv.Itoa(port), "MYSQL_USER": u, "MYSQL_PASSWORD": p, "MYSQL_DATABASE": d,
			}
		},
	},
	"redis": {
		image: "redis:7-alpine", port: 6379, dataDir: "/data",
		// REDIS_PASSWORD is not read by the image; it is stored so the
		// password can be recovered when the database is reused.
		env:   func(_, p, _ string) []string { return []string{"REDIS_PASSWORD=" + p} },
		ready: func(_, p string) []string { return []string{"redis-cli", "-a", p, "--no-auth-warning", "ping"} },
		suggested: func(h string, port int, _, p, _ string) map[string]string {
			return map[string]string{"REDIS_URL": fmt.Sprintf("redis://:%s@%s:%d", p, h, port)}
		},
	},
	"mongodb": {
		image: "mongo:7", port: 27017, dataDir: "/data/db", defUser: "root",
		env: func(u, p, _ string) []string {
			return []string{"MONGO_INITDB_ROOT_USERNAME=" + u, "MONGO_INITDB_ROOT_PASSWORD=" + p}
		},
		ready: func(_, _ string) []string {
			return []string{"mongosh", "--quiet", "--eval", "db.adminCommand('ping').ok"}
		},
		suggested: func(h string, port int, u, p, d string) map[string]string {
			return map[string]string{
				"MONGODB_URI": fmt.Sprintf("mongodb://%s:%s@%s:%d/%s?authSource=admin", u, p, h, port, d),
			}
		},
	},
}

// SupportedDatabases lists the database types CreateDatabase accepts.
func SupportedDatabases() []string {
	out := make([]string, 0, len(dbSpecs))
	for k := range dbSpecs {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// CreateDatabase starts (or reuses) a database container in the project network.
func CreateDatabase(ctx context.Context, project, svc, dbType, dbName string, publishPort int) (DatabaseInfo, error) {
	spec, ok := dbSpecs[dbType]
	if !ok {
		return DatabaseInfo{}, fmt.Errorf("unsupported database type %q (supported: %s)", dbType, strings.Join(SupportedDatabases(), ", "))
	}
	if svc == "" {
		svc = dbType
	}
	if err := checkNames(project, svc); err != nil {
		return DatabaseInfo{}, err
	}
	if dbName == "" {
		dbName = strings.ReplaceAll(project, "-", "_")
	}
	name := containerName(project, svc)
	info := DatabaseInfo{Project: project, Service: svc, Type: dbType, Image: spec.image, Host: svc, Port: spec.port, Database: dbName}

	// Reuse an existing database and read its credentials back.
	if st, exists, err := dockercli.InspectContainer(ctx, name); err != nil {
		return info, err
	} else if exists {
		if st.Labels[labelKind] != "database" || !ownedBy(st, project, svc) {
			return info, fmt.Errorf("container %s exists but is not a berth database of project %s; pick another service name", name, project)
		}
		env := dockercli.EnvMap(st.Env)
		user, pass := credentialsFromEnv(dbType, env)
		if dbType != "redis" {
			info.Database = firstNonEmpty(env["POSTGRES_DB"], env["MYSQL_DATABASE"], dbName)
		} else {
			info.Database = ""
		}
		if st.Status != "running" {
			if _, err := dockercli.Run(ctx, nil, "start", name); err != nil {
				return info, err
			}
		}
		info.User, info.Password, info.Image = user, pass, st.Image
		info.SuggestedEnv = spec.suggested(svc, spec.port, user, pass, info.Database)
		info.Status, err = waitDBReady(ctx, name, spec, user, pass)
		return info, err
	}

	if err := dockercli.EnsureNetwork(ctx, networkName(project), map[string]string{labelProject: project}); err != nil {
		return info, err
	}
	user, pass := spec.defUser, randomSecret(16)
	args := []string{
		"run", "-d", "--name", name,
		"--network", networkName(project), "--network-alias", svc,
		"--restart", "unless-stopped",
		"--label", labelProject + "=" + project, "--label", labelService + "=" + svc,
		"--label", labelKind + "=database", "--label", labelDBType + "=" + dbType,
		"-v", volumeName(project, svc, "data") + ":" + spec.dataDir,
	}
	for _, e := range spec.env(user, pass, dbName) {
		args = append(args, "-e", e)
	}
	if publishPort > 0 {
		args = append(args, "-p", fmt.Sprintf("127.0.0.1:%d:%d", publishPort, spec.port))
		info.HostPort = publishPort
	}
	args = append(args, spec.image)
	if dbType == "redis" {
		args = append(args, "redis-server", "--requirepass", pass, "--appendonly", "yes")
	}
	if _, err := dockercli.Run(ctx, nil, args...); err != nil {
		return info, err
	}
	if dbType == "redis" {
		user, info.Database = "", ""
	}
	info.User, info.Password, info.Created = user, pass, true
	info.SuggestedEnv = spec.suggested(svc, spec.port, user, pass, info.Database)
	status, err := waitDBReady(ctx, name, spec, user, pass)
	info.Status = status
	return info, err
}

func credentialsFromEnv(dbType string, env map[string]string) (string, string) {
	switch dbType {
	case "postgres":
		return env["POSTGRES_USER"], env["POSTGRES_PASSWORD"]
	case "mysql":
		return "root", env["MYSQL_ROOT_PASSWORD"]
	case "mongodb":
		return env["MONGO_INITDB_ROOT_USERNAME"], env["MONGO_INITDB_ROOT_PASSWORD"]
	case "redis":
		return "", env["REDIS_PASSWORD"]
	}
	return "", ""
}

func waitDBReady(ctx context.Context, name string, spec dbSpec, user, pass string) (string, error) {
	deadline := time.Now().Add(90 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		st, ok, err := dockercli.InspectContainer(ctx, name)
		if err == nil && ok && st.Status != "running" && st.Status != "created" && st.Status != "restarting" {
			logs, _ := dockercli.RunCombined(ctx, "logs", "--tail", "50", name)
			return st.Status, fmt.Errorf("database container stopped (%s, exit %d): %s", st.Status, st.ExitCode, dockercli.Tail(logs, 4000))
		}
		args := append([]string{"exec", name}, spec.ready(user, pass)...)
		if _, err := dockercli.Run(ctx, nil, args...); err == nil {
			return "ready", nil
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return "starting", ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return "starting", fmt.Errorf("database did not become ready within 90s: %v", lastErr)
}

// ---------------------------------------------------------------- build

// BuildResult is the outcome of BuildService.
type BuildResult struct {
	OK               bool              `json:"ok"`
	Image            string            `json:"image,omitempty"`
	DockerfileSource string            `json:"dockerfile_source" jsonschema:"repo (the project's own Dockerfile), override (given by the caller) or zbpack (generated)"`
	DockerfilePath   string            `json:"dockerfile_path" jsonschema:"where the Dockerfile used for this build was saved"`
	Dockerfile       string            `json:"dockerfile" jsonschema:"the Dockerfile used, after build_env injection"`
	PlanType         string            `json:"plan_type,omitempty"`
	PlanMeta         map[string]string `json:"plan_meta,omitempty"`
	ExposedPorts     []string          `json:"exposed_ports,omitempty"`
	Platform         string            `json:"platform,omitempty"`
	Log              string            `json:"log" jsonschema:"tail of the build log"`
	Hint             string            `json:"hint,omitempty"`
	Warnings         []string          `json:"warnings,omitempty"`
	DurationSeconds  float64           `json:"duration_seconds"`
}

// BuildOptions configures BuildService.
type BuildOptions struct {
	Project    string
	Service    string
	Path       string
	BuildEnv   map[string]string
	Dockerfile string // override; when empty the repo Dockerfile or zbpack is used
	Platform   string
	NoCache    bool
}

var (
	fromLine        = regexp.MustCompile(`(?i)^\s*FROM\s+`)
	envKey          = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	escapeDirective = regexp.MustCompile(`(?i)^#\s*escape\s*=\s*(\S)\s*$`)
)

// dockerfileEscape returns the Dockerfile's escape character: "\" unless a
// `# escape=` parser directive at the top of the file says otherwise.
func dockerfileEscape(dockerfile string) string {
	for _, l := range strings.Split(dockerfile, "\n") {
		l = strings.TrimSpace(l)
		if !strings.HasPrefix(l, "#") {
			break // parser directives must come before anything else
		}
		if m := escapeDirective.FindStringSubmatch(l); m != nil {
			return m[1]
		}
	}
	return `\`
}

// quoteDockerfile quotes v for a double-quoted Dockerfile ENV value. Inside
// double quotes Dockerfile only treats the escape character before `"`, `$`
// and itself specially, so exactly those are escaped; `$` must be escaped or
// the value would undergo variable substitution.
func quoteDockerfile(v, esc string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range v {
		switch string(r) {
		case `"`, "$", esc:
			b.WriteString(esc)
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}

// InjectEnv adds `ENV K="V"` after every FROM line, so build-time variables
// are visible in every stage (the same approach zbpack uses). Keys must be
// valid variable names and values must not contain newlines or other control
// characters, which a single Dockerfile line cannot hold.
func InjectEnv(dockerfile string, env map[string]string) (string, error) {
	if len(env) == 0 {
		return dockerfile, nil
	}
	keys := make([]string, 0, len(env))
	for k, v := range env {
		if !envKey.MatchString(k) {
			return "", fmt.Errorf("build_env: invalid variable name %q (use letters, digits and underscores)", k)
		}
		if strings.IndexFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return "", fmt.Errorf("build_env: value of %s contains a newline or control character", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	esc := dockerfileEscape(dockerfile)
	var block strings.Builder
	block.WriteString("# --- injected by berth (build_env) ---\n")
	for _, k := range keys {
		fmt.Fprintf(&block, "ENV %s=%s\n", k, quoteDockerfile(env[k], esc))
	}
	lines := strings.Split(dockerfile, "\n")
	out := make([]string, 0, len(lines)+len(keys)*2)
	for _, l := range lines {
		out = append(out, l)
		if fromLine.MatchString(l) {
			out = append(out, strings.TrimRight(block.String(), "\n"))
		}
	}
	return strings.Join(out, "\n"), nil
}

// BuildService produces a container image for one service directory.
func BuildService(ctx context.Context, o BuildOptions) (BuildResult, error) {
	start := time.Now()
	res := BuildResult{Platform: o.Platform}
	if err := checkNames(o.Project, o.Service); err != nil {
		return res, err
	}
	if o.Service == "" {
		return res, errors.New("service is required")
	}
	abs, err := filepath.Abs(o.Path)
	if err != nil {
		return res, err
	}
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		return res, fmt.Errorf("path %s is not a directory", abs)
	}

	dockerfile := o.Dockerfile
	switch {
	case dockerfile != "":
		res.DockerfileSource = "override"
	case fileExists(filepath.Join(abs, "Dockerfile")):
		b, err := os.ReadFile(filepath.Join(abs, "Dockerfile"))
		if err != nil {
			return res, err
		}
		dockerfile, res.DockerfileSource = string(b), "repo"
	default:
		plan, err := zbpack.Run(ctx, abs, o.Service)
		if err != nil {
			res.Hint = "zbpack could not plan this directory. Write a Dockerfile yourself and call build_service again with the dockerfile parameter."
			return res, err
		}
		dockerfile, res.DockerfileSource = plan.Dockerfile, "zbpack"
		res.PlanType, res.PlanMeta = plan.PlanType, plan.PlanMeta
	}
	dockerfile, err = InjectEnv(dockerfile, o.BuildEnv)
	if err != nil {
		return res, err
	}
	res.Dockerfile = dockercli.Tail(dockerfile, maxDockerfileBytes)

	dir := stateDir(o.Project)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return res, err
	}
	res.DockerfilePath = filepath.Join(dir, o.Service+".Dockerfile")
	if err := os.WriteFile(res.DockerfilePath, []byte(dockerfile), 0o644); err != nil {
		return res, err
	}
	if res.DockerfileSource == "override" {
		// Kept as given (before build_env injection) so Redeploy can reuse it.
		if err := os.WriteFile(overrideDockerfilePath(o.Project, o.Service), []byte(o.Dockerfile), 0o644); err != nil {
			return res, err
		}
	}

	tag := imageTag(o.Project, o.Service)
	args := []string{"build", "--progress", "plain", "-t", tag, "-f", res.DockerfilePath,
		"--label", labelProject + "=" + o.Project, "--label", labelService + "=" + o.Service}
	snap, snapErr := snapshotSource(ctx, abs)
	if snapErr != nil {
		res.Warnings = append(res.Warnings, "could not fingerprint the source, so get_status cannot tell when it changes: "+snapErr.Error())
	}
	labels := buildLabels(abs, res.DockerfileSource, o, snap, start)
	for _, k := range sortedKeys(labels) {
		args = append(args, "--label", k+"="+labels[k])
	}
	if o.Platform != "" {
		args = append(args, "--platform", o.Platform)
	}
	if o.NoCache {
		args = append(args, "--no-cache")
	}
	args = append(args, abs)

	bctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	logs, buildErr := dockercli.RunCombined(bctx, args...)
	res.Log = dockercli.Tail(logs, maxLogBytes)
	res.DurationSeconds = time.Since(start).Seconds()
	if buildErr != nil {
		res.Hint = "Read the log, fix the Dockerfile (or the project's source if the error is in the code) and call build_service again; pass the corrected Dockerfile in the dockerfile parameter."
		return res, nil // a failed build is a normal result for the agent to act on
	}
	res.OK, res.Image = true, tag
	res.ExposedPorts, _ = dockercli.ImageExposedPorts(ctx, tag)
	sort.Strings(res.ExposedPorts)
	return res, nil
}

// ---------------------------------------------------------------- run

// RunOptions configures RunService.
// Zero values (and a nil Public) mean "not given": the previous container's
// setting is kept, or a default is used on a first deploy.
type RunOptions struct {
	Project    string
	Service    string
	Image      string
	Env        map[string]string
	UnsetEnv   []string
	EnvFile    string            // absolute path of a dotenv file to load
	Volumes    map[string]string // container path -> volume name; "" removes
	Port       int
	Public     *bool
	HealthPath string
	Platform   string
}

// RunResult is the outcome of RunService.
type RunResult struct {
	OK          bool              `json:"ok"`
	Container   string            `json:"container"`
	Image       string            `json:"image"`
	Status      string            `json:"status"`
	Port        int               `json:"port" jsonschema:"container port the service listens on"`
	InternalURL string            `json:"internal_url" jsonschema:"URL other services in the same project use"`
	PublicURL   string            `json:"public_url,omitempty" jsonschema:"URL to open in a browser on this computer"`
	HealthCheck string            `json:"health_check"`
	EnvKeys     []string          `json:"env_keys" jsonschema:"names of the environment variables set on the service; values are never returned"`
	CarriedOver []string          `json:"carried_over,omitempty" jsonschema:"settings kept from the previous container because they were not passed: env var names, port, public, health_path, volume:<path>"`
	FromEnvFile []string          `json:"from_env_file,omitempty" jsonschema:"variables loaded from env_file"`
	Volumes     map[string]string `json:"volumes,omitempty" jsonschema:"container path -> Docker volume"`
	Log         string            `json:"log" jsonschema:"tail of the container log"`
	Hint        string            `json:"hint,omitempty"`
}

// RunService (re)starts a service container from an image.
func RunService(ctx context.Context, o RunOptions) (RunResult, error) {
	if err := checkNames(o.Project, o.Service); err != nil {
		return RunResult{}, err
	}
	if o.Image == "" {
		o.Image = imageTag(o.Project, o.Service)
	}
	name := containerName(o.Project, o.Service)
	res := RunResult{Container: name, Image: o.Image}

	// Make sure the image is available before the running container is
	// removed, so a missing image never takes a working service down.
	if err := ensureImage(ctx, o.Image, o.Platform); err != nil {
		res.Hint = "The image is not available; the existing container (if any) was left running. Run build_service first, or check the image name."
		return res, err
	}

	var prev *serviceConfig
	if st, exists, err := dockercli.InspectContainer(ctx, name); err != nil {
		return res, err
	} else if exists && st.Labels[labelKind] == "database" {
		return res, fmt.Errorf("%s is a database container; use another service name", name)
	} else if exists && !ownedBy(st, o.Project, o.Service) {
		return res, fmt.Errorf("container %s exists but was not created by berth for %s/%s; refusing to replace it", name, o.Project, o.Service)
	} else if exists {
		c := previousConfig(ctx, st, o.Project, o.Service)
		prev = &c
	}

	var fileEnv map[string]string
	if o.EnvFile != "" {
		var err error
		if fileEnv, err = loadEnvFile(o.EnvFile); err != nil {
			return res, err
		}
		res.FromEnvFile = sortedKeys(fileEnv)
	}
	cfg, carried, err := mergeConfig(prev, o, fileEnv)
	if err != nil {
		return res, err
	}
	if cfg.Port == 0 {
		cfg.Port = guessPort(ctx, o.Image)
	}
	res.Port, res.CarriedOver = cfg.Port, carried
	res.EnvKeys = sortedKeys(cfg.Env)
	res.InternalURL = fmt.Sprintf("http://%s:%d", o.Service, cfg.Port)

	if err := dockercli.EnsureNetwork(ctx, networkName(o.Project), map[string]string{labelProject: o.Project}); err != nil {
		return res, err
	}
	if cfg.Public {
		if err := ensureProxy(ctx, o.Project); err != nil {
			return res, err
		}
	}
	if err := dockercli.RemoveContainer(ctx, name); err != nil {
		return res, err
	}

	args := []string{
		"run", "-d", "--name", name,
		"--network", networkName(o.Project), "--network-alias", o.Service,
		"--restart", "unless-stopped",
		"--label", labelProject + "=" + o.Project, "--label", labelService + "=" + o.Service,
		"--label", labelKind + "=app",
		"--label", labelPort + "=" + strconv.Itoa(cfg.Port),
		"--label", labelPublic + "=" + strconv.FormatBool(cfg.Public),
		"--label", labelEnvKeys + "=" + strings.Join(res.EnvKeys, " "),
	}
	if cfg.HealthPath != "" {
		args = append(args, "--label", labelHealthPath+"="+cfg.HealthPath)
	}
	if o.Platform != "" {
		args = append(args, "--platform", o.Platform)
	}
	for _, k := range res.EnvKeys {
		args = append(args, "-e", k+"="+cfg.Env[k])
	}
	if _, set := cfg.Env["PORT"]; !set {
		args = append(args, "-e", "PORT="+strconv.Itoa(cfg.Port))
	}
	if len(cfg.Volumes) > 0 {
		res.Volumes = map[string]string{}
		for _, p := range sortedKeys(cfg.Volumes) {
			vol := volumeName(o.Project, o.Service, cfg.Volumes[p])
			args = append(args, "-v", vol+":"+p)
			res.Volumes[p] = vol
		}
	}
	if cfg.Public {
		router := routerName(o.Project, o.Service)
		host := o.Service + "." + o.Project + "." + Domain()
		args = append(args,
			"--label", "traefik.enable=true",
			"--label", "traefik.docker.network="+networkName(o.Project),
			"--label", "traefik.http.routers."+router+".rule=Host(`"+host+"`)",
			"--label", "traefik.http.routers."+router+".entrypoints=web",
			"--label", "traefik.http.services."+router+".loadbalancer.server.port="+strconv.Itoa(cfg.Port),
		)
		if prefix := TitlePrefix(); prefix != "" {
			mw := router + "-title"
			args = append(args,
				"--label", "traefik.http.middlewares."+mw+".plugin.titleprefix.prefix="+prefix,
				"--label", "traefik.http.routers."+router+".middlewares="+mw,
			)
		}
		res.PublicURL = ServiceURL(o.Project, o.Service)
	}
	args = append(args, o.Image)

	if _, err := dockercli.Run(ctx, nil, args...); err != nil {
		res.Hint = "docker run failed; check that the image exists (build_service first) and the name is free."
		return res, err
	}

	res.Status, res.HealthCheck = waitHealthy(ctx, o.Project, o.Service, name, cfg.Public, cfg.HealthPath, 0)
	logs, _ := dockercli.RunCombined(ctx, "logs", "--tail", "80", name)
	res.Log = dockercli.Tail(logs, maxLogBytes)
	res.OK = res.Status == "running" && !strings.HasPrefix(res.HealthCheck, "failed")
	if !res.OK {
		res.Hint = "The service is not healthy. Read the log: a missing environment variable, a wrong port (the app must listen on 0.0.0.0 and the given port) or a database that is not reachable are the usual causes."
	}
	return res, nil
}

// ensureImage succeeds if image exists locally or can be pulled.
func ensureImage(ctx context.Context, image, platform string) error {
	if _, err := dockercli.Run(ctx, nil, "image", "inspect", image); err == nil {
		return nil
	}
	args := []string{"pull"}
	if platform != "" {
		args = append(args, "--platform", platform)
	}
	if _, err := dockercli.Run(ctx, nil, append(args, image)...); err != nil {
		return fmt.Errorf("image %s not found locally and could not be pulled: %w", image, err)
	}
	return nil
}

func guessPort(ctx context.Context, image string) int {
	ports, _ := dockercli.ImageExposedPorts(ctx, image)
	return pickPort(ports)
}

// Ports images expose that are never the app's HTTP port.
var adminPorts = map[int]bool{2019: true} // Caddy admin API (zbpack static sites)

// Common app ports, most likely first.
var preferredPorts = []int{8080, 3000, 80, 8000, 5000, 4000}

// pickPort chooses the app port among an image's EXPOSE entries ("8080/tcp").
// With several ports, a well-known app port wins over the lowest number, which
// is often an admin or metrics port. With none, it defaults to 8080.
func pickPort(exposed []string) int {
	var ports []int
	for _, p := range exposed {
		num, proto, _ := strings.Cut(p, "/")
		n, err := strconv.Atoi(num)
		if err != nil || (proto != "" && proto != "tcp") || adminPorts[n] {
			continue
		}
		ports = append(ports, n)
	}
	sort.Ints(ports)
	for _, want := range preferredPorts {
		for _, n := range ports {
			if n == want {
				return n
			}
		}
	}
	if len(ports) > 0 {
		return ports[0]
	}
	return 8080
}

// waitHealthy waits until a just-started container runs and answers HTTP.
// baseRestarts is the container's restart count before it was started, so
// restarts from an earlier life are not taken for a crash loop.
func waitHealthy(ctx context.Context, project, svc, name string, public bool, healthPath string, baseRestarts int) (status, health string) {
	deadline := time.Now().Add(60 * time.Second)
	stableSince := time.Time{}
	lastHTTP := "no HTTP check ran"
	for time.Now().Before(deadline) {
		st, ok, err := dockercli.InspectContainer(ctx, name)
		if err != nil || !ok {
			return "unknown", "failed: container disappeared"
		}
		if st.Status == "exited" || st.Status == "dead" || st.RestartCount > baseRestarts {
			return st.Status, fmt.Sprintf("failed: container stopped (exit code %d, restarts %d)", st.ExitCode, st.RestartCount-baseRestarts)
		}
		if st.Status == "running" {
			if stableSince.IsZero() {
				stableSince = time.Now()
			}
			if public {
				verdict, msg := checkHTTP(func(path string) (int, string, error) {
					return probe(ctx, project, svc, path)
				}, ServiceURL(project, svc), healthPath)
				lastHTTP = msg
				switch verdict {
				case healthOK:
					return "running", "ok: " + msg
				case healthFail:
					return "running", "failed: " + msg
				}
			} else if time.Since(stableSince) > 8*time.Second {
				return "running", "ok: container has been running for 8s (not public, no HTTP check)"
			}
		}
		select {
		case <-ctx.Done():
			return "unknown", "failed: " + ctx.Err().Error()
		case <-time.After(2 * time.Second):
		}
	}
	if public {
		return "running", "failed: still unhealthy after 60s, last check: " + lastHTTP
	}
	return "running", "ok"
}

type healthVerdict int

const (
	healthWait healthVerdict = iota // not healthy yet; check again
	healthOK
	healthFail // will not get better by waiting
)

// Endpoints tried when the caller gave no health_path and "/" answers 404.
var fallbackHealthPaths = []string{"/healthz", "/health", "/api/health"}

// proxyNotFound recognizes Traefik's own 404, which means it has no route for
// the host yet. (Go's http.NotFound uses the same body, so a Go app that 404s
// on the checked path looks the same and is only reported after the timeout.)
func proxyNotFound(code int, body string) bool {
	return code == 404 && strings.Contains(body, "404 page not found")
}

// checkHTTP decides whether a service is healthy from HTTP responses.
//
// Any status below 500 on the checked path means the app is serving, except
// 404: a 404 on "/" only proves the process answers HTTP (an API with routes
// under /api does that even when its database is down), so the usual health
// endpoints are tried instead. A 404 on an explicit health_path is a wrong
// path and fails at once.
func checkHTTP(get func(path string) (int, string, error), base, healthPath string) (healthVerdict, string) {
	path := healthPath
	if path == "" {
		path = "/"
	} else if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	code, body, err := get(path)
	switch {
	case err != nil:
		return healthWait, fmt.Sprintf("GET %s%s: %v", base, path, err)
	case proxyNotFound(code, body):
		return healthWait, fmt.Sprintf("GET %s%s -> 404 (the proxy has no route yet, or the app returns 404)", base, path)
	case code >= 500:
		return healthWait, fmt.Sprintf("GET %s%s -> %d", base, path, code)
	case code != 404:
		return healthOK, fmt.Sprintf("GET %s%s -> %d", base, path, code)
	case healthPath != "":
		return healthFail, fmt.Sprintf("GET %s%s -> 404: health_path does not exist in the app", base, path)
	}
	for _, p := range fallbackHealthPaths {
		c, _, err := get(p)
		switch {
		case err != nil || c == 404:
			continue
		case c >= 500:
			return healthWait, fmt.Sprintf("GET %s%s -> %d", base, p, c)
		default:
			return healthOK, fmt.Sprintf("GET %s%s -> %d", base, p, c)
		}
	}
	return healthOK, fmt.Sprintf("GET %s/ -> 404 and there is no /healthz, /health or /api/health: the app answers HTTP but its health is unverified; pass health_path for a real check", base)
}

// probe sends GET path to the local proxy with the service's Host header.
// It dials 127.0.0.1 directly so it does not depend on *.localhost resolution.
func probe(ctx context.Context, project, svc, path string) (int, string, error) {
	if path == "" {
		path = "/"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", HTTPPort(), path), nil)
	if err != nil {
		return 0, "", err
	}
	req.Host = svc + "." + project + "." + Domain()
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	return resp.StatusCode, string(b), nil
}

func ensureProxy(ctx context.Context, project string) error {
	st, exists, err := dockercli.InspectContainer(ctx, proxyName)
	if err != nil {
		return err
	}
	var networks []string
	if exists && st.Labels[labelProxyVersion] != proxyVersion() {
		// Recreate an outdated proxy and reattach it to every project.
		if networks, err = berthNetworks(ctx, proxyName); err != nil {
			return err
		}
		if err := dockercli.RemoveContainer(ctx, proxyName); err != nil {
			return err
		}
		exists = false
	}
	if !exists {
		if err := portFree(HTTPPort()); err != nil {
			return fmt.Errorf("cannot start the local proxy on port %d: %v (set BERTH_HTTP_PORT to another port)", HTTPPort(), err)
		}
		if err := createProxy(ctx); err != nil {
			return fmt.Errorf("start proxy: %w", err)
		}
		for _, n := range networks {
			if err := dockercli.ConnectNetwork(ctx, n, proxyName); err != nil {
				return err
			}
		}
	} else if st.Status != "running" {
		if _, err := dockercli.Run(ctx, nil, "start", proxyName); err != nil {
			return err
		}
	}
	if err := dockercli.ConnectNetwork(ctx, networkName(project), proxyName); err != nil {
		return err
	}
	// berth-cloudflared reaches the proxy through the edge network.
	if _, err := dockercli.Run(ctx, nil, "network", "inspect", edgeNetwork); err == nil {
		return dockercli.ConnectNetwork(ctx, edgeNetwork, proxyName)
	}
	return nil
}

// proxyArgs are the docker create arguments of the proxy, without the
// version label.
func proxyArgs() []string {
	return []string{
		"--restart", "unless-stopped",
		"--label", labelKind + "=proxy",
		"-p", fmt.Sprintf("127.0.0.1:%d:80", HTTPPort()),
		"-v", "/var/run/docker.sock:/var/run/docker.sock:ro",
		proxyImage,
		"--providers.docker=true",
		"--providers.docker.exposedbydefault=false",
		"--entrypoints.web.address=:80",
		// Requests only reach the proxy from this computer or through
		// berth-cloudflared, so the X-Forwarded-* headers they bring
		// (https from Cloudflare) can be passed on to the apps.
		"--entrypoints.web.forwardedHeaders.insecure=true",
		"--log.level=WARN",
		"--experimental.localPlugins.titleprefix.moduleName=" + titleprefix.ModuleName,
		// Routes of services published through Cloudflare (see public.go).
		"--providers.file.directory=" + proxyDynamicDir,
		"--providers.file.watch=true",
	}
}

// proxyVersion changes whenever the proxy's arguments or plugin change.
func proxyVersion() string {
	sum := sha256.Sum256([]byte(strings.Join(proxyArgs(), "\x00") + "\x00" + titleprefix.Source))
	return hex.EncodeToString(sum[:6])
}

// createProxy creates the proxy, copies the title prefix plugin into it
// (Traefik loads local plugins from ./plugins-local, its workdir is /) and
// starts it. Copying instead of bind-mounting works with any Docker host.
func createProxy(ctx context.Context) error {
	args := append([]string{"create", "--name", proxyName, "--label", labelProxyVersion + "=" + proxyVersion()}, proxyArgs()...)
	if _, err := dockercli.Run(ctx, nil, args...); err != nil {
		return err
	}
	plugin, err := pluginTar()
	if err == nil {
		_, err = dockercli.Run(ctx, bytes.NewReader(plugin), "cp", "-", proxyName+":/")
	}
	if err == nil {
		rec, rerr := loadPublic()
		routes, terr := dynamicTar(rec.Services)
		if err = errors.Join(rerr, terr); err == nil {
			_, err = dockercli.Run(ctx, bytes.NewReader(routes), "cp", "-", proxyName+":/")
		}
	}
	if err == nil {
		_, err = dockercli.Run(ctx, nil, "start", proxyName)
	}
	if err != nil {
		_ = dockercli.RemoveContainer(ctx, proxyName)
	}
	return err
}

func pluginTar() ([]byte, error) {
	dir := "plugins-local/src/" + titleprefix.ModuleName + "/"
	return tarFiles(
		[]string{"plugins-local/", "plugins-local/src/", "plugins-local/src/github.com/", "plugins-local/src/github.com/berth/", dir},
		[]tarFile{
			{dir + "go.mod", "module " + titleprefix.ModuleName + "\n\ngo 1.22\n"},
			{dir + ".traefik.yml", "displayName: berth title prefix\ntype: middleware\nimport: " + titleprefix.ModuleName +
				"\nsummary: Puts a prefix before the page title of berth services.\ntestData:\n  prefix: \"[berth] \"\n"},
			{dir + "titleprefix.go", titleprefix.Source},
		})
}

type tarFile struct{ name, body string }

// tarFiles builds a tar archive for `docker cp -` (world-readable, so the
// proxy can read it whichever user it runs as).
func tarFiles(dirs []string, files []tarFile) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, d := range dirs {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d, Mode: 0o755}); err != nil {
			return nil, err
		}
	}
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: f.name, Mode: 0o644, Size: int64(len(f.body))}); err != nil {
			return nil, err
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			return nil, err
		}
	}
	err := tw.Close()
	return buf.Bytes(), err
}

// berthNetworks lists the berth project networks a container is attached to.
func berthNetworks(ctx context.Context, container string) ([]string, error) {
	res, err := dockercli.Run(ctx, nil, "inspect", "-f", "{{json .NetworkSettings.Networks}}", container)
	if err != nil {
		return nil, err
	}
	var nets map[string]json.RawMessage
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &nets); err != nil {
		return nil, fmt.Errorf("read proxy networks: %w", err)
	}
	var out []string
	for n := range nets {
		if strings.HasPrefix(n, "berth-") {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

// portFree reports an error only when something already listens on the port.
// Docker, not this process, binds the port, so other errors are ignored: on
// macOS an unprivileged process may not bind 127.0.0.1:80 (EACCES) even
// though Docker can, and docker run reports a real failure itself.
func portFree(port int) error {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return err
		}
		return nil
	}
	return l.Close()
}

// ---------------------------------------------------------------- status, logs, destroy

// ServiceStatus is one row of Status.
type ServiceStatus struct {
	Service    string   `json:"service"`
	Kind       string   `json:"kind" jsonschema:"app or database"`
	Container  string   `json:"container"`
	Image      string   `json:"image"`
	State      string   `json:"state"`
	Status     string   `json:"status"`
	PublicURL  string   `json:"public_url,omitempty"`
	DBType     string   `json:"db_type,omitempty"`
	Port       int      `json:"port,omitempty"`
	HealthPath string   `json:"health_path,omitempty"`
	EnvKeys    []string `json:"env_keys,omitempty" jsonschema:"names of the environment variables set through berth; values are not shown"`
	Volumes    []string `json:"volumes,omitempty"`
	Project    string   `json:"project"`
	// Set for services published through Cloudflare (expose_service).
	InternetURL string `json:"internet_url,omitempty" jsonschema:"https URL on the internet, through the Cloudflare tunnel"`
	Access      string `json:"access,omitempty" jsonschema:"who can open internet_url: an Access policy name, emails, or public"`
	// Source is set for app services built by build_service.
	Source *DeployedSource `json:"source,omitempty" jsonschema:"where the deployed image was built from and whether those files changed since"`
}

// Status lists the services of a project, or of all projects when project is "".
func Status(ctx context.Context, project string) ([]ServiceStatus, error) {
	var entries []dockercli.PSEntry
	var err error
	if project == "" {
		entries, err = dockercli.ListByLabel(ctx, labelKind, "app")
		if err == nil {
			var dbs []dockercli.PSEntry
			dbs, err = dockercli.ListByLabel(ctx, labelKind, "database")
			entries = append(entries, dbs...)
		}
	} else {
		entries, err = dockercli.ListByLabel(ctx, labelProject, project)
	}
	if err != nil {
		return nil, err
	}
	out := make([]ServiceStatus, 0, len(entries))
	snapshots := map[string]snapshotResult{}
	published := publishedByService()
	for _, e := range entries {
		l := dockercli.ParseLabels(e.Labels)
		s := ServiceStatus{
			Service: l[labelService], Kind: l[labelKind], Container: e.Names, Image: e.Image,
			State: e.State, Status: e.Status, DBType: l[labelDBType], Project: l[labelProject],
		}
		if s.Kind == "app" {
			s.Source = sourceStatus(ctx, l, snapshots)
		}
		if project == "" {
			s.Service = l[labelProject] + "/" + l[labelService]
		}
		if l[labelPublic] == "true" {
			s.PublicURL = ServiceURL(l[labelProject], l[labelService])
		}
		if p, ok := published[l[labelProject]+"/"+l[labelService]]; ok {
			s.InternetURL, s.Access = "https://"+p.Host, p.Access
		}
		s.Port, _ = strconv.Atoi(l[labelPort])
		s.HealthPath = l[labelHealthPath]
		s.EnvKeys = strings.Fields(l[labelEnvKeys])
		for _, m := range strings.Split(e.Mounts, ",") {
			if m = strings.TrimSpace(m); strings.HasPrefix(m, "berth-") {
				s.Volumes = append(s.Volumes, m)
			}
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out, nil
}

// Logs returns the tail of a service's container log.
func Logs(ctx context.Context, project, svc string, tail int) (string, error) {
	if err := checkNames(project, svc); err != nil {
		return "", err
	}
	if tail <= 0 || tail > 2000 {
		tail = 200
	}
	out, err := dockercli.RunCombined(ctx, "logs", "--tail", strconv.Itoa(tail), containerName(project, svc))
	return dockercli.Tail(out, maxLogBytes*2), err
}

// DestroyResult reports what Destroy removed.
type DestroyResult struct {
	RemovedContainers []string `json:"removed_containers"`
	RemovedImages     []string `json:"removed_images,omitempty"`
	RemovedVolumes    []string `json:"removed_volumes,omitempty"`
	RemovedNetwork    string   `json:"removed_network,omitempty"`
	RemovedFiles      []string `json:"removed_files,omitempty"`
	KeptVolumes       []string `json:"kept_volumes,omitempty" jsonschema:"data volumes (databases and app volumes) that were kept; call destroy again with remove_data=true to delete them"`
	KeptFiles         []string `json:"kept_files,omitempty" jsonschema:"Dockerfiles of the last builds, kept so a redeploy can reuse them; remove_data=true deletes them"`
	BuildCacheFreed   string   `json:"build_cache_freed,omitempty" jsonschema:"disk space freed by pruning unused Docker build cache after the images were removed"`
	Warnings          []string `json:"warnings,omitempty"`
}

// Destroy removes one service, or the whole project when svc is "": its
// containers, images, unused build cache and (for a whole project) network. Database volumes and
// the saved Dockerfiles are only removed when removeData is true.
//
// Every kind of resource is looked up on its own, so leftovers are found even
// when the containers are already gone (e.g. a project that has only a data
// volume left after an earlier destroy without remove_data).
func Destroy(ctx context.Context, project, svc string, removeData bool) (DestroyResult, error) {
	res := DestroyResult{RemovedContainers: []string{}}
	if err := checkNames(project, svc); err != nil {
		return res, err
	}

	// Take published services off the internet first.
	res.Warnings = append(res.Warnings, unexposeProject(ctx, project, svc)...)

	entries, err := dockercli.ListByLabel(ctx, labelProject, project)
	if err != nil {
		return res, err
	}
	for _, e := range entries {
		if svc != "" && dockercli.ParseLabels(e.Labels)[labelService] != svc {
			continue
		}
		if err := dockercli.RemoveContainer(ctx, e.Names); err != nil {
			return res, err
		}
		res.RemovedContainers = append(res.RemovedContainers, e.Names)
	}

	// Images carry the labels build_service puts on them.
	imgArgs := []string{"image", "ls", "--filter", "label=" + labelProject + "=" + project, "--format", "{{.ID}} {{.Repository}}:{{.Tag}}"}
	if svc != "" {
		imgArgs = append(imgArgs, "--filter", "label="+labelService+"="+svc)
	}
	if out, err := dockercli.Run(ctx, nil, imgArgs...); err == nil {
		seen := map[string]bool{}
		for _, line := range strings.Split(strings.TrimSpace(out.Stdout), "\n") {
			id, ref, _ := strings.Cut(strings.TrimSpace(line), " ")
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			if ref == "" || strings.Contains(ref, "<none>") {
				ref = id
			}
			if _, err := dockercli.Run(ctx, nil, "image", "rm", id); err != nil {
				res.Warnings = append(res.Warnings, "could not remove image "+ref+": "+err.Error())
				continue
			}
			res.RemovedImages = append(res.RemovedImages, ref)
		}
	}

	// BuildKit does not record which project a cache entry came from, so once
	// images are gone the only way to free their cache is to prune all unused
	// build cache. Other projects keep working; their next build is just slower.
	if len(res.RemovedImages) > 0 {
		if out, err := dockercli.Run(ctx, nil, "builder", "prune", "-f"); err != nil {
			res.Warnings = append(res.Warnings, "could not prune build cache: "+err.Error())
		} else {
			res.BuildCacheFreed = prunedTotal(out.Stdout)
		}
	}

	// Volumes were created by `docker run -v` without labels; find them by name.
	if out, err := dockercli.Run(ctx, nil, "volume", "ls", "-q", "--filter", "name=berth-"+project+"--"); err == nil {
		for _, vol := range strings.Fields(out.Stdout) {
			if !volumeBelongs(vol, project, svc) {
				continue
			}
			if !removeData {
				res.KeptVolumes = append(res.KeptVolumes, vol)
				continue
			}
			if _, err := dockercli.Run(ctx, nil, "volume", "rm", vol); err != nil {
				res.Warnings = append(res.Warnings, "could not remove volume "+vol+": "+err.Error())
				continue
			}
			res.RemovedVolumes = append(res.RemovedVolumes, vol)
		}
	}

	if svc == "" {
		_, _ = dockercli.Run(ctx, nil, "network", "disconnect", networkName(project), proxyName)
		if _, err := dockercli.Run(ctx, nil, "network", "rm", networkName(project)); err == nil {
			res.RemovedNetwork = networkName(project)
		}
	}

	files, _ := filepath.Glob(filepath.Join(stateDir(project), "*.Dockerfile"))
	for _, f := range files {
		if b := filepath.Base(f); svc != "" && b != svc+".Dockerfile" && b != svc+".override.Dockerfile" {
			continue
		}
		if !removeData {
			res.KeptFiles = append(res.KeptFiles, f)
			continue
		}
		if err := os.Remove(f); err != nil {
			res.Warnings = append(res.Warnings, "could not remove "+f+": "+err.Error())
			continue
		}
		res.RemovedFiles = append(res.RemovedFiles, f)
	}
	// The berth CLI's redeploy progress is not data: it goes with the service.
	progress, _ := filepath.Glob(filepath.Join(stateDir(project), "*.redeploy.json"))
	for _, f := range progress {
		if svc == "" || filepath.Base(f) == svc+".redeploy.json" {
			_ = os.Remove(f)
		}
	}
	if svc == "" && removeData {
		_ = os.Remove(stateDir(project)) // only succeeds once the directory is empty
	}

	if len(res.RemovedContainers)+len(res.RemovedImages)+len(res.RemovedVolumes)+len(res.RemovedFiles) == 0 &&
		res.RemovedNetwork == "" && len(res.KeptVolumes) == 0 {
		return res, fmt.Errorf("nothing to remove for project %q service %q", project, svc)
	}
	return res, nil
}

var prunedTotalRe = regexp.MustCompile(`(?m)^Total(?: reclaimed space)?:\s*(\S+)`)

// prunedTotal extracts the freed size from `docker builder prune` output.
func prunedTotal(out string) string {
	if m := prunedTotalRe.FindStringSubmatch(out); m != nil {
		return m[1]
	}
	return "0B"
}

// volumeBelongs reports whether a volume belongs to project (and to svc, when
// svc is not ""). Names never contain "--", so the "--" after a name cannot
// match a longer project or service name.
func volumeBelongs(vol, project, svc string) bool {
	if svc != "" {
		return strings.HasPrefix(vol, volumePrefix(project, svc))
	}
	return strings.HasPrefix(vol, "berth-"+project+"--")
}

// ownedBy reports whether a container carries berth labels of project/svc.
func ownedBy(st dockercli.ContainerState, project, svc string) bool {
	return st.Labels[labelProject] == project && st.Labels[labelService] == svc
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
