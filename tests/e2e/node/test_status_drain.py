"""Exercise the local status CLI against an isolated real Node."""
import json
import os
from contextlib import ExitStack
from pathlib import Path
import subprocess
import sys

from topology_fixture import Hub


def test_status_reports_drain_without_changing_existing_fields(tmp_path):
    root = Path(__file__).resolve().parents[3]
    binary = Path(os.environ.get('STATUS_DRAIN_NODE_BINARY', str(tmp_path / 'node')))
    if 'STATUS_DRAIN_NODE_BINARY' not in os.environ:
        subprocess.run(['go', 'build', '-o', str(binary), './cmd/gptadmin-node'], cwd=root / 'go-hub', check=True)
    manager = root / 'scripts/gptadmin_node_manage.py'
    with ExitStack() as stack:
        hub = Hub(stack, tmp_path, 'isolated', binary)
        hub.start()
        config = tmp_path / 'etc'
        config.mkdir()
        (config / 'primary').mkdir()
        (config / 'primary' / 'gptadmin.env').write_text(
            f'GPTADMIN_HUB_HOST=127.0.0.1\nGPTADMIN_HUB_PORT={hub.origin.rsplit(":", 1)[1]}\nCTL_TOKEN={hub.owner}\n')
        opt, state, units, fakebin = [tmp_path / n for n in ('opt', 'state', 'units', 'bin')]
        for path in (opt, state, units, fakebin):
            path.mkdir()
        (fakebin / 'systemctl').write_text('#!/bin/sh\necho active\n')
        (fakebin / 'systemctl').chmod(0o755)
        def status():
            result = subprocess.run(['bwrap', '--ro-bind', '/', '/', '--dev-bind', '/dev', '/dev',
                '--proc', '/proc', '--tmpfs', '/etc', '--tmpfs', '/opt', '--tmpfs', '/var',
                '--dir', '/etc/gptadmin-node', '--dir', '/etc/systemd', '--dir', '/etc/systemd/system',
                '--dir', '/opt/gptadmin-node', '--dir', '/var/lib', '--dir', '/var/lib/gptadmin-node',
                '--bind', str(config), '/etc/gptadmin-node', '--bind', str(opt), '/opt/gptadmin-node',
                '--bind', str(state), '/var/lib/gptadmin-node', '--bind', str(units), '/etc/systemd/system',
                '--setenv', 'PATH', str(fakebin) + ':' + os.environ['PATH'],
                sys.executable, str(manager), 'status', '--name', 'primary'], capture_output=True, text=True, check=True)
            return json.loads(result.stdout)
        normal = status()
        assert normal['health']['healthz'] == 200
        assert normal['drain']['draining'] is False
        hub.api('/admin/api/node/drain', {'action': 'begin', 'reason': 'isolated test'})
        draining = status()
        assert draining['drain']['draining'] is True
        assert draining['service'] == normal['service']
        (config / 'primary' / 'gptadmin.env').write_text(
            f'GPTADMIN_HUB_HOST=127.0.0.1\nGPTADMIN_HUB_PORT={hub.origin.rsplit(":", 1)[1]}\nCTL_TOKEN=invalid-test-token\n')
        denied = status()
        assert denied['drain']['draining'] is None
        assert 'invalid-test-token' not in json.dumps(denied)
        (config / 'primary' / 'gptadmin.env').write_text(
            f'GPTADMIN_HUB_HOST=127.0.0.1\nGPTADMIN_HUB_PORT={hub.origin.rsplit(":", 1)[1]}\n')
        assert status()['drain']['draining'] is None
        (config / 'primary' / 'owner.credential').write_text(hub.owner)
        assert status()['drain']['draining'] is True
        (config / 'primary' / 'owner.credential').unlink()
        (config / 'primary' / 'gptadmin.env').write_text(
            f'GPTADMIN_HUB_HOST=127.0.0.1\nGPTADMIN_HUB_PORT={hub.origin.rsplit(":", 1)[1]}\nCTL_TOKEN={hub.owner}\n')
        hub.stop()
        unavailable = status()
        assert unavailable['drain']['draining'] is None
