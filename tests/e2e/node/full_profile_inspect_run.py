#!/usr/bin/env python3
"""Exercise the full inspection opt-in through real OAuth, MCP, and executor queues."""

import argparse
from base64 import urlsafe_b64encode
from contextlib import ExitStack
from hashlib import sha256
import json
from pathlib import Path
from tempfile import TemporaryDirectory
from urllib.error import HTTPError
from urllib.parse import parse_qs, urlencode, urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener

from topology_fixture import Hub, Service, secret, wait


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def form(hub, path, values, expected):
    request = Request(hub.origin + path, data=urlencode(values).encode(),
                      headers={"Content-Type": "application/x-www-form-urlencoded"})
    try:
        response = build_opener(NoRedirect()).open(request, timeout=10)
    except HTTPError as exc:
        response = exc
    with response:
        assert response.status == expected, (path, response.status)
        if expected == 302:
            return parse_qs(urlsplit(response.headers["Location"]).query)["code"][0]
        return json.load(response)


def oauth(hub, client, callback, password, scope):
    verifier = secret() + secret()
    challenge = urlsafe_b64encode(sha256(verifier.encode()).digest()).decode().rstrip("=")
    code = form(hub, "/oauth/authorize", dict(client_id=client, redirect_uri=callback,
                resource=hub.origin, scope=scope, password=password, code_challenge=challenge,
                code_challenge_method="S256"), 302)
    return form(hub, "/oauth/token", dict(grant_type="authorization_code", code=code,
                client_id=client, redirect_uri=callback, resource=hub.origin, code_verifier=verifier), 200)["access_token"]


def mcp(hub, token, name, arguments):
    result = hub.api("/mcp", {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                     "params": {"name": name, "arguments": arguments}}, token=token)
    assert "result" in result, (name, result.get("error"))
    return result["result"].get("structuredContent", result["result"])


def call(hub, token, target, tool, args, facade="exec"):
    code = "return await mcp.call(" + ",".join(json.dumps(value) for value in (target, tool, args)) + ");"
    result = mcp(hub, token, facade, {"code": code})
    if result.get("executed") is False and result.get("error", {}).get("code") == "instructions_required":
        assert result["instructions"]
        result = mcp(hub, token, facade, {"code": code, "context": result["context"]})
    return result


def result_text(result):
    assert result.get("status") == "completed", (result.get("status"), result.get("error"))
    return json.dumps(result.get("result"))


def run(node, shell, scratch):
    with TemporaryDirectory(prefix="full-inspect-", dir=scratch) as tmp, ExitStack() as stack:
        root = Path(tmp).resolve()
        hub = Hub(stack, root, "inspect-node", node)
        password = secret()
        hub.env.update(ADMIN_PASSWORD=password, SHELLMCP_INSPECT_ROOTS=str(hub.path))
        hub.start()
        callback = "http://127.0.0.1:49173/callback/full-inspection"
        status, registration = hub.request("/register", {"redirect_uris": [callback]})
        assert status == 201
        client = registration["client_id"]
        full = oauth(hub, client, callback, password, "gptadmin.read gptadmin.exec offline_access")
        readonly = oauth(hub, client, callback, password, "gptadmin.read offline_access")
        profile_path = "/admin/api/access-profiles/qa-full-inspect"
        profile = {"access_mode": "full", "approval_mode": "unrestricted", "allowed_targets": ["*"],
                   "allowed_tools": ["*"], "inspect_all_files": True}
        role = hub.api("/admin/api/client-roles/" + client, {"role": "admin"}, method="PUT")
        assert role["role"] == "admin"
        assert hub.request(profile_path, profile, token=full, method="PUT", headers={"If-Match": "*"})[0] == 403
        saved = hub.api(profile_path, profile, method="PUT", headers={"If-Match": "*"})
        assert saved["inspect_all_files"] and "read_roots" not in saved and "write_roots" not in saved
        binding = "/admin/api/client-bindings/" + client
        def assignment(client_id):
            row, = [c for c in hub.api("/admin/api/clients")["clients"] if c["id"] == client_id]
            return {"profile_id": saved["id"], "profile_version": saved["version"],
                    "binding_revision": row["binding_revision"], "confirm": True}

        change = assignment(client)
        assert hub.request(binding, change, token=full, method="PUT")[0] == 403

        marker, redacted = "typed inspection fixture", "fixture-sensitive-value"
        outside = root / "outside-inspect-root.txt"
        outside.write_text(marker + "\nAPI_KEY=" + redacted + "\n")
        args = {"action": "read_file", "path": str(outside)}
        assert call(hub, full, "file:" + hub.name, "system_inspect", args)["status"] == "failed"
        hub.api(binding, change, method="PUT")

        def proof(executor):
            file_target = "file:" + executor.name
            data = result_text(call(hub, full, file_target, "system_inspect", args))
            assert marker in data and redacted not in data
            listed = result_text(call(hub, full, file_target, "system_inspect", {"action": "list_directory", "path": str(root)}))
            assert outside.name in listed
            assert call(hub, readonly, file_target, "system_inspect", args, facade="ro")["status"] == "failed"
            inside = executor.path / "ordinary-inspect-root.txt"
            inside.write_text(marker)
            ordinary = call(hub, readonly, file_target, "system_inspect", dict(args, path=str(inside)), facade="ro")
            assert marker in result_text(ordinary)
            assert marker in result_text(call(hub, full, file_target, "file_editor", {"action": "view", "path": str(outside)}))
            shell_output = result_text(call(hub, full, executor.target, "shell_exec", {"argv": ["printf", "inspection-shell-ok"]}))
            assert "inspection-shell-ok" in shell_output

        proof(hub)
        protected = root / ".ssh" / "fixture.txt"
        protected.parent.mkdir()
        protected.write_text("never return this fixture")
        denied = call(hub, full, "file:" + hub.name, "system_inspect", dict(args, path=str(protected)))
        assert denied["status"] == "failed" and "credential directory" in json.dumps(denied)
        alias = root / "alias-to-protected"
        alias.symlink_to(protected)
        assert call(hub, full, "file:" + hub.name, "system_inspect", dict(args, path=str(alias)))["status"] == "failed"
        identity = result_text(call(hub, full, "hub", "access_clients", {"action": "whoami"}))
        assert client in identity and '"admin": true' in identity
        ordinary = {"action": "create", "id": "qa-managed-as-connector", "profile": {"access_mode": "readonly"}}
        assert ordinary["id"] in result_text(call(hub, full, "hub", "access_profiles", ordinary))

        future = Service(stack, root, "inspect-detached", shell)
        future.env.update(HUB_URL=hub.origin, SHELLMCP_TOKEN=secret(), SHELLMCP_MODE="long_poll",
                          SHELLMCP_QUEUE="1", SHELLMCP_HEARTBEAT="0", SHELLMCP_INSPECT_ROOTS=str(future.path))
        future.start()
        wait("pending executor", lambda: hub.registered(future.name, "awaiting_approval"))
        rejected = call(hub, full, "file:" + future.name, "system_inspect", args)
        assert rejected["status"] == "failed" and "approved pinned executor" in json.dumps(rejected)
        hub.api("/mcp-relay/call", {"target": "hub", "tool": "approve_pending_server", "arguments": {"server_id": future.target}})
        wait("approved executor", lambda: hub.registered(future.name, "online"))
        proof(future)

        status, managed = hub.request("/admin/api/mcp/issue-token", {"client_id": "inspect-managed", "access_mode": "full"})
        assert status == 200
        managed_binding = "/admin/api/client-bindings/" + managed["token_id"]
        hub.api(managed_binding, assignment(managed["token_id"]), method="PUT")
        assert marker in result_text(call(hub, managed["access_token"], "file:" + future.name, "system_inspect", args))

        hub.api(profile_path, dict(profile, inspect_all_files=False), method="PUT", headers={"If-Match": '"1"'})
        assert call(hub, full, "file:" + future.name, "system_inspect", args)["status"] == "failed"
        audit = hub.api("/admin/api/audit?name=tool_policy_decision&actor=" + client + "&limit=100")
        records = json.dumps(audit)
        assert client in records and "system_inspect" in records and "shell_exec" in records
        print("PASS: real OAuth and MCP, owner-only opt-in, redacted typed read/list, readonly and pending denial, detached approved executor, shell/admin/editor and opt-out.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("node", type=Path)
    parser.add_argument("shell", type=Path)
    parser.add_argument("--scratch", type=Path)
    args = parser.parse_args()
    run(args.node, args.shell, args.scratch)
