"""SendSIGKILL=no keeps systemd from starting a Node next to living agent commands."""
import subprocess
from types import SimpleNamespace

import pytest

from scripts import gptadmin_node_manage as node


class Systemd:
    def __init__(self, value):
        self.value, self.calls = value, []

    def run(self, argv, timeout=None):
        self.calls.append(argv)
        return subprocess.CompletedProcess(argv, 0, self.value + '\n', '')


def installed(tmp_path):
    layout = node.Layout(opt_root=tmp_path / 'opt', config_root=tmp_path / 'config', state_root=tmp_path / 'state')
    slot = layout.versions_root() / ('a' * 40 + '-1')
    slot.mkdir(parents=True)
    node.switch_current(layout, slot)
    node.write_env_file(layout.env_file('unit'), {'CTL_TOKEN': 't', 'GPTADMIN_HUB_PORT': '9'})
    return layout, slot


@pytest.mark.parametrize('command', ['update', 'rollback'])
def test_refused_before_anything_changes(tmp_path, monkeypatch, command):
    layout, slot = installed(tmp_path)
    monkeypatch.setattr(node, 'require_root', lambda: None)
    monkeypatch.setattr(node, 'read_admin_token', lambda *a, **k: 't')
    systemd = Systemd('no')
    args = SimpleNamespace(name='unit', package=str(tmp_path / 'absent.tar.gz'), to=None, expected_revision=None)
    run = node.cmd_rollback if command == 'rollback' else node.cmd_update
    with pytest.raises(node.PreflightError, match='gptadmin-node@unit.service has SendSIGKILL=no'):
        run(args, layout, systemd)
    assert node.current_target(layout) == slot
    assert systemd.calls == [['systemctl', 'show', 'gptadmin-node@unit.service', '-p', 'SendSIGKILL', '--value']]


@pytest.mark.parametrize('value', ['yes', ''])
def test_default_setting_passes(value):
    node.require_startable_with_leftovers(Systemd(value), 'gptadmin-node@unit.service')
