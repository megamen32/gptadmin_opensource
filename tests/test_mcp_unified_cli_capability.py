"""CLI compatibility regressions for a Node that predates conditional writes.

These are dispatch/unit tests. The request double deliberately models the old
native handler accepting unknown arguments; it is not runtime acceptance.
"""

import importlib.util
from pathlib import Path
import sys
from types import SimpleNamespace

import pytest


@pytest.fixture
def cli_module(monkeypatch, tmp_path):
    root = Path(__file__).resolve().parents[1]
    monkeypatch.syspath_prepend(str(root))
    monkeypatch.setenv("GPTADMIN_INSTALL_MODE", "user")
    monkeypatch.setenv("GPTADMIN_HOME", str(tmp_path / "install"))
    monkeypatch.setenv("GPTADMIN_CONFIG_DIR", str(tmp_path / "config"))
    monkeypatch.setenv("HOME", str(tmp_path))
    name = "gptadmin_cli_capability_test"
    spec = importlib.util.spec_from_file_location(name, root / "cli.py")
    module = importlib.util.module_from_spec(spec)
    monkeypatch.setitem(sys.modules, name, module)
    spec.loader.exec_module(module)
    return module


def pre_cas_client(cli, monkeypatch):
    client = cli._MCPNodeClient("http://127.0.0.1:19001", "unit-owner", "control:unit")
    mutations = []
    requests = []

    def request(method, path, body=None):
        requests.append((method, path, body))
        if path == "/mcp-relay/tools":
            return {
                "response": {"tools": [{
                    "name": "mcp_manage",
                    "inputSchema": {
                        "type": "object",
                        "properties": {
                            "action": {"type": "string"},
                            "ref": {"type": ["string", "null"]},
                            "config": {"type": ["object", "null"]},
                        },
                        "additionalProperties": False,
                    },
                }]},
                "context": "unit-instruction-context",
            }
        assert path == "/mcp-relay/call", "unexpected CLI request"
        arguments = body["arguments"]
        action = arguments["action"]
        if action == "list":
            return {"agents": []}
        # Old native handlers did not consume expected_revision. A request
        # reaching this branch therefore represents an unsafe unconditional
        # write, even if the published old schema said additionalProperties=false.
        mutations.append(arguments)
        if action == "upsert":
            return {"action": action, "ref": arguments["config"]["ref"]}
        assert action == "remove"
        return {"action": action, "ref": arguments["ref"]}

    monkeypatch.setattr(client, "request", request)
    return client, mutations, requests


def test_native_create_refuses_node_without_conditional_write_schema(cli_module, monkeypatch, capsys):
    client, mutations, _ = pre_cas_client(cli_module, monkeypatch)
    args = SimpleNamespace(
        name="new-child", force=False, url="https://example.test/mcp",
        command=None, args=[], env=[], cwd=None, disabled=False, status=False,
    )
    with pytest.raises(SystemExit):
        cli_module._mcp_node_add(client, args)
    assert mutations == [], "pre-CAS Node received an unconditional create/replace"
    output = capsys.readouterr()
    assert "expected_revision" in output.out + output.err


def test_native_read_only_context_does_not_skip_write_capability_check(cli_module, monkeypatch, capsys):
    client, mutations, requests = pre_cas_client(cli_module, monkeypatch)
    assert client.call("mcp_manage", {"action": "list"}) == {"agents": []}
    assert client.context == "unit-instruction-context"
    with pytest.raises(SystemExit):
        client.call("mcp_manage", {
            "action": "remove", "ref": "existing-child", "expected_revision": "a" * 64,
        })
    assert mutations == [], "cached read-only context allowed an unsupported write"
    assert sum(path == "/mcp-relay/tools" for _, path, _ in requests) == 1
    output = capsys.readouterr()
    assert "expected_revision" in output.out + output.err
