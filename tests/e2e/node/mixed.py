#!/usr/bin/env python3
"""Route scoped calls between two peers after the policy writer goes offline."""
import json
import sys
import tempfile
from contextlib import ExitStack
from pathlib import Path

from topology_fixture import Hub, Service, wait, command, execute, secret


def run(root, stack, node, shell):
    writer = Hub(stack, root, "policy", node)
    writer.env["GPTADMIN_AUTH_MODE"] = "writer"
    issuer = "https://mixed.example"
    writer.env.update(PUBLIC_ORIGIN=issuer, MCP_RESOURCE=issuer + "/mcp")
    writer.start()
    ingress = Hub(stack, root, "entry", node)
    ingress.env["GPTADMIN_AUTH_MODE"] = "standalone"
    owner = Hub(stack, root, "department", node)
    source = json.loads((writer.path / "shellmcp_identity.json").read_text())["server_id"]
    for peer in (ingress, owner):
        peer.owner = writer.owner
        peer.env.update(GPTADMIN_AUTH_MODE="reader", GPTADMIN_AUTH_SOURCE_ID=source,
                        PUBLIC_ORIGIN=issuer, MCP_RESOURCE=issuer + "/mcp",
                        OAUTH_CLIENT_SECRET=writer.env["OAUTH_CLIENT_SECRET"], CTL_TOKEN=writer.owner)
    Service.start(owner)
    worker = None
    ingress.env["GPTADMIN_NODE_PEERS"] = json.dumps({owner.target: owner.origin, "shell:field-worker": owner.origin})
    Service.start(ingress)
    # worker is enrolled after the replicated auth snapshot is applied.
    groups = {"company": {}, "engineering": {"parent":"company"},
              "field":{"parent":"engineering","targets":["shell:field-worker", owner.target]},
              "finance":{"parent":"company","targets":[ingress.target]}}
    clients = {}
    for group in groups:
        writer.api("/admin/api/access-profiles/" + group, {"access_mode":"full",
                   "approval_mode":"bounded_autonomous", "allowed_tools":["shell_exec"], "allowed_targets":[]},
                   method="PUT", headers={"If-Match":"*"})
        clients[group] = writer.api("/admin/api/mcp/issue-token", {"client_id":group, "role":"client",
                         "profile_id":group, "access_mode":"full","ttl_days":1})["access_token"]
    path = "/admin/api/access-profile-trees/company"
    body = {"groups":groups}
    etag = writer.api(path, body)["etag"]
    writer.api(path, body, method="PUT", headers={"If-Match":etag})
    snapshot = writer.api("/admin/api/auth-snapshot/export", {})
    for peer in (ingress, owner):
        peer.api("/admin/api/auth-snapshot/apply", snapshot)
        for token in (clients["engineering"], clients["finance"]):
            peer.api("/mcp", {"jsonrpc":"2.0","id":1,"method":"initialize","params":{
                "protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"mixed","version":"1"}}},token)
    ingress.stop()
    Service.start(ingress)
    wait("entry online", lambda: ingress.request("/healthz")[0] == 200)
    wait("department online", lambda: owner.registered(owner.name, "online"))
    worker = owner.worker(root, "field-worker", shell)
    writer.stop()
    routed = [execute(ingress, owner, owner, clients["engineering"]), execute(owner, owner, worker, clients["engineering"])]
    marker = secret()
    status, _ = owner.request("/mcp-relay/call", command(worker, marker), clients["finance"])
    assert status == 403 and not (worker.path / marker).exists(), status
    return dict(ok=routed == [owner.target, worker.target], routed=routed, sibling_status=status,
                writer_exit=writer.proc.returncode)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as directory, ExitStack() as stack:
        print(json.dumps(run(Path(directory), stack, *map(Path, sys.argv[1:]))))
