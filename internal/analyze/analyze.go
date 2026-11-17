// Package analyze inspects a project directory and reports the services it
// contains, what each one probably is, which databases it needs, and which
// environment variables it reads.
//
// It only reads manifests and a bounded number of source files; it never runs
// project code. The result is a set of hints for the agent, not a decision.
package analyze

import (
	"bufio"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Service is one deployable unit found in the project.
type Service struct {
	Name           string   `json:"name" jsonschema:"suggested service name (directory name)"`
	Path           string   `json:"path" jsonschema:"absolute path of the service directory"`
	Kind           string   `json:"kind" jsonschema:"frontend, backend, fullstack or unknown"`
	Language       string   `json:"language"`
	Frameworks     []string `json:"frameworks,omitempty"`
	HasDockerfile  bool     `json:"has_dockerfile"`
	NeedsDatabases []string `json:"needs_databases,omitempty" jsonschema:"databases this service appears to use: postgres, mysql, mongodb, redis"`
	EnvVars        []EnvVar `json:"env_vars,omitempty"`
	ToolEnvVars    []string `json:"tool_env_vars,omitempty" jsonschema:"variables read only in build/tool config files (*.config.*); usually settings of the tooling, not of the app"`
	Signals        []string `json:"signals,omitempty" jsonschema:"evidence behind the guesses above"`
}

// EnvVar is an environment variable the service reads.
type EnvVar struct {
	Name string `json:"name"`
	// BuildTime is true for variables bundled into frontend code at build time
	// (VITE_*, NEXT_PUBLIC_*, ...). They must be given to build_service, not
	// only to run_service.
	BuildTime bool   `json:"build_time"`
	Example   string `json:"example,omitempty" jsonschema:"value from .env.example, if any"`
	Source    string `json:"source" jsonschema:"where the reference was found"`
}

// Result is the analysis of a whole project.
type Result struct {
	Root     string    `json:"root"`
	Services []Service `json:"services"`
	Notes    []string  `json:"notes,omitempty"`
}

var manifestFiles = []string{
	"package.json", "go.mod", "requirements.txt", "pyproject.toml", "Pipfile",
	"Gemfile", "composer.json", "Cargo.toml", "pom.xml", "build.gradle",
	"build.gradle.kts", "deno.json", "mix.exs", "Dockerfile",
}

var skipDirs = map[string]bool{
	"node_modules": true, ".git": true, "dist": true, "build": true, ".next": true,
	".nuxt": true, ".venv": true, "venv": true, "__pycache__": true, "vendor": true,
	"target": true, ".turbo": true, ".cache": true, "coverage": true,
}

// Project analyzes root. It looks at root itself and up to two directory
// levels below it (enough for client/, server/, apps/web, services/api ...).
func Project(root string) (Result, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return Result{}, err
	}
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		return Result{}, &fs.PathError{Op: "analyze", Path: root, Err: fs.ErrNotExist}
	}

	var dirs []string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			rel, _ := filepath.Rel(root, path)
			depth := 0
			if rel != "." {
				depth = strings.Count(rel, string(filepath.Separator)) + 1
			}
			if path != root && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			if depth > 2 {
				return filepath.SkipDir
			}
			if hasManifest(path) {
				dirs = append(dirs, path)
			}
		}
		return nil
	})

	res := Result{Root: root}
	for _, dir := range dirs {
		svc := analyzeDir(dir)
		// A root package.json that only orchestrates workspaces is not a service.
		if dir == root && len(dirs) > 1 && svc.Kind == "unknown" {
			res.Notes = append(res.Notes, "root manifest looks like a workspace/orchestration file and was not treated as a service")
			continue
		}
		res.Services = append(res.Services, svc)
	}
	if len(res.Services) == 0 {
		res.Notes = append(res.Notes, "no service manifests found (package.json, go.mod, requirements.txt, ...)")
	}
	fixNames(&res, root)
	return res, nil
}

func hasManifest(dir string) bool {
	for _, m := range manifestFiles {
		if _, err := os.Stat(filepath.Join(dir, m)); err == nil {
			return true
		}
	}
	return false
}

func fixNames(res *Result, root string) {
	seen := map[string]int{}
	for i := range res.Services {
		name := filepath.Base(res.Services[i].Path)
		if res.Services[i].Path == root {
			name = "app"
		}
		name = Sanitize(name)
		seen[name]++
		if seen[name] > 1 {
			name = name + "-" + strconv.Itoa(seen[name])
		}
		res.Services[i].Name = name
	}
}

var (
	nonName   = regexp.MustCompile(`[^a-z0-9-]+`)
	multiDash = regexp.MustCompile(`-{2,}`)
)

// Sanitize turns s into a lowercase DNS-label-safe name. Runs of dashes are
// collapsed to one, because the deployer joins project and service names with
// "--" and that must stay unambiguous.
func Sanitize(s string) string {
	s = strings.ToLower(s)
	s = nonName.ReplaceAllString(s, "-")
	s = multiDash.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 40 {
		s = strings.Trim(s[:40], "-")
	}
	if s == "" {
		s = "svc"
	}
	return s
}

func analyzeDir(dir string) Service {
	svc := Service{Path: dir, Kind: "unknown", Language: "unknown"}
	if fileExists(filepath.Join(dir, "Dockerfile")) {
		svc.HasDockerfile = true
		svc.Signals = append(svc.Signals, "Dockerfile present (build_service will use it)")
	}
	dbs := map[string]bool{}

	if b, err := os.ReadFile(filepath.Join(dir, "package.json")); err == nil {
		svc.Language = "javascript"
		analyzeNode(b, &svc, dbs)
		if fileExists(filepath.Join(dir, "tsconfig.json")) {
			svc.Language = "typescript"
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil {
		svc.Language = "go"
		matchDeps(string(b), goDBDeps, dbs, &svc, "go.mod")
		if svc.Kind == "unknown" {
			svc.Kind = "backend"
		}
	}
	for _, f := range []string{"requirements.txt", "pyproject.toml", "Pipfile"} {
		if b, err := os.ReadFile(filepath.Join(dir, f)); err == nil {
			svc.Language = "python"
			lower := strings.ToLower(string(b))
			matchDeps(lower, pyDBDeps, dbs, &svc, f)
			for _, fw := range []string{"fastapi", "django", "flask", "starlette", "litestar"} {
				if strings.Contains(lower, fw) {
					svc.Frameworks = appendUnique(svc.Frameworks, fw)
				}
			}
			if svc.Kind == "unknown" {
				svc.Kind = "backend"
			}
		}
	}
	if fileExists(filepath.Join(dir, "Gemfile")) {
		svc.Language, svc.Kind = "ruby", "backend"
	}
	if fileExists(filepath.Join(dir, "composer.json")) {
		svc.Language, svc.Kind = "php", "backend"
	}
	if fileExists(filepath.Join(dir, "Cargo.toml")) {
		svc.Language, svc.Kind = "rust", "backend"
	}
	if b, err := os.ReadFile(filepath.Join(dir, "prisma", "schema.prisma")); err == nil {
		if m := regexp.MustCompile(`provider\s*=\s*"(postgresql|mysql|mongodb)"`).FindStringSubmatch(string(b)); m != nil {
			db := map[string]string{"postgresql": "postgres", "mysql": "mysql", "mongodb": "mongodb"}[m[1]]
			dbs[db] = true
			svc.Signals = append(svc.Signals, "prisma/schema.prisma provider "+m[1])
		}
	}

	for _, f := range []string{"wrangler.toml", "wrangler.json", "wrangler.jsonc"} {
		if fileExists(filepath.Join(dir, f)) {
			svc.Signals = append(svc.Signals, f+" present: "+cloudflareHint)
			break
		}
	}

	envs, toolEnvs := scanEnv(dir)
	svc.EnvVars, svc.ToolEnvVars = envs, toolEnvs
	for _, e := range envs {
		switch {
		case e.Name == "DATABASE_URL" && len(dbs) == 0:
			svc.Signals = append(svc.Signals, "reads DATABASE_URL but the driver is unknown; ask which database")
		case strings.HasPrefix(e.Name, "REDIS_"):
			dbs["redis"] = true
		case strings.HasPrefix(e.Name, "MONGO"):
			dbs["mongodb"] = true
		}
	}
	for db := range dbs {
		svc.NeedsDatabases = append(svc.NeedsDatabases, db)
	}
	sort.Strings(svc.NeedsDatabases)
	return svc
}

var (
	nodeFrontend = []string{"vite", "react-scripts", "@angular/core", "vue", "svelte", "@sveltejs/kit", "astro", "solid-js", "preact"}
	// Frameworks that render on a server or have server routes; several are
	// built on Vite, so they must win over the "vite" frontend signal.
	nodeFullstack = []string{"next", "nuxt", "@remix-run/node", "@remix-run/dev", "@react-router/node", "@react-router/dev",
		"vinext", "@tanstack/react-start", "@solidjs/start", "vike", "waku", "@analogjs/platform"}
	nodeCloudflare = []string{"wrangler", "@cloudflare/vite-plugin", "@opennextjs/cloudflare", "@cloudflare/workers-types"}
	nodeBackend    = []string{"express", "fastify", "koa", "@nestjs/core", "hono", "@hapi/hapi", "restify"}
	nodeDBDeps     = map[string]string{
		"pg": "postgres", "postgres": "postgres", "@neondatabase/serverless": "postgres", "pg-promise": "postgres",
		"mysql": "mysql", "mysql2": "mysql",
		"mongodb": "mongodb", "mongoose": "mongodb",
		"redis": "redis", "ioredis": "redis", "bullmq": "redis", "@redis/client": "redis",
	}
	goDBDeps = map[string]string{
		"github.com/jackc/pgx": "postgres", "github.com/lib/pq": "postgres",
		"github.com/go-sql-driver/mysql": "mysql",
		"go.mongodb.org/mongo-driver":    "mongodb",
		"github.com/redis/go-redis":      "redis", "github.com/go-redis/redis": "redis",
	}
	pyDBDeps = map[string]string{
		"psycopg": "postgres", "asyncpg": "postgres", "pg8000": "postgres",
		"pymysql": "mysql", "mysqlclient": "mysql", "aiomysql": "mysql",
		"pymongo": "mongodb", "motor": "mongodb", "beanie": "mongodb",
		"redis": "redis", "celery[redis]": "redis",
	}
)

func analyzeNode(b []byte, svc *Service, dbs map[string]bool) {
	var pkg struct {
		Scripts         map[string]string `json:"scripts"`
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
		Workspaces      json.RawMessage   `json:"workspaces"`
	}
	if err := json.Unmarshal(b, &pkg); err != nil {
		svc.Signals = append(svc.Signals, "package.json could not be parsed: "+err.Error())
		return
	}
	all := map[string]bool{}
	for k := range pkg.Dependencies {
		all[k] = true
	}
	for k := range pkg.DevDependencies {
		all[k] = true
	}
	front, back, full := false, false, false
	for _, d := range nodeFrontend {
		if all[d] {
			front = true
			svc.Frameworks = appendUnique(svc.Frameworks, d)
		}
	}
	for _, d := range nodeFullstack {
		if all[d] {
			full = true
			svc.Frameworks = appendUnique(svc.Frameworks, d)
		}
	}
	for _, d := range nodeBackend {
		if pkg.Dependencies[d] != "" {
			back = true
			svc.Frameworks = appendUnique(svc.Frameworks, d)
		}
	}
	for dep, db := range nodeDBDeps {
		if pkg.Dependencies[dep] != "" {
			dbs[db] = true
			svc.Signals = append(svc.Signals, "dependency "+dep+" → "+db)
		}
	}
	for _, d := range nodeCloudflare {
		if all[d] {
			svc.Signals = append(svc.Signals, "dependency "+d+": "+cloudflareHint)
			break
		}
	}
	switch {
	case full:
		svc.Kind = "fullstack"
		svc.Signals = append(svc.Signals, "fullstack: only variables with a public prefix (VITE_, NEXT_PUBLIC_, ...) are baked in at build time; the others are read by the server at runtime")
	case back:
		svc.Kind = "backend"
	case front:
		svc.Kind = "frontend"
		svc.Signals = append(svc.Signals, "static frontend: the variables it reads are baked in at build time and must be passed in build_env")
	case len(pkg.Workspaces) > 0:
		svc.Signals = append(svc.Signals, "package.json declares workspaces")
	case pkg.Scripts["start"] != "":
		svc.Kind = "backend"
	}
}

func matchDeps(text string, deps map[string]string, dbs map[string]bool, svc *Service, file string) {
	for dep, db := range deps {
		if strings.Contains(text, dep) {
			dbs[db] = true
			svc.Signals = append(svc.Signals, file+" mentions "+dep+" → "+db)
		}
	}
}

var envPatterns = []*regexp.Regexp{
	regexp.MustCompile(`process\.env\.([A-Z][A-Z0-9_]+)`),
	regexp.MustCompile(`process\.env\[['"]([A-Z][A-Z0-9_]+)['"]\]`),
	regexp.MustCompile(`import\.meta\.env\.([A-Z][A-Z0-9_]+)`),
	regexp.MustCompile(`os\.(?:getenv|environ\.get)\(\s*['"]([A-Z][A-Z0-9_]+)['"]`),
	regexp.MustCompile(`os\.environ\[['"]([A-Z][A-Z0-9_]+)['"]\]`),
	regexp.MustCompile(`os\.(?:Getenv|LookupEnv)\("([A-Z][A-Z0-9_]+)"\)`),
	regexp.MustCompile(`env\(\s*["']([A-Z][A-Z0-9_]+)["']\s*\)`), // prisma schema
}

var sourceExt = map[string]bool{
	".js": true, ".mjs": true, ".cjs": true, ".jsx": true, ".ts": true, ".tsx": true,
	".vue": true, ".svelte": true, ".py": true, ".go": true, ".prisma": true,
}

// Variables every runtime sets or the deployer sets itself; not worth reporting.
var ignoredEnv = map[string]bool{"NODE_ENV": true, "MODE": true, "DEV": true, "PROD": true, "SSR": true, "BASE_URL": true, "HOME": true, "PATH": true}

const cloudflareHint = "Cloudflare Workers project. It runs on workerd, not plain Node: zbpack's Dockerfile will likely not work. Run it in the container with wrangler/miniflare (e.g. vite preview with the Cloudflare plugin); bindings such as D1, KV or R2 are then local files inside the container; mount their state directory (e.g. .wrangler/state) as a volume in run_service to keep the data across redeploys"

// Destructuring reads such as `const { A, B: b } = process.env`.
var destructuredEnv = regexp.MustCompile(`\{([^{}]*)\}\s*=\s*process\.env\b`)

var envName = regexp.MustCompile(`^[A-Z][A-Z0-9_]+$`)

// configFile matches build and tool configuration files such as
// vite.config.ts or eslint.config.mjs.
var configFile = regexp.MustCompile(`\.config\.[cm]?[jt]s$`)

// Connection settings stay app variables even when only a config file (e.g.
// drizzle.config.ts) reads them: migrations need them too.
func isConnectionName(n string) bool {
	for _, p := range []string{"DATABASE", "DB_", "POSTGRES", "PG", "MYSQL", "REDIS", "MONGO"} {
		if strings.Contains(n, p) {
			return true
		}
	}
	return false
}

func isBuildTimeName(n string) bool {
	for _, p := range []string{"VITE_", "NEXT_PUBLIC_", "REACT_APP_", "NUXT_PUBLIC_", "PUBLIC_", "GATSBY_", "EXPO_PUBLIC_"} {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

// scanEnv returns the variables the app reads, and separately the ones only
// build/tool config files read.
func scanEnv(dir string) ([]EnvVar, []string) {
	found := map[string]*EnvVar{}
	inApp := map[string]bool{} // seen outside config files
	add := func(name, source, example string, buildTime bool) {
		if ignoredEnv[name] {
			return
		}
		if !configFile.MatchString(source) {
			inApp[name] = true
		}
		e, ok := found[name]
		if !ok {
			e = &EnvVar{Name: name, Source: source}
			found[name] = e
		} else if configFile.MatchString(e.Source) && !configFile.MatchString(source) {
			e.Source = source // prefer showing where the app itself reads it
		}
		if example != "" && e.Example == "" {
			e.Example = example
		}
		if buildTime || isBuildTimeName(name) {
			e.BuildTime = true
		}
	}

	for _, f := range []string{".env.example", ".env.sample", ".env.template", "example.env", ".env.local.example"} {
		file, err := os.Open(filepath.Join(dir, f))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(file)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			line = strings.TrimPrefix(line, "export ")
			if k, v, ok := strings.Cut(line, "="); ok {
				add(strings.TrimSpace(k), f, strings.Trim(strings.TrimSpace(v), `"'`), false)
			}
		}
		_ = file.Close()
	}

	scanned := 0
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != dir && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if scanned >= 400 || !sourceExt[filepath.Ext(path)] {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > 256*1024 {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		scanned++
		rel, _ := filepath.Rel(dir, path)
		text := string(b)
		for i, re := range envPatterns {
			for _, m := range re.FindAllStringSubmatch(text, -1) {
				add(m[1], rel, "", i == 2) // import.meta.env is build time
			}
		}
		for _, m := range destructuredEnv.FindAllStringSubmatch(text, -1) {
			for _, part := range strings.Split(m[1], ",") {
				name, _, _ := strings.Cut(part, ":") // { A: alias }
				name, _, _ = strings.Cut(name, "=")  // { A = "default" }
				if name = strings.TrimSpace(name); envName.MatchString(name) {
					add(name, rel, "", false)
				}
			}
		}
		return nil
	})

	out := make([]EnvVar, 0, len(found))
	var tool []string
	for _, e := range found {
		if !inApp[e.Name] && !isConnectionName(e.Name) {
			tool = append(tool, e.Name)
			continue
		}
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	sort.Strings(tool)
	return out, tool
}

func appendUnique(s []string, v string) []string {
	for _, x := range s {
		if x == v {
			return s
		}
	}
	return append(s, v)
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}
