package analyze

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGuestbookExample(t *testing.T) {
	root, _ := filepath.Abs("../../examples/guestbook")
	res, err := Project(root)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]Service{}
	for _, s := range res.Services {
		byName[s.Name] = s
	}
	api, ok := byName["api"]
	if !ok || api.Kind != "backend" {
		t.Fatalf("api not detected as backend: %+v", res.Services)
	}
	if len(api.NeedsDatabases) != 1 || api.NeedsDatabases[0] != "postgres" {
		t.Fatalf("api should need postgres, got %v", api.NeedsDatabases)
	}
	web, ok := byName["web"]
	if !ok || web.Kind != "frontend" {
		t.Fatalf("web not detected as frontend: %+v", res.Services)
	}
	found := false
	for _, e := range web.EnvVars {
		if e.Name == "VITE_API_URL" && e.BuildTime {
			found = true
		}
	}
	if !found {
		t.Fatalf("VITE_API_URL should be a build-time var: %+v", web.EnvVars)
	}
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func has(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// A Vite-based fullstack app on Cloudflare Workers (shaped like a vinext
// project) must not be reported as a static frontend.
func TestCloudflareFullstackApp(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "package.json", `{"dependencies":{"vinext":"1.0.0","react":"19"},"devDependencies":{"vite":"7","wrangler":"4","@cloudflare/vite-plugin":"1"}}`)
	write(t, dir, "vite.config.ts", `const log = process.env.WRANGLER_LOG_PATH; const sb = process.env.CODEX_SANDBOX`)
	write(t, dir, "drizzle.config.ts", `export default { url: process.env.DATABASE_URL }`)
	write(t, dir, "src/app/api/route.ts", `const key = process.env.GOOGLE_PLACES_API_KEY`)

	res, err := Project(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Services) != 1 {
		t.Fatalf("want 1 service, got %+v", res.Services)
	}
	s := res.Services[0]
	if s.Kind != "fullstack" {
		t.Errorf("kind = %q, want fullstack", s.Kind)
	}
	if !has(s.Signals, "Cloudflare Workers") {
		t.Errorf("missing Cloudflare signal: %v", s.Signals)
	}
	if has(s.Signals, "static frontend") {
		t.Errorf("must not claim everything is baked in at build time: %v", s.Signals)
	}
	app := map[string]EnvVar{}
	for _, e := range s.EnvVars {
		app[e.Name] = e
	}
	if e, ok := app["GOOGLE_PLACES_API_KEY"]; !ok || e.BuildTime {
		t.Errorf("GOOGLE_PLACES_API_KEY should be a runtime app variable: %+v", s.EnvVars)
	}
	if _, ok := app["DATABASE_URL"]; !ok {
		t.Errorf("DATABASE_URL read only in drizzle.config.ts should stay an app variable: %+v", s.EnvVars)
	}
	for _, n := range []string{"WRANGLER_LOG_PATH", "CODEX_SANDBOX"} {
		if _, ok := app[n]; ok {
			t.Errorf("%s comes from vite.config.ts and should not be an app variable", n)
		}
		if !has(s.ToolEnvVars, n) {
			t.Errorf("%s should be listed in tool_env_vars: %v", n, s.ToolEnvVars)
		}
	}
}

func TestDestructuredEnv(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "package.json", `{"dependencies":{"express":"5"}}`)
	write(t, dir, "index.js", "const { SESSION_SECRET, API_KEY: key, LIMIT = '10' } = process.env\nconst { a } = props\n")
	res, err := Project(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range res.Services[0].EnvVars {
		got[e.Name] = true
	}
	for _, n := range []string{"SESSION_SECRET", "API_KEY", "LIMIT"} {
		if !got[n] {
			t.Errorf("%s not detected: %v", n, got)
		}
	}
	if len(got) != 3 {
		t.Errorf("unexpected variables: %v", got)
	}
}
