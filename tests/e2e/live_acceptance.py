#!/usr/bin/env python3
"""Run a secret-safe authenticated smoke against a deployed Hub.

This runner validates the public endpoint/discovery contract and one harmless
authenticated MCP call. It deliberately does not claim client, Tunnel,
profile, file-sharing or webhook certification; those require the deployment
and the corresponding configured target. Use it as the first gate in an
authorized deployment session.
"""

from __future__ import annotations

import argparse
import json
import os
import sys
import urllib.error
import urllib.request
from typing import Any


class LiveAcceptanceError(RuntimeError):
    """Raised when a live acceptance stage fails without exposing response data."""


def _request(base_url: str, path: str, bearer: str | None = None, payload: dict[str, Any] | None = None) -> tuple[int, bytes]:
    """Perform one bounded request and return only status/body bytes.

    The caller decides how to parse the response. HTTP error bodies are never
    included in an exception because deployed responses can contain secrets.
    """

    url = base_url.rstrip("/") + path
    data = json.dumps(payload).encode("utf-8") if payload is not None else None
    headers = {"Accept": "application/json"}
    if payload is not None:
        headers["Content-Type"] = "application/json"
    if bearer:
        headers["Authorization"] = f"Bearer {bearer}"
    request = urllib.request.Request(url, data=data, headers=headers, method="POST" if payload is not None else "GET")
    try:
        with urllib.request.urlopen(request, timeout=10) as response:
            return response.status, response.read()
    except urllib.error.HTTPError as exc:
        raise LiveAcceptanceError(f"{path}: HTTP {exc.code}") from None
    except (OSError, urllib.error.URLError) as exc:
        raise LiveAcceptanceError(f"{path}: transport failure ({type(exc).__name__})") from None


def _json_response(base_url: str, path: str, bearer: str | None = None, payload: dict[str, Any] | None = None) -> dict[str, Any]:
    """Return a successful JSON object from one live endpoint."""

    status, body = _request(base_url, path, bearer, payload)
    if status != 200:
        raise LiveAcceptanceError(f"{path}: HTTP {status}")
    try:
        decoded = json.loads(body.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise LiveAcceptanceError(f"{path}: invalid JSON response ({type(exc).__name__})") from None
    if not isinstance(decoded, dict):
        raise LiveAcceptanceError(f"{path}: JSON object required")
    return decoded


def _status_stage(base_url: str, path: str) -> None:
    """Require a successful status response without retaining its body."""

    status, _ = _request(base_url, path)
    if status != 200:
        raise LiveAcceptanceError(f"{path}: HTTP {status}")


def _call_tool(base_url: str, bearer: str, name: str, arguments: dict[str, Any]) -> dict[str, Any]:
    """Decode an MCP result, keeping provider errors out of diagnostics."""

    envelope = _json_response(base_url, "/mcp", bearer, {
        "jsonrpc": "2.0", "id": 2, "method": "tools/call",
        "params": {"name": name, "arguments": arguments},
    })
    result = envelope.get("result")
    if envelope.get("error") is not None or not isinstance(result, dict) or result.get("isError"):
        raise LiveAcceptanceError("/mcp tools/call: tool call failed")
    payload = result.get("structuredContent")
    if not isinstance(payload, dict):
        raise LiveAcceptanceError("/mcp tools/call: structured result is missing")
    if payload.get("error") is not None or payload.get("status") == "failed" or payload.get("executed") is False:
        raise LiveAcceptanceError("/mcp tools/call: operation failed")
    return payload


def run_acceptance(base_url: str, bearer: str, required_tools: set[str] | None = None) -> dict[str, Any]:
    """Run the bounded live Hub smoke and return a redacted result summary.

    Args:
        base_url: Hub origin, without a required trailing slash.
        bearer: Existing short-lived scoped connection token. It is never
            included in the return value or error text.
        required_tools: Required hub tools, listed directly or available by exact schema.
    """

    if not base_url.strip() or not bearer.strip():
        raise LiveAcceptanceError("base URL and bearer connection are required")
    stages: list[str] = []
    _status_stage(base_url, "/healthz")
    stages.append("health")
    _status_stage(base_url, "/version")
    stages.append("version")

    connection = _json_response(base_url, "/connect.json")
    if not connection.get("mcp_endpoint") or not connection.get("oauth_authorization_server"):
        raise LiveAcceptanceError("/connect.json: MCP/OAuth discovery is incomplete")
    stages.append("connection")

    oauth = _json_response(base_url, "/.well-known/oauth-authorization-server")
    for key, suffix in (("authorization_endpoint", "/oauth/authorize"), ("token_endpoint", "/oauth/token")):
        if not str(oauth.get(key, "")).endswith(suffix):
            raise LiveAcceptanceError(f"/.well-known/oauth-authorization-server: {key} is not canonical")
    stages.append("oauth")

    _status_stage(base_url, "/actions/openapi.yaml")
    stages.append("openapi")

    listed = _json_response(base_url, "/mcp", bearer, {"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": {}})
    tools = listed.get("result", {}).get("tools", [])
    if not isinstance(tools, list):
        raise LiveAcceptanceError("/mcp tools/list: tools array is missing")
    tool_names = {tool.get("name") for tool in tools if isinstance(tool, dict)}
    if not {"discover", "schema", "search", "exec", "ro", "job", "expand"} <= tool_names:
        raise LiveAcceptanceError("/mcp tools/list: core catalog is incomplete")

    discovery = _call_tool(base_url, bearer, "discover", {})
    profile = discovery
    if discovery.get("instructions_status") == "unchanged":
        # Receipts survive reconnects and restarts. A new smoke must read the
        # document itself, not mistake an earlier delivery for missing guidance.
        version, context = discovery.get("instruction_version"), discovery.get("context")
        if not all(isinstance(value, str) and value.strip() for value in (version, context)):
            raise LiveAcceptanceError("/mcp discover: instruction receipt/version is missing")
        profile = _call_tool(base_url, bearer, "schema", {"target": "hub", "detail": "full"})
        if profile.get("instruction_version") != version:
            raise LiveAcceptanceError("/mcp schema: instruction version changed during profile reread")
    instructions, context, version = (profile.get(key) for key in ("instructions", "context", "instruction_version"))
    if (profile.get("instructions_status") != "delivered"
            or not all(isinstance(value, str) and value.strip() for value in (instructions, context, version))):
        raise LiveAcceptanceError("/mcp: profile instructions and delivery receipt are missing")
    if not any(isinstance(server, dict) and server.get("server_id") == "hub" for server in discovery.get("servers", [])):
        raise LiveAcceptanceError("/mcp discover: hub target is missing")
    for name in sorted({"access_clients"} | ((required_tools or set()) - tool_names)):
        selected = _call_tool(base_url, bearer, "schema", {
            "target": "hub", "tool": name, "detail": "full",
        })
        definitions = selected.get("response", {}).get("tools", [])
        if (len(definitions) != 1 or definitions[0].get("name") != name
                or not isinstance(definitions[0].get('inputSchema'), dict)):
            raise LiveAcceptanceError("/mcp schema: exact authorized tool schema is missing")

    called = _call_tool(base_url, bearer, "exec", {
        "code": 'return await mcp.call("hub", "access_clients", {action:"whoami"});',
    })
    if "instructions" in called or "context" in called:
        raise LiveAcceptanceError("/mcp exec repeated profile instructions or receipt after discovery")
    identity = called.get("result", called)
    if not isinstance(identity, dict) or identity.get("access_mode") not in {"full", "readonly"} or "client_id" not in identity:
        raise LiveAcceptanceError("/mcp exec: self identity result is missing")
    stages.append("mcp")
    return {"status": "passed", "stages": stages, "tool_count": len(tools)}


def main(argv: list[str] | None = None) -> int:
    """Parse deployment-session inputs and print only redacted JSON."""

    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-url", default=os.environ.get("GPTADMIN_LIVE_BASE_URL", ""))
    parser.add_argument("--bearer", default=os.environ.get("GPTADMIN_LIVE_BEARER", ""), help=argparse.SUPPRESS)
    parser.add_argument("--required-tool", action="append", default=[])
    args = parser.parse_args(argv)
    try:
        result = run_acceptance(args.base_url, args.bearer, set(args.required_tool))
    except LiveAcceptanceError as exc:
        print(json.dumps({"status": "failed", "error": str(exc)}, ensure_ascii=False))
        return 1
    print(json.dumps(result, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    sys.exit(main())
