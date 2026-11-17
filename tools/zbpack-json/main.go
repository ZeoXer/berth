// zbpack-json runs Zeabur's zbpack planner on a directory and prints the plan
// and the generated Dockerfile as JSON on stdout.
//
// It lives in its own Go module because zbpack pulls in BuildKit and many
// other dependencies that the MCP server does not need.
//
// Usage: zbpack-json -path /abs/path/to/service [-submodule name]
package main

import (
	"encoding/json"
	"flag"
	"io"
	"log"
	"os"
	"path/filepath"

	"github.com/zeabur/zbpack/pkg/zeaburpack"
)

type output struct {
	PlanType   string            `json:"planType"`
	PlanMeta   map[string]string `json:"planMeta"`
	Dockerfile string            `json:"dockerfile,omitempty"`
	Error      string            `json:"error,omitempty"`
}

func main() {
	path := flag.String("path", "", "absolute path of the service directory")
	submodule := flag.String("submodule", "", "service name (defaults to the directory name)")
	flag.Parse()

	// zbpack logs to the standard logger and some planners print to stdout;
	// keep the real stdout clean for the JSON result.
	log.SetOutput(io.Discard)
	realStdout = os.Stdout
	os.Stdout = os.Stderr

	if *path == "" {
		writeAndExit(output{Error: "-path is required"}, 2)
	}
	abs, err := filepath.Abs(*path)
	if err != nil {
		writeAndExit(output{Error: err.Error()}, 2)
	}
	name := *submodule
	if name == "" {
		name = filepath.Base(abs)
	}

	planType, planMeta := zeaburpack.Plan(zeaburpack.PlanOptions{
		SubmoduleName: &name,
		Path:          &abs,
	})
	out := output{PlanType: string(planType), PlanMeta: map[string]string(planMeta)}

	dockerfile, err := zeaburpack.GenerateDockerfile(&zeaburpack.GenerateDockerfileOptions{
		PlanType: planType,
		PlanMeta: planMeta,
	})
	if err != nil {
		out.Error = err.Error()
	}
	out.Dockerfile = dockerfile

	// Some planners write a .zeabur directory; zbpack's own CLI removes it too.
	_ = os.RemoveAll(filepath.Join(abs, ".zeabur"))

	code := 0
	if out.Error != "" {
		code = 1
	}
	writeAndExit(out, code)
}

var realStdout = os.Stdout

func writeAndExit(o output, code int) {
	enc := json.NewEncoder(realStdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(o)
	os.Exit(code)
}
