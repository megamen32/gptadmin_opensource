#!/usr/bin/env python3
"""Real packaged Node: authority-store failure, same-credential recovery and no replay."""
import base64
from contextlib import ExitStack
import hashlib
import json
import os
import socket
from pathlib import Path
import sys
import tempfile
import time
from urllib.error import HTTPError
from urllib.parse import parse_qs, urlencode, urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener

from topology_fixture import Hub, secret, wait

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "scripts"))
from live_canary_native import PROTOCOL, exact_stdout, metadata, native_rpc, unexecuted_context


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def main(binary):
    assert {name for _, name in socket.if_nameindex()} == {"lo"}, "isolated loopback-only network required"
    with tempfile.TemporaryDirectory(prefix="auth-availability-", dir=binary.parent) as tmp, ExitStack() as stack:
        root = Path(tmp)
        hub = Hub(stack, root, "availability-node", binary)
        password, client = secret(), "availability-legacy"
        callback = hub.origin + "/connect/callback"
        ordered_config = hub.path / "ordered.json"
        ordered_config.write_text(json.dumps({"node_id": hub.name}))
        ordered_config.chmod(0o600)
        hub.env.update(ADMIN_PASSWORD=password, GPTADMIN_AUTH_MODE="writer", MCP_RESOURCE=hub.origin,
                       GPTADMIN_MESH_MODE="ordered", GPTADMIN_NODE_PEERS="{}",
                       GPTADMIN_ORDERED_CONFIG_FILE=str(ordered_config))
        (hub.path / "oauth_clients_state.json").write_text(json.dumps({"clients": {
            client: {"role": "client", "redirect_uris": [callback], "created_at": int(time.time())}}}))
        hub.start()
        wait("standalone ordered writer", lambda: hub.api("/healthz").get("role") == "writer")
        pid = hub.proc.pid
        opener = build_opener(NoRedirect())

        def http(path, token=None, body=None, form=None):
            headers = {"Content-Type": "application/json"}
            if path == "/mcp":
                headers.update({"Accept": "application/json", "MCP-Protocol-Version": PROTOCOL,
                                "Mcp-Method": body["method"], "Mcp-Name": body["params"]["name"]})
            if token:
                headers["Authorization"] = "Bearer " + token
            data = None if body is None else json.dumps(body).encode()
            if form is not None:
                headers["Content-Type"] = "application/x-www-form-urlencoded"
                data = urlencode(form).encode()
            try:
                response = opener.open(Request(hub.origin + path, data=data, headers=headers), timeout=12)
            except HTTPError as error:
                response = error
            with response:
                raw = response.read()
                return response.status, json.loads(raw) if raw and response.status != 302 else {}, response.headers

        profile = {"id": "availability-policy", "name": "Availability fixture", "instruction_set_id": "default",
                   "access_mode": "full", "approval_mode": "unrestricted", "allowed_targets": ["*"], "allowed_tools": ["*"]}
        hub.api("/admin/api/access-profiles/" + profile["id"], profile, method="PUT", headers={"If-Match": "*"})
        issued = hub.api("/admin/api/mcp/issue-token", {"client_id": "availability-managed", "role": "client", "access_mode": "full", "ttl_days": 1})
        for identity in (issued["token_id"], client):
            hub.api("/admin/api/client-bindings/" + identity, {
                "profile_id": profile["id"], "profile_version": 1, "binding_revision": 0, "confirm": True}, method="PUT")
        verifier = secret() + secret()
        challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")
        query = {"client_id": client, "redirect_uri": callback, "resource": hub.origin, "response_type": "code",
                 "scope": "gptadmin.read gptadmin.exec offline_access", "state": secret(),
                 "code_challenge": challenge, "code_challenge_method": "S256", "password": password}
        status, _, headers = http("/oauth/authorize", form=query)
        assert status == 302, ("legacy PKCE authorize", status)
        code = parse_qs(urlsplit(headers["Location"]).query)["code"][0]
        status, oauth, _ = http("/oauth/token", form={"grant_type": "authorization_code", "client_id": client,
                               "redirect_uri": callback, "resource": hub.origin, "code": code, "code_verifier": verifier})
        assert status == 200 and oauth.get("access_token"), ("PKCE exchange", status)
        credentials = {"managed": issued["access_token"], "oauth": oauth["access_token"]}
        serial = 0

        def rpc(token, method, params):
            nonlocal serial
            serial += 1
            return native_rpc(hub.origin + "/mcp", token, method, {**params, "_meta": metadata()}, serial)

        def tool(token, name, args):
            nonlocal serial
            result = rpc(token, "tools/call", {"name": name, "arguments": args})
            context = unexecuted_context(result)
            if context:
                serial += 1
                result = native_rpc(hub.origin + "/mcp", token, "tools/call",
                                    {"name": name, "arguments": dict(args, context=context), "_meta": metadata(context)}, serial)
            assert not result.get("isError"), (name, "tool error")
            return result.get("structuredContent", result)

        def payload(name, args):
            return {"jsonrpc": "2.0", "id": 400, "method": "tools/call",
                    "params": {"name": name, "arguments": args, "_meta": metadata()}}

        def command(token, label):
            marker = hub.path / (label + ".count")
            script = "from pathlib import Path; p=Path(" + repr(str(marker)) + "); p.open('a').write(" + repr(label + "\n") + "); print(" + repr(label) + ",end='')"
            args = {"argv": ["python3", "-c", script], "timeout": 10}
            code = "return await mcp.tasks.start(" + json.dumps(hub.target) + ", 'shell_exec', " + json.dumps(args) + ");"
            outcome = tool(token, "exec", {"code": code})
            assert outcome.get("status") == "completed", ("start", outcome.get("status"))
            identity = outcome["result"]["taskId"]
            def completed():
                result = rpc(token, "tasks/get", {"taskId": identity})
                assert result.get("taskId") == identity
                if result.get("status") == "working":
                    return False
                assert result.get("status") == "completed", ("task", result.get("status"))
                assert exact_stdout(result) == label, "wrong executor stdout"
                return True
            wait("real executor receipt", completed)
            assert marker.read_text().splitlines() == [label], "execution was replayed"
            return identity, label, marker

        retained = {kind: command(token, "before-" + kind) for kind, token in credentials.items()}

        def replace(path, raw):
            temporary = path.with_name(path.name + ".fixture-tmp")
            temporary.write_bytes(raw)
            temporary.chmod(0o600)
            os.replace(temporary, path)

        for store, filename in (("profiles", "access_profiles_state.json"), ("tokens", "mcp_tokens_state.json"), ("clients", "oauth_clients_state.json")):
            state = json.loads((hub.path / "auth-continuity/state.json").read_text())
            path = hub.path / "auth-continuity" / ("slot-" + str(state["slot"])) / filename
            saved = path.read_bytes()
            damaged = b'{"fixture_corruption":'
            if store == "profiles":
                data = json.loads(saved)
                bad = dict(data["profiles"][profile["id"]], id="private-invalid-fixture", approved_fleet=True)
                data["profiles"][bad["id"]] = bad
                damaged = json.dumps(data).encode()
            rejected = []
            replace(path, damaged)
            try:
                for kind, token in credentials.items():
                    blocked = hub.path / ("must-not-run-" + store + "-" + kind)
                    blocked_args = {"code": "return await mcp.tasks.start(" + json.dumps(hub.target) + ", 'shell_exec', " +
                                    json.dumps({"argv": ["touch", str(blocked)], "timeout": 5}) + ");"}
                    for name, args in (("search", {"query": "shell_exec", "limit": 1}),
                                       ("schema", {"target": hub.target, "tool": "shell_exec"}),
                                       ("job", {"job_id": retained[kind][0]}), ("exec", blocked_args)):
                        status, failure, headers = http("/mcp", token, payload(name, args))
                        assert status == 503 and failure.get("reason_code") == "access_state_unavailable", (store, kind, name, status)
                        assert failure.get("executed") is False and failure.get("retryable") is True
                        assert headers.get("Retry-After") == "1" and not headers.get("WWW-Authenticate")
                        rendered = json.dumps(failure)
                        assert token not in rendered and str(path) not in rendered and "private-invalid-fixture" not in rendered
                    assert not blocked.exists(), "request executed during authority outage"
                    rejected.append(blocked)
            finally:
                replace(path, saved)
            assert hub.proc.pid == pid and hub.proc.poll() is None, "recovery restarted the process"
            for kind, token in credentials.items():
                tool(token, "search", {"query": "shell_exec", "limit": 1})
                identity, label, marker = retained[kind]
                result = rpc(token, "tasks/get", {"taskId": identity})
                assert exact_stdout(result) == label and marker.read_text().splitlines() == [label]
                command(token, "after-" + store + "-" + kind)
            assert all(not path.exists() for path in rejected)
            print("Native authority recovery: " + store + ", same managed/OAuth credentials, retained receipts, executions once", flush=True)

        current = hub.api("/admin/api/access-profiles/" + profile["id"])
        restricted = dict(profile, allowed_tools=["search"])
        hub.api("/admin/api/access-profiles/" + profile["id"], restricted, method="PUT", headers={"If-Match": json.dumps(str(current["version"]))})
        for kind, token in credentials.items():
            status, failure, _ = http("/mcp", token, payload("exec", {"code": "return 1"}))
            assert status == 200 and failure.get("error", {}).get("message") == "access profile denies this facade", ("real restriction", kind, status, failure.get("error"))
        hub.api("/admin/api/clients/" + issued["token_id"], method="DELETE")
        status, _, _ = http("/mcp", issued["access_token"], payload("search", {"query": "shell_exec"}))
        assert status == 401, ("real revocation", status)
        tool(oauth["access_token"], "search", {"query": "shell_exec", "limit": 1})
        status, _, _ = http("/mcp", secret(), payload("search", {"query": "shell_exec"}))
        assert status == 401, ("invalid credential", status)
        version = hub.api("/version")
        print(json.dumps({"ok": True, "build_version": version.get("build_version"), "git_commit": version.get("git_commit"),
                          "same_credentials": True, "restart_required": False, "retained_receipts": True,
                          "denial_and_revocation_preserved": True}), flush=True)


if __name__ == "__main__":
    os.umask(0o077)
    assert len(sys.argv) == 2, "usage: auth_availability_run.py NODE"
    main(Path(sys.argv[1]).resolve(strict=True))
