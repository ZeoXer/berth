package ops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func snap(t *testing.T, dir string) sourceSnapshot {
	t.Helper()
	s, err := snapshotSource(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSnapshotPlainDirectory(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "index.html"), "hi")
	write(t, filepath.Join(dir, "node_modules/x/i.js"), "ignored")
	a := snap(t, dir)
	if a.Hash == "" || a.Commit != "" {
		t.Fatalf("want a hash and no commit outside git: %+v", a)
	}

	write(t, filepath.Join(dir, "node_modules/x/i.js"), "still ignored")
	if b := snap(t, dir); b.Hash != a.Hash {
		t.Fatal("node_modules must not affect the fingerprint")
	}
	// Touching a file without changing it is not a change.
	future := time.Now().Add(time.Hour)
	_ = os.Chtimes(filepath.Join(dir, "index.html"), future, future)
	if b := snap(t, dir); b.Hash != a.Hash {
		t.Fatal("mtime must not affect the fingerprint")
	}
	write(t, filepath.Join(dir, "index.html"), "hello")
	if b := snap(t, dir); b.Hash == a.Hash {
		t.Fatal("an edit must change the fingerprint")
	}
}

func TestSnapshotGitWorkTree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	write(t, filepath.Join(root, ".gitignore"), "dist/\n")
	write(t, filepath.Join(root, "web/index.html"), "v1")
	write(t, filepath.Join(root, "api/main.go"), "package main")
	run("add", ".")
	run("commit", "-q", "-m", "init")

	web := filepath.Join(root, "web")
	a := snap(t, web)
	if a.Commit == "" || a.Dirty {
		t.Fatalf("want a clean commit: %+v", a)
	}

	write(t, filepath.Join(web, "dist/out.js"), "build output")
	write(t, filepath.Join(root, "api/main.go"), "package main // edited")
	if b := snap(t, web); b.Hash != a.Hash || b.Dirty {
		t.Fatalf("ignored files and other directories must not count: %+v", b)
	}

	write(t, filepath.Join(web, "new.css"), "body{}")
	b := snap(t, web)
	if b.Hash == a.Hash || !b.Dirty {
		t.Fatalf("an untracked file must count: %+v", b)
	}
	if err := os.Remove(filepath.Join(web, "new.css")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(web, "index.html")); err != nil {
		t.Fatal(err)
	}
	if c := snap(t, web); c.Hash == a.Hash {
		t.Fatal("deleting a tracked file must count")
	}
}

func TestBuildEnvRoundTrip(t *testing.T) {
	env := map[string]string{"VITE_API_URL": "http://api.demo.localhost/?a=1&b=2", "X": "a,b c"}
	enc := encodeBuildEnv(env)
	if strings.Contains(enc, ",") {
		t.Fatalf("encoded build env must not contain commas (docker ps joins labels with them): %s", enc)
	}
	got, err := decodeBuildEnv(enc)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["VITE_API_URL"] != env["VITE_API_URL"] || got["X"] != env["X"] {
		t.Fatalf("round trip: %v", got)
	}
	if got, _ := decodeBuildEnv(""); len(got) != 0 {
		t.Fatalf("empty label: %v", got)
	}
}

func TestSourceStatus(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "index.html"), "v1")
	s := snap(t, dir)
	labels := buildLabels(dir, "repo", BuildOptions{}, s, time.Now())

	if ds := sourceStatus(context.Background(), labels, map[string]snapshotResult{}); ds.State != SourceCurrent {
		t.Fatalf("want current, got %+v", ds)
	}
	write(t, filepath.Join(dir, "index.html"), "v2")
	if ds := sourceStatus(context.Background(), labels, map[string]snapshotResult{}); ds.State != SourceChanged {
		t.Fatalf("want changed, got %+v", ds)
	}

	labels[labelSource] = filepath.Join(dir, "gone")
	if ds := sourceStatus(context.Background(), labels, map[string]snapshotResult{}); ds.State != SourceUnknown || ds.Detail == "" {
		t.Fatalf("want unknown with a reason, got %+v", ds)
	}
	if ds := sourceStatus(context.Background(), map[string]string{}, map[string]snapshotResult{}); ds != nil {
		t.Fatalf("no source label: want nil, got %+v", ds)
	}
}
