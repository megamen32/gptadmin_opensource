"""A user-mode Linux install must keep running after the installing session ends.

Covers the pure linger decision (linger_enable_attempts), the thin adapter
(ensure_user_linger) against fake loginctl/sudo on PATH, and the call sites
(setup source-level, cmd_update in user mode).
"""

from pathlib import Path
from types import SimpleNamespace
import os
import pwd
import pytest

import cli

ROOT = Path(__file__).resolve().parents[1]
CLI = ROOT / "cli.py"


# ===== Pure decision: ordered enable attempts, no I/O =====

@pytest.mark.parametrize(('linger', 'is_root', 'expected'), [
    ('yes', False, ()),
    ('yes', True, ()),
    ('no', False, (
        ('loginctl', 'enable-linger', 'ubuntu'),
        ('sudo', '-n', 'loginctl', 'enable-linger', 'ubuntu'),
    )),
    ('no', True, (('loginctl', 'enable-linger', 'ubuntu'),)),
    ('', False, (
        ('loginctl', 'enable-linger', 'ubuntu'),
        ('sudo', '-n', 'loginctl', 'enable-linger', 'ubuntu'),
    )),
    ('', True, (('loginctl', 'enable-linger', 'ubuntu'),)),
])
def test_linger_enable_attempts_table(linger, is_root, expected):
    assert cli.linger_enable_attempts(linger, 'ubuntu', is_root) == expected


# ===== Black-box adapter against fake loginctl/sudo on PATH =====

@pytest.fixture
def linger_tools(monkeypatch, tmp_path):
    """Fake loginctl/sudo recording argv; enable-linger flips the state file only on success."""
    tools = tmp_path / 'tools'
    tools.mkdir()
    state = tmp_path / 'linger-state'
    state.write_text('no')
    capture = tmp_path / 'linger-calls.log'
    capture.write_text('')
    loginctl = tools / 'loginctl'
    loginctl.write_text(
        '#!/bin/sh\n'
        'printf "%s\\n" "$*" >> "$LINGER_CAPTURE"\n'
        'case "$1" in\n'
        '  show-user) cat "$LINGER_STATE" ;;\n'
        '  enable-linger) [ "$LINGER_ENABLE_EXIT" = "0" ] && printf yes > "$LINGER_STATE"\n'
        '    exit "$LINGER_ENABLE_EXIT" ;;\n'
        'esac\n'
    )
    sudo = tools / 'sudo'
    sudo.write_text(
        '#!/bin/sh\n'
        'printf "%s\\n" "$*" >> "$LINGER_CAPTURE"\n'
        'exit "$LINGER_SUDO_EXIT"\n'
    )
    for script in (loginctl, sudo):
        script.chmod(0o755)
    monkeypatch.setenv('LINGER_STATE', str(state))
    monkeypatch.setenv('LINGER_CAPTURE', str(capture))
    monkeypatch.setenv('PATH', f'{tools}:{os.environ["PATH"]}')
    hub_unit = tmp_path / 'gptadmin-hub.service'
    hub_unit.write_text('[Unit]\n')
    monkeypatch.setattr(cli, 'UNIT_PATH_HUB', hub_unit)
    monkeypatch.setattr(cli, 'UNIT_PATH_SHELLMCP', tmp_path / 'absent-shellmcp.service')
    return SimpleNamespace(capture=capture, state=state)


def test_ensure_user_linger_enables_and_reports(linger_tools, capsys, monkeypatch):
    monkeypatch.setenv('LINGER_ENABLE_EXIT', '0')
    monkeypatch.setenv('LINGER_SUDO_EXIT', '1')
    user = pwd.getpwuid(os.getuid()).pw_name

    assert cli.ensure_user_linger() is True

    out = capsys.readouterr().out
    assert out.count('\n') == 1
    assert f'linger включён для {user}' in out
    assert [line for line in linger_tools.capture.read_text().splitlines() if 'enable-linger' in line] == [
        f'enable-linger {user}',
    ]
    assert linger_tools.state.read_text() == 'yes'


def test_ensure_user_linger_hint_when_enable_fails(linger_tools, capsys, monkeypatch):
    monkeypatch.setenv('LINGER_ENABLE_EXIT', '1')
    monkeypatch.setenv('LINGER_SUDO_EXIT', '1')
    user = pwd.getpwuid(os.getuid()).pw_name

    assert cli.ensure_user_linger() is False

    out = capsys.readouterr().out
    assert out.count('\n') == 1
    assert f'sudo loginctl enable-linger {user}' in out


def test_ensure_user_linger_noop_when_already_enabled(linger_tools, capsys, monkeypatch):
    monkeypatch.setenv('LINGER_ENABLE_EXIT', '0')
    monkeypatch.setenv('LINGER_SUDO_EXIT', '0')
    linger_tools.state.write_text('yes')

    assert cli.ensure_user_linger() is True

    assert capsys.readouterr().out == ''
    assert linger_tools.capture.read_text().splitlines() == [
        'show-user ' + pwd.getpwuid(os.getuid()).pw_name + ' --property=Linger --value',
    ]


# ===== Call sites =====

def test_setup_enables_linger_in_user_mode_on_linux():
    """Source-level contract: setup starts linger right after services start."""
    text = CLI.read_text()
    assert "if IS_USER_INSTALL and sys.platform == 'linux':" in text
    assert 'ensure_user_linger()' in text


def test_update_calls_ensure_user_linger_in_user_mode(monkeypatch, tmp_path):
    """cmd_update re-arms linger at the end; fixture mirrors the auth-restoration update test."""
    monkeypatch.setenv("GPTADMIN_UPDATE_SKIP_MANIFEST", "1")
    env_file = tmp_path / "gptadmin.env"
    original = {
        "CTL_TOKEN": "ctl-before",
        "SHELLMCP_TOKEN": "shell-before",
        "SHELL_TOKEN": "shell-before",
        "ROOTD_TOKEN": "rootd-before",
        "ROOTD_UPDATE_TOKEN": "rootd-update-before",
        "ADMIN_PASSWORD": "admin-before",
        "OAUTH_CLIENT_SECRET": "oauth-before",
        "GPTADMIN_CODEX_MCP_BEARER": "jwt-before",
        "GPTADMIN_SLOT_COMPUTER_USE": "disabled",
        "GPTADMIN_SLOT_BROWSER_USE": "inherit",
        "GPTADMIN_SLOT_SECRETS": "builtin",
        "INSTALL_HUB": "true",
    }
    env_file.write_text("\n".join(f"{key}={value}" for key, value in original.items()) + "\n")

    monkeypatch.setattr(cli, "ENV_FILE", env_file)
    monkeypatch.setattr(cli, "UNIT_PATH_HUB", tmp_path / "hub.unit")
    monkeypatch.setattr(cli, "UNIT_PATH_SHELLMCP", tmp_path / "shell.unit")
    monkeypatch.setattr(cli, "BIN_DIR", tmp_path / "bin")
    monkeypatch.setattr(cli, "INSTALL_DIR", tmp_path / "install")
    monkeypatch.setattr(cli, "CLI_PATH", tmp_path / "bin" / "gptadmin")
    monkeypatch.setattr(cli, "need_root", lambda: None)
    monkeypatch.setattr(cli, "download", lambda _url, path: path.write_bytes(b"package"))
    monkeypatch.setattr(cli, "install_component_from_pkg", lambda _pkg, _component: env_file.write_text("HUB_URL=http://127.0.0.1:9001\n"))
    monkeypatch.setattr(cli, "_remote_artifact_build_info", lambda _url: {})
    monkeypatch.setattr(cli, "_installed_build_info", lambda _env, _hub: {})
    monkeypatch.setattr(cli, "svc_stop_multi", lambda _pairs: None)
    monkeypatch.setattr(cli, "_write_installed_build_marker", lambda _info, _pkg: None)
    monkeypatch.setattr(cli, "_cleanup_obsolete_runtime_files", lambda: None)
    monkeypatch.setattr(cli, "write_hub_unit", lambda *_args: None)
    monkeypatch.setattr(cli, "write_shellmcp_unit", lambda *_args: None)
    monkeypatch.setattr(cli, "svc_daemon_reload", lambda: None)
    monkeypatch.setattr(cli, "svc_enable_start", lambda *_args: None)
    monkeypatch.setattr(cli, "wait_local_hub_health", lambda *_args, **_kwargs: True)
    monkeypatch.setattr(cli, "svc_autoupdate_enable_start", lambda *_args: None)
    monkeypatch.setattr(cli, "auto_configure_ai_mcp_clients", lambda *_args: None)
    monkeypatch.setattr(cli, "_run_hub_candidate_pre_restart_gate", lambda *_args, **_kwargs: {"status": "passed", "client_origin": "https://client.example", "target": "shell:test"})
    monkeypatch.setattr(cli, "_update_runtime_paths", lambda: [])
    linger_calls = []
    monkeypatch.setattr(cli, "ensure_user_linger", lambda: linger_calls.append(True))
    monkeypatch.setattr(cli, "IS_USER_INSTALL", True)

    cli.cmd_update(SimpleNamespace(
        hub=False,
        shellmcp=False,
        no_hub=False,
        no_shellmcp=True,
        pkg_all="https://example.test/all.tgz",
        pkg_hub="https://example.test/hub.tgz",
        pkg_shellmcp=None,
        force=True,
        auto=False,
    ))

    assert linger_calls == [True]
