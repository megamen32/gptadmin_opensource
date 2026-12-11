#!/usr/bin/env python3
"""Real Node/MCP acceptance for durable public app short-slug binding.

Starts candidate Nodes as front and backend MCP servers, plus two real
ShellMCP workers. Both workers register the same app ref against separate
Node backends identified through their local executor registrations.
"""
import argparse
import asyncio
from contextlib import ExitStack
import fcntl
import httpx
import json
import os
from pathlib import Path
import secrets
import tempfile
import time

from mcp import ClientSession, McpError
from mcp.client.streamable_http import streamable_http_client
from topology_fixture import Hub, Service, secret, wait

SLUG = "agent-herder"
REF = "agent-herder"
TARGET = "mcp:shell:node-100:agent-herder"


def qa_credential(hub):
    """Issue an ordinary MCP credential through native QA admin APIs."""
    profile_id = "qa-public-app-binding"
    profile = {
        "access_mode": "full",
        "approval_mode": "unrestricted",
        "allowed_targets": ["*"],
        "allowed_tools": ["*"],
    }
    saved = hub.api(
        "/admin/api/access-profiles/" + profile_id,
        profile,
        method="PUT",
        headers={"If-Match": "*"},
    )
    issued = hub.api(
        "/admin/api/mcp/issue-token",
        {
            "client_id": "qa-public-app-binding-" + secrets.token_hex(4),
            "access_mode": "full",
        },
    )
    binding = hub.api(
        "/admin/api/client-bindings/" + issued["token_id"],
        {"profile_id": saved["id"], "profile_version": saved["version"], "binding_revision": 0, "confirm": True},
        method="PUT",
    )
    assert binding.get("profile_id") == saved["id"], binding
    return issued["access_token"]


async def public_call(url, token, code):
    async with httpx.AsyncClient(headers={"Authorization": "Bearer " + token}, timeout=30.0) as client, streamable_http_client(
        url, http_client=client
    ) as (read, write, _):
        async with ClientSession(read, write) as session:
            await session.initialize()
            tools = await session.list_tools()
            assert any(row.name == "exec" for row in tools.tools), [
                row.name for row in tools.tools
            ]
            args = {"code": code, "timeout_ms": 10000}
            result = await session.call_tool("exec", args)
            detail = result.structuredContent or {}
            # Native MCP can require a one-use instruction receipt before running
            # code. Only retry an explicitly unexecuted call with its exact context.
            for _ in range(3):
                if detail.get("executed") is not False or not detail.get("context"):
                    break
                args["context"] = detail["context"]
                result = await session.call_tool("exec", args)
                detail = result.structuredContent or {}
            assert detail.get("executed") is not False, detail
            return result


def ok_result(result):
    assert not result.isError, result
    content = json.dumps(result.structuredContent or {}, sort_keys=True)
    content += json.dumps([getattr(item, "text", "") for item in result.content])
    return content


def extract(value):
    """Unwrap admin relay envelopes without logging credential-bearing values."""
    if isinstance(value, dict):
        if "response" in value:
            return extract(value["response"])
        if "result" in value:
            return extract(value["result"])
        if "structuredContent" in value:
            return extract(value["structuredContent"])
        if "content" in value:
            for item in value["content"]:
                if isinstance(item, dict) and item.get("text"):
                    try:
                        return extract(json.loads(item["text"]))
                    except ValueError:
                        pass
    return value


def admin_call(hub, target, tool, arguments):
    raw = hub.api(
        "/mcp-relay/call",
        {"target": target, "tool": tool, "arguments": arguments, "detail": "full"},
    )
    if isinstance(raw, dict) and raw.get("status") == "running":
        job_id = raw.get("job_id") or raw.get("task_id")
        assert job_id, raw

        def completed():
            nonlocal raw
            raw = hub.api("/mcp-relay/job/" + job_id)
            return raw.get("status") != "running"

        wait("native MCP task " + tool, completed)
    return extract(raw)


def install_binding(hub):
    target = "hub"
    before = admin_call(hub, target, "settings_get", {})
    assert isinstance(before, dict) and isinstance(before.get("revision"), int), before
    ack = admin_call(
        hub,
        target,
        "settings_set",
        {
            "settings": {"public_app_bindings": {SLUG: TARGET}},
            "expected_revision": before["revision"],
        },
    )
    assert isinstance(ack, dict), ack
    assert ack.get("ok") is True and ack.get("isError") is not True and ack.get("executed") is not False, ack
    assert ack.get("status") not in {"failed", "error"}, ack
    after = admin_call(hub, target, "settings_get", {})
    saved = after.get("settings", after)
    assert saved.get("public_app_bindings", {}).get(SLUG) == TARGET, after
    assert after["revision"] > before["revision"], after
    return after["revision"]


def write_child_config(worker, backend, enabled=True):
    # This is the documented native supervisor startup file, not a Hub registry injection.
    path = worker.path / "child-mcp.json"
    config = [{"ref": REF, "name": REF, "transport": "streamable-http",
               "url": backend.origin + "/mcp",
               "headers": {"Authorization": "Bearer " + backend.owner},
               "enabled": enabled}]
    path.write_text(json.dumps(config) + "\n")
    path.chmod(0o600)
    worker.env["SHELLMCP_MCP_CONFIG"] = str(path)


def child_rows(hub):
    inventory = hub.api("/mcp-relay/agents")
    rows = inventory.get("agents", []) if isinstance(inventory, dict) else []
    return [
        row
        for row in rows
        if isinstance(row, dict)
        and (row.get("meta") or {}).get("child_ref") == REF
    ]


def polling_worker(hub, root, name, binary, backend):
    """Use a real polling executor with short native heartbeat for child discovery."""
    worker = Service(hub.stack, root, name, binary)
    worker.env.update(
        HUB_URL=hub.origin,
        SHELLMCP_TOKEN=secret(),
        SHELLMCP_MODE="long_poll",
        SHELLMCP_QUEUE="1",
        SHELLMCP_HEARTBEAT="1",
        HB_INTERVAL_S="1",
    )
    write_child_config(worker, backend)
    worker.start()
    wait(name + " awaiting approval", lambda: hub.registered(name, "awaiting_approval"))
    hub.api(
        "/mcp-relay/call",
        {
            "target": "hub",
            "tool": "approve_pending_server",
            "arguments": {"server_id": worker.target},
        },
    )
    wait(name + " online", lambda: hub.registered(name, "online"))
    return worker


def wait_for_children(hub, expected_owners, timeout=15):
    deadline = time.monotonic() + timeout
    last_rows = []
    while time.monotonic() < deadline:
        last_rows = child_rows(hub)
        owners = {
            (row.get("meta") or {}).get("parent_server_id") for row in last_rows
        }
        if len(owners) >= expected_owners:
            return last_rows
        time.sleep(0.2)
    raise AssertionError(
        "child MCP catalog did not refresh; observed "
        + json.dumps(
            [
                {
                    "ref": (row.get("meta") or {}).get("child_ref"),
                    "parent_server_id": (row.get("meta") or {}).get("parent_server_id"),
                    "status": row.get("status"),
                }
                for row in last_rows
            ],
            sort_keys=True,
        )
    )


def probe_route(token, hub, backend, route_slug):
    # Backend Nodes have different real embedded shell identities. A native
    # read-only discover proves which Node received the routed MCP request.
    code = "return await mcp.discover(" + json.dumps(backend.target) + ");"
    result = asyncio.run(public_call(hub.origin + "/server/" + route_slug + "/mcp", token, code))
    ok_result(result)
    detail = result.structuredContent or {}
    rows = (detail.get("result") or {}).get("servers") or []
    matches = [row for row in rows if row.get("name") == backend.name and row.get("status") == "online" and row.get("server_id")]
    if len(matches) != 1:
        raise AssertionError("routed discovery did not identify expected backend " + backend.name)
    direct = asyncio.run(public_call(backend.origin + "/mcp", backend.owner, code))
    ok_result(direct)
    direct_rows = ((direct.structuredContent or {}).get("result") or {}).get("servers") or []
    direct_matches = [row for row in direct_rows if row.get("name") == backend.name and row.get("status") == "online" and row.get("server_id")]
    assert len(direct_matches) == 1 and matches[0]["server_id"] == direct_matches[0]["server_id"], "routed backend identity differs from direct native discover"
    return {"served_by": backend.name, "route": route_slug, "server_id": direct_matches[0]["server_id"]}


def must_fail(token, hub, allow_terminated=False):
    code = 'return "should-not-route-to-duplicate";'
    try:
        result = asyncio.run(public_call(hub.origin + "/server/" + SLUG + "/mcp", token, code))
    except Exception as exc:
        def expected(error):
            if isinstance(error, BaseExceptionGroup):
                return bool(error.exceptions) and all(expected(child) for child in error.exceptions)
            if isinstance(error, httpx.HTTPStatusError):
                return error.response.status_code in (404, 503)
            if isinstance(error, McpError):
                if allow_terminated and error.error.code == 32600 and error.error.message == "Session terminated" and error.error.data is None:
                    return True
                data = error.error.data or {}
                if (error.error.code == -32000 and error.error.message == "upstream MCP call failed"
                        and isinstance(data, dict) and data.get("server_id") == "shell:node-100"
                        and data.get("status") == "failed" and "offline" in str(data.get("error", "")).lower()):
                    return True
                detail = str(error).lower()
                return not any(word in detail for word in ("unauthor", "forbidden", "scope")) and any(word in detail for word in ("target", "bound", "disabled", "unavailable", "offline", "not found"))
            return False
        if not expected(exc):
            def describe(error):
                if isinstance(error, BaseExceptionGroup):
                    return [describe(child) for child in error.exceptions]
                if isinstance(error, McpError):
                    item = error.error
                    return {"type": "McpError", "code": item.code, "message": item.message, "data": item.data}
                return {"type": type(error).__name__}
            raise AssertionError("unexpected offline error: " + json.dumps(describe(exc), default=str)[:1000]) from exc
        return
    assert result.isError, "bound short URL succeeded with missing or disabled target"


def run(front_binary, shell_binary, backend_binary, work_root=None):
    lock_fd = None
    if work_root:
        work_root = Path(work_root)
        work_root.mkdir(parents=True, exist_ok=True, mode=0o700)
        lock_fd = os.open(work_root / ".cleanup.lock", os.O_CREAT | os.O_RDWR, 0o600)
        fcntl.flock(lock_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        temporary = tempfile.TemporaryDirectory(prefix="binding-", dir=work_root)
    else:
        temporary = tempfile.TemporaryDirectory(prefix="binding-")
    os.environ["GOMAXPROCS"] = "2"
    try:
        with temporary as directory, ExitStack() as stack:
            root = Path(directory)
            backend_a = Hub(stack, root, "backend-a", backend_binary)
            backend_b = Hub(stack, root, "backend-b", backend_binary)
            for node in (backend_a, backend_b):
                node.env.update(GPTADMIN_AUTH_MODE="legacy", GPTADMIN_MESH_MODE="raft")
            backend_a.start()
            backend_b.start()
            front = Hub(stack, root, "binding-front", front_binary)
            front.env.update(GPTADMIN_AUTH_MODE="legacy", GPTADMIN_MESH_MODE="raft")
            front.start()
            ack = admin_call(front, "hub", "settings_set", {"settings": {"mcp_offline_after_seconds": 15}})
            assert ack.get("ok") is True
            a = polling_worker(front, root, "node-100", shell_binary, backend_a)
            wait_for_children(front, 1)
            token = qa_credential(front)
            def advertised_a():
                rows = [row for row in child_rows(front) if (row.get("meta") or {}).get("parent_server_id") == a.target]
                assert len(rows) == 1
                return (rows[0].get("meta") or {}).get("public_mcp_slug")
            stable_slug = "shell-node-100-agent-herder"
            assert advertised_a() == stable_slug
            unique_a = probe_route(token, front, backend_a, stable_slug)
            b = polling_worker(front, root, "node-44", shell_binary, backend_b)
            rows = wait_for_children(front, 2)
            assert advertised_a() == stable_slug
            assert probe_route(token, front, backend_a, stable_slug)["server_id"] == unique_a["server_id"]
            a.stop()
            wait("unbound node-100 absent", lambda: not front.registered("node-100", "online"))
            assert advertised_a() == stable_slug
            a.start()
            wait("unbound node-100 restored", lambda: front.registered("node-100", "online"))
            wait_for_children(front, 2)
            assert advertised_a() == stable_slug
            assert probe_route(token, front, backend_a, stable_slug)["server_id"] == unique_a["server_id"]
            rows = child_rows(front)
            b_row = next(
                row for row in rows
                if (row.get("meta") or {}).get("parent_server_id") == b.target
            )
            b_slug = (b_row.get("meta") or {}).get("public_mcp_slug")
            assert b_slug and b_slug != SLUG, b_row
            revision = install_binding(front)
            # Real backend-specific discovery proves which Node serves each route.
            initial_a = probe_route(token, front, backend_a, SLUG)
            initial_b = probe_route(token, front, backend_b, b_slug)
            assert initial_a["served_by"] == "backend-a"
            assert initial_b["served_by"] == "backend-b"
            assert initial_a["server_id"] != initial_b["server_id"]

            # B remains healthy and demonstrably serves its qualified URL while A
            # is absent; the short published URL must fail, never silently select B.
            a.stop()
            wait("node-100 absent", lambda: not front.registered("node-100", "online"))
            assert front.registered("node-44", "online")
            healthy_b = probe_route(token, front, backend_b, b_slug)
            assert healthy_b["served_by"] == "backend-b"
            must_fail(token, front)
            saved = admin_call(front, "hub", "settings_get", {})
            assert saved.get("settings", saved).get("public_app_bindings", {}).get(SLUG) == TARGET
            assert probe_route(token, front, backend_b, b_slug)["server_id"] == initial_b["server_id"]

            a.start()
            wait("node-100 restored", lambda: front.registered("node-100", "online"))
            restored_a = probe_route(token, front, backend_a, SLUG)
            assert restored_a["served_by"] == "backend-a"

            # Disable the pinned app on A while B remains healthy; still fail closed.
            a.stop()
            write_child_config(a, backend_a, enabled=False)
            a.start()
            wait("node-100 disabled config online", lambda: front.registered("node-100", "online"))
            wait("disabled child withdrawn", lambda: all(
                (row.get("meta") or {}).get("parent_server_id") != a.target
                for row in child_rows(front)))
            healthy_b_disabled = probe_route(token, front, backend_b, b_slug)
            assert healthy_b_disabled["served_by"] == "backend-b"
            must_fail(token, front, allow_terminated=True)
            saved = admin_call(front, "hub", "settings_get", {})
            assert saved.get("settings", saved).get("public_app_bindings", {}).get(SLUG) == TARGET
            assert probe_route(token, front, backend_b, b_slug)["server_id"] == initial_b["server_id"]
            assert front.registered("node-44", "online")
            a.stop()
            write_child_config(a, backend_a, enabled=True)
            a.start()
            wait("node-100 enabled config online", lambda: front.registered("node-100", "online"))
            wait_for_children(front, 2)

            # The authoritative registry setting survives a real Hub process restart.
            front.stop()
            front.start()
            wait("node-100 after Hub restart", lambda: front.registered("node-100", "online"))
            wait_for_children(front, 2)
            post_restart = probe_route(token, front, backend_a, SLUG)

            # Explicit native CAS restoration on a second isolated frontend records
            # persistence evidence without claiming automatic owner failover.
            mirror_root = root / "mirror"
            mirror_root.mkdir(mode=0o700)
            mirror = Hub(stack, mirror_root, "binding-mirror", front_binary)
            mirror.env.update(GPTADMIN_AUTH_MODE="legacy", GPTADMIN_MESH_MODE="raft")
            mirror.start()
            mirror_a = polling_worker(mirror, mirror_root, "node-100", shell_binary, backend_a)
            wait_for_children(mirror, 1)
            mirror_revision = install_binding(mirror)
            mirror_token = qa_credential(mirror)
            mirrored = probe_route(mirror_token, mirror, backend_a, SLUG)
            print(json.dumps({
                "acceptance": "PASS",
                "url": "/server/agent-herder/mcp",
                "bound_id": TARGET,
                "unbound_qualified_stable": stable_slug,
                "unbound_unique_and_duplicate_backend": unique_a,
                "settings_revision": revision,
                "mirror_revision": mirror_revision,
                "initial_a": initial_a,
                "initial_b_qualified": initial_b,
                "b_healthy_while_a_absent": healthy_b,
                "restored_a": restored_a,
                "disabled_a_fails_closed": True,
                "after_hub_restart": post_restart,
                "second_frontend_mirror": mirrored,
                "failover_claim": "none; settings were explicitly restored through native CAS",
            }, sort_keys=True))
    finally:
        if lock_fd is not None:
            fcntl.flock(lock_fd, fcntl.LOCK_UN)
            os.close(lock_fd)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("front_binary", type=Path)
    parser.add_argument("shell_binary", type=Path)
    parser.add_argument("backend_binary", type=Path)
    parser.add_argument("--work-root", type=Path)
    args = parser.parse_args()
    run(args.front_binary, args.shell_binary, args.backend_binary, args.work_root)
