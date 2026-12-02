package ops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/andrewyang/berth/internal/dockercli"
)

// build_service records where an image came from as image labels. Containers
// inherit their image's labels, so the source of what is deployed can be read
// from the container itself, and a later redeploy can rebuild the same way.
const (
	labelSource           = "berth.source"            // absolute path of the build context
	labelSourceHash       = "berth.source-hash"       // fingerprint of the files in it at build time
	labelGitCommit        = "berth.git-commit"        // HEAD at build time, if it is a git work tree
	labelGitDirty         = "berth.git-dirty"         // "true" if it had uncommitted changes
	labelBuiltAt          = "berth.built-at"          // RFC 3339, UTC
	labelDockerfileSource = "berth.dockerfile-source" // repo, override or zbpack
	labelBuildEnv         = "berth.build-env"         // build_env, URL-query encoded (no commas: docker ps joins labels with them)
	labelBuildPlatform    = "berth.platform"
)

// Source states reported by Status.
const (
	SourceCurrent = "current" // the files match the deployed build
	SourceChanged = "changed" // the files changed since the deployed build
	SourceUnknown = "unknown" // no record of the build, or the files cannot be read
)

const maxSourceFiles = 50000

// sourceSnapshot fingerprints a build context directory.
type sourceSnapshot struct {
	Hash   string
	Commit string
	Dirty  bool
}

// snapshotSource hashes every file of dir that git would track (tracked plus
// untracked, minus ignored ones), or, outside a git work tree, every file
// except .git and node_modules. Contents are hashed, not modification times,
// so a checkout that restores the same files counts as unchanged.
func snapshotSource(ctx context.Context, dir string) (sourceSnapshot, error) {
	var snap sourceSnapshot
	files, inGit, err := gitFiles(ctx, dir)
	if err != nil {
		return snap, err
	}
	if inGit {
		if out, err := git(ctx, dir, "rev-parse", "HEAD"); err == nil {
			snap.Commit = strings.TrimSpace(out)
		}
		if out, err := git(ctx, dir, "status", "--porcelain", "--", "."); err == nil {
			snap.Dirty = strings.TrimSpace(out) != ""
		}
	} else if files, err = walkFiles(dir); err != nil {
		return snap, err
	}
	if len(files) > maxSourceFiles {
		return snap, fmt.Errorf("%s has more than %d files", dir, maxSourceFiles)
	}

	sort.Strings(files)
	h := sha256.New()
	for _, rel := range files {
		fmt.Fprintf(h, "%s\x00%s\n", rel, fileDigest(filepath.Join(dir, rel)))
	}
	snap.Hash = hex.EncodeToString(h.Sum(nil))
	return snap, nil
}

// fileDigest describes one file for the fingerprint.
func fileDigest(p string) string {
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "deleted" // tracked by git but removed from the work tree
	case err != nil:
		return "error:" + err.Error()
	case fi.Mode()&fs.ModeSymlink != 0:
		target, _ := os.Readlink(p)
		return "link:" + target
	case fi.IsDir():
		return "dir" // a git submodule
	}
	f, err := os.Open(p)
	if err != nil {
		return "error:" + err.Error()
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "error:" + err.Error()
	}
	return hex.EncodeToString(h.Sum(nil))
}

// gitFiles lists the files under dir that git tracks or would track, relative
// to dir. inGit is false when dir is not inside a git work tree.
func gitFiles(ctx context.Context, dir string) (files []string, inGit bool, err error) {
	if _, err := exec.LookPath("git"); err != nil {
		return nil, false, nil
	}
	if out, err := git(ctx, dir, "rev-parse", "--is-inside-work-tree"); err != nil || strings.TrimSpace(out) != "true" {
		return nil, false, nil
	}
	out, err := git(ctx, dir, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, true, err
	}
	seen := map[string]bool{}
	for _, f := range strings.Split(out, "\x00") {
		if f != "" && !seen[f] { // a file with merge conflicts is listed once per stage
			seen[f] = true
			files = append(files, f)
		}
	}
	return files, true, nil
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func walkFiles(dir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != dir && (d.Name() == ".git" || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if len(files) >= maxSourceFiles {
			return fmt.Errorf("%s has more than %d files", dir, maxSourceFiles)
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	return files, err
}

// buildLabels returns the labels that record how an image was built.
func buildLabels(abs, dockerfileSource string, o BuildOptions, snap sourceSnapshot, at time.Time) map[string]string {
	l := map[string]string{
		labelSource:           abs,
		labelBuiltAt:          at.UTC().Format(time.RFC3339),
		labelDockerfileSource: dockerfileSource,
		labelBuildPlatform:    o.Platform,
		labelBuildEnv:         encodeBuildEnv(o.BuildEnv),
	}
	if snap.Hash != "" {
		l[labelSourceHash] = snap.Hash
	}
	if snap.Commit != "" {
		l[labelGitCommit] = snap.Commit
		l[labelGitDirty] = fmt.Sprint(snap.Dirty)
	}
	return l
}

func encodeBuildEnv(env map[string]string) string {
	v := url.Values{}
	for k, val := range env {
		v.Set(k, val)
	}
	return v.Encode()
}

func decodeBuildEnv(s string) (map[string]string, error) {
	v, err := url.ParseQuery(s)
	if err != nil {
		return nil, fmt.Errorf("parse %s label: %w", labelBuildEnv, err)
	}
	env := make(map[string]string, len(v))
	for k := range v {
		env[k] = v.Get(k)
	}
	return env, nil
}

// overrideDockerfilePath is where a caller-given Dockerfile is kept as given,
// before build_env injection, so a redeploy can build from it again.
func overrideDockerfilePath(project, svc string) string {
	return filepath.Join(stateDir(project), svc+".override.Dockerfile")
}

// DeployedSource tells where a service's running image was built from and
// whether those files changed since.
type DeployedSource struct {
	Path      string `json:"path"`
	BuiltAt   string `json:"built_at,omitempty"`
	GitCommit string `json:"git_commit,omitempty"`
	GitDirty  bool   `json:"git_dirty,omitempty" jsonschema:"the work tree had uncommitted changes when it was built"`
	State     string `json:"state" jsonschema:"current (the files match the deployed build), changed (they changed since: redeploy to ship them) or unknown"`
	Detail    string `json:"detail,omitempty"`
}

// sourceStatus compares a container's build labels with the files on disk.
// cache maps a source path to its snapshot (or error) within one Status call.
func sourceStatus(ctx context.Context, labels map[string]string, cache map[string]snapshotResult) *DeployedSource {
	path := labels[labelSource]
	if path == "" {
		return nil // built before berth recorded sources, or not by build_service
	}
	ds := &DeployedSource{
		Path: path, BuiltAt: labels[labelBuiltAt],
		GitCommit: labels[labelGitCommit], GitDirty: labels[labelGitDirty] == "true",
		State: SourceUnknown,
	}
	r, ok := cache[path]
	if !ok {
		if st, err := os.Stat(path); err != nil || !st.IsDir() {
			r.err = fmt.Errorf("%s no longer exists", path)
		} else {
			r.snap, r.err = snapshotSource(ctx, path)
		}
		cache[path] = r
	}
	switch {
	case r.err != nil:
		ds.Detail = r.err.Error()
	case labels[labelSourceHash] == "":
		ds.Detail = "the files could not be fingerprinted when it was built"
	case r.snap.Hash == labels[labelSourceHash]:
		ds.State = SourceCurrent
	default:
		ds.State = SourceChanged
		if r.snap.Commit != "" && ds.GitCommit != "" && r.snap.Commit != ds.GitCommit {
			ds.Detail = "HEAD moved from " + short(ds.GitCommit) + " to " + short(r.snap.Commit)
		} else {
			ds.Detail = "files changed since the build"
		}
	}
	return ds
}

type snapshotResult struct {
	snap sourceSnapshot
	err  error
}

func short(commit string) string {
	if len(commit) > 7 {
		return commit[:7]
	}
	return commit
}

// RedeployResult is the outcome of Redeploy.
type RedeployResult struct {
	OK    bool        `json:"ok"`
	Build BuildResult `json:"build"`
	Run   *RunResult  `json:"run,omitempty" jsonschema:"missing when the build failed; the running container is then left as it was"`
}

// Redeploy rebuilds a running app service from the source and build settings
// recorded on its image, then replaces its container keeping every setting.
func Redeploy(ctx context.Context, project, svc string) (RedeployResult, error) {
	return redeployWithBuildEnv(ctx, project, svc, nil)
}

// redeployWithBuildEnv is Redeploy with another build_env (nil keeps the
// recorded one). The new build_env is recorded on the image as usual, so later
// redeploys keep it.
func redeployWithBuildEnv(ctx context.Context, project, svc string, buildEnv map[string]string) (RedeployResult, error) {
	var res RedeployResult
	if err := checkNames(project, svc); err != nil {
		return res, err
	}
	if svc == "" {
		return res, errors.New("service is required")
	}
	st, exists, err := dockercli.InspectContainer(ctx, containerName(project, svc))
	if err != nil {
		return res, err
	}
	if !exists || !ownedBy(st, project, svc) {
		return res, fmt.Errorf("service %s/%s is not deployed", project, svc)
	}
	if st.Labels[labelKind] != "app" {
		return res, fmt.Errorf("%s/%s is a database; only app services can be redeployed", project, svc)
	}
	l := st.Labels
	if l[labelSource] == "" {
		return res, fmt.Errorf("%s/%s was built before berth recorded where images come from; run build_service with its path once, then run_service", project, svc)
	}
	env, err := decodeBuildEnv(l[labelBuildEnv])
	if err != nil {
		return res, err
	}
	if buildEnv != nil {
		env = buildEnv
	}
	o := BuildOptions{Project: project, Service: svc, Path: l[labelSource], BuildEnv: env, Platform: l[labelBuildPlatform]}
	if l[labelDockerfileSource] == "override" {
		b, err := os.ReadFile(overrideDockerfilePath(project, svc))
		if err != nil {
			return res, fmt.Errorf("the Dockerfile given for %s/%s is missing (%v); run build_service with it again", project, svc, err)
		}
		o.Dockerfile = string(b)
	}

	if res.Build, err = BuildService(ctx, o); err != nil || !res.Build.OK {
		return res, err
	}
	run, err := RunService(ctx, RunOptions{Project: project, Service: svc, Platform: o.Platform})
	res.Run, res.OK = &run, err == nil && run.OK
	return res, err
}

// StateDir is where berth keeps a project's files (saved Dockerfiles and the
// berth CLI's redeploy progress).
func StateDir(project string) string { return stateDir(project) }
