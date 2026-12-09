#!/usr/bin/env python3
"""MCP Apps 2026-01-26 contract through two isolated, real Node processes.

Run: python3 tests/e2e/mcp_modern_apps_real.py /path/to/gptadmin-node
This is a wire-contract test, not a browser or host bridge acceptance test.
"""
import json
import os
from pathlib import Path
import subprocess
import sys
from contextlib import ExitStack
from tempfile import TemporaryDirectory
from urllib.error import HTTPError
from urllib.parse import urlsplit
from urllib.request import ProxyHandler, Request, build_opener

sys.path.insert(0, str(Path(__file__).resolve().parent / "node"))
from topology_fixture import Hub, wait
from unified_mcp_cli_real import Consumer, native_call, payload, wait_for_writer

VERSION = "2026-07-28"
EXT = "io.modelcontextprotocol/ui"
MIME = "text/html;profile=mcp-app"
CLI = Path(__file__).resolve().parents[2] / "cli.py"


class Client:
    def __init__(self, origin, path, token):
        self.url = origin + path
        self.token = token
        self.opener = build_opener(ProxyHandler({}))
        self.serial = 0

    def call(self, method, params=None, expected=200):
        self.serial += 1
        params = dict(params or {})
        params["_meta"] = {
            "io.modelcontextprotocol/protocolVersion": VERSION,
            "io.modelcontextprotocol/clientInfo": {"name": "apps-contract", "version": "1", "private": "do-not-relay-fixture"},
            "io.modelcontextprotocol/clientCapabilities": {"extensions": {EXT: {"mimeTypes": [MIME], "private": "do-not-relay-fixture"},
                                                                          "private": {"value": "do-not-relay-fixture"}}},
            "private": "do-not-relay-fixture",
        }
        body = {"jsonrpc": "2.0", "id": self.serial, "method": method, "params": params}
        headers = {"Authorization": "Bearer " + self.token, "Content-Type": "application/json",
                   "Accept": "application/json, text/event-stream", "MCP-Protocol-Version": VERSION,
                   "Mcp-Method": method}
        routing_name = params.get("uri") if method == "resources/read" else params.get("name") if method == "tools/call" else None
        if routing_name:
            headers["Mcp-Name"] = routing_name
        try:
            response = self.opener.open(Request(self.url, data=json.dumps(body).encode(), headers=headers), timeout=30)
        except HTTPError as error:
            response = error
        with response:
            status, data = response.status, json.loads(response.read())
        assert status == expected, f"{method}: HTTP {status}, expected {expected}"
        if expected != 200:
            return data
        assert not data.get("error"), f"{method}: JSON-RPC error {data.get('error')}"
        return data["result"]


def app(client):
    discovery = client.call("server/discover")
    assert VERSION in discovery["supportedVersions"]
    assert EXT in discovery["capabilities"]["extensions"], "Apps capability missing"
    tools = client.call("tools/list")["tools"]
    candidates = [t for t in tools if t.get("_meta", {}).get("ui", {}).get("resourceUri", "").startswith("ui://")]
    assert candidates, "no app tool with a ui:// resourceUri; tool names: " + repr([t.get("name") for t in tools])
    tool = candidates[0]
    ui = tool["_meta"]["ui"]
    assert ui.get("visibility", ["model", "app"]) == ["model", "app"], "unexpected App tool visibility"
    uri = ui["resourceUri"]
    contents = client.call("resources/read", {"uri": uri})["contents"]
    assert any(c.get("uri") == uri and c.get("mimeType") == MIME and
               (c.get("text") or c.get("blob")) for c in contents), "app resource URI/MIME/content mismatch"
    return tool["name"], ui, contents


def run(binary):
    with TemporaryDirectory(prefix="mcp-modern-apps-") as temporary, ExitStack() as stack:
        root = Path(temporary)
        parent = Hub(stack, root, "apps-parent", binary)
        child = Hub(stack, root, "apps-child", binary)
        for node in (parent, child):
            config = node.path / "ordered.json"
            config.write_text(json.dumps({"node_id": node.name}))
            node.env.update(GPTADMIN_AUTH_MODE="writer", GPTADMIN_NODE_PEERS="{}",
                            GPTADMIN_MESH_MODE="ordered", GPTADMIN_ORDERED_CONFIG_FILE=str(config),
                            SHELL_HOST="127.0.0.1", SHELL_PORT="0", HB_INTERVAL_S="1", POLL_INTERVAL_S="1",
                            GOMAXPROCS="2", ROOTD_AUTO_UPDATE="0")
            node.start()
            wait_for_writer(node)

        profile = "apps-test-owner"
        parent.api("/admin/api/access-profiles/" + profile,
                   {"name": "Apps test owner", "access_mode": "full", "approval_mode": "unrestricted",
                    "allowed_targets": ["*"], "allowed_tools": ["*"]}, method="PUT", headers={"If-Match": "*"})
        owner = parent.api("/admin/api/mcp/issue-token", {"client_id": "apps-owner", "profile_id": profile,
                           "access_mode": "full", "role": "client"})["access_token"]
        foreign = parent.api("/admin/api/mcp/issue-token", {"client_id": "apps-foreign", "access_mode": "full",
                             "role": "client"})["access_token"]
        upstream = child.api("/admin/api/mcp/issue-token", {"client_id": "apps-upstream", "access_mode": "readonly",
                             "role": "client"})["access_token"]

        # A real independently running Node serves the App; its bytes and tool
        # metadata are compared with the same App through the managed child.
        direct = Client(child.origin, "/server/hub/mcp", upstream)
        direct_name, direct_ui, direct_contents = app(direct)
        print("PASS direct candidate Node: capability, resource URI and MIME", flush=True)

        settings = root / "settings"
        settings.mkdir(mode=0o700)
        (settings / "gptadmin.env").write_text("".join(k + "=" + v + "\n" for k, v in {
            "GPTADMIN_AUTH_MODE": "writer", "GPTADMIN_HUB_HOST": "127.0.0.1",
            "GPTADMIN_HUB_PORT": str(urlsplit(parent.origin).port), "SHELL_NAME": parent.name,
            "CTL_TOKEN": parent.owner, "SHELL_IDENTITY_DIR": parent.env["SHELL_IDENTITY_DIR"]}.items()))
        (settings / "gptadmin.env").chmod(0o600)
        header = root / "headers"
        header.write_text("Authorization: Bearer " + upstream + "\n")
        header.chmod(0o600)
        env = {"PATH": os.environ["PATH"], "HOME": str(root), "PYTHONDONTWRITEBYTECODE": "1",
               "GPTADMIN_CONFIG_DIR": str(settings), "GPTADMIN_HOME": str(root / "install"),
               "GPTADMIN_INSTALL_MODE": "user", "NO_PROXY": "*"}
        result = subprocess.run([sys.executable, str(CLI), "--user", "mcp", "add", "--url",
                                 child.origin + "/server/hub/mcp", "--header-file", str(header),
                                 "--owner-profile", profile, "--install", "apps-upstream"],
                                env=env, cwd=root, capture_output=True, timeout=60)
        assert result.returncode == 0, "isolated CLI registration failed (output withheld to protect credentials)"
        inventory = native_call(parent, "mcp_manage", {"action": "list"})
        assert any(row["ref"] == "apps-upstream" and row.get("owner_profile_id") == profile
                   for row in inventory["agents"])

        discovery = Client(parent.origin, "/server/hub/mcp", owner)
        descriptor = None
        context = ""
        def find_child():
            nonlocal descriptor, context
            data = payload(discovery.call("tools/call", {"name": "discover", "arguments": {"detail": "full"}}))
            context = data.get("context", "")
            descriptor = next((x for x in data["servers"] if x.get("meta", {}).get("child_ref") == "apps-upstream"), None)
            return descriptor is not None
        wait("managed child discovery", find_child)
        slug = descriptor["meta"]["public_mcp_slug"]
        path = "/connection/" + slug + "/mcp"
        legacy = Consumer(parent.origin, path, owner, context)
        legacy.initialize()
        legacy_tools = legacy.send("tools/list")["tools"]
        legacy_tool = next(t for t in legacy_tools if t["name"] == direct_name)
        assert legacy_tool.get("_meta", {}).get("ui") == direct_ui, "legacy child changed Apps metadata/visibility"
        legacy_contents = legacy.send("resources/read", {"uri": direct_ui["resourceUri"]})["contents"]
        assert legacy_contents == direct_contents, "legacy child changed App resource"
        legacy.close()
        other = Consumer(parent.origin, path, foreign)
        other.send("initialize", {"protocolVersion": "2025-03-26"}, expected=403)
        other.send("resources/read", {"uri": direct_ui["resourceUri"]}, expected=403)
        print("PASS legacy managed child: metadata/visibility, resource bytes and foreign denial", flush=True)

        proxied = Client(parent.origin, path, owner)
        name, ui, contents = app(proxied)
        assert name == direct_name and ui == direct_ui, "child App metadata/visibility changed in transit"
        assert contents == direct_contents, "child App resource changed in transit"
        print("PASS managed real child: matching metadata, visibility and resource bytes", flush=True)
        Client(parent.origin, path, foreign).call("server/discover", expected=403)
        Client(parent.origin, path, foreign).call("resources/read", {"uri": ui["resourceUri"]}, expected=403)
        print("PASS different principal denied discovery and app resource", flush=True)
        previous_instance = descriptor["meta"].get("connection_instance")
        native_call(parent, "mcp_manage", {"action": "upsert", "config": {
            "ref": "apps-upstream", "url": child.origin + "/server/hub/mcp", "enabled": True,
            "owner_profile_id": profile, "protocol_version": VERSION, "connection_mode": "stateless",
            "headers": {"Authorization": "Bearer " + upstream}}})
        def modern_child_ready():
            inventory = native_call(parent, "mcp_manage", {"action": "config", "ref": "apps-upstream"})
            return inventory["agent"].get("protocol_version") == VERSION
        wait("modern child config", modern_child_ready)
        wait("updated managed child discovery", lambda: find_child() and descriptor["meta"].get("connection_instance") != previous_instance)
        modern = Client(parent.origin, "/connection/" + descriptor["meta"]["public_mcp_slug"] + "/mcp", owner)
        name, ui, contents = app(modern)
        assert name == direct_name and ui == direct_ui and contents == direct_contents, "modern upstream App mismatch"
        receipt_args = {"name": "resource_receipt", "arguments": {"uri": ui["resourceUri"]}}
        expected_receipt = direct.call("tools/call", receipt_args)
        actual_receipt = modern.call("tools/call", receipt_args)
        assert actual_receipt.get("structuredContent") == expected_receipt.get("structuredContent"), "managed tool call result changed"
        jobs = parent.api("/admin/api/jobs?limit=100")
        previews = [row.get("arguments_preview", "") for row in jobs.get("recent", [])
                    if row.get("tool_name") in ("mcp_tools", "mcp_request", "mcp_call")]
        assert any("apps-contract" in p and MIME in p for p in previews), "negotiated Apps metadata not relayed"
        assert all("do-not-relay-fixture" not in p for p in previews), "private metadata crossed executor boundary"
        print("PASS managed child uses modern upstream protocol and preserves App", flush=True)
        print("PASS allowed Apps metadata relayed; private metadata excluded", flush=True)
        print("NOT TESTED: app host rendering and bridge", flush=True)


if __name__ == "__main__":
    if len(sys.argv) != 2:
        raise SystemExit(__doc__)
    run(Path(sys.argv[1]).resolve())
