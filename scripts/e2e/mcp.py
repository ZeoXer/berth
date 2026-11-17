"""Minimal MCP stdio client for bin/deployer-mcp.

As a library:  from mcp import Client
From a shell:  python3 -I scripts/e2e/mcp.py <tool> '<json args>' [<tool> '<json args>' ...]
               e.g. python3 -I scripts/e2e/mcp.py get_status '{"project": "guestbook"}'
"""
import json, os, subprocess, sys

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
BIN = os.environ.get("DEPLOYER_MCP", os.path.join(ROOT, "bin", "deployer-mcp"))


class ToolError(Exception):
    pass


class Client:
    def __init__(self, cmd=None):
        self.p = subprocess.Popen([cmd or BIN], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        self.nid = 0
        self.rpc("initialize", {"protocolVersion": "2025-06-18", "capabilities": {},
                                "clientInfo": {"name": "deployer-e2e", "version": "0"}})
        self.send({"jsonrpc": "2.0", "method": "notifications/initialized"})

    def send(self, msg):
        self.p.stdin.write(json.dumps(msg) + "\n")
        self.p.stdin.flush()

    def rpc(self, method, params):
        self.nid += 1
        self.send({"jsonrpc": "2.0", "id": self.nid, "method": method, "params": params})
        while True:  # skip notifications until our response arrives
            line = self.p.stdout.readline()
            if not line:
                raise ToolError("deployer-mcp exited")
            r = json.loads(line)
            if r.get("id") == self.nid:
                if "error" in r:
                    raise ToolError(json.dumps(r["error"]))
                return r["result"]

    def list_tools(self):
        return [t["name"] for t in self.rpc("tools/list", {})["tools"]]

    def call(self, name, _allow_error=False, **args):
        res = self.rpc("tools/call", {"name": name, "arguments": args})
        if res.get("isError"):
            text = res["content"][0]["text"] if res.get("content") else "error"
            if _allow_error:
                return {"ERROR": text}
            raise ToolError(f"{name}: {text}")
        return res.get("structuredContent")

    def close(self):
        self.p.terminate()


if __name__ == "__main__":
    a = sys.argv[1:]
    if not a or len(a) % 2:
        sys.exit(__doc__)
    c = Client()
    try:
        for i in range(0, len(a), 2):
            out = c.call(a[i], _allow_error=True, **json.loads(a[i + 1]))
            print(f"== {a[i]}:", json.dumps(out, ensure_ascii=False, indent=1))
    finally:
        c.close()
