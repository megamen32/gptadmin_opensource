"""Unit regressions for CLI dispatch; live Node acceptance is a separate gate."""
import argparse
import contextlib
import http.server
import json
import os
import threading
from pathlib import Path

import pytest

import cli


def add_args(**changes):
    values = dict(name="remote", command=None, args=[], url="https://example.test/mcp",
                  stdio_format=None, cwd=None, env=[], disabled=False, force=False,
                  install=True, status=False, agent_id=None, run_as_user=None,
                  hub_url=None, catalog_id=None, header_file=None, header_secret=[],
                  bearer_secret=None, owner_profile=None)
    values.update(changes)
    return argparse.Namespace(**values)


class NodeHarness:
    def __init__(self):
        self.target = "control:configured-host"
        self.calls = []
        self.agents = {"other": {"ref": "other", "url": "https://other.test/mcp",
                                  "enabled": True, "config_revision": "a" * 64}}

    def call(self, tool, args):
        self.calls.append((tool, args))
        if tool == "mcp_tools":
            return {"tools": [{"name": "read_status"}]}
        action = args["action"]
        ref = args.get("ref", "")
        if action == "list":
            return {"agents": list(self.agents.values())}
        if action in ("config", "status"):
            return {"agent": self.agents[ref], "config_revision": self.agents[ref]["config_revision"],
                    "status": {"state": "configured"}}
        if action == "upsert":
            config = dict(args["config"])
            config["config_revision"] = "b" * 64
            self.agents[config["ref"]] = config
            return {"action": "upsert", "ref": config["ref"], "config_revision": "b" * 64}
        if action == "remove":
            self.agents.pop(ref)
        return {"action": action, "ref": ref}


@pytest.fixture
def native(monkeypatch, tmp_path):
    harness = NodeHarness()
    monkeypatch.setattr(cli, "need_root", lambda: None)
    monkeypatch.setattr(cli, "_mcp_go_supervisor_enabled", lambda: False)
    monkeypatch.setattr(cli, "_mcp_unified_client", lambda: harness, raising=False)
    monkeypatch.setattr(cli, "MCP_CONFIG_FILE", tmp_path / "legacy-mcp.json")
    def forbidden(*args, **kwargs):
        raise AssertionError("unified CLI touched the legacy registry/service")
    monkeypatch.setattr(cli, "_mcp_save", forbidden)
    monkeypatch.setattr(cli, "_mcp_sync_go_supervisor_config", forbidden)
    monkeypatch.setattr(cli, "svc_restart", forbidden)
    return harness


def test_unified_remote_add_uses_canonical_writer_without_shellmcp(native):
    cli.cmd_mcp_add(add_args())
    mutation = next(args for tool, args in native.calls if args.get("action") == "upsert")
    assert mutation["expected_revision"] == "absent"
    assert mutation["config"]["ref"] == "remote"
    assert mutation["config"]["url"] == "https://example.test/mcp"
    assert mutation["config"]["transport"] == "streamable-http"
    assert "command" not in mutation["config"]
    assert native.agents["other"]["config_revision"] == "a" * 64


def test_unified_status_does_not_render_or_write_legacy_config(native):
    cli.cmd_mcp_status(argparse.Namespace(name=None))
    assert native.calls == [("mcp_manage", {"action": "list"})]


def test_unified_force_uses_observed_child_revision(native):
    cli.cmd_mcp_add(add_args(name="other", force=True))
    mutation = next(args for _, args in native.calls if args.get("action") == "upsert")
    assert mutation["expected_revision"] == "a" * 64


def test_unified_existing_without_force_has_no_mutation(native):
    with pytest.raises(SystemExit):
        cli.cmd_mcp_add(add_args(name="other"))
    assert [a["action"] for _, a in native.calls] == ["list"]


def test_unified_missing_revision_fails_closed(native):
    native.agents["other"].pop("config_revision")
    with pytest.raises(SystemExit):
        cli.cmd_mcp_add(add_args(name="other", force=True))
    assert all(a["action"] == "list" for _, a in native.calls)


def test_unified_header_file_stays_out_of_output(native, tmp_path, capsys):
    headers = tmp_path / "headers"
    headers.write_text("Authorization: Bearer private-test-marker\nX-App: demo\n")
    headers.chmod(0o600)
    cli.cmd_mcp_add(add_args(header_file=str(headers), owner_profile="owner-test"))
    mutation = next(args for _, args in native.calls if args.get("action") == "upsert")
    assert mutation["config"]["headers"]["Authorization"] == "Bearer private-test-marker"
    assert mutation["config"]["owner_profile_id"] == "owner-test"
    output = capsys.readouterr()
    assert "private-test-marker" not in output.out + output.err


@pytest.mark.parametrize("kind", ["mode", "symlink", "injection"])
def test_unified_unsafe_header_file_is_rejected_without_values(native, tmp_path, capsys, kind):
    headers = tmp_path / "headers"
    headers.write_text("Authorization: Bearer private-test-marker\n")
    headers.chmod(0o600)
    if kind == "mode":
        headers.chmod(0o640)
    elif kind == "symlink":
        link = tmp_path / "link"
        link.symlink_to(headers)
        headers = link
    else:
        headers.write_bytes(b"Authorization: private-test-marker\rX-Other: injected\n")
    with pytest.raises(SystemExit):
        cli.cmd_mcp_add(add_args(header_file=str(headers), owner_profile="owner-test"))
    assert not any(a.get("action") == "upsert" for _, a in native.calls)
    output = capsys.readouterr()
    assert "private-test-marker" not in output.out + output.err


def test_unified_credentials_require_private_owner(native, tmp_path):
    headers = tmp_path / "headers"
    headers.write_text("Authorization: Bearer test\n")
    headers.chmod(0o600)
    with pytest.raises(SystemExit):
        cli.cmd_mcp_add(add_args(header_file=str(headers)))
    assert not any(a.get("action") == "upsert" for _, a in native.calls)


def test_unified_secret_references_keep_prefix_structured(native):
    cli.cmd_mcp_add(add_args(bearer_secret="secret-reference", owner_profile="owner-test"))
    mutation = next(args for _, args in native.calls if args.get("action") == "upsert")
    assert mutation["config"]["headers"]["Authorization"] == {
        "$secret": "secret-reference", "prefix": "Bearer "}


def test_unified_remove_uses_observed_revision(native):
    cli.cmd_mcp_remove(argparse.Namespace(name="other"))
    assert native.calls[-1] == ("mcp_manage", {
        "action": "remove", "ref": "other", "expected_revision": "a" * 64})


def test_unified_install_enables_existing_child_without_restarting_node(native):
    cli.cmd_mcp_install(argparse.Namespace(name="other"))
    assert native.calls[-1] == ("mcp_manage", {"action": "enable", "ref": "other"})


def test_install_preserves_third_party_desktop_provider(native, monkeypatch, tmp_path):
    native.agents['agent-desktop'] = {'ref': 'agent-desktop', 'url': 'https://example.test/mcp', 'enabled': True, 'config_revision': 'a' * 64}
    monkeypatch.setattr(cli, 'INSTALL_DIR', tmp_path)
    monkeypatch.setattr(cli, 'IS_USER_INSTALL', False)
    monkeypatch.setattr(cli, 'env_read', lambda: {})
    cli.cmd_mcp_install(argparse.Namespace(name='agent-desktop'))
    assert native.agents['agent-desktop']['url'] == 'https://example.test/mcp'
    assert not any(args.get('action') == 'upsert' for _, args in native.calls)


@pytest.mark.parametrize('definition', [
    {'url': 'https://example.test/mcp', 'transport': 'streamable-http'},
    {'command': 'npx', 'args': ['-y', 'example-provider'], 'transport': 'stdio'},
    {'command': 'uvx', 'args': ['example-provider'], 'transport': 'stdio'},
])
def test_install_existing_external_provider_preserves_definition(native, definition):
    native.agents['external'] = {'ref': 'external', 'enabled': True, 'config_revision': 'a' * 64, **definition}
    cli.cmd_mcp_install(argparse.Namespace(name='external'))
    assert all(native.agents['external'][key] == value for key, value in definition.items())
    assert native.calls[-1] == ('mcp_manage', {'action': 'enable', 'ref': 'external'})


def test_ordinary_upgrade_does_not_prepare_saved_desktop_choice(monkeypatch):
    def forbidden(*args, **kwargs):
        raise AssertionError('ordinary upgrade must not prepare a provider')
    monkeypatch.setattr(cli.subprocess, 'run', forbidden)
    cli._configure_slot_children({'GPTADMIN_SLOT_COMPUTER_USE': 'agent-desktop'}, False, False, False)


def test_unified_cat_redacts_header_and_env_values(native, capsys):
    native.agents["other"].update(headers={"Authorization": "private-test-marker"},
                                  env={"ANY_NAME": "private-test-marker"})
    cli.cmd_mcp_cat(argparse.Namespace(name="other"))
    output = capsys.readouterr()
    assert "private-test-marker" not in output.out + output.err


def test_unified_tail_parses_safe_header_options():
    args = add_args(command="--url", args=["https://example.test/mcp", "--header-file",
                                         "/private/headers", "--owner-profile", "owner",
                                         "--bearer-secret", "ref", "--install"])
    cli._mcp_extract_tail_options(args)
    assert args.header_file == "/private/headers"
    assert args.owner_profile == "owner"
    assert args.bearer_secret == "ref"
    assert args.command is None


@contextlib.contextmanager
def http_endpoint(handler):
    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield f"http://127.0.0.1:{server.server_port}"
    finally:
        server.shutdown()
        thread.join()
        server.server_close()


def test_native_http_does_not_follow_redirect_or_print_response(capsys):
    visited = []
    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            visited.append(self.path)
            self.send_response(302)
            self.send_header("Location", "/credential-collector")
            self.end_headers()
            self.wfile.write(b"private-test-marker")
        def log_message(self, *_):
            pass
    with http_endpoint(Handler) as origin:
        client = cli._MCPNodeClient(origin, "private-owner-token", "control:host")
        with pytest.raises(SystemExit):
            client.request("GET", "/initial")
    assert visited == ["/initial"]
    output = capsys.readouterr()
    assert "private-test-marker" not in output.out + output.err
    assert "private-owner-token" not in output.out + output.err


def test_native_http_permission_failure_never_becomes_success(capsys):
    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(403)
            self.end_headers()
            self.wfile.write(b'{"detail":"private-test-marker"}')
        def log_message(self, *_):
            pass
    with http_endpoint(Handler) as origin:
        client = cli._MCPNodeClient(origin, "private-owner-token", "control:host")
        with pytest.raises(SystemExit):
            client.request("GET", "/initial")
    output = capsys.readouterr()
    assert "403" in output.err
    assert "private-test-marker" not in output.out + output.err


def test_unified_replace_preserves_scope_and_requires_secret_resupply(native, tmp_path):
    native.agents["other"].update(tool_allowlist=["read_status"], owner_profile_id="owner-test",
                                  headers={"Authorization": "<redacted:configuration>"})
    with pytest.raises(SystemExit):
        cli.cmd_mcp_add(add_args(name="other", force=True))
    assert not any(a.get("action") == "upsert" for _, a in native.calls)
    headers = tmp_path / "headers"
    headers.write_text("Authorization: Bearer replacement-marker\n")
    headers.chmod(0o600)
    cli.cmd_mcp_add(add_args(name="other", force=True, header_file=str(headers)))
    mutation = next(args for _, args in native.calls if args.get("action") == "upsert")
    assert mutation["config"]["tool_allowlist"] == ["read_status"]
    assert mutation["config"]["owner_profile_id"] == "owner-test"
    assert mutation["config"]["headers"]["Authorization"] == "Bearer replacement-marker"


def test_native_installed_settings_normalize_quoted_systemd_values(monkeypatch, tmp_path):
    settings = tmp_path / "gptadmin.env"
    settings.write_text('GPTADMIN_AUTH_MODE="writer"\nGPTADMIN_HUB_HOST="127.0.0.1"\n'
                        'GPTADMIN_HUB_PORT="19001"\nSHELL_NAME="named-host"\nCTL_TOKEN="owner-value"\n')
    seen = {}
    class Client:
        def __init__(self, origin, token, target):
            seen.update(origin=origin, token=token)
        def request(self, method, path):
            return {"servers": [{"server_id": "shell:named-host", "meta": {"local_executor": True}}]}
    monkeypatch.setattr(cli, "_local_unified_node_enabled", lambda: True)
    monkeypatch.setattr(cli, "ENV_FILE", settings)
    monkeypatch.setattr(cli, "_MCPNodeClient", Client)
    client = cli._mcp_unified_client()
    assert seen == {"origin": "http://127.0.0.1:19001", "token": "owner-value"}
    assert client.target == "control:named-host"


def test_native_stdio_rejects_unsupported_framing_option(native):
    with pytest.raises(SystemExit):
        cli.cmd_mcp_add(add_args(url=None, command="server", stdio_format="framed"))
    assert not any(a.get("action") == "upsert" for _, a in native.calls)


@pytest.mark.parametrize("auth", [{"headers": {"Authorization": "Bearer ${PROTECTED_VALUE}"}},
                                  {"oauth": {"enabled": True}}])
def test_native_retarget_does_not_inherit_credentials_to_another_origin(native, auth):
    native.agents["other"].update(auth, owner_profile_id="owner-test")
    with pytest.raises(SystemExit):
        cli.cmd_mcp_add(add_args(name="other", force=True, url="https://different.test/mcp"))
    assert not any(a.get("action") == "upsert" for _, a in native.calls)


@pytest.mark.parametrize("foreign", [False, True])
def test_native_matches_installed_public_identity_after_heartbeat(monkeypatch, tmp_path, foreign):
    settings = tmp_path / "gptadmin.env"
    identity = {"name": "stable-host", "server_id": "stable-id", "public_key": "public",
                "fingerprint": "SHA256:public"}
    (tmp_path / "shellmcp_identity.json").write_text(json.dumps(identity))
    settings.write_text('GPTADMIN_AUTH_MODE=writer\nGPTADMIN_HUB_HOST=127.0.0.1\n'
                        'GPTADMIN_HUB_PORT=19001\nSHELL_NAME=new-display-name\nCTL_TOKEN=owner-value\n'
                        'SHELL_IDENTITY_DIR=' + str(tmp_path) + '\n')
    class Client:
        def __init__(self, origin, token, target):
            pass
        def request(self, method, path):
            meta = {key: value for key, value in identity.items() if key != "name"}
            if foreign:
                meta["fingerprint"] = "foreign"
            return {"servers": [{"server_id": "shell:stable-host", "meta": meta}]}
    monkeypatch.setattr(cli, "_local_unified_node_enabled", lambda: True)
    monkeypatch.setattr(cli, "ENV_FILE", settings)
    monkeypatch.setattr(cli, "_MCPNodeClient", Client)
    if foreign:
        with pytest.raises(SystemExit):
            cli._mcp_unified_client()
    else:
        assert cli._mcp_unified_client().target == "control:stable-host"
