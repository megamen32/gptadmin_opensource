"""`bezhands status` reads what systemctl answers instead of letting it print past the table."""
import os
from pathlib import Path
import subprocess
import sys

import pytest

CLI = Path(__file__).resolve().parents[1] / 'cli.py'


def status(tmp_path, systemctl):
    home, tools = tmp_path / 'home', tmp_path / 'bin'
    unit = home / '.config/systemd/user/gptadmin-hub.service'
    unit.parent.mkdir(parents=True)
    unit.write_text('[Service]\nExecStart=/bin/true\n')
    tools.mkdir()
    fake = tools / 'systemctl'
    fake.write_text('#!/bin/sh\n' + systemctl)
    fake.chmod(0o755)
    env = {'PATH': f"{tools}:{os.environ['PATH']}", 'HOME': str(home), 'NO_COLOR': '1',
           'GPTADMIN_INSTALL_MODE': 'user', 'LANG': 'C.UTF-8'}
    result = subprocess.run([sys.executable, str(CLI), 'status'], env=env, cwd=tmp_path,
                            capture_output=True, text=True, timeout=60)
    assert result.returncode == 0, result.stderr
    return [line for line in result.stdout.splitlines() if 'PID' in line], result.stdout.splitlines()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd layout')
def test_status_shows_real_state_and_pid(tmp_path):
    rows, lines = status(tmp_path, 'case "$*" in *is-active*) echo active ;; *is-enabled*) echo enabled ;; '
                                   '*MainPID*) echo 4321 ;; esac\n')
    assert len(rows) == 1 and 'active' in rows[0] and '4321' in rows[0] and 'enabled' in rows[0]
    assert '4321' not in [line.strip() for line in lines]


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd layout')
def test_status_says_unknown_when_systemctl_gives_no_answer(tmp_path):
    rows, _ = status(tmp_path, 'exit 1\n')
    assert len(rows) == 1 and 'unknown' in rows[0]
