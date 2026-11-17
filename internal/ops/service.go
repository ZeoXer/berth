package ops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/andrewyang/deployer/internal/analyze"
	"github.com/andrewyang/deployer/internal/dockercli"
)

// A service's settings are not kept in a separate state file. They live on its
// container: env vars in the container config, the rest in labels, volumes as
// mounts. run_service reads them back from the old container before replacing
// it, so a redeploy keeps whatever the caller does not pass again.
const (
	labelEnvKeys    = "deployer.env-keys" // space-separated names of the env vars set through the deployer
	labelPort       = "deployer.port"
	labelPublic     = "deployer.public"
	labelHealthPath = "deployer.health-path"
)

// serviceConfig is the part of an app service's setup that survives a redeploy.
type serviceConfig struct {
	Env        map[string]string
	Port       int
	Public     bool
	HealthPath string
	Volumes    map[string]string // container path -> volume short name
}

// previousConfig reads the settings of an existing app container.
func previousConfig(ctx context.Context, st dockercli.ContainerState, project, svc string) serviceConfig {
	cfg := serviceConfig{Env: map[string]string{}, Volumes: map[string]string{}}
	cfg.Port, _ = strconv.Atoi(st.Labels[labelPort])
	cfg.Public = st.Labels[labelPublic] == "true"
	cfg.HealthPath = st.Labels[labelHealthPath]

	env := dockercli.EnvMap(st.Env)
	var keys []string
	if v, ok := st.Labels[labelEnvKeys]; ok {
		keys = strings.Fields(v)
	} else if imgEnv, err := dockercli.ImageEnv(ctx, st.ImageID); err == nil {
		// Containers from before the label existed: the variables the deployer
		// set are the ones the image does not set itself.
		keys = userEnvKeys(env, dockercli.EnvMap(imgEnv), cfg.Port)
	}
	for _, k := range keys {
		if v, ok := env[k]; ok {
			cfg.Env[k] = v
		}
	}

	prefix := volumePrefix(project, svc)
	for _, m := range st.Mounts {
		if m.Type == "volume" && strings.HasPrefix(m.Name, prefix) {
			cfg.Volumes[m.Destination] = strings.TrimPrefix(m.Name, prefix)
		}
	}
	return cfg
}

// userEnvKeys returns the variables of a container's env that its image does
// not set. PORT is skipped when it is the value the deployer adds by default.
func userEnvKeys(containerEnv, imageEnv map[string]string, port int) []string {
	var keys []string
	for k, v := range containerEnv {
		if iv, ok := imageEnv[k]; ok && iv == v {
			continue
		}
		if k == "PORT" && v == strconv.Itoa(port) {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// mergeConfig combines the previous container's settings with the ones given
// now. Precedence for env vars: explicit env > env file > previous container;
// unset removes. Settings not given are taken from prev and reported in
// carried. prev is nil for a first deploy.
func mergeConfig(prev *serviceConfig, o RunOptions, fileEnv map[string]string) (cfg serviceConfig, carried []string, err error) {
	cfg = serviceConfig{Env: map[string]string{}, Volumes: map[string]string{}, Public: true}
	if prev != nil {
		for k, v := range prev.Env {
			cfg.Env[k] = v
		}
		for p, n := range prev.Volumes {
			cfg.Volumes[p] = n
		}
	}
	for k, v := range fileEnv {
		cfg.Env[k] = v
	}
	for k, v := range o.Env {
		cfg.Env[k] = v
	}
	for _, k := range o.UnsetEnv {
		delete(cfg.Env, k)
	}
	if prev != nil {
		for k := range prev.Env {
			_, inFile := fileEnv[k]
			_, given := o.Env[k]
			if _, kept := cfg.Env[k]; kept && !inFile && !given {
				carried = append(carried, k)
			}
		}
	}

	for p, n := range o.Volumes {
		if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, ":,") {
			return cfg, nil, fmt.Errorf("volumes: %q must be an absolute path inside the container", p)
		}
		p = path.Clean(p)
		if n == "" {
			delete(cfg.Volumes, p)
			continue
		}
		if analyze.Sanitize(n) != n {
			return cfg, nil, fmt.Errorf("volumes: invalid volume name %q (use lowercase letters, digits and dashes, e.g. %q)", n, analyze.Sanitize(n))
		}
		cfg.Volumes[p] = n
	}
	if prev != nil {
		for p, n := range prev.Volumes {
			if _, given := o.Volumes[p]; !given && cfg.Volumes[p] == n {
				carried = append(carried, "volume:"+p)
			}
		}
	}

	cfg.Port = o.Port
	if cfg.Port == 0 && prev != nil && prev.Port > 0 {
		cfg.Port = prev.Port
		carried = append(carried, "port")
	}
	switch {
	case o.Public != nil:
		cfg.Public = *o.Public
	case prev != nil:
		cfg.Public = prev.Public
		carried = append(carried, "public")
	}
	cfg.HealthPath = o.HealthPath
	if cfg.HealthPath == "" && prev != nil && prev.HealthPath != "" {
		cfg.HealthPath = prev.HealthPath
		carried = append(carried, "health_path")
	}
	sort.Strings(carried)
	return cfg, carried, nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ---------------------------------------------------------------- env files

// loadEnvFile reads a dotenv file such as a project's .env.local.
func loadEnvFile(p string) (map[string]string, error) {
	if !filepath.IsAbs(p) {
		return nil, fmt.Errorf("env_file must be an absolute path, got %q", p)
	}
	st, err := os.Stat(p)
	if err != nil {
		return nil, fmt.Errorf("env_file: %w", err)
	}
	if st.IsDir() || st.Size() > 1<<20 {
		return nil, fmt.Errorf("env_file %s is not a dotenv file", p)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("env_file: %w", err)
	}
	env, err := parseDotenv(string(b))
	if err != nil {
		return nil, fmt.Errorf("env_file %s: %w", p, err)
	}
	return env, nil
}

// parseDotenv parses KEY=VALUE lines with optional `export`, # comments and
// single or double quotes. Multi-line values are not supported.
func parseDotenv(text string) (map[string]string, error) {
	env := map[string]string{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		k, v, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if !ok || !envKey.MatchString(k) {
			return nil, fmt.Errorf("line %d: expected KEY=VALUE", i+1)
		}
		v = strings.TrimSpace(v)
		switch {
		case strings.HasPrefix(v, `"`):
			val, err := unquoteDouble(v)
			if err != nil {
				return nil, fmt.Errorf("line %d: %v", i+1, err)
			}
			v = val
		case strings.HasPrefix(v, "'"):
			end := strings.IndexByte(v[1:], '\'')
			if end < 0 {
				return nil, fmt.Errorf("line %d: unterminated single quote (multi-line values are not supported)", i+1)
			}
			v = v[1 : end+1]
		default:
			if j := strings.Index(v, " #"); j >= 0 {
				v = strings.TrimSpace(v[:j])
			}
		}
		env[k] = v
	}
	return env, nil
}

func unquoteDouble(v string) (string, error) {
	var b strings.Builder
	for i := 1; i < len(v); i++ {
		c := v[i]
		switch {
		case c == '"':
			return b.String(), nil
		case c == '\\' && i+1 < len(v):
			i++
			switch v[i] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			default:
				b.WriteByte(v[i])
			}
		default:
			b.WriteByte(c)
		}
	}
	return "", errors.New("unterminated double quote (multi-line values are not supported)")
}

// ---------------------------------------------------------------- stop / start

// ServiceAction is the outcome of stopping or starting one service.
type ServiceAction struct {
	Service     string `json:"service"`
	Kind        string `json:"kind" jsonschema:"app or database"`
	OK          bool   `json:"ok"`
	Status      string `json:"status"`
	HealthCheck string `json:"health_check,omitempty"`
	PublicURL   string `json:"public_url,omitempty"`
	Log         string `json:"log,omitempty" jsonschema:"tail of the container log, when starting failed"`
}

// projectContainers lists a project's app and database containers (or the
// one service svc), databases first.
func projectContainers(ctx context.Context, project, svc string) ([]dockercli.PSEntry, error) {
	if err := checkNames(project, svc); err != nil {
		return nil, err
	}
	entries, err := dockercli.ListByLabel(ctx, labelProject, project)
	if err != nil {
		return nil, err
	}
	var out []dockercli.PSEntry
	for _, e := range entries {
		l := dockercli.ParseLabels(e.Labels)
		if svc != "" && l[labelService] != svc {
			continue
		}
		out = append(out, e)
	}
	if len(out) == 0 {
		if svc != "" {
			return nil, fmt.Errorf("no service %q in project %q", svc, project)
		}
		return nil, fmt.Errorf("project %q has no services", project)
	}
	sort.SliceStable(out, func(i, j int) bool {
		di := dockercli.ParseLabels(out[i].Labels)[labelKind] == "database"
		dj := dockercli.ParseLabels(out[j].Labels)[labelKind] == "database"
		return di && !dj
	})
	return out, nil
}

// StopServices stops a service, or every service of a project, keeping the
// containers and all their settings. Apps are stopped before databases.
func StopServices(ctx context.Context, project, svc string) ([]ServiceAction, error) {
	entries, err := projectContainers(ctx, project, svc)
	if err != nil {
		return nil, err
	}
	out := []ServiceAction{}
	for i := len(entries) - 1; i >= 0; i-- { // reverse: apps first
		e := entries[i]
		l := dockercli.ParseLabels(e.Labels)
		a := ServiceAction{Service: l[labelService], Kind: l[labelKind]}
		if _, err := dockercli.Run(ctx, nil, "stop", e.Names); err != nil {
			a.Status = "error: " + err.Error()
		} else {
			a.OK, a.Status = true, "stopped"
		}
		out = append(out, a)
	}
	return out, nil
}

// StartServices starts stopped services again with their saved settings and
// checks them like run_service does. Databases are started first.
func StartServices(ctx context.Context, project, svc string) ([]ServiceAction, error) {
	entries, err := projectContainers(ctx, project, svc)
	if err != nil {
		return nil, err
	}
	out := []ServiceAction{}
	for _, e := range entries {
		out = append(out, startOne(ctx, project, e.Names))
	}
	return out, nil
}

func startOne(ctx context.Context, project, name string) ServiceAction {
	st, ok, err := dockercli.InspectContainer(ctx, name)
	if err != nil || !ok {
		return ServiceAction{Service: name, Status: fmt.Sprintf("error: cannot inspect %s: %v", name, err)}
	}
	svc := st.Labels[labelService]
	a := ServiceAction{Service: svc, Kind: st.Labels[labelKind]}
	public := st.Labels[labelPublic] == "true"
	if public {
		if err := ensureProxy(ctx, project); err != nil {
			a.Status = "error: " + err.Error()
			return a
		}
	}
	if _, err := dockercli.Run(ctx, nil, "start", name); err != nil {
		a.Status = "error: " + err.Error()
		return a
	}

	if a.Kind == "database" {
		dbType := st.Labels[labelDBType]
		spec, known := dbSpecs[dbType]
		if !known {
			a.Status = "started (unknown database type, not checked)"
			return a
		}
		user, pass := credentialsFromEnv(dbType, dockercli.EnvMap(st.Env))
		a.Status, err = waitDBReady(ctx, name, spec, user, pass)
		a.OK = err == nil
		if err != nil {
			a.HealthCheck = err.Error()
		}
		return a
	}

	a.Status, a.HealthCheck = waitHealthy(ctx, project, svc, name, public, st.Labels[labelHealthPath], st.RestartCount)
	a.OK = a.Status == "running" && !strings.HasPrefix(a.HealthCheck, "failed")
	if public {
		a.PublicURL = ServiceURL(project, svc)
	}
	if !a.OK {
		logs, _ := dockercli.RunCombined(ctx, "logs", "--tail", "60", name)
		a.Log = dockercli.Tail(logs, maxLogBytes)
	}
	return a
}
