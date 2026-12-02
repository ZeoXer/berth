"""End-to-end test: drive bin/berth-mcp over stdio the way an agent would.

Deploys examples/guestbook as project "e2e-guestbook", then checks redeploy
carry-over, stop/start and destroy. Cleans up afterwards (even on failure)
unless --keep is given.

    go build -o bin/berth-mcp ./cmd/berth-mcp
    python3 -I scripts/e2e/e2e.py [--no-cache] [--keep]

Needs Docker running and port 80 on 127.0.0.1 free (or already used by berth-traefik).
"""
import json, os, sys, time, urllib.error, urllib.request

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from mcp import ROOT, Client  # noqa: E402

EX = os.path.join(ROOT, "examples", "guestbook")
P = "e2e-guestbook"
NO_CACHE = "--no-cache" in sys.argv
KEEP = "--keep" in sys.argv

failures = []


def check(cond, what):
    print(("  ok   " if cond else "  FAIL ") + what)
    if not cond:
        failures.append(what)
    return cond


def step(title):
    print(f"\n== {title}")


def http(method, host, path, body=None, accept=None):
    """Request through the local proxy; returns (status, text)."""
    headers = {"Host": host, "Content-Type": "application/json"}
    if accept:
        headers["Accept"] = accept
    rq = urllib.request.Request("http://127.0.0.1" + path, method=method,
                                data=json.dumps(body).encode() if body else None, headers=headers)
    try:
        with urllib.request.urlopen(rq, timeout=10) as r:
            return r.status, r.read().decode()
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode()
    except OSError as e:
        return 0, str(e)


def messages():
    st, txt = http("GET", f"api.{P}.localhost", "/api/messages")
    return json.loads(txt) if st == 200 else None


def main(c):
    tools = c.list_tools()
    check({"analyze_project", "build_service", "run_service", "stop_service", "start_service", "destroy"} <= set(tools),
          "all tools are listed")

    step("analyze_project")
    a = c.call("analyze_project", path=EX)
    kinds = {s["name"]: s["kind"] for s in a["services"]}
    print("  services:", kinds)
    check(set(kinds) >= {"api", "web"}, "finds api and web")

    step("create_database")
    db = c.call("create_database", project=P, type="postgres")
    check(db["status"] == "ready", "postgres is ready")
    dburl = db["suggested_env"]["DATABASE_URL"]

    step("build + run api")
    b = c.call("build_service", project=P, service="api", path=EX + "/api", no_cache=NO_CACHE)
    print(f"  built in {b['duration_seconds']:.0f}s from {b['dockerfile_source']}")
    if not check(b["ok"], "api builds"):
        print(b["log"]); return
    r = c.call("run_service", project=P, service="api", env={"DATABASE_URL": dburl}, health_path="/healthz")
    if not check(r["ok"], f"api is healthy ({r['health_check']})"):
        print(r["log"]); return
    api_url = r["public_url"]

    step("build + run web")
    b = c.call("build_service", project=P, service="web", path=EX + "/web",
               build_env={"VITE_API_URL": api_url}, no_cache=NO_CACHE)
    print(f"  built in {b['duration_seconds']:.0f}s from {b['dockerfile_source']}")
    if not check(b["ok"], "web builds"):
        print(b["log"]); return
    r = c.call("run_service", project=P, service="web")
    if not check(r["ok"], f"web is healthy ({r['health_check']})"):
        print(r["log"]); return

    step("use the app")
    st, _ = http("POST", f"api.{P}.localhost", "/api/messages", {"author": "e2e", "body": "hello $USER"})
    check(st in (200, 201), f"POST message ({st})")
    msgs = messages()
    check(bool(msgs) and msgs[0].get("body") == "hello $USER", "message is stored verbatim")
    st, html = http("GET", f"web.{P}.localhost", "/")
    check(st == 200 and 'id="root"' in html, "web serves the page")
    st, html = http("GET", f"web.{P}.localhost", "/", accept="text/html,*/*")
    check(st == 200 and 'const p="[berth] "' in html and html.index("const p=") < html.lower().index("</head>"),
          "browser page load gets the [berth] title script in <head>")
    st, txt = http("GET", f"api.{P}.localhost", "/api/messages", accept="text/html,*/*")
    check(st == 200 and "const p=" not in txt, "JSON responses are left alone")
    check("listening" in c.call("get_logs", project=P, service="api", tail=20)["log"], "get_logs returns the api log")

    step("get_status")
    svcs = {s["service"]: s for s in c.call("get_status", project=P)["services"]}
    check(set(svcs) == {"postgres", "api", "web"}, "three services")
    check("DATABASE_URL" in (svcs.get("api", {}).get("env_keys") or []), "api env_keys lists DATABASE_URL")

    step("redeploy api with only project + service")
    r = c.call("run_service", project=P, service="api")
    check(r["ok"], "api is healthy after redeploy")
    carried = set(r.get("carried_over") or [])
    check({"DATABASE_URL", "port", "public", "health_path"} <= carried, f"settings carried over {sorted(carried)}")
    check(messages() == msgs, "messages survive the redeploy")

    step("stop_service / start_service")
    s = c.call("stop_service", project=P)["services"]
    check([x["service"] for x in s][-1] == "postgres", "postgres is stopped last")
    st, _ = http("GET", f"api.{P}.localhost", "/healthz")
    check(st != 200, f"api is down while stopped ({st})")
    s = c.call("start_service", project=P)["services"]
    check([x["service"] for x in s][0] == "postgres", "postgres is started first")
    check(all(x["ok"] for x in s), "all services healthy after start")
    check(messages() == msgs, "messages survive stop/start")

    if KEEP:
        return
    step("destroy")
    d = c.call("destroy", project=P, remove_data=True)
    check(len(d["removed_containers"]) == 3, "three containers removed")
    check(len(d.get("removed_images") or []) == 2, "two images removed")
    check(any(v.endswith("--postgres--data") for v in d.get("removed_volumes") or []), "database volume removed")
    check(bool(d.get("build_cache_freed")), f"build cache pruned ({d.get('build_cache_freed')})")
    check(c.call("get_status", project=P)["services"] == [], "nothing left in get_status")


if __name__ == "__main__":
    start = time.time()
    c = Client()
    try:
        main(c)
    except Exception as e:  # report and still clean up
        failures.append(f"exception: {e}")
        print("!!", e)
    finally:
        if not KEEP:
            try:
                c.call("destroy", project=P, remove_data=True, _allow_error=True)
            except Exception:
                pass
        c.close()
    print(f"\n{'PASS' if not failures else 'FAIL'} in {time.time() - start:.0f}s")
    for f in failures:
        print("  -", f)
    sys.exit(1 if failures else 0)
