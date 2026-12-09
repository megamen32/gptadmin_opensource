#!/usr/bin/env python3
"""Fail-closed, isolated MCP discovery/legacy smoke gate for two real binaries.

Run inside a cgroup v2 with memory.max <= 1 GiB. This is not the official
conformance suite, a load test, or evidence for tasks and subscriptions.
"""
import argparse
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import tempfile
import time
import urllib.error
import urllib.request

VERSION = "2026-07-28"
PREFIX = "io.modelcontextprotocol/"
CHECKS = {"legacy_initialize", "legacy_tools_list", "legacy_harmless_read",
          "wrong_credential_denied", "modern_discovery", "modern_harmless_read",
          "modern_header_mismatch_rejected"}


def check_discovery(response):
    assert response.get("jsonrpc") == "2.0" and response.get("id") == 1
    assert "error" not in response
    result = response.get("result")
    assert isinstance(result, dict) and result.get("resultType") == "complete"
    assert VERSION in result.get("supportedVersions", [])
    assert isinstance(result.get("capabilities"), dict)
    info = result.get("_meta", {}).get(PREFIX + "serverInfo")
    if info is not None:
        assert isinstance(info, dict)
        assert isinstance(info.get("name"), str) and info["name"]
        assert isinstance(info.get("version"), str) and info["version"]


def modern_success(response, ident):
    if not isinstance(response, dict) or response.get("jsonrpc") != "2.0" or response.get("id") != ident or "error" in response:
        return False
    result = response.get("result")
    return (isinstance(result, dict) and result.get("resultType") == "complete"
            and isinstance(result.get("content"), list) and not result.get("isError", False))


def read_succeeded(result, kind):
    if not isinstance(result, dict) or result.get("isError", False):
        return False
    structured = result.get("structuredContent")
    if not isinstance(structured, dict):
        return False
    if kind == "node":
        return structured.get("status") == "completed" and structured.get("result") == "conformance-read-ok"
    return bool(structured.get("system"))


def gate_passes(report):
    limit = report.get("cgroup_memory_limit_bytes")
    roles = report.get("roles", [])
    return (isinstance(limit, int) and 0 < limit <= 1024 ** 3
            and len(roles) == 2 and {r.get("role") for r in roles} == {"node", "standalone"}
            and all(set(r.get("checks", {})) == CHECKS and all(r["checks"].values()) for r in roles))


def cap_bytes():
    # Check all ancestors: a descendant may say 'max' while its parent is capped.
    path = Path("/sys/fs/cgroup") / Path(Path("/proc/self/cgroup").read_text().strip().split("::", 1)[1].lstrip("/"))
    root = Path("/sys/fs/cgroup")
    limits = []
    while path == root or root in path.parents:
        # The cgroup v2 root itself has no memory.max.
        if path != root:
            value = (path / "memory.max").read_text().strip()
            if value != "max":
                limits.append(int(value))
        if path == root:
            break
        path = path.parent
    return min(limits) if limits else None


def post(origin, token, body, modern=False, method_header=None):
    headers = {"Content-Type": "application/json", "Accept": "application/json, text/event-stream", "Authorization": "Bearer " + token}
    if modern:
        headers.update({"MCP-Protocol-Version": VERSION, "Mcp-Method": method_header or body["method"]})
        if body["method"] == "tools/call":
            headers["Mcp-Name"] = body["params"]["name"]
    req = urllib.request.Request(origin + "/mcp", data=json.dumps(body).encode(), headers=headers)
    try:
        response = urllib.request.urlopen(req, timeout=5)
    except urllib.error.HTTPError as error:
        response = error
    with response:
        data = response.read(2 * 1024 * 1024 + 1)
        assert len(data) <= 2 * 1024 * 1024, "response exceeds probe limit"
        try:
            payload = json.loads(data)
        except (ValueError, UnicodeDecodeError):
            payload = None
        return response.status, payload


def rpc(method, ident, params=None, modern=False):
    params = dict(params or {})
    if modern:
        params["_meta"] = {PREFIX + "protocolVersion": VERSION,
                            PREFIX + "clientInfo": {"name": "gptadmin-conformance", "version": "1"},
                            PREFIX + "clientCapabilities": {}}
    return {"jsonrpc": "2.0", "id": ident, "method": method, "params": params}


def usage(pid):
    status = Path(f"/proc/{pid}/status").read_text().splitlines()
    rss = next((int(line.split()[1]) for line in status if line.startswith("VmHWM:")), 0)
    stat = Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()
    return {"peak_rss_kib": rss, "cpu_seconds": (int(stat[11]) + int(stat[12])) / os.sysconf("SC_CLK_TCK")}


def role(binary, kind, root):
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    origin = f"http://127.0.0.1:{port}"
    token = secrets.token_urlsafe(32)
    env = {"PATH": os.defpath, "HOME": str(root), "TMPDIR": str(root),
           "GPTADMIN_ROOT": str(root), "GPTADMIN_CONFIG_DIR": str(root),
           "GPTADMIN_ENV_FILE": str(root / "absent"), "GPTADMIN_HUB_HOST": "127.0.0.1",
           "GPTADMIN_HUB_PORT": str(port), "PUBLIC_ORIGIN": origin,
           "CTL_TOKEN": token, "SHELL_TOKEN": token, "OAUTH_CLIENT_SECRET": secrets.token_urlsafe(32),
           "SHELL_HOST": "127.0.0.1", "SHELL_PORT": str(port), "SHELL_NAME": "conformance-local",
           "SHELL_IDENTITY_DIR": str(root), "SHELL_SPOOL_DIR": str(root / "spool"),
           "SHELL_DEFAULT_HOME": str(root), "SHELL_DEFAULT_CWD": str(root),
           "SHELLMCP_MCP_CONFIG": str(root / "absent-mcp"), "SHELLMCP_MODE": "webhook",
           "SHELLMCP_SELF_REPAIR_DISABLE": "1", "GPTADMIN_INSTRUCTION_CONTEXT_REQUIRED": "0"}
    checks = {}
    with (root / "log").open("w") as log:
        process = subprocess.Popen([str(binary.resolve())], env=env, stdout=log, stderr=log)
        try:
            deadline = time.monotonic() + 20
            while True:
                if process.poll() is not None:
                    raise RuntimeError("process exited before accepting MCP")
                try:
                    status, init = post(origin, token, rpc("initialize", 2, {"protocolVersion": "2025-11-25", "capabilities": {}, "clientInfo": {"name": "legacy-probe", "version": "1"}}))
                    break
                except (urllib.error.URLError, TimeoutError):
                    if time.monotonic() >= deadline:
                        raise RuntimeError("MCP listener timeout")
                    time.sleep(.1)
            checks["legacy_initialize"] = status == 200 and isinstance(init, dict) and isinstance(init.get("result"), dict) and isinstance(init["result"].get("protocolVersion"), str)
            status, data = post(origin, token, rpc("tools/list", 3))
            checks["legacy_tools_list"] = status == 200 and isinstance(data, dict) and isinstance(data.get("result", {}).get("tools"), list)
            name, arguments = ("ro", {"code": "const r=await mcp.call('hub','settings_schema',{}); return r && typeof r === 'object' ? 'conformance-read-ok' : 'read-failed';"}) if kind == "node" else ("system_info", {})
            status, data = post(origin, token, rpc("tools/call", 5, {"name": name, "arguments": arguments}))
            result = data.get("result", {}) if isinstance(data, dict) else {}
            checks["legacy_harmless_read"] = status == 200 and read_succeeded(result, kind)
            status, _ = post(origin, "invalid-conformance-token", rpc("tools/list", 4))
            checks["wrong_credential_denied"] = status in (401, 403)
            status, data = post(origin, token, rpc("server/discover", 1, modern=True), modern=True)
            try:
                assert status == 200
                check_discovery(data or {})
                checks["modern_discovery"] = True
            except (AssertionError, TypeError, KeyError):
                checks["modern_discovery"] = False
            status, data = post(origin, token, rpc("tools/call", 6, {"name": name, "arguments": arguments}, modern=True), modern=True)
            result = data.get("result", {}) if isinstance(data, dict) else {}
            checks["modern_harmless_read"] = status == 200 and modern_success(data, 6) and read_succeeded(result, kind)
            status, data = post(origin, token, rpc("server/discover", 7, modern=True), modern=True, method_header="tools/list")
            checks["modern_header_mismatch_rejected"] = (status == 400 and isinstance(data, dict) and data.get("error", {}).get("code") == -32020)
            error = data.get("error", {}) if isinstance(data, dict) else {}
            return {"role": kind, "checks": checks, "header_mismatch": {"http_status": status, "error_code": error.get("code")}, "usage": usage(process.pid)}
        finally:
            process.terminate()
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--node", type=Path, required=True)
    parser.add_argument("--standalone", type=Path, required=True)
    args = parser.parse_args()
    try:
        limit = cap_bytes()
    except (OSError, ValueError, IndexError):
        limit = None
    reports = []
    for kind, binary in (("node", args.node), ("standalone", args.standalone)):
        try:
            with tempfile.TemporaryDirectory(prefix="mcp-conformance-", dir=Path(__file__).resolve().parents[2] / ".tmp") as directory:
                reports.append(role(binary, kind, Path(directory)))
        except (OSError, RuntimeError, AssertionError, ValueError) as error:
            reports.append({"role": kind, "error": type(error).__name__})
    report = {"spec": VERSION, "cgroup_memory_limit_bytes": limit, "roles": reports}
    print(json.dumps(report, sort_keys=True))
    return 0 if gate_passes(report) else 1


if __name__ == "__main__":
    raise SystemExit(main())
