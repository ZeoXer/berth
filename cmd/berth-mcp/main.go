// berth-mcp is an MCP server (stdio) that lets an AI agent deploy a
// project's services as containers on the local Docker engine.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ZeoXer/berth/internal/analyze"
	"github.com/ZeoXer/berth/internal/dockercli"
	"github.com/ZeoXer/berth/internal/ops"
	"github.com/ZeoXer/berth/internal/zbpack"
)

// version is set at build time (scripts/release.sh); "dev" for local builds.
var version = "dev"

const instructions = `Deploy a project's services as containers on this computer's Docker engine.

Recommended order:
1. analyze_project on the project root. Read services, needs_databases and env_vars.
2. Show the user the plan (services, databases, which env vars you will set) before changing anything.
3. create_database for each database a service needs. Use its suggested_env when running the services that use it.
4. Build and run backends first: build_service, then run_service with the env they need (e.g. DATABASE_URL). If the user keeps values such as API keys in a file (e.g. the project's .env.local), pass it as env_file instead of copying the values into the conversation; check its values still make sense in a container (localhost there is the container itself).
5. Frontends bake env vars in at build time (VITE_*, NEXT_PUBLIC_*, ...): pass them in build_service's build_env, e.g. VITE_API_URL set to the backend's public_url. Then run_service.
6. If a build fails, read the log, fix the Dockerfile and call build_service again with the dockerfile parameter. If the problem is in the source code, tell the user what to change.
7. If run_service reports an unhealthy service, read its log (get_logs) and fix env vars, ports or the database connection.
8. Finish with get_status and give the user the public URLs.

Shipping code changes: restarting a container does not pick them up, because the code is copied into the image at build time. Call redeploy_service with project and service: it rebuilds from the recorded path, Dockerfile and build_env and replaces the container. get_status reports source.state=changed for services whose files changed since their deployed build. If the project has its own build step that writes files the image copies (e.g. a static site generator whose output is committed), run it first.

Redeploying: run_service keeps every setting of the previous container that you do not pass again (env vars, port, public, health_path, volumes) and lists them in carried_over, so to ship a new image you normally pass only project and service. Use unset_env to drop a variable. Secrets that were generated earlier are kept this way; do not generate new ones on a redeploy.

Files an app writes (SQLite databases, uploads, local Cloudflare D1/KV state) are lost when its container is recreated unless that directory is a volume: pass volumes, e.g. {"/app/data": "data"}.

To pause services use stop_service and start_service: they keep the containers and all settings. destroy removes services and forgets their settings.

Publishing on the internet (through the user's Cloudflare account): expose_service gives a running service an https URL such as https://myapp.example.com, through one shared Cloudflare Tunnel, behind Cloudflare Access. Before calling it, propose a host name to the user and wait for them to confirm it, and ask who may open it (an existing Access policy name, a list of emails, or "public"); never pick either on your own. The service must run with public=true. A frontend whose build_env calls other services through their local URLs gets them published with it: by default they are mounted under the frontend's host at /_berth/<service> (same Access login, no CORS), and berth rebuilds the frontend with those URLs. Only if that does not work for the app (its API calls fail after publishing), unexpose the frontend and pass backend_hosts (hosts the user confirmed) and backend_access to give the backends their own hosts. unexpose_service takes a service off the internet. The computer must stay on for the URL to work. Needs a Cloudflare API token (the user runs "berth token set" once).

Service names must be lowercase letters, digits and dashes. Services in one project reach each other by service name (e.g. postgres://...@postgres:5432). destroy deletes containers and images; it keeps database data and saved Dockerfiles unless remove_data is true, and needs the user's confirmation.`

func main() {
	check := flag.Bool("check", false, "check the environment (docker, zbpack-json) and exit")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if *check {
		os.Exit(runCheck())
	}

	// stdout carries the MCP protocol; logs go to stderr.
	log.SetOutput(os.Stderr)

	server := mcp.NewServer(&mcp.Implementation{Name: "berth", Version: version}, &mcp.ServerOptions{Instructions: instructions})
	registerTools(server)
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		log.Fatal(err)
	}
}

func runCheck() int {
	ctx := context.Background()
	failed := 0
	if res, err := dockercli.Run(ctx, nil, "version", "--format", "{{.Server.Version}}"); err != nil {
		fmt.Println("✗ docker:", err)
		failed++
	} else {
		fmt.Println("✓ docker engine", strings.TrimSpace(res.Stdout))
	}
	if p, err := zbpack.HelperPath(); err != nil {
		fmt.Println("✗ zbpack-json:", err)
		failed++
	} else {
		fmt.Println("✓ zbpack-json", p)
	}
	fmt.Printf("  local URLs: %s\n", ops.ServiceURL("<project>", "<service>"))
	return failed
}

func ptr[T any](v T) *T { return &v }

// ---------------------------------------------------------------- tool inputs

type analyzeIn struct {
	Path string `json:"path" jsonschema:"absolute path of the project root"`
}

type createDBIn struct {
	Project     string `json:"project" jsonschema:"project name (lowercase, digits, dashes)"`
	Type        string `json:"type" jsonschema:"postgres, mysql, redis or mongodb"`
	Service     string `json:"service,omitempty" jsonschema:"service name and hostname inside the project; defaults to the type"`
	Database    string `json:"database,omitempty" jsonschema:"database name; defaults to the project name"`
	PublishPort int    `json:"publish_port,omitempty" jsonschema:"also publish the database on 127.0.0.1:<publish_port> for local debugging; 0 = do not publish (recommended, matches a real server)"`
}

type buildIn struct {
	Project    string            `json:"project"`
	Service    string            `json:"service"`
	Path       string            `json:"path" jsonschema:"absolute path of the service directory"`
	BuildEnv   map[string]string `json:"build_env,omitempty" jsonschema:"variables available while building, e.g. VITE_API_URL for frontends. Do not put secrets here: they end up in the image."`
	Dockerfile string            `json:"dockerfile,omitempty" jsonschema:"full Dockerfile to use instead of the project's own or zbpack's; use it to fix a failed build"`
	Platform   string            `json:"platform,omitempty" jsonschema:"target platform, e.g. linux/amd64 to match a typical server; empty = this computer's architecture"`
	NoCache    bool              `json:"no_cache,omitempty"`
}

type runIn struct {
	Project    string            `json:"project"`
	Service    string            `json:"service"`
	Image      string            `json:"image,omitempty" jsonschema:"image to run; defaults to the image build_service produced for this service"`
	Env        map[string]string `json:"env,omitempty" jsonschema:"runtime environment variables to set or change; variables not given keep their previous value"`
	UnsetEnv   []string          `json:"unset_env,omitempty" jsonschema:"names of environment variables to remove"`
	EnvFile    string            `json:"env_file,omitempty" jsonschema:"absolute path of a dotenv file to load (e.g. the project's .env.local); env overrides it. Values are never returned."`
	Volumes    map[string]string `json:"volumes,omitempty" jsonschema:"persistent directories: container path -> volume name (lowercase, digits, dashes), e.g. {\"/app/data\": \"data\"}; an empty name removes the mount (the volume itself is kept)"`
	Port       int               `json:"port,omitempty" jsonschema:"port the app listens on inside the container; default: previous value, else the image's EXPOSE or 8080. PORT is set to it unless env sets PORT."`
	Public     *bool             `json:"public,omitempty" jsonschema:"route http://<service>.<project>.localhost to it; default: previous value, else true"`
	HealthPath string            `json:"health_path,omitempty" jsonschema:"path for the HTTP health check; default: previous value, else / (falling back to /healthz, /health, /api/health when / is 404)"`
	Platform   string            `json:"platform,omitempty" jsonschema:"platform of the image, if it was built for another architecture"`
}

type redeployIn struct {
	Project string `json:"project"`
	Service string `json:"service"`
}

type serviceIn struct {
	Project string `json:"project"`
	Service string `json:"service,omitempty" jsonschema:"service name; empty means every service of the project"`
}

type actionsOut struct {
	Services []ops.ServiceAction `json:"services"`
}

type logsIn struct {
	Project string `json:"project"`
	Service string `json:"service"`
	Tail    int    `json:"tail,omitempty" jsonschema:"number of lines, default 200"`
}

type statusIn struct {
	Project string `json:"project,omitempty" jsonschema:"project name; empty lists every project"`
}

type destroyIn struct {
	Project    string `json:"project"`
	Service    string `json:"service,omitempty" jsonschema:"service to remove; empty removes the whole project"`
	RemoveData bool   `json:"remove_data,omitempty" jsonschema:"also delete database volumes and the saved Dockerfiles. Data cannot be recovered."`
}

// ---------------------------------------------------------------- tool outputs

type logsOut struct {
	Log string `json:"log"`
}

type statusOut struct {
	Services []ops.ServiceStatus `json:"services"`
	Tunnel   *ops.TunnelStatus   `json:"tunnel,omitempty" jsonschema:"the Cloudflare tunnel connector, if berth set one up"`
}

type exposeIn struct {
	Project       string            `json:"project"`
	Service       string            `json:"service"`
	Host          string            `json:"host" jsonschema:"full host name the user confirmed, one level under their domain, e.g. myapp.example.com"`
	Access        string            `json:"access,omitempty" jsonschema:"name of an existing reusable Cloudflare Access policy, or \"public\" for no login at all; give this or access_emails"`
	AccessEmails  []string          `json:"access_emails,omitempty" jsonschema:"emails allowed to log in; berth creates a policy for this service"`
	SetAccessEnv  bool              `json:"set_access_env,omitempty" jsonschema:"also set CF_ACCESS_TEAM_DOMAIN and CF_ACCESS_AUD on the service and restart it, for apps that verify Access tokens themselves"`
	BackendHosts  map[string]string `json:"backend_hosts,omitempty" jsonschema:"optional, for a frontend: service -> host, to give some of the services its build_env calls their own host (hosts the user confirmed) instead of mounting them under the frontend's host at /_berth/<service>"`
	BackendAccess string            `json:"backend_access,omitempty" jsonschema:"access for the backend_hosts backends: a policy name or \"public\" (a browser calling another host sends no Access cookie, so behind Access the calls usually fail)"`
}

func registerTools(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "analyze_project",
		Description: "Read a project directory and report its services (frontend/backend), the databases they appear to need and the environment variables they read. Read-only.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in analyzeIn) (*mcp.CallToolResult, analyze.Result, error) {
		if !filepath.IsAbs(in.Path) {
			return nil, analyze.Result{}, errors.New("path must be absolute")
		}
		res, err := analyze.Project(in.Path)
		return nil, res, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "create_database",
		Description: "Start a database container (postgres, mysql, redis, mongodb) in the project's private network with a persistent volume and a generated password, wait until it accepts connections, and return connection details and suggested env vars. Reuses the database if it already exists.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: ptr(false), OpenWorldHint: ptr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in createDBIn) (*mcp.CallToolResult, ops.DatabaseInfo, error) {
		info, err := ops.CreateDatabase(ctx, in.Project, in.Service, strings.ToLower(in.Type), in.Database, in.PublishPort)
		return nil, info, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "build_service",
		Description: "Build a container image for one service directory. Uses, in order: the dockerfile parameter, the project's own Dockerfile, or a Dockerfile generated by Zeabur's zbpack. A failed build is returned with ok=false and the log tail so you can fix the Dockerfile and retry.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(true)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in buildIn) (*mcp.CallToolResult, ops.BuildResult, error) {
		res, err := ops.BuildService(ctx, ops.BuildOptions{
			Project: in.Project, Service: in.Service, Path: in.Path, BuildEnv: in.BuildEnv,
			Dockerfile: in.Dockerfile, Platform: in.Platform, NoCache: in.NoCache,
		})
		return nil, res, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "run_service",
		Description: "Start or redeploy a service container from its image in the project network, optionally behind the local proxy at http://<service>.<project>.localhost, wait for it and check it over HTTP. Settings not passed are kept from the previous container. Returns the status, URLs, the names of the env vars set (never values), what was carried over and the log tail.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: ptr(false), OpenWorldHint: ptr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in runIn) (*mcp.CallToolResult, ops.RunResult, error) {
		res, err := ops.RunService(ctx, ops.RunOptions{
			Project: in.Project, Service: in.Service, Image: in.Image, Env: in.Env,
			UnsetEnv: in.UnsetEnv, EnvFile: in.EnvFile, Volumes: in.Volumes,
			Port: in.Port, Public: in.Public, HealthPath: in.HealthPath, Platform: in.Platform,
		})
		return nil, res, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "redeploy_service",
		Description: "Ship source changes of a deployed app service: rebuild it from the path, Dockerfile and build_env its current image was built with, then replace the container keeping every runtime setting (like run_service with only project and service). get_status shows source.state=changed when there is something to ship. If the build fails the running container is left as it was.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(true)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in redeployIn) (*mcp.CallToolResult, ops.RedeployResult, error) {
		res, err := ops.Redeploy(ctx, in.Project, in.Service)
		return nil, res, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "stop_service",
		Description: "Stop a service, or every service of a project when service is empty. Containers, settings and data are kept; start_service brings them back.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: ptr(false), OpenWorldHint: ptr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in serviceIn) (*mcp.CallToolResult, actionsOut, error) {
		list, err := ops.StopServices(ctx, in.Project, in.Service)
		return nil, actionsOut{Services: list}, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "start_service",
		Description: "Start stopped services again with their saved settings (databases first) and check them like run_service does. service empty = the whole project.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: ptr(false), OpenWorldHint: ptr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in serviceIn) (*mcp.CallToolResult, actionsOut, error) {
		list, err := ops.StartServices(ctx, in.Project, in.Service)
		return nil, actionsOut{Services: list}, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_logs",
		Description: "Return the last lines of a service's container log.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in logsIn) (*mcp.CallToolResult, logsOut, error) {
		out, err := ops.Logs(ctx, in.Project, in.Service, in.Tail)
		return nil, logsOut{Log: out}, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_status",
		Description: "List the services and databases of a project (or of all projects) with their state and public URLs.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in statusIn) (*mcp.CallToolResult, statusOut, error) {
		list, err := ops.Status(ctx, in.Project)
		return nil, statusOut{Services: list, Tunnel: ops.Tunnel(ctx)}, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "setup_tunnel",
		Description: "Create (or find) the shared Cloudflare Tunnel \"berth\" and run the berth-cloudflared container that connects it. expose_service does this by itself; call it to check the setup. Needs the Cloudflare API token (berth token set).",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: ptr(false), OpenWorldHint: ptr(true)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ops.TunnelResult, error) {
		res, err := ops.SetupTunnel(ctx)
		return nil, res, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "expose_service",
		Description: "Publish a running service on the internet at https://<host> through the shared Cloudflare Tunnel: adds the tunnel route, a DNS record and (unless access is \"public\") a Cloudflare Access application so only allowed people can log in. Propose the host to the user and get their confirmation first, and ask them who may open it. Services a frontend's build_env calls are published with it, mounted under its host at /_berth/<service> (or on their own host with backend_hosts), and the frontend is rebuilt with their https URLs.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(true)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in exposeIn) (*mcp.CallToolResult, ops.ExposeResult, error) {
		res, err := ops.Expose(ctx, ops.ExposeOptions{
			Project: in.Project, Service: in.Service, Host: in.Host,
			Access: in.Access, AccessEmails: in.AccessEmails, SetAccessEnv: in.SetAccessEnv,
			BackendHosts: in.BackendHosts, BackendAccess: in.BackendAccess,
		})
		return nil, res, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "unexpose_service",
		Description: "Take a published service off the internet: removes its DNS record, tunnel route and Access application (and the policy berth created for it). A frontend that was rebuilt with internet URLs is rebuilt with the local URLs again. Refused while a published frontend still calls it.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(true)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in redeployIn) (*mcp.CallToolResult, ops.UnexposeResult, error) {
		res, err := ops.Unexpose(ctx, in.Project, in.Service)
		return nil, res, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "destroy",
		Description: "Remove a service, or a whole project: its containers, images and (for a project) network, then prunes unused Docker build cache (shared by all projects, so later builds of other projects may be slower). Database volumes and the saved Dockerfiles are kept unless remove_data is true. Also cleans up leftovers, e.g. a project that only has a data volume left. Services published with expose_service are taken off the internet first. Ask the user before calling this.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in destroyIn) (*mcp.CallToolResult, ops.DestroyResult, error) {
		res, err := ops.Destroy(ctx, in.Project, in.Service, in.RemoveData)
		return nil, res, err
	})
}
