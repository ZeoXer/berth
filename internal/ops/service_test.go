package ops

import (
	"reflect"
	"strings"
	"testing"
)

func boolp(b bool) *bool { return &b }

func TestMergeConfigFirstDeploy(t *testing.T) {
	cfg, carried, err := mergeConfig(nil, RunOptions{Env: map[string]string{"A": "1"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Public || cfg.Port != 0 || cfg.HealthPath != "" || len(carried) != 0 {
		t.Fatalf("defaults wrong: %+v carried=%v", cfg, carried)
	}
	if !reflect.DeepEqual(cfg.Env, map[string]string{"A": "1"}) {
		t.Fatalf("env = %v", cfg.Env)
	}
}

func TestMergeConfigRedeployKeepsSettings(t *testing.T) {
	prev := &serviceConfig{
		Env:        map[string]string{"DATABASE_URL": "postgres://x", "SESSION_SECRET": "s3cret", "OLD": "o", "FROM_FILE": "old"},
		Port:       3000,
		Public:     false,
		HealthPath: "/healthz",
		Volumes:    map[string]string{"/app/data": "data", "/app/tmp": "tmp"},
	}
	o := RunOptions{
		Env:      map[string]string{"DATABASE_URL": "postgres://new"},
		UnsetEnv: []string{"OLD"},
		Volumes:  map[string]string{"/app/tmp": "", "/app/uploads/": "uploads"},
	}
	cfg, carried, err := mergeConfig(prev, o, map[string]string{"FROM_FILE": "new", "KEY": "k"})
	if err != nil {
		t.Fatal(err)
	}
	wantEnv := map[string]string{"DATABASE_URL": "postgres://new", "SESSION_SECRET": "s3cret", "FROM_FILE": "new", "KEY": "k"}
	if !reflect.DeepEqual(cfg.Env, wantEnv) {
		t.Errorf("env = %v, want %v", cfg.Env, wantEnv)
	}
	wantVol := map[string]string{"/app/data": "data", "/app/uploads": "uploads"}
	if !reflect.DeepEqual(cfg.Volumes, wantVol) {
		t.Errorf("volumes = %v, want %v", cfg.Volumes, wantVol)
	}
	if cfg.Port != 3000 || cfg.Public || cfg.HealthPath != "/healthz" {
		t.Errorf("port/public/health not kept: %+v", cfg)
	}
	wantCarried := []string{"SESSION_SECRET", "health_path", "port", "public", "volume:/app/data"}
	if !reflect.DeepEqual(carried, wantCarried) {
		t.Errorf("carried = %v, want %v", carried, wantCarried)
	}
}

func TestMergeConfigExplicitWins(t *testing.T) {
	prev := &serviceConfig{Env: map[string]string{}, Volumes: map[string]string{}, Port: 3000, Public: true, HealthPath: "/a"}
	cfg, carried, err := mergeConfig(prev, RunOptions{Port: 8080, Public: boolp(false), HealthPath: "/b"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 8080 || cfg.Public || cfg.HealthPath != "/b" || len(carried) != 0 {
		t.Fatalf("explicit values not used: %+v carried=%v", cfg, carried)
	}
}

func TestMergeConfigRejectsBadVolumes(t *testing.T) {
	for _, v := range []map[string]string{
		{"relative/path": "data"},
		{"/a:b": "data"},
		{"/data": "Bad_Name"},
		{"/data": "a--b"},
	} {
		if _, _, err := mergeConfig(nil, RunOptions{Volumes: v}, nil); err == nil {
			t.Errorf("%v should be rejected", v)
		}
	}
}

func TestParseDotenv(t *testing.T) {
	text := "# comment\n\nexport A=1\nB = two words # trailing comment\nC=\"quoted # not a comment\\n\\\"x\\\"\"\nD='single $NOT_EXPANDED'\nE=\r\nURL=postgres://u:p@h:5432/db?ssl=true\n"
	got, err := parseDotenv(text)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"A": "1", "B": "two words", "C": "quoted # not a comment\n\"x\"",
		"D": "single $NOT_EXPANDED", "E": "", "URL": "postgres://u:p@h:5432/db?ssl=true",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v\nwant %#v", got, want)
	}
	for _, bad := range []string{"NOEQUALS", "1BAD=x", "A=\"unterminated", "A='unterminated"} {
		if _, err := parseDotenv(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		} else if strings.Contains(err.Error(), "1BAD") {
			// error messages must not echo values (they may be secrets)
			t.Errorf("error echoes the line: %v", err)
		}
	}
}

func TestUserEnvKeys(t *testing.T) {
	container := map[string]string{"PATH": "/usr/bin", "NODE_VERSION": "22", "PORT": "8080", "DATABASE_URL": "x", "TZ": "Asia/Taipei"}
	image := map[string]string{"PATH": "/usr/bin", "NODE_VERSION": "22", "TZ": "UTC"}
	got := userEnvKeys(container, image, 8080)
	if want := []string{"DATABASE_URL", "TZ"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
