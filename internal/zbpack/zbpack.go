// Package zbpack runs the zbpack-json helper (tools/zbpack-json), which wraps
// Zeabur's zbpack planner, and parses its output.
package zbpack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Plan is what zbpack decided for one service directory.
type Plan struct {
	PlanType   string            `json:"planType"`
	PlanMeta   map[string]string `json:"planMeta"`
	Dockerfile string            `json:"dockerfile,omitempty"`
	Error      string            `json:"error,omitempty"`
}

// ErrHelperMissing means the zbpack-json binary could not be found.
var ErrHelperMissing = errors.New("zbpack-json helper not found: build it with `make` (see README) or set BERTH_ZBPACK_JSON")

// HelperPath locates the zbpack-json binary: $BERTH_ZBPACK_JSON, then next
// to the running executable, then $PATH.
func HelperPath() (string, error) {
	if p := os.Getenv("BERTH_ZBPACK_JSON"); p != "" {
		return p, nil
	}
	if exe, err := os.Executable(); err == nil {
		name := "zbpack-json"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		p := filepath.Join(filepath.Dir(exe), name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	if p, err := exec.LookPath("zbpack-json"); err == nil {
		return p, nil
	}
	return "", ErrHelperMissing
}

// Run plans the service at dir.
func Run(ctx context.Context, dir, name string) (Plan, error) {
	helper, err := HelperPath()
	if err != nil {
		return Plan{}, err
	}
	cmd := exec.CommandContext(ctx, helper, "-path", dir, "-submodule", name)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()

	var p Plan
	if err := json.Unmarshal(stdout.Bytes(), &p); err != nil {
		return Plan{}, fmt.Errorf("zbpack-json produced no JSON (%v): %s", runErr, strings.TrimSpace(tail(stderr.String(), 2000)))
	}
	if p.Error != "" && p.Dockerfile == "" {
		return p, fmt.Errorf("zbpack: %s", p.Error)
	}
	return p, nil
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
