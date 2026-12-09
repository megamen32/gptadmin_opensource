#!/usr/bin/env python3
"""Fail closed if the exact packaged Node cannot serve a real OAuth MCP client."""

import base64
from contextlib import ExitStack
import hashlib
import json
from pathlib import Path
import signal
import sys
import tempfile
from urllib.error import HTTPError
from urllib.parse import parse_qs, urlencode, urlsplit
from urllib.request import build_opener, HTTPRedirectHandler, Request

from topology_fixture import Hub, secret

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "scripts"))
from live_canary_native import exact_stdout


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def prove(hub, password, on_registration=lambda _: None):
    http = build_opener(NoRedirect())
    auth = {"Accept": "application/json, text/event-stream"}

    def post(path, value, status=200, form=False, headers=None):
        body = urlencode(value) if form else json.dumps(value)
        request = Request(hub.origin + path, data=body.encode(), headers={**(headers or {}),
            "Content-Type": "application/x-www-form-urlencoded" if form else "application/json"})
        try:
            response = http.open(request, timeout=7)
        except HTTPError as exc:
            response = exc
        with response:
            expected = status if isinstance(status, tuple) else (status,)
            assert response.status in expected, (path, response.status, expected)
            if response.status in (202, 204, 302):
                return response.headers, {}
            raw = response.read(256 * 1024 + 1)
            assert len(raw) <= 256 * 1024, (path, "response budget exceeded")
            if response.headers.get_content_type() == "text/event-stream":
                raw, = [line[6:] for line in raw.splitlines() if line.startswith(b"data: ")]
            return response.headers, json.loads(raw)

    callback = hub.origin + "/release-callback"
    _, registration = post("/register", {"client_name": "MCP release gate", "redirect_uris": [callback],
        "token_endpoint_auth_method": "none"}, 201)
    client, verifier, state = registration["client_id"], secret(), secret()
    on_registration(client)
    challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")
    form = {"client_id": client, "redirect_uri": callback, "response_type": "code", "resource": hub.origin,
        "state": state, "scope": "gptadmin.read gptadmin.exec", "code_challenge": challenge,
        "code_challenge_method": "S256", "password": password}
    headers, _ = post("/oauth/authorize", form, 302, form=True)
    location = urlsplit(headers["Location"])
    assert location._replace(query="").geturl() == callback
    result = parse_qs(location.query)
    assert result["state"] == [state]
    _, token = post("/oauth/token", {"grant_type": "authorization_code", "client_id": client,
        "code": result["code"][0], "code_verifier": verifier, "redirect_uri": callback, "resource": hub.origin}, form=True)
    auth["Authorization"] = "Bearer " + token["access_token"]

    def rpc(seq, method, params):
        headers, payload = post("/mcp", {"jsonrpc": "2.0", "id": seq, "method": method, "params": params}, headers=auth)
        if headers.get("Mcp-Session-Id"):
            auth["Mcp-Session-Id"] = headers["Mcp-Session-Id"]
        assert payload.get("id") == seq and "error" not in payload, (method, "RPC failure")
        return payload["result"]

    init = rpc(1, "initialize", {"protocolVersion": "2025-06-18", "capabilities": {},
        "clientInfo": {"name": "MCP release gate", "version": "1"}})
    assert init["serverInfo"]["name"] and init["protocolVersion"]
    auth["MCP-Protocol-Version"] = init["protocolVersion"]
    post("/mcp", {"jsonrpc": "2.0", "method": "notifications/initialized"}, (202, 204), headers=auth)
    tools = {tool["name"] for tool in rpc(2, "tools/list", {})["tools"]}
    assert {"ro", "exec"} <= tools

    def call(seq, tool, code):
        args = {"code": code, "timeout_ms": 5000}
        params = {"name": tool, "arguments": args}
        result = rpc(seq, "tools/call", params)
        detail = result.get("structuredContent") or {}
        if (result.get("isError") and detail.get("executed") is False
                and (detail.get("error") or {}).get("code") == "instructions_required" and detail.get("context")):
            args["context"] = detail["context"]
            result = rpc(seq + 1, "tools/call", params)
        assert not result.get("isError"), (tool, "tool call failed")
        return result["structuredContent"]["result"]

    local_marker, server_marker = secret(), secret()
    assert call(3, "ro", "return " + json.dumps(local_marker)) == local_marker, "local result did not match"
    command = json.dumps({"cmd": "printf " + server_marker, "timeout": 5})
    output = call(5, "exec", f"return await mcp.call('shell:node-100', 'shell_exec', {command});")
    assert exact_stdout(output) == server_marker, "fresh node-100 stdout was not returned"
    print("Packaged Node: OAuth authorization + PKCE, MCP initialize/list, local result and node-100 command stdout verified")


def deadline(*_):
    raise TimeoutError("packaged OAuth/MCP release gate exceeded 75 seconds")


if __name__ == "__main__":
    signal.signal(signal.SIGALRM, deadline)
    signal.alarm(75)
    try:
        with tempfile.TemporaryDirectory(prefix="gptadmin-mcp-release-") as temp, ExitStack() as stack:
            hub = Hub(stack, Path(temp), "node-100", Path(sys.argv[1]))
            password = secret()
            hub.env["ADMIN_PASSWORD"] = password
            hub.start()
            prove(hub, password)
    finally:
        signal.alarm(0)
