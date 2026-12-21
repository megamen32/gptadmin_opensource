"""Regression coverage for zero-config local MCP client registration."""

from __future__ import annotations

import base64
import json
import os
import subprocess
import sys
from pathlib import Path
from types import SimpleNamespace

import pytest

import cli


def _client_env() -> dict[str, str]:
    """Return the minimal public Hub environment required by MCP clients."""
    return {
        "HUB_URL": "http://127.0.0.1:9001",
        "HUB_PUBLIC_URL": "https://hub.example.test",
        "OAUTH_CLIENT_SECRET": "test-signing-secret",
        "ADMIN_PASSWORD": "test-admin-password",
    }


def test_zed_jsonc_registration_preserves_other_settings(tmp_path):
    cfg = tmp_path / '.config/zed/settings.json'
    cfg.parent.mkdir(parents=True)
    original = '''// preferences
{
  "profiles": [{"context_servers": {"gptadmin": {"enabled": false},},}],
  "context_servers": {
    "peer": {"url": "https://example.test/a,}",}, /* untouched */
    "gptadmin": {"url":"https://old.test"},
  },
}
'''
    cfg.write_text(original)
    settings = tmp_path / '.config/gptadmin/gptadmin.env'
    settings.parent.mkdir(parents=True)
    settings.write_text('HUB_PUBLIC_URL=https://hub.example.test\n')
    for _ in range(2):
        result = subprocess.run([sys.executable, cli.__file__, '--user', 'connect-mcp', '--client', 'zed'],
                                env={'HOME': str(tmp_path), 'PATH': str(tmp_path)}, capture_output=True, text=True)
        assert result.returncode == 0 and 'zed=ok' in result.stdout
    prefix, suffix = original.split('{"url":"https://old.test"}')
    updated = cfg.read_text()
    assert updated.startswith(prefix) and updated.endswith(suffix)
    assert json.loads(updated[len(prefix):-len(suffix)])['url'] == 'https://hub.example.test/mcp'
    assert any(p.read_text() == original for p in cfg.parent.glob('settings.json.bak.*'))


@pytest.mark.parametrize('original', ['{"context_servers": null}', '{/* incomplete', '{"context_servers": {}, "context_servers": {}}'])
def test_zed_refuses_ambiguous_or_invalid_settings(tmp_path, original):
    cfg = tmp_path / '.config/zed/settings.json'
    cfg.parent.mkdir(parents=True)
    cfg.write_text(original)
    settings = tmp_path / '.config/gptadmin/gptadmin.env'
    settings.parent.mkdir(parents=True)
    settings.write_text('HUB_PUBLIC_URL=https://hub.example.test\n')
    result = subprocess.run([sys.executable, cli.__file__, '--user', 'connect-mcp', '--client', 'zed'],
                            env={'HOME': str(tmp_path), 'PATH': str(tmp_path)}, capture_output=True, text=True)
    assert result.returncode != 0 and 'zed=error' in result.stdout
    assert cfg.read_text() == original


def test_mcp_clients_use_the_canonical_public_hub_url() -> None:
    """Desktop clients must not receive the Hub's loopback-only service URL."""
    assert cli._mcp_client_url(_client_env()) == "https://hub.example.test/mcp"


def test_readonly_cli_token_has_inspection_scope_without_exec() -> None:
    """The CLI fallback can issue a token that cannot request command execution."""
    token = cli.make_mcp_bearer_token(_client_env(), "chatgpt", access_mode="readonly")
    payload_segment = token.split(".")[1]
    payload = json.loads(base64.urlsafe_b64decode(payload_segment + "=" * (-len(payload_segment) % 4)))

    assert payload["access_mode"] == "readonly"
    assert payload["scope"] == "gptadmin.read gptadmin.inspect"
    assert payload["resource"] == "https://hub.example.test"
    assert payload["kid"] == "gptadmin-hs256-v1"
    assert "gptadmin.exec" not in payload["scope"]


@pytest.mark.parametrize(('readonly', 'no_save', 'save', 'result'), [
    (True, False, False, 'none'), (True, True, False, 'print'),
    (True, False, True, 'save'), (False, False, False, 'save'),
    (False, True, False, 'print'),
])
def test_token_delivery_policy(readonly, no_save, save, result):
    assert cli.token_delivery(readonly, no_save, save) == result


def test_readonly_issue_default_is_silent_and_does_not_persist(monkeypatch, tmp_path, capsys):
    env_file = tmp_path / 'gptadmin.env'
    original = 'PUBLIC_ORIGIN=https://hub.example.test\nOAUTH_CLIENT_SECRET=synthetic-signing-secret\n'
    env_file.write_text(original)
    monkeypatch.setattr(cli, 'ENV_FILE', env_file)
    monkeypatch.setattr(cli, 'need_root', lambda: None)
    monkeypatch.setattr(cli.time, 'time', lambda: 1800000000)
    monkeypatch.setattr(cli, '_set_process_env_for_gui_clients', lambda _: pytest.fail('unexpected credential export'))
    token = cli.make_mcp_bearer_token({'PUBLIC_ORIGIN': 'https://hub.example.test', 'OAUTH_CLIENT_SECRET': 'synthetic-signing-secret'}, 'memory-review', access_mode='readonly')
    cli.cmd_mcp_token(SimpleNamespace(name='memory-review', readonly=True, no_save=False))
    output = capsys.readouterr()
    assert token not in output.out and token not in output.err
    assert env_file.read_text() == original


def test_readonly_no_save_explicitly_delivers_without_persistence(monkeypatch, tmp_path, capsys):
    env_file = tmp_path / 'gptadmin.env'
    original = 'PUBLIC_ORIGIN=https://hub.example.test\nOAUTH_CLIENT_SECRET=synthetic-signing-secret\n'
    env_file.write_text(original)
    monkeypatch.setattr(cli, 'ENV_FILE', env_file)
    monkeypatch.setattr(cli, 'need_root', lambda: None)
    monkeypatch.setattr(cli.time, 'time', lambda: 1800000000)
    token = cli.make_mcp_bearer_token({'PUBLIC_ORIGIN': 'https://hub.example.test', 'OAUTH_CLIENT_SECRET': 'synthetic-signing-secret'}, 'memory-review', access_mode='readonly')
    cli.cmd_mcp_token(SimpleNamespace(name='memory-review', readonly=True, no_save=True))
    output = capsys.readouterr()
    assert token in output.out and token not in output.err
    assert env_file.read_text() == original


@pytest.mark.parametrize('command', [('issue-token',), ('mcp', 'token')])
def test_real_cli_readonly_delivery(command, tmp_path):
    config = tmp_path / 'config'
    config.mkdir()
    env_file = config / 'gptadmin.env'
    original = 'PUBLIC_ORIGIN=https://hub.example.test\nOAUTH_CLIENT_SECRET=synthetic-signing-secret\n'
    env_file.write_text(original)
    env = {'PATH': os.environ['PATH'], 'HOME': str(tmp_path), 'GPTADMIN_INSTALL_MODE': 'user',
           'GPTADMIN_CONFIG_DIR': str(config), 'GPTADMIN_HOME': str(tmp_path / 'home'), 'PYTHONDONTWRITEBYTECODE': '1'}
    cli_file = Path(cli.__file__).resolve()
    def run(*flags):
        return subprocess.run([sys.executable, str(cli_file), *command, 'memory-review', '--readonly', *flags],
                              env=env, capture_output=True, text=True, timeout=15)
    default = run()
    assert default.returncode == 0
    assert 'Authorization: Bearer ' not in default.stdout + default.stderr
    assert env_file.read_text() == original
    delivered = run('--no-save')
    assert delivered.returncode == 0
    assert 'Authorization: Bearer ' in delivered.stdout and not delivered.stderr
    token = delivered.stdout.split('Authorization: Bearer ', 1)[1].splitlines()[0]
    assert len(token.split('.')) == 3
    assert token not in default.stdout + default.stderr
    assert all(token.encode() not in p.read_bytes() for p in tmp_path.rglob('*') if p.is_file())
    saved = run('--save')
    assert saved.returncode == 0 and 'Authorization: Bearer ' in saved.stdout
    persisted = saved.stdout.split('Authorization: Bearer ', 1)[1].splitlines()[0]
    assert persisted in env_file.read_text() and persisted not in saved.stderr


def test_real_cli_no_save_requires_existing_signing_key(tmp_path):
    config = tmp_path / 'config'
    config.mkdir()
    env_file = config / 'gptadmin.env'
    original = 'PUBLIC_ORIGIN=https://hub.example.test\n'
    env_file.write_text(original)
    env = {'PATH': os.environ['PATH'], 'HOME': str(tmp_path), 'GPTADMIN_INSTALL_MODE': 'user',
           'GPTADMIN_CONFIG_DIR': str(config), 'PYTHONDONTWRITEBYTECODE': '1'}
    result = subprocess.run([sys.executable, str(Path(cli.__file__).resolve()), 'issue-token', 'diagnostic', '--readonly', '--no-save'],
                            env=env, capture_output=True, text=True, timeout=15)
    assert result.returncode != 0
    assert 'Authorization: Bearer ' not in result.stdout + result.stderr
    assert env_file.read_text() == original


def test_real_cli_save_uses_persisted_signing_key_when_missing(tmp_path):
    import hashlib
    import hmac
    config = tmp_path / 'config'
    config.mkdir()
    env_file = config / 'gptadmin.env'
    env_file.write_text('PUBLIC_ORIGIN=https://hub.example.test\n')
    env = {'PATH': os.environ['PATH'], 'HOME': str(tmp_path), 'GPTADMIN_INSTALL_MODE': 'user',
           'GPTADMIN_CONFIG_DIR': str(config), 'PYTHONDONTWRITEBYTECODE': '1'}
    result = subprocess.run([sys.executable, str(Path(cli.__file__).resolve()), 'issue-token', 'diagnostic', '--readonly', '--save'],
                            env=env, capture_output=True, text=True, timeout=15)
    assert result.returncode == 0
    token = result.stdout.split('Authorization: Bearer ', 1)[1].splitlines()[0]
    values = dict(line.split('=', 1) for line in env_file.read_text().splitlines() if '=' in line)
    key = values['OAUTH_CLIENT_SECRET'].strip('"\'')
    message, signature = token.rsplit('.', 1)
    expected = base64.urlsafe_b64encode(hmac.new(key.encode(), message.encode(), hashlib.sha256).digest()).rstrip(b'=').decode()
    assert signature == expected


def test_cli_token_normalizes_the_public_origin_contract() -> None:
    """Whitespace, hostname case and trailing slashes cannot desynchronise CLI and Hub."""
    token = cli.make_mcp_bearer_token(
        {
            "PUBLIC_ORIGIN": " HTTPS://Hub.Example.Test/// ",
            "MCP_RESOURCE": " HTTPS://Hub.Example.Test/// ",
            "OAUTH_CLIENT_SECRET": "test-signing-secret",
        },
        "chatgpt",
    )
    payload_segment = token.split(".")[1]
    payload = json.loads(base64.urlsafe_b64decode(payload_segment + "=" * (-len(payload_segment) % 4)))

    assert payload["iss"] == "https://hub.example.test"
    assert payload["aud"] == "https://hub.example.test"
    assert payload["resource"] == "https://hub.example.test"


def test_default_cli_mcp_token_has_five_year_lifetime() -> None:
    """Default MCP client credentials must remain valid for the five-year policy."""
    token = cli.make_mcp_bearer_token(_client_env(), "custom-endpoint-client")
    payload_segment = token.split(".")[1]
    payload = json.loads(base64.urlsafe_b64decode(payload_segment + "=" * (-len(payload_segment) % 4)))

    assert payload["exp"] - payload["iat"] == 5 * 365 * 24 * 3600


def test_auth_diagnose_reports_contract_without_printing_token_or_secret(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    """Operator diagnostics must distinguish a bad issuer without leaking credentials."""
    env_file = tmp_path / "gptadmin.env"
    secret = "test-signing-secret"
    env_file.write_text(
        "\n".join(
            [
                "PUBLIC_ORIGIN=https://hub.example.test/",
                "MCP_RESOURCE=https://hub.example.test/",
                f"OAUTH_CLIENT_SECRET={secret}",
            ]
        )
        + "\n"
    )
    monkeypatch.setattr(cli, "ENV_FILE", env_file)
    token = cli.make_mcp_bearer_token(
        {"PUBLIC_ORIGIN": "https://other.example.test", "OAUTH_CLIENT_SECRET": secret}, "diagnose"
    )

    cli.cmd_auth_diagnose(SimpleNamespace(token=token, offline=True))

    output = capsys.readouterr().out
    assert "Token verdict: issuer mismatch" in output
    assert token not in output
    assert secret not in output


def test_configure_all_supported_clients_registers_vscode(monkeypatch: pytest.MonkeyPatch) -> None:
    """One registration pass configures every supported local MCP client."""
    registered: dict[str, tuple[str, str]] = {}

    monkeypatch.setattr(cli, "env_remove_keys", lambda _keys: None)
    monkeypatch.setattr(cli, "env_set_many", lambda _values: None)
    monkeypatch.setattr(cli, "_set_process_env_for_gui_clients", lambda _tokens: None)
    monkeypatch.setattr(cli, "_configure_claude_code_mcp", lambda url, token: registered.setdefault("claude-code", (url, token)) and "ok")
    monkeypatch.setattr(cli, "_configure_codex_mcp", lambda url, token: registered.setdefault("codex", (url, token)) and "ok")
    monkeypatch.setattr(cli, "_configure_opencode_mcp", lambda url, token: registered.setdefault("opencode", (url, token)) and "ok")
    monkeypatch.setattr(cli, "_configure_vscode_mcp", lambda url, token: registered.setdefault("vscode", (url, token)) and "ok")

    results = cli.configure_ai_mcp_clients(_client_env(), print_custom=False)

    assert set(registered) == {"claude-code", "codex", "opencode", "vscode"}
    assert {url for url, _token in registered.values()} == {"https://hub.example.test/mcp"}
    assert results["_url"] == "https://hub.example.test/mcp"
    assert "_custom_token" not in results


def test_vscode_registration_uses_its_global_mcp_cli_contract(monkeypatch: pytest.MonkeyPatch) -> None:
    """VS Code must receive a named remote HTTP server in its user profile."""
    calls: list[list[str]] = []
    monkeypatch.setattr(cli.shutil, "which", lambda name: "/usr/bin/code" if name == "code" else None)
    monkeypatch.setattr(
        cli,
        "_run_quiet",
        lambda command, env=None: calls.append(command) or SimpleNamespace(returncode=0, stdout="", stderr=""),
    )

    assert cli._configure_vscode_mcp("https://hub.example.test/mcp", "hidden-token") == "ok"
    assert calls[0][:2] == ["code", "--add-mcp"]
    payload = json.loads(calls[0][2])
    assert payload == {
        "name": "gptadmin",
        "type": "http",
        "url": "https://hub.example.test/mcp",
        "headers": {"Authorization": "Bearer hidden-token"},
    }


def test_auto_registration_never_prints_a_bearer_token(monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]) -> None:
    """Automatic setup reports client status without leaking a reusable secret."""
    monkeypatch.setattr(
        cli,
        "configure_ai_mcp_clients",
        lambda _env, **_kwargs: {"codex": "ok", "_url": "https://hub.example.test/mcp"},
    )

    cli.auto_configure_ai_mcp_clients(_client_env(), install_hub=True)

    output = capsys.readouterr().out
    assert "codex=ok" in output
    assert "Authorization" not in output
    assert "Bearer" not in output
