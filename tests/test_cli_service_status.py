"""`bezhands status` reads what systemctl answers instead of letting it print past the table."""
import os
import subprocess
import sys

import pytest

import cli


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd layout')
def test_service_table_shows_real_state_and_pid(tmp_path, monkeypatch, capfd):
    systemctl = tmp_path / 'systemctl'
    systemctl.write_text('#!/bin/sh\ncase "$*" in *is-active*) echo active ;; *is-enabled*) echo enabled ;; '
                         '*MainPID*) echo 4321 ;; esac\necho noise >&2\n')
    systemctl.chmod(0o755)
    monkeypatch.setenv('PATH', f"{tmp_path}:{os.environ['PATH']}")
    unit = tmp_path / 'hub.service'
    unit.touch()
    cli.svc_status_multi([('hub', unit)])
    lines = capfd.readouterr().out.strip().splitlines()
    assert len(lines) == 1
    assert 'active' in lines[0] and '4321' in lines[0] and 'unknown' not in lines[0]


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd layout')
def test_silent_systemctl_is_reported_as_unknown(tmp_path, monkeypatch, capfd):
    monkeypatch.setattr(subprocess, 'run', lambda *a, **k: subprocess.CompletedProcess(a, 1, stdout='', stderr=''))
    unit = tmp_path / 'hub.service'
    unit.touch()
    cli.svc_status_multi([('hub', unit)])
    assert 'unknown' in capfd.readouterr().out
