#!/usr/bin/env python3
"""Call a GrepMesh MCP endpoint directly, without the GPTAdmin relay."""

import argparse
import json
import os
import sys
import urllib.error
import urllib.request
from typing import Any


class GrepMeshMCPError(RuntimeError):
    pass


def _decode_response(response: Any) -> tuple[dict[str, Any] | None, str | None]:
    content_type = response.headers.get("Content-Type", "")
    body = response.read().decode("utf-8")
    if "text/event-stream" not in content_type:
        if not body.strip():
            return None, response.headers.get("Mcp-Session-Id")
        return json.loads(body), response.headers.get("Mcp-Session-Id")

    message = None
    for line in body.splitlines():
        if line.startswith("data:"):
            candidate = line[5:].strip()
            if candidate:
                message = json.loads(candidate)
    if message is None:
        raise GrepMeshMCPError("GrepMesh returned an SSE response without a data message")
    return message, response.headers.get("Mcp-Session-Id")


def _post(
    url: str,
    token: str,
    request: dict[str, Any],
    session_id: str | None,
    timeout: float,
) -> tuple[dict[str, Any] | None, str | None]:
    headers = {
        "Accept": "application/json, text/event-stream",
        "Content-Type": "application/json",
    }
    if token:
        headers["Authorization"] = f"Bearer {token}"
    if session_id:
        headers["Mcp-Session-Id"] = session_id
    body = json.dumps(request, separators=(",", ":")).encode("utf-8")
    try:
        with urllib.request.urlopen(urllib.request.Request(url, body, headers, method="POST"), timeout=timeout) as response:
            return _decode_response(response)
    except urllib.error.HTTPError as error:
        detail = error.read(512).decode("utf-8", errors="replace").strip()
        raise GrepMeshMCPError(f"GrepMesh HTTP {error.code}: {detail or 'empty response'}") from error
    except urllib.error.URLError as error:
        raise GrepMeshMCPError(f"GrepMesh transport failed: {error.reason}") from error


def _result(message: dict[str, Any] | None, phase: str) -> dict[str, Any] | None:
    if message is None:
        return None
    if "error" in message:
        raise GrepMeshMCPError(f"GrepMesh {phase} failed: {message['error']}")
    return message.get("result")


def call_tool(url: str, token: str, tool: str, arguments: dict[str, Any], timeout: float = 30) -> dict[str, Any]:
    initialize = {
        "jsonrpc": "2.0",
        "id": 1,
        "method": "initialize",
        "params": {
            "protocolVersion": "2026-07-28",
            "capabilities": {},
            "clientInfo": {"name": "gptadmin-grepmesh-direct", "version": "1"},
        },
    }
    message, session_id = _post(url, token, initialize, None, timeout)
    _result(message, "initialize")
    if session_id:
        notification = {"jsonrpc": "2.0", "method": "notifications/initialized"}
        message, _ = _post(url, token, notification, session_id, timeout)
        _result(message, "initialized notification")

    request = {
        "jsonrpc": "2.0",
        "id": 2,
        "method": "tools/call",
        "params": {"name": tool, "arguments": arguments},
    }
    message, _ = _post(url, token, request, session_id, timeout)
    result = _result(message, "tools/call")
    if not isinstance(result, dict):
        raise GrepMeshMCPError("GrepMesh tools/call returned no result object")
    return result


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("tool", choices=("search", "search_text", "search_status", "find_paths", "read_text"))
    parser.add_argument("arguments", help="JSON object passed as MCP tool arguments")
    parser.add_argument("--url", default=os.environ.get("GREPMESH_MCP_URL"))
    parser.add_argument("--token", default=os.environ.get("GREPMESH_MCP_TOKEN", ""))
    parser.add_argument("--timeout", type=float, default=30)
    args = parser.parse_args()
    if not args.url:
        parser.error("--url or GREPMESH_MCP_URL is required")
    try:
        arguments = json.loads(args.arguments)
        if not isinstance(arguments, dict):
            raise ValueError("arguments must be a JSON object")
        result = call_tool(args.url, args.token, args.tool, arguments, args.timeout)
    except (ValueError, json.JSONDecodeError, GrepMeshMCPError) as error:
        print(str(error), file=sys.stderr)
        return 1
    print(json.dumps(result, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
