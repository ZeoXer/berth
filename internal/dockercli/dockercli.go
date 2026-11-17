// Package dockercli is a thin wrapper around the docker CLI.
//
// The deployer shells out to `docker` instead of using the Docker SDK so the
// same code works against any Docker-compatible engine (Docker Desktop,
// OrbStack, a remote host through DOCKER_HOST or `docker context`).
package dockercli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// dockerBin finds the docker CLI. Apps launched from the macOS Dock (such as
// Claude Desktop) often get a minimal PATH, so common install locations are
// tried as well.
func dockerBin() string {
	if p := os.Getenv("DEPLOYER_DOCKER"); p != "" {
		return p
	}
	if p, err := exec.LookPath("docker"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, p := range []string{
		"/usr/local/bin/docker",
		"/opt/homebrew/bin/docker",
		filepath.Join(home, ".orbstack", "bin", "docker"),
		"/Applications/Docker.app/Contents/Resources/bin/docker",
	} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return "docker"
}

// Result is the captured output of one docker invocation.
type Result struct {
	Stdout string
	Stderr string
}

// Run executes `docker <args...>`. stdin may be nil.
func Run(ctx context.Context, stdin io.Reader, args ...string) (Result, error) {
	cmd := exec.CommandContext(ctx, dockerBin(), args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if stdin != nil {
		cmd.Stdin = stdin
	}
	err := cmd.Run()
	res := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	if err != nil {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(res.Stdout)
		}
		return res, fmt.Errorf("docker %s: %w: %s", firstArgs(args), err, Tail(msg, 2000))
	}
	return res, nil
}

// RunCombined executes docker and returns stdout+stderr interleaved, which is
// what build logs and container logs need.
func RunCombined(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, dockerBin(), args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if err != nil {
		return out.String(), fmt.Errorf("docker %s: %w", firstArgs(args), err)
	}
	return out.String(), nil
}

func firstArgs(args []string) string {
	if len(args) > 2 {
		return strings.Join(args[:2], " ")
	}
	return strings.Join(args, " ")
}

// Tail returns at most max bytes from the end of s, cut at a line boundary
// when possible.
func Tail(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := s[len(s)-max:]
	if i := strings.IndexByte(cut, '\n'); i >= 0 && i < len(cut)-1 {
		cut = cut[i+1:]
	}
	return "[... truncated ...]\n" + cut
}

// EnsureNetwork creates a bridge network if it does not exist.
func EnsureNetwork(ctx context.Context, name string, labels map[string]string) error {
	if _, err := Run(ctx, nil, "network", "inspect", name); err == nil {
		return nil
	}
	args := []string{"network", "create", "--driver", "bridge"}
	for k, v := range labels {
		args = append(args, "--label", k+"="+v)
	}
	args = append(args, name)
	_, err := Run(ctx, nil, args...)
	return err
}

// ConnectNetwork attaches a container to a network, ignoring "already connected".
func ConnectNetwork(ctx context.Context, network, container string) error {
	_, err := Run(ctx, nil, "network", "connect", network, container)
	if err != nil && strings.Contains(err.Error(), "already exists") {
		return nil
	}
	return err
}

// ContainerState is the subset of `docker inspect` the deployer uses.
type ContainerState struct {
	Name    string
	Image   string // image reference the container was created from
	ImageID string
	Status  string // created, running, exited, restarting, ...
	// ExitCode and RestartCount help explain crash loops.
	ExitCode     int
	RestartCount int
	Env          []string
	Labels       map[string]string
	Mounts       []Mount
}

// Mount is one volume or bind mount of a container.
type Mount struct {
	Type        string // volume, bind, tmpfs
	Name        string // volume name, for Type "volume"
	Destination string // path inside the container
}

// InspectContainer returns the state of a container, or ok=false if it does
// not exist.
func InspectContainer(ctx context.Context, name string) (ContainerState, bool, error) {
	res, err := Run(ctx, nil, "container", "inspect", name)
	if err != nil {
		if strings.Contains(err.Error(), "No such") || strings.Contains(strings.ToLower(err.Error()), "no such") {
			return ContainerState{}, false, nil
		}
		return ContainerState{}, false, err
	}
	var raw []struct {
		Name         string `json:"Name"`
		ImageID      string `json:"Image"`
		RestartCount int    `json:"RestartCount"`
		Mounts       []struct {
			Type        string `json:"Type"`
			Name        string `json:"Name"`
			Destination string `json:"Destination"`
		} `json:"Mounts"`
		State struct {
			Status   string `json:"Status"`
			ExitCode int    `json:"ExitCode"`
		} `json:"State"`
		Config struct {
			Image  string            `json:"Image"`
			Env    []string          `json:"Env"`
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &raw); err != nil || len(raw) == 0 {
		return ContainerState{}, false, fmt.Errorf("parse docker inspect: %v", err)
	}
	r := raw[0]
	mounts := make([]Mount, 0, len(r.Mounts))
	for _, m := range r.Mounts {
		mounts = append(mounts, Mount{Type: m.Type, Name: m.Name, Destination: m.Destination})
	}
	return ContainerState{
		Name:         strings.TrimPrefix(r.Name, "/"),
		Image:        r.Config.Image,
		ImageID:      r.ImageID,
		Mounts:       mounts,
		Status:       r.State.Status,
		ExitCode:     r.State.ExitCode,
		RestartCount: r.RestartCount,
		Env:          r.Config.Env,
		Labels:       r.Config.Labels,
	}, true, nil
}

// EnvMap turns KEY=VALUE pairs into a map.
func EnvMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

// RemoveContainer force-removes a container if it exists.
func RemoveContainer(ctx context.Context, name string) error {
	_, err := Run(ctx, nil, "rm", "-f", name)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "no such") {
		return nil
	}
	return err
}

// PSEntry is one line of `docker ps --format json`.
type PSEntry struct {
	Names  string `json:"Names"`
	Image  string `json:"Image"`
	State  string `json:"State"`
	Status string `json:"Status"`
	Labels string `json:"Labels"`
	Ports  string `json:"Ports"`
	Mounts string `json:"Mounts"` // comma-separated volume names
}

// ListByLabel lists containers (running or not) that carry label=value.
func ListByLabel(ctx context.Context, label, value string) ([]PSEntry, error) {
	res, err := Run(ctx, nil, "ps", "-a", "--no-trunc", "--filter", "label="+label+"="+value, "--format", "{{json .}}")
	if err != nil {
		return nil, err
	}
	var out []PSEntry
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e PSEntry
		if err := json.Unmarshal([]byte(line), &e); err == nil {
			out = append(out, e)
		}
	}
	return out, nil
}

// ParseLabels parses the comma-separated Labels field of `docker ps`.
func ParseLabels(s string) map[string]string {
	m := map[string]string{}
	for _, kv := range strings.Split(s, ",") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

// ImageEnv returns the environment an image sets with ENV.
func ImageEnv(ctx context.Context, image string) ([]string, error) {
	res, err := Run(ctx, nil, "image", "inspect", "--format", "{{json .Config.Env}}", image)
	if err != nil {
		return nil, err
	}
	var env []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &env); err != nil {
		return nil, fmt.Errorf("parse image env: %w", err)
	}
	return env, nil
}

// ImageExposedPorts returns the container ports an image declares with EXPOSE
// (for example "8080/tcp").
func ImageExposedPorts(ctx context.Context, image string) ([]string, error) {
	res, err := Run(ctx, nil, "image", "inspect", "--format", "{{json .Config.ExposedPorts}}", image)
	if err != nil {
		return nil, err
	}
	var ports map[string]any
	_ = json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &ports)
	out := make([]string, 0, len(ports))
	for p := range ports {
		out = append(out, p)
	}
	return out, nil
}
