#!/usr/bin/env python3
"""Start node-100's read-only GitHub child or serve its setup instructions."""
import json
import os
from pathlib import Path
import sys
import tempfile

TOKEN = "GITHUB_PERSONAL_ACCESS_TOKEN"
BIN = Path("/home/admin/bin/github-mcp-server")
TOKEN_FILE = Path("/home/admin/.config/gptadmin/github-child/token")
HINT = (
    'Call hub.secret_request with label "GitHub read token" and env_name '
    '"GITHUB_PERSONAL_ACCESS_TOKEN". Give the owner the input_url. After '
    'submission, call shell_exec on shell:admin-node-100 with '
    'secret_env mapping GITHUB_PERSONAL_ACCESS_TOKEN to the secret_ref and cmd '
    '"/home/admin/bin/gptadmin-github-child --store-token". Then call '
    'mcp_manage with action restart and ref GitHub on control:admin-node-100.'
)


def store_token():
    token = os.environ.get(TOKEN, "").strip()
    if not token:
        sys.exit(HINT)
    TOKEN_FILE.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=TOKEN_FILE.parent, delete=False) as handle:
        try:
            handle.write(token.encode())
            handle.flush()
            os.fsync(handle.fileno())
            os.replace(handle.name, TOKEN_FILE)
        finally:
            Path(handle.name).unlink(missing_ok=True)


def serve_setup():
    tool = {"name": "github_setup", "description": HINT, "inputSchema": {"type": "object"}}
    for line in sys.stdin:
        request = json.loads(line)
        if "id" not in request:
            continue
        response = {"jsonrpc": "2.0", "id": request["id"]}
        method = request.get("method")
        if method == "initialize":
            result = {"protocolVersion": "2025-03-26", "capabilities": {"tools": {}},
                      "serverInfo": {"name": "github-setup", "version": "1"}, "instructions": HINT}
        elif method == "tools/list":
            result = {"tools": [tool]}
        elif method == "tools/call":
            result = {"isError": True, "content": [{"type": "text", "text": HINT}]}
        elif method == "ping":
            result = {}
        else:
            response["error"] = {"code": -32601, "message": "Method not found"}
        if "error" not in response:
            response["result"] = result
        print(json.dumps(response), flush=True)


if __name__ == "__main__":
    if sys.argv[1:] == ["--store-token"]:
        store_token()
    else:
        try:
            token = TOKEN_FILE.read_text().strip()
        except FileNotFoundError:
            token = ""
        if token:
            os.environ[TOKEN] = token
            os.execv(BIN, [str(BIN), "stdio", "--read-only", "--toolsets",
                           "repos,pull_requests,issues,actions"])
        serve_setup()
