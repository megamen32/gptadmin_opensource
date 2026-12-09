"""Post-merge CLI contracts: guided inputs must retain native write safeguards.

Apply after both source branches are integrated. These tests use the real CLI
entry points and native request adapter, with an in-memory HTTP response double.
They are dispatch/unit regressions, not live transport or owner acceptance.
"""

import copy
import sys

import pytest

import cli


class NativeNode:
    def __init__(self, monkeypatch, *, conditional=True):
        self.conditional = conditional
        self.agents = {}
        self.requests = []
        self.writes = []
        self.bridge_requests = []
        self.private_probes = []
        self.concurrent_ref = None
        self.clients = {}
        self.monkeypatch = monkeypatch

    @property
    def hosts(self):
        return [
            {"server_id": "shell:configured-host", "name": "configured-host",
             "status": "online", "paired": True, "meta": {"approved": True}},
            {"server_id": "shell:other-host", "name": "other-host",
             "status": "online", "paired": True, "meta": {"approved": True}},
        ]

    def client_for_target(self, target):
        if target not in self.clients:
            client = cli._MCPNodeClient("http://127.0.0.1:19001", "unit-owner", target)
            self.monkeypatch.setattr(client, "request", self.request)
            self.clients[target] = client
        return self.clients[target]

    def request(self, method, path, body=None):
        self.requests.append((method, path, copy.deepcopy(body)))
        if path in ("/mcp-relay/servers?detail=full", "/admin/api/overview?limit=1"):
            return {"servers": self.hosts}
        if path == "/mcp-relay/tools":
            properties = {"action": {"type": "string"}, "ref": {"type": "string"},
                          "config": {"type": "object"}}
            if self.conditional:
                properties["expected_revision"] = {
                    "type": "string", "pattern": "^(absent|[0-9a-f]{64})$",
                }
            return {"context": "unit-instruction-context", "response": {"tools": [
                {"name": "mcp_manage", "inputSchema": {
                    "type": "object", "properties": properties,
                }},
                {"name": "mcp_tools", "inputSchema": {"type": "object"}},
            ]}}
        assert path == "/mcp-relay/call", "unexpected request in guided unit fixture"
        tool, arguments = body["tool"], body["arguments"]
        if tool == "mcp_tools":
            ref = arguments["ref"]
            if self.agents[ref].get("owner_profile_id"):
                self.private_probes.append(ref)
                raise RuntimeError("personal MCP requires a profile-bound managed connection")
            return {"tools": [{"name": "read_status"}]}
        assert tool == "mcp_manage"
        action, ref = arguments["action"], arguments.get("ref")
        if action == "list":
            return {"agents": copy.deepcopy(list(self.agents.values()))}
        if action == "upsert":
            config = copy.deepcopy(arguments["config"])
            ref = config["ref"]
            self.writes.append(copy.deepcopy(arguments))
            if self.concurrent_ref == ref:
                self.agents[ref] = {"ref": ref, "url": "https://foreign.example/mcp",
                                    "config_revision": "a" * 64}
                self.concurrent_ref = None
            if arguments.get("expected_revision") == "absent" and ref in self.agents:
                return {"status": "failed", "error": "config revision conflict"}
            config["config_revision"] = "b" * 64
            self.agents[ref] = config
            return {"action": action, "ref": ref, "config_revision": "b" * 64,
                    "unchanged": False}
        if action in ("status", "config"):
            agent = copy.deepcopy(self.agents[ref])
            return {"agent": agent, "config_revision": agent["config_revision"],
                    "status": {"state": "configured"}}
        if action == "oauth_start":
            return {"action": action, "ref": ref,
                    "oauth": {"authorization_url": "https://auth.example/authorize"}}
        raise AssertionError("unexpected management action in guided unit fixture")


@pytest.fixture
def guided_node(monkeypatch):
    node = NativeNode(monkeypatch)

    class Control:
        # Proposed adapter seam from the merge plan. If the final implementation
        # chooses another name, adapt this fixture's seam without weakening the
        # observable mutation, transport, owner or probe assertions below.
        def __init__(self):
            self.client = node.client_for_target("control:configured-host")
            self.local_target = self.client.target

        def hosts(self):
            return node.hosts

        def client_for_target(self, target):
            return node.client_for_target(target)

        def call(self, target, tool, arguments):
            return self.client_for_target(target).call(tool, arguments)

        def save_bearer(self, host, ref, token):
            # Model the upstream bridge path without writing a file or invoking
            # shell. A native guided registration must never reach this method.
            node.bridge_requests.append((host, ref))
            return "/unit-private/legacy-bridge.headers"

    monkeypatch.setattr(cli, "_MCPAddControl", Control)
    monkeypatch.setattr(cli.socket, "gethostname", lambda: "configured-host")
    monkeypatch.setattr(sys.stdin, "isatty", lambda: False)
    return node


def guided_args(*options, owner=None):
    args = cli._parse_simple_mcp_add([
        "--name", "guided-child", "--host", "configured-host",
        "https://example.test/mcp", *options,
    ])
    # Setting these attributes separately lets the transport/owner regressions
    # expose writer behavior even before the shorthand parser gains the flags.
    args.owner_profile = owner
    for name, value in (("header_file", None), ("header_secret", []), ("bearer_secret", None)):
        if not hasattr(args, name):
            setattr(args, name, value)
    return args


@pytest.mark.parametrize("prefix", [[], ["--system"], ["--user"]])
def test_explicit_url_keeps_classic_native_dispatch(monkeypatch, tmp_path, prefix):
    calls = []
    monkeypatch.setenv("GPTADMIN_CONFIG_DIR", str(tmp_path / "config"))
    monkeypatch.setenv("GPTADMIN_HOME", str(tmp_path / "install"))
    monkeypatch.setenv("HOME", str(tmp_path))
    monkeypatch.setattr(cli, "need_root", lambda: None)
    monkeypatch.setattr(cli, "cmd_mcp_add", lambda args: calls.append(args))

    def unexpected_guided(_):
        raise AssertionError("explicit --url was stolen by the shorthand parser")

    monkeypatch.setattr(cli, "_simple_mcp_add", unexpected_guided)
    monkeypatch.setattr(sys, "argv", ["gptadmin", *prefix, "mcp", "add", "--url",
                                     "https://example.test/mcp", "native-child"])
    cli.main()
    assert len(calls) == 1 and calls[0].name == "native-child"
    assert calls[0].url == "https://example.test/mcp"


def test_guided_parser_accepts_existing_private_header_inputs(tmp_path):
    path = tmp_path / "headers"
    args = cli._parse_simple_mcp_add([
        "--owner-profile", "existing-owner", "--header-file", str(path),
        "https://example.test/mcp",
    ])
    assert args.owner_profile == "existing-owner"
    assert args.header_file == str(path)


def test_guided_owner_adapter_uses_installed_bootstrap_without_minted_fallback(monkeypatch):
    node = NativeNode(monkeypatch)
    installed = node.client_for_target("control:configured-host")
    bootstrap = []

    def installed_owner():
        bootstrap.append(True)
        return installed

    def forbidden(*args, **kwargs):
        raise AssertionError("guided control bypassed the verified installed owner adapter")

    monkeypatch.setattr(cli, "_mcp_unified_client", installed_owner)
    monkeypatch.setattr(cli, "env_read", lambda: {})
    monkeypatch.setattr(cli, "make_mcp_bearer_token", forbidden)
    monkeypatch.setattr(cli, "_candidate_http", forbidden)
    monkeypatch.setattr(cli.socket, "gethostname", lambda: "renamed-os-host")
    monkeypatch.setattr(sys.stdin, "isatty", lambda: False)
    args = cli._parse_simple_mcp_add(["--name", "guided-child", "https://example.test/mcp"])
    cli._simple_mcp_add(args)
    assert bootstrap == [True]
    writes = [body for _, path, body in node.requests
              if path == "/mcp-relay/call" and body["arguments"].get("action") == "upsert"]
    assert len(writes) == 1 and writes[0]["target"] == "control:configured-host"


def test_guided_create_uses_conditional_native_writer(guided_node):
    cli._simple_mcp_add(guided_args())
    assert len(guided_node.writes) == 1
    write = guided_node.writes[0]
    assert write["expected_revision"] == "absent"
    assert write["config"]["url"] == "https://example.test/mcp"
    assert write["config"]["transport"] == "streamable-http"
    assert "command" not in write["config"]


def test_guided_create_refuses_pre_cas_node_before_mutation(guided_node):
    guided_node.conditional = False
    with pytest.raises((SystemExit, RuntimeError)):
        cli._simple_mcp_add(guided_args())
    assert guided_node.writes == []


def test_guided_create_cannot_replace_concurrent_foreign_definition(guided_node):
    guided_node.concurrent_ref = "guided-child"
    with pytest.raises((SystemExit, RuntimeError)):
        cli._simple_mcp_add(guided_args())
    assert guided_node.agents["guided-child"]["url"] == "https://foreign.example/mcp"
    assert guided_node.writes[0]["expected_revision"] == "absent"


@pytest.mark.parametrize("authentication", [["--token", "unit-bearer"], ["--oauth"]])
def test_guided_credentials_without_owner_fail_before_mutation(guided_node, authentication):
    with pytest.raises((SystemExit, RuntimeError)):
        cli._simple_mcp_add(guided_args(*authentication))
    assert guided_node.writes == []
    assert guided_node.bridge_requests == []


def test_guided_bearer_is_native_private_and_does_not_probe_unscoped(guided_node, capsys):
    marker = "unit-guided-private-marker"
    cli._simple_mcp_add(guided_args("--token", marker, owner="existing-owner"))
    config = guided_node.writes[0]["config"]
    assert config["url"] == "https://example.test/mcp"
    assert config["transport"] == "streamable-http"
    assert config["owner_profile_id"] == "existing-owner"
    headers = dict(config.get("headers") or {}, **(config.get("protected_headers") or {}))
    assert headers["Authorization"] == "Bearer " + marker
    assert "command" not in config
    assert guided_node.bridge_requests == []
    assert guided_node.private_probes == []
    output = capsys.readouterr()
    assert marker not in output.out + output.err
    assert "ready" not in output.out.lower()


def test_guided_oauth_retains_explicit_owner(guided_node):
    cli._simple_mcp_add(guided_args("--oauth", owner="existing-owner"))
    config = guided_node.writes[0]["config"]
    assert config["owner_profile_id"] == "existing-owner"
    oauth = config["oauth"]
    assert oauth is True or isinstance(oauth, dict) and oauth.get("enabled") is True
    assert guided_node.writes[0]["expected_revision"] == "absent"
    assert guided_node.private_probes == []
