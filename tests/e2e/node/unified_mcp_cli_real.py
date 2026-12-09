#!/usr/bin/env python3
"""Real unified Node CLI acceptance, using two disposable native Node processes.

No simulator or monkeypatched transport is used. Both the parent and upstream
are the candidate executable. Credentials and profiles exist only in the
temporary fixture; ordinary logs/output are checked for credential leakage.
"""
import argparse
from contextlib import ExitStack
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import time
from urllib.error import HTTPError
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener

from topology_fixture import Hub, secret, wait


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


class Evidence:
    def __init__(self):
        self.private = []
        self.phase = "prepare"
        self.checks = []

    def clean(self, value):
        text = str(value)
        for marker in self.private:
            if marker:
                text = text.replace(marker, "<redacted>")
        return text

    def no_secret(self, value, label):
        text = value if isinstance(value, str) else json.dumps(value)
        if any(marker and marker in text for marker in self.private):
            raise AssertionError("credential leaked in " + label)

    def passed(self, label):
        self.checks.append(label)


def payload(value):
    if not isinstance(value, dict):
        return None
    if value.get("isError") or value.get("error") or value.get("status") in ("failed", "cancelled"):
        raise AssertionError("native operation failed")
    if any(key in value for key in ("agents", "agent", "action", "tools", "servers")):
        return value
    for key in ("structuredContent", "result", "response", "data"):
        found = payload(value.get(key))
        if found is not None:
            return found
    for entry in value.get("content", []):
        if not isinstance(entry, dict):
            continue
        try:
            found = payload(json.loads(entry.get("text", "")))
        except (ValueError, TypeError):
            continue
        if found is not None:
            return found
    return None


def native_call(hub, tool, arguments):
    result = hub.api("/mcp-relay/call", {"target": "control:" + hub.name, "tool": tool,
                                        "arguments": arguments, "detail": "full"})
    task = result.get("job_id") or result.get("task_id")
    deadline = time.monotonic() + 25
    while result.get("status") in ("running", "queued", "pending"):
        assert task, "missing native task receipt"
        assert time.monotonic() < deadline, "native task did not complete"
        time.sleep(.2)
        result = hub.api("/mcp-relay/job/" + task + "?detail=full")
    result = payload(result)
    assert result is not None, "missing completed native payload"
    return result


class Consumer:
    def __init__(self, origin, path, token, context=""):
        self.url = origin + path
        self.token, self.context = token, context
        self.sid = ""
        self.request_id = 0
        self.opener = build_opener(ProxyHandler({}), NoRedirect())

    def send(self, method, params=None, *, expected=200, notification=False):
        self.request_id += 1
        body = {"jsonrpc": "2.0", "method": method, "params": dict(params or {})}
        if not notification:
            body["id"] = self.request_id
        if self.context:
            body["params"]["_meta"] = {"io.gptadmin/context": self.context}
        headers = {"Authorization": "Bearer " + self.token, "Content-Type": "application/json",
                   "Accept": "application/json, text/event-stream", "MCP-Protocol-Version": "2025-03-26"}
        if self.sid:
            headers["Mcp-Session-Id"] = self.sid
        request = Request(self.url, data=json.dumps(body).encode(), headers=headers)
        try:
            response = self.opener.open(request, timeout=25)
        except HTTPError as error:
            response = error
        with response:
            status = response.status
            self.sid = response.headers.get("Mcp-Session-Id", self.sid)
            raw = response.read(2 * 1024 * 1024)
        assert status == expected, "consumer HTTP status " + str(status) + ": " + raw.decode(errors="replace")[:1200]
        if notification:
            return None
        result = json.loads(raw)
        if expected != 200:
            return result
        assert not result.get("error"), "managed consumer JSON-RPC error: " + json.dumps(result.get("error"))[:1200]
        return result["result"]

    def initialize(self, require_session=True):
        result = self.send("initialize", {"protocolVersion": "2025-03-26", "capabilities": {},
                           "clientInfo": {"name": "unified-cli-real-acceptance", "version": "1"}})
        assert result["protocolVersion"] == "2025-03-26"
        assert self.sid or not require_session, "managed initialize omitted session"
        self.send("notifications/initialized", notification=True, expected=204)

    def close(self):
        headers = {"Authorization": "Bearer " + self.token, "Mcp-Session-Id": self.sid}
        request = Request(self.url, headers=headers, method="DELETE")
        try:
            response = self.opener.open(request, timeout=20)
        except HTTPError as error:
            response = error
        with response:
            assert response.status in (200, 204, 404), "consumer close rejected"


def wait_for_writer(node):
    def ready():
        health = node.api("/healthz")
        ordered = health.get("ordered") or {}
        return (health.get("ok") is True and health.get("mesh_mode") == "ordered"
                and health.get("role") == "writer"
                and health.get("node_id") == node.name
                and health.get("writer_id") == node.name
                and ordered.get("observer") == "none"
                and ordered.get("writable") is True)
    wait(node.name + " isolated authority writer", ready)


def run(binary, cli, scratch, evidence, *, guided=False):
    with TemporaryDirectory(prefix="unified-mcp-cli-real-", dir=scratch) as temporary, ExitStack() as stack:
        root = Path(temporary).resolve()
        os.chmod(root, 0o700)
        parent = Hub(stack, root, "cli-parent", binary)
        upstream = Hub(stack, root, "cli-upstream", binary)
        for node in (parent, upstream):
            # Packaged Nodes include mesh observers; explicitly configure the
            # supported standalone ordered store for these independent writers.
            # This avoids auto-enrolling the disposable fixtures into a mesh.
            ordered_config = node.path / "ordered.json"
            ordered_config.write_text(json.dumps({"node_id": node.name}) + "\n")
            ordered_config.chmod(0o600)
            node.env.update(GPTADMIN_AUTH_MODE="writer", GPTADMIN_NODE_PEERS="{}",
                            GPTADMIN_MESH_MODE="ordered",
                            GPTADMIN_ORDERED_CONFIG_FILE=str(ordered_config),
                            SHELL_HOST="127.0.0.1", SHELL_PORT="0",
                            HB_INTERVAL_S="1", POLL_INTERVAL_S="1",
                            GOMAXPROCS="2", ROOTD_AUTO_UPDATE="0",
                            SHELLMCP_AUDIT_LOG=str(node.path / "executor-audit.jsonl"),
                            GPTADMIN_AUDIT_STATE_FILE=str(node.path / "hub-audit.jsonl"))
        evidence.private.extend([parent.owner, upstream.owner])
        evidence.phase = "start candidate Nodes"
        upstream.start()
        parent.start()
        original_pid = parent.proc.pid
        evidence.passed("two real candidate Node processes")
        evidence.phase = "verify isolated authority writers"
        for node in (parent, upstream):
            wait_for_writer(node)
        evidence.passed("explicit standalone ordered writers verified by real health readback")

        evidence.phase = "create isolated profile and upstream credential"
        profile_id = "cli-acceptance-owner"
        parent.api("/admin/api/access-profiles/" + profile_id,
                   {"name": "CLI acceptance owner", "access_mode": "full",
                    "approval_mode": "unrestricted", "allowed_targets": ["*"],
                    "allowed_tools": ["*"]}, method="PUT", headers={"If-Match": "*"})
        issued = parent.api("/admin/api/mcp/issue-token",
                            {"client_id": "cli-consumer", "profile_id": profile_id,
                             "access_mode": "full", "role": "client"})
        consumer_token = issued["access_token"]
        upstream_token = upstream.api("/admin/api/mcp/issue-token",
                                      {"client_id": "cli-upstream-consumer", "access_mode": "readonly",
                                       "role": "client"})["access_token"]
        foreign_token = parent.api("/admin/api/mcp/issue-token",
                                   {"client_id": "cli-foreign", "access_mode": "full",
                                    "role": "client"})["access_token"]
        evidence.private.extend([consumer_token, upstream_token, foreign_token])

        settings = root / "cli-settings"
        settings.mkdir(mode=0o700)
        settings_file = settings / "gptadmin.env"
        settings_values = {"GPTADMIN_AUTH_MODE": "writer", "GPTADMIN_HUB_HOST": "127.0.0.1",
                           "GPTADMIN_HUB_PORT": str(urlsplit(parent.origin).port),
                           "SHELL_NAME": parent.name, "CTL_TOKEN": parent.owner,
                           "SHELL_IDENTITY_DIR": parent.env["SHELL_IDENTITY_DIR"]}
        def save_settings(values):
            settings_file.write_text("".join(key + "=" + value + "\n" for key, value in values.items()))
            settings_file.chmod(0o600)
        save_settings(settings_values)
        cli_env = {"PATH": os.environ["PATH"], "HOME": str(root), "PYTHONDONTWRITEBYTECODE": "1",
                   "GPTADMIN_CONFIG_DIR": str(settings), "GPTADMIN_HOME": str(root / "cli-install"),
                   "GPTADMIN_INSTALL_MODE": "user", "NO_PROXY": "*"}
        outputs = []
        def command(*arguments, success=True):
            argv = [sys.executable, str(cli), "--user", "mcp", *arguments]
            evidence.no_secret(json.dumps(argv), "CLI argv")
            result = subprocess.run(argv, env=cli_env, cwd=root, text=True, capture_output=True, timeout=50)
            evidence.no_secret(result.stdout + result.stderr, "CLI stdout/stderr")
            outputs.append(result.stdout + result.stderr)
            assert (result.returncode == 0) == success, evidence.clean(
                "CLI " + arguments[0] + " exited " + str(result.returncode) + ": " + result.stderr[:1000])
            return result.stdout

        if guided:
            evidence.phase = "guided stdio registration and real tools readback"
            stdio_ref = "guided-stdio"
            child = root / "stdio-child.py"
            child.write_text('''import json, sys
for line in sys.stdin:
    request = json.loads(line)
    if "id" not in request:
        continue
    method = request.get("method")
    if method == "initialize":
        result = {"protocolVersion": "2025-03-26", "capabilities": {"tools": {}},
                  "serverInfo": {"name": "guided-stdio-canary", "version": "1"}}
    elif method == "tools/list":
        result = {"tools": [{"name": "canary", "inputSchema": {"type": "object"}}]}
    else:
        result = {"content": [{"type": "text", "text": "canary-ready"}]}
    print(json.dumps({"jsonrpc": "2.0", "id": request["id"], "result": result}), flush=True)
''')
            child.chmod(0o600)
            output = command("add", "--host", parent.name, "--name", stdio_ref,
                             "--", sys.executable, "-u", str(child))
            assert stdio_ref + ": ready" in output
            stdio = native_call(parent, "mcp_manage", {"action": "config", "ref": stdio_ref})["agent"]
            assert stdio["transport"] == "stdio" and stdio["command"] == sys.executable
            assert any(item["name"] == "canary" for item in native_call(parent, "mcp_tools", {"ref": stdio_ref})["tools"])
            command("remove", stdio_ref)
            assert all(item["ref"] != stdio_ref for item in native_call(parent, "mcp_manage", {"action": "list"})["agents"])
            evidence.passed("production guided CLI stdio add/tools-list/conditional remove")

        headers = root / "upstream-headers"
        headers.write_text("Authorization: Bearer " + upstream_token + "\n")
        headers.chmod(0o600)
        ref = "private-upstream"
        add = ("add", "--url", upstream.origin + "/server/hub/mcp", "--header-file", str(headers),
               "--owner-profile", profile_id, "--install", ref)
        evidence.phase = "actual CLI registration"
        if guided:
            output = command("add", "--host", parent.name, "--name", ref,
                             upstream.origin + "/server/hub/mcp", "--header-file", str(headers),
                             "--owner-profile", profile_id)
            assert ref + ": configured" in output
            evidence.passed("production guided CLI native private header-file registration")
        else:
            command(*add)
        inventory = native_call(parent, "mcp_manage", {"action": "list"})
        registered = next(item for item in inventory["agents"] if item["ref"] == ref)
        assert registered["transport"] == "streamable-http"
        assert registered["owner_profile_id"] == profile_id and registered["config_revision"]
        assert not registered.get("command"), "HTTP registration used a bridge executable"
        command("status", ref)
        command("cat", ref)
        assert parent.proc.pid == original_pid and parent.proc.poll() is None
        assert not (settings / "mcp.json").exists() and not (settings / "mcp-supervisor.json").exists()
        evidence.passed("production CLI native HTTP add/status/cat; no legacy registry or Node restart")

        evidence.phase = "real owner managed connection"
        descriptor = None
        context = ""
        discovery = Consumer(parent.origin, "/server/hub/mcp", consumer_token)
        discovery.initialize(require_session=False)
        def child_visible():
            nonlocal descriptor, context
            visible = payload(discovery.send("tools/call", {"name": "discover",
                              "arguments": {"detail": "full"}}))
            assert visible is not None, "public MCP discovery omitted inventory"
            context = visible.get("context", "")
            descriptor = next((row for row in visible["servers"]
                               if (row.get("meta") or {}).get("child_ref") == ref), None)
            return descriptor is not None
        wait("private child discovery", child_visible)
        slug = descriptor["meta"]["public_mcp_slug"]
        consumer = Consumer(parent.origin, "/connection/" + slug + "/mcp", consumer_token, context)
        consumer.initialize()
        actual_tools = consumer.send("tools/list", {})
        assert any(tool["name"] == "discover" for tool in actual_tools["tools"])
        result = consumer.send("tools/call", {"name": "discover",
                               "arguments": {"query": upstream.name, "detail": "full"}})
        evidence.no_secret(result, "upstream result")
        assert upstream.name in json.dumps(result), "real upstream identity absent from discover result: " + evidence.clean(json.dumps(result))[:2000]
        evidence.passed("owner-bound managed initialize/tools-list/discover through actual upstream Node")

        evidence.phase = "idempotency and owner rejection"
        revision = registered["config_revision"]
        command("add", "--force", *add[1:])
        repeated = next(item for item in native_call(parent, "mcp_manage", {"action": "list"})["agents"]
                        if item["ref"] == ref)
        assert repeated["config_revision"] == revision, "identical CLI registration changed revision"
        assert consumer.send("tools/list", {})["tools"], "idempotent registration closed managed session"
        foreign = Consumer(parent.origin, "/connection/" + slug + "/mcp", foreign_token)
        foreign.send("initialize", {"protocolVersion": "2025-03-26"}, expected=403)
        evidence.passed("same definition preserves revision/session; foreign profile refused")
        consumer.close()

        evidence.phase = "persistence through actual process restart"
        parent.stop()
        parent.start()
        wait_for_writer(parent)
        assert parent.proc.pid != original_pid
        command("status", ref)
        persistent = next(item for item in native_call(parent, "mcp_manage", {"action": "list"})["agents"]
                          if item["ref"] == ref)
        assert persistent["config_revision"] == revision
        wait("private child after restart", child_visible)
        consumer = Consumer(parent.origin, "/connection/" + slug + "/mcp", consumer_token, context)
        consumer.initialize()
        assert consumer.send("tools/list", {})["tools"]
        result = consumer.send("tools/call", {"name": "discover",
                               "arguments": {"query": upstream.name, "detail": "full"}})
        assert upstream.name in json.dumps(result)
        consumer.close()
        evidence.passed("persistent config and authenticated real operation after Node restart")

        evidence.phase = "authorization failure and secret nonleak"
        save_settings(dict(settings_values, CTL_TOKEN="invalid-test-owner-credential"))
        command("status", ref, success=False)
        save_settings(settings_values)
        assert next(item for item in native_call(parent, "mcp_manage", {"action": "list"})["agents"]
                    if item["ref"] == ref)["config_revision"] == revision
        for path in ("/admin/api/jobs?limit=100", "/admin/api/audit?limit=100"):
            evidence.no_secret(parent.api(path), path)
        for node in (parent, upstream):
            for filename in ("runtime.log", "executor-audit.jsonl", "hub-audit.jsonl"):
                path = node.path / filename
                if path.exists():
                    evidence.no_secret(path.read_text(errors="replace"), node.name + "/" + filename)
        evidence.passed("owner auth failure leaves config intact; outputs/history/audit/logs omit credentials")

        evidence.phase = "canonical remove"
        command("remove", ref)
        assert all(item["ref"] != ref for item in native_call(parent, "mcp_manage", {"action": "list"})["agents"])
        evidence.passed("CLI remove uses canonical conditional writer")
        return {"result": "PASS", "node_sha256": hashlib.sha256(binary.read_bytes()).hexdigest(),
                "cli_sha256": hashlib.sha256(cli.read_bytes()).hexdigest(),
                "checks": evidence.checks}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--node-binary", type=Path, required=True)
    parser.add_argument("--cli", type=Path, default=Path(__file__).resolve().parents[3] / "cli.py")
    parser.add_argument("--scratch", type=Path)
    parser.add_argument("--output", type=Path)
    parser.add_argument("--guided", action="store_true", help="Also exercise guided stdio and private URL registration")
    args = parser.parse_args()
    evidence = Evidence()
    try:
        result = run(args.node_binary.resolve(strict=True), args.cli.resolve(strict=True), args.scratch, evidence, guided=args.guided)
    except Exception as error:
        result = {"result": "FAIL", "phase": evidence.phase, "error": type(error).__name__,
                  "detail": evidence.clean(str(error))[:1500], "checks": evidence.checks}
    text = json.dumps(result, indent=2)
    if args.output:
        args.output.write_text(text + "\n")
    print(text)
    return 0 if result["result"] == "PASS" else 1


if __name__ == "__main__":
    sys.exit(main())
