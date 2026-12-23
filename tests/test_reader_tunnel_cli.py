"""Black box: inspect the client files before any connection leaves the fixture."""
import hashlib
import json
import os
import shutil
from pathlib import Path
import subprocess
import sys
import tarfile
if sys.version_info >= (3, 11):
    import tomllib
else:
    import tomli as tomllib

import pytest


CLI = Path(os.environ.get('GPTADMIN_GUARD_TEST_CLI', Path(__file__).resolve().parents[1] / 'cli.py'))


def package_stub(home, name):
    # Package payloads must be self-written scripts, never host ELF binaries:
    # hardened CI runners drop executables extracted from archives into /tmp,
    # and the installer then reports the binary as missing.
    path = home / ('stub-' + name)
    path.write_text('#!/bin/sh\ncase "$1" in --version) echo "gptadmin-%s stub" ;; esac\nexit 0\n' % name)
    path.chmod(0o755)
    return path


def configure(home, initial=None, *, preserve=False, managed=False, wrong_issuer=False):
    binaries = home / 'bin'
    binaries.mkdir(parents=True, exist_ok=True)
    for name in ('systemctl', 'frpc'):
        command = binaries / name
        command.write_text('#!/bin/sh\nexit 77\n')  # never start a service on the host
        command.chmod(0o700)
    config = home / 'config'
    config.mkdir(exist_ok=True)
    if initial:
        (config / 'gptadmin.env').write_text(initial)
    if managed:
        units = home / '.config/systemd/user'
        units.mkdir(parents=True, exist_ok=True)
        (units / 'gptadmin-hub.service').touch()
        (binaries / 'systemctl').write_text('''#!/bin/sh
echo "$*" >> "$HOME/events"
case "$*" in
  *"is-active gptadmin-hub-standby.service") echo active ;;
  *"is-active gptadmin-hub.service")
    if test -f "$HOME/stopped"; then echo inactive; exit 3; fi
    echo active ;;
  *"is-active gptadmin-tunnel-frpc.service") echo active ;;
  *"stop gptadmin-hub.service")
    if test -f "$HOME/hub-stop-fails"; then exit 77; fi
    touch "$HOME/stopped" ;;
  *" start gptadmin-hub.service"*)
    if test -f "$HOME/hub-start-fails"; then exit 77; fi
    rm -f "$HOME/stopped" ;;
  *"restart gptadmin-hub.service")
    if test -f "$HOME/interrupt-restart"; then kill -KILL "$PPID"; exit 0; fi
    if test -f "$HOME/restart-fails"; then exit 77; fi
    if test -f "$HOME/port-busy" && grep -qx HUB_PORT=9001 "$GPTADMIN_CONFIG_DIR/gptadmin.env"; then exit 77; fi
    rm -f "$HOME/stopped"
    sed -n '/^PUBLIC_ORIGIN=/p' "$GPTADMIN_CONFIG_DIR/gptadmin.env" > "$HOME/applied" ;;
  *"disable --now gptadmin-tunnel-frpc.service")
    if test -f "$HOME/interrupt-withdraw"; then kill -KILL "$PPID"; exit 0; fi
    if test -f "$HOME/stop-fails"; then exit 77; fi ;;
  *" enable gptadmin-tunnel-frpc.service")
    cp "$GPTADMIN_CONFIG_DIR/frpc.toml" "$HOME/published.toml"
    cp "$GPTADMIN_CONFIG_DIR/gptadmin.env" "$HOME/published.env"
    cp "$HOME/applied" "$HOME/published.origin"
    if test -f "$HOME/interrupt"; then kill -KILL "$PPID"; exit 0; fi
    if test -f "$HOME/changed"; then
      sed 's/^OTHER_SETTING=.*/OTHER_SETTING=accepted/' "$GPTADMIN_CONFIG_DIR/gptadmin.env" > "$HOME/updated"
      mv "$HOME/updated" "$GPTADMIN_CONFIG_DIR/gptadmin.env"
    fi
    test -f "$HOME/wrong-issuer" || exit 77 ;;
esac
''')
        curl = binaries / 'curl'
        curl.write_text('''#!/bin/sh
case "$*" in
  *127.0.0.1:19001/version*)
    if test ! -e "$HOME/legacy"; then
      echo '{"ok":true,"name":"gptadmin-go-hub","capabilities":["env-directory-lock-v1"]}'
      exit 0
    fi ;;
esac
echo '{"ok":true,"name":"gptadmin_hub"}'
''')
        curl.chmod(0o700)
        if wrong_issuer:
            (home / 'wrong-issuer').touch()
    env = dict(HOME=str(home), PATH=str(binaries) + ':/usr/bin:/bin', GPTADMIN_USER_HOME=str(home),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(home), GPTADMIN_CONFIG_DIR=str(config))
    result = subprocess.run([sys.executable, str(CLI), '--user', 'tunnel', 'enable'], env=env,
                            capture_output=True, timeout=25 if wrong_issuer else 10)
    assert result.returncode != 0
    if (home / 'stop-fails').exists():
        assert b'rollback incomplete' in result.stderr.lower()
    if wrong_issuer:
        assert 'адрес FRP не прошёл проверку' in result.stderr.decode()
    if preserve:
        assert (config / 'gptadmin.env').read_text() == initial
        assert not (config / 'reader.key').exists()
        assert not (config / 'frpc.toml').exists()
        return
    if not managed:
        assert b'daemon-reload' in result.stderr
    path = home / 'published.toml' if managed else config / 'frpc.toml'
    doc = tomllib.loads(path.read_text())
    if doc.get('metadatas'):
        assert not path.stat().st_mode & 0o077
        assert doc['metadatas']['reader_key'].encode() not in result.stdout + result.stderr
    return doc


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('field', ['HUB_PUBLIC_URL', 'PUBLIC_ORIGIN', 'MCP_RESOURCE'])
@pytest.mark.parametrize('origin', ['https://example.invalid', '"https://example.invalid"'])
def test_enable_preserves_existing_public_service(tmp_path, field, origin):
    configure(tmp_path, f'{field}={origin}\n', preserve=True)


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('origin', ['http://127.0.0.1:9001', 'https://localhost:9001', 'https://[::1]:9001',
                                    '"https://localhost:9001"', "'http://127.0.0.1:9001'"])
def test_enable_applies_issuer_before_publishing(tmp_path, origin):
    doc = configure(tmp_path, f'INSTALL_HUB=true\nTUNNEL_MODE=none\nPUBLIC_ORIGIN={origin}\n', managed=True)
    assert doc['proxies'][0]['requestHeaders']['set']['X-Forwarded-Proto'] == 'https'
    label = doc['proxies'][0]['subdomain']
    assert (tmp_path / 'published.origin').read_text() == f'PUBLIC_ORIGIN=https://{label}.t.became.bezrabotnyi.com\n'
    events = (tmp_path / 'events').read_text()
    assert events.index('restart gptadmin-hub.service') < events.index('enable gptadmin-tunnel-frpc.service')


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
def test_resume_after_saved_origin_before_restart(tmp_path):
    configure(tmp_path, 'INSTALL_HUB=true\nTUNNEL_MODE=none\n', managed=True)
    applied = tmp_path / 'applied'
    saved = (tmp_path / 'published.origin').read_text()
    shutil.copyfile(tmp_path / 'published.env', tmp_path / 'config/gptadmin.env')
    applied.write_text('PUBLIC_ORIGIN=http://127.0.0.1:9001\n')
    configure(tmp_path, managed=True)
    assert applied.read_text() == saved


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('failure', ['changed', 'interrupt', 'stop-fails'])
def test_reader_activation_recovery_preserves_server_changes(tmp_path, failure):
    initial = 'INSTALL_HUB=true\nPUBLIC_ORIGIN=http://localhost:9001\nOTHER_SETTING=initial\n'
    marker = tmp_path / failure
    marker.touch()
    configure(tmp_path, initial, managed=True)
    if failure != 'changed':
        marker.unlink()
        configure(tmp_path, managed=True)
    lines = (tmp_path / 'config/gptadmin.env').read_text().splitlines()
    assert 'PUBLIC_ORIGIN=http://localhost:9001' in lines
    assert ('OTHER_SETTING=accepted' if failure == 'changed' else 'OTHER_SETTING=initial') in lines
    assert not (tmp_path / 'config/frpc.toml').exists()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('repair', ['port', 'node-update'])
def test_repair_after_interrupted_activation(tmp_path, repair):
    interrupt = tmp_path / 'interrupt'
    interrupt.touch()
    configure(tmp_path, 'INSTALL_HUB=true\nHUB_PORT=9001\nPUBLIC_ORIGIN=http://localhost:9001\n', managed=True)
    interrupt.unlink()
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}/bin:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'))
    cli = [sys.executable, str(CLI), '--user']
    if repair == 'port':
        (tmp_path / 'port-busy').touch()
        result = subprocess.run(cli + ['port', '9002'], env=env, capture_output=True, timeout=8)
        assert result.returncode == 0, result.stderr[-150:]
        assert 'HUB_PORT=9002' in (tmp_path / 'config/gptadmin.env').read_text().splitlines()
        assert (tmp_path / 'applied').read_text() == 'PUBLIC_ORIGIN=http://localhost:9001\n'
    else:
        (tmp_path / 'stop-fails').touch()
        state = tmp_path / 'update_state.json'
        state.write_text(json.dumps({'current': {'status': 'running'}, 'last_result': {'started_at': 123}}))
        result = subprocess.run(cli + ['update', '--auto', '--trigger', 'server'], env=env, capture_output=True, timeout=10)
        assert result.returncode != 0 and b'rollback incomplete' in result.stderr.lower()
        assert (tmp_path / 'config/.reader-activation/record.json').is_file()
        finished = json.loads(state.read_text())
        assert finished['current']['status'] == 'idle' and finished['last_result']['status'] == 'error'


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
def test_reader_disable_reports_failed_withdrawal(tmp_path):
    configure(tmp_path, 'INSTALL_HUB=true\n', managed=True)
    config = tmp_path / 'config/gptadmin.env'
    shutil.copyfile(tmp_path / 'published.env', config)
    (tmp_path / '.config/systemd/user/gptadmin-tunnel-frpc.service').touch()
    (tmp_path / 'stop-fails').touch()
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}/bin:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(config.parent))
    result = subprocess.run([sys.executable, str(CLI), '--user', 'tunnel', 'disable'], env=env,
                            capture_output=True, timeout=8)
    assert result.returncode and b'Tunnel disabled.' not in result.stdout
    assert 'FRP_ENABLE=true' in config.read_text().splitlines()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('legacy', [False, True])
def test_reader_rollback_keeps_shared_standby_serving(tmp_path, legacy):
    units = tmp_path / '.config/systemd/user'
    units.mkdir(parents=True)
    config = tmp_path / 'config/gptadmin.env'
    (units / 'gptadmin-hub-standby.service').write_text(f'[Service]\nEnvironmentFile={config}\n')
    initial = 'INSTALL_HUB=true\nOTHER_SETTING=initial\nPUBLIC_ORIGIN=http://localhost:9001\n'
    if legacy:
        (tmp_path / 'legacy').touch()
        configure(tmp_path, initial, managed=True, preserve=True)
        assert 'stop ' not in (tmp_path / 'events').read_text()
        return
    (tmp_path / 'changed').touch()
    configure(tmp_path, initial, managed=True)
    assert 'OTHER_SETTING=accepted' in config.read_text().splitlines()
    assert 'PUBLIC_ORIGIN=http://localhost:9001' in config.read_text().splitlines()
    events = (tmp_path / 'events').read_text()
    assert 'stop gptadmin-hub-standby.service' not in events and 'start gptadmin-hub-standby.service' not in events


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('command', [['tunnel', 'disable'], ['set-url', 'https://example.invalid']])
@pytest.mark.parametrize('fails', [False, True])
def test_tunnel_change_restores_interrupted_hub(tmp_path, command, fails):
    configure(tmp_path, 'INSTALL_HUB=true\nHUB_PORT=9001\n', managed=True)
    config = tmp_path / 'config'
    identity = config.stat()
    (config / '.reader-resume').write_text(json.dumps({
        'directory': [identity.st_dev, identity.st_ino], 'tunnel': True,
    }))
    (tmp_path / 'stopped').touch()
    if fails:
        (tmp_path / 'restart-fails').touch()
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}/bin:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(config))
    result = subprocess.run([sys.executable, str(CLI), '--user', *command], env=env, capture_output=True, timeout=10)
    if fails:
        assert result.returncode != 0
        assert (config / '.reader-resume').exists()
        (tmp_path / 'restart-fails').unlink()
        result = subprocess.run([sys.executable, str(CLI), '--user', *command], env=env, capture_output=True, timeout=10)
    assert result.returncode == 0, result.stderr
    assert not (tmp_path / 'stopped').exists(), 'previously active Hub remains stopped'
    assert not (config / '.reader-resume').exists()
    assert 'restart gptadmin-tunnel-frpc.service' not in (tmp_path / 'events').read_text()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('command', [['tunnel', 'disable'], ['set-url', 'https://example.invalid']])
def test_tunnel_change_after_interrupted_activation_never_republishes(tmp_path, command):
    configure(tmp_path, 'INSTALL_HUB=true\nHUB_PORT=9001\n', managed=True)
    initial = (tmp_path / 'published.env').read_text()
    shutil.copyfile(tmp_path / 'published.toml', tmp_path / 'config/frpc.toml')
    (tmp_path / '.config/systemd/user/gptadmin-tunnel-frpc.service').touch()
    (tmp_path / 'interrupt').touch()
    configure(tmp_path, initial, managed=True)
    (tmp_path / 'interrupt').unlink()
    (tmp_path / 'wrong-issuer').touch()
    (tmp_path / 'events').write_text('')
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}/bin:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'))
    result = subprocess.run([sys.executable, str(CLI), '--user', *command], env=env, capture_output=True, timeout=10)
    assert result.returncode == 0, result.stderr
    events = (tmp_path / 'events').read_text().splitlines()
    assert '--user restart gptadmin-tunnel-frpc.service' not in events
    assert '--user enable gptadmin-tunnel-frpc.service' not in events
    assert not (tmp_path / 'stopped').exists()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('command', [['tunnel', 'disable'], ['set-url', 'https://example.invalid']])
def test_tunnel_change_keeps_intentionally_stopped_hub_stopped(tmp_path, command):
    configure(tmp_path, 'INSTALL_HUB=true\nHUB_PORT=9001\n', managed=True)
    (tmp_path / 'events').write_text('')
    (tmp_path / 'stopped').touch()
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}/bin:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'))
    result = subprocess.run([sys.executable, str(CLI), '--user', *command], env=env, capture_output=True, timeout=10)
    assert result.returncode == 0, result.stderr
    assert (tmp_path / 'stopped').exists()
    assert 'restart gptadmin-hub.service' not in (tmp_path / 'events').read_text()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('command', [['tunnel', 'disable'], ['set-url', 'https://example.invalid']])
def test_next_update_does_not_republish_withdrawn_reader(tmp_path, command):
    configure(tmp_path, 'INSTALL_HUB=true\nHUB_PORT=9001\n', managed=True)
    config = tmp_path / 'config'
    shutil.copyfile(tmp_path / 'published.env', config / 'gptadmin.env')
    identity = config.stat()
    (config / '.reader-resume').write_text(json.dumps({'directory': [identity.st_dev, identity.st_ino], 'tunnel': True}))
    (tmp_path / 'stopped').touch()
    (tmp_path / 'restart-fails').touch()
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}/bin:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(config))
    cli = [sys.executable, str(CLI), '--user']
    assert subprocess.run(cli + command, env=env, capture_output=True, timeout=10).returncode
    assert (config / '.reader-resume').exists()
    (tmp_path / 'restart-fails').unlink()
    (tmp_path / 'events').write_text('')
    package = tmp_path / 'server.tar.gz'
    package.write_bytes(b'candidate')
    (tmp_path / 'bezhands-release-matrix.json').write_text(json.dumps({
        'build_version': 1247, 'artifacts': [{'file': package.name, 'size': 9,
                                             'sha256': hashlib.sha256(b'candidate').hexdigest()}]}))
    (tmp_path / 'gptadmin_installed_build.json').write_text('{"build_version":9999}')
    result = subprocess.run(cli + ['update', '--pkg-hub', str(package)], env=env, capture_output=True, timeout=15)
    assert result.returncode == 0, result.stderr
    assert 'restart gptadmin-tunnel-frpc.service' not in (tmp_path / 'events').read_text()
    assert not (tmp_path / 'stopped').exists()
    assert not (config / '.reader-resume').exists()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('command', [['tunnel', 'disable'], ['set-url', 'https://example.invalid']])
def test_next_process_keeps_withdrawal_after_interrupted_rollback(tmp_path, command):
    configure(tmp_path, 'INSTALL_HUB=true\nHUB_PORT=9001\n', managed=True)
    initial = (tmp_path / 'published.env').read_text()
    shutil.copyfile(tmp_path / 'published.toml', tmp_path / 'config/frpc.toml')
    (tmp_path / '.config/systemd/user/gptadmin-tunnel-frpc.service').touch()
    (tmp_path / 'interrupt').touch()
    configure(tmp_path, initial, managed=True)
    (tmp_path / 'interrupt').unlink()
    (tmp_path / 'wrong-issuer').touch()
    (tmp_path / 'interrupt-withdraw').touch()
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}/bin:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'))
    cli = [sys.executable, str(CLI), '--user']
    assert subprocess.run(cli + command, env=env, capture_output=True, timeout=10).returncode == -9
    (tmp_path / 'interrupt-withdraw').unlink()
    (tmp_path / 'events').write_text('')
    package = tmp_path / 'server.tar.gz'
    package.write_bytes(b'candidate')
    (tmp_path / 'bezhands-release-matrix.json').write_text(json.dumps({
        'build_version': 1247, 'artifacts': [{'file': package.name, 'size': 9,
                                             'sha256': hashlib.sha256(b'candidate').hexdigest()}]}))
    (tmp_path / 'gptadmin_installed_build.json').write_text('{"build_version":9999}')
    result = subprocess.run(cli + ['update', '--pkg-hub', str(package)], env=env, capture_output=True, timeout=20)
    assert result.returncode == 0, (result.stdout, result.stderr)
    events = (tmp_path / 'events').read_text().splitlines()
    assert '--user enable gptadmin-tunnel-frpc.service' not in events
    assert '--user restart gptadmin-tunnel-frpc.service' not in events
    assert 'FRP_ENABLE=false' in (tmp_path / 'config/gptadmin.env').read_text().splitlines()
    assert not (tmp_path / 'stopped').exists()
    assert not (tmp_path / 'config/.reader-activation').exists()
    assert not (tmp_path / 'config/.reader-resume').exists()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
def test_invalid_custom_url_does_not_change_interrupted_reader(tmp_path):
    configure(tmp_path, 'INSTALL_HUB=true\nHUB_PORT=9001\n', managed=True)
    initial = (tmp_path / 'published.env').read_text()
    (tmp_path / 'interrupt').touch()
    configure(tmp_path, initial, managed=True)
    (tmp_path / 'interrupt').unlink()
    record = tmp_path / 'config/.reader-activation/record.json'
    before_record = record.read_bytes()
    before_env = (tmp_path / 'config/gptadmin.env').read_bytes()
    (tmp_path / 'events').write_text('')
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}/bin:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'))
    result = subprocess.run([sys.executable, str(CLI), '--user', 'set-url', 'http://example.invalid'],
                            env=env, capture_output=True, timeout=10)
    assert result.returncode != 0
    assert record.read_bytes() == before_record
    assert (tmp_path / 'config/gptadmin.env').read_bytes() == before_env
    assert not (tmp_path / 'events').read_text()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('stop', [['stop'], ['hub', 'stop']])
@pytest.mark.parametrize('pending', [False, True])
def test_explicit_stop_cancels_interrupted_start_without_discarding_snapshot(tmp_path, stop, pending):
    configure(tmp_path, 'INSTALL_HUB=true\nHUB_PORT=9001\n', managed=True)
    config = tmp_path / 'config'
    if pending:
        (tmp_path / 'interrupt').touch()
        configure(tmp_path, (tmp_path / 'published.env').read_text(), managed=True)
        (tmp_path / 'interrupt').unlink()
    else:
        identity = config.stat()
        (config / '.reader-resume').write_text(json.dumps({'directory': [identity.st_dev, identity.st_ino], 'tunnel': True}))
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}/bin:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(config))
    cli = [sys.executable, str(CLI), '--user']
    result = subprocess.run(cli + stop, env=env, capture_output=True, timeout=10)
    assert result.returncode == 0, result.stderr
    assert (config / '.reader-activation').exists() == pending
    (tmp_path / 'events').write_text('')
    result = subprocess.run(cli + ['tunnel', 'disable'], env=env, capture_output=True, timeout=10)
    assert result.returncode == 0, result.stderr
    assert (tmp_path / 'stopped').exists()
    assert 'restart gptadmin-hub.service' not in (tmp_path / 'events').read_text()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('start', [['start'], ['hub', 'start'], ['restart'], ['hub', 'restart']])
@pytest.mark.parametrize('action', [['tunnel', 'disable'], ['set-url', 'https://example.invalid']])
def test_explicit_start_after_stop_survives_reader_recovery(tmp_path, start, action):
    configure(tmp_path, 'INSTALL_HUB=true\nHUB_PORT=9001\n', managed=True)
    config = tmp_path / 'config'
    (tmp_path / 'interrupt').touch()
    configure(tmp_path, (tmp_path / 'published.env').read_text(), managed=True)
    (tmp_path / 'interrupt').unlink()
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}/bin:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(config))
    cli = [sys.executable, str(CLI), '--user']
    for command in (['stop'], start):
        result = subprocess.run(cli + command, env=env, capture_output=True, timeout=10)
        assert result.returncode == 0, (command, result.stderr)
    (tmp_path / 'events').write_text('')
    result = subprocess.run(cli + action, env=env, capture_output=True, timeout=10)
    assert result.returncode == 0, (action, result.stderr)
    events = (tmp_path / 'events').read_text().splitlines()
    assert '--user enable gptadmin-tunnel-frpc.service' not in events
    assert '--user restart gptadmin-tunnel-frpc.service' not in events
    assert not (tmp_path / 'stopped').exists()
    assert not (config / '.reader-activation').exists()
    assert not (config / '.reader-resume').exists()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
def test_failed_explicit_start_does_not_restore_stopped_intent(tmp_path):
    configure(tmp_path, 'INSTALL_HUB=true\nHUB_PORT=9001\n', managed=True)
    config = tmp_path / 'config'
    (tmp_path / 'interrupt').touch()
    configure(tmp_path, (tmp_path / 'published.env').read_text(), managed=True)
    (tmp_path / 'interrupt').unlink()
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}/bin:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(config))
    cli = [sys.executable, str(CLI), '--user']
    assert subprocess.run(cli + ['stop'], env=env, capture_output=True, timeout=10).returncode == 0
    (tmp_path / 'hub-start-fails').touch()
    assert subprocess.run(cli + ['start'], env=env, capture_output=True, timeout=10).returncode != 0
    (tmp_path / 'hub-start-fails').unlink()
    assert subprocess.run(cli + ['tunnel', 'disable'], env=env, capture_output=True, timeout=10).returncode == 0
    assert (tmp_path / 'stopped').exists()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('command', [['start'], ['hub', 'start'], ['restart'], ['hub', 'restart']])
def test_explicit_start_waits_for_install_lock(tmp_path, command):
    import fcntl
    configure(tmp_path, 'INSTALL_HUB=true\nHUB_PORT=9001\n', managed=True)
    (tmp_path / 'events').write_text('')
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}/bin:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'))
    fd = os.open(tmp_path / 'config', os.O_RDONLY | os.O_DIRECTORY)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX)
        result = subprocess.run([sys.executable, str(CLI), '--user', *command], env=env, capture_output=True, timeout=10)
        assert result.returncode != 0 and b'Installation busy' in result.stderr
        assert not (tmp_path / 'events').read_text()
    finally:
        os.close(fd)


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
def test_failed_stop_keeps_interrupted_start(tmp_path):
    configure(tmp_path, 'INSTALL_HUB=true\nHUB_PORT=9001\n', managed=True)
    config = tmp_path / 'config'
    identity = config.stat()
    resume = config / '.reader-resume'
    resume.write_text(json.dumps({'directory': [identity.st_dev, identity.st_ino], 'tunnel': True}))
    (tmp_path / 'hub-stop-fails').touch()
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}/bin:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(config))
    result = subprocess.run([sys.executable, str(CLI), '--user', 'stop'], env=env, capture_output=True, timeout=10)
    assert result.returncode != 0
    assert resume.exists()


@pytest.mark.parametrize('platform', ['linux', 'darwin'])
def test_failed_stop_preserves_all_recovery_records_across_platforms(tmp_path, platform):
    commands = tmp_path / 'commands'
    commands.mkdir()
    ctl = commands / ('launchctl' if platform == 'darwin' else 'systemctl')
    ctl.write_text('''#!/bin/sh
case "$*" in *print*) exit 0 ;; esac
exit 77
''')
    ctl.chmod(0o755)
    config = tmp_path / 'config'
    config.mkdir()
    (config / 'gptadmin.env').write_text('INSTALL_HUB=true\nGPTADMIN_AUTO_UPDATE=true\n')
    identity = config.stat()
    directory = [identity.st_dev, identity.st_ino]
    pending = config / '.reader-activation'
    pending.mkdir()
    record = pending / 'record.json'
    record.write_text(json.dumps({'directory': directory, 'hub_active': True, 'tunnel_active': True}))
    resume = config / '.reader-resume'
    resume.write_text(json.dumps({'directory': directory, 'tunnel': True}))
    record_before, resume_before = record.read_bytes(), resume.read_bytes()
    unit = (tmp_path / 'Library/LaunchAgents/com.gptadmin.hub.plist' if platform == 'darwin'
            else tmp_path / '.config/systemd/user/gptadmin-hub.service')
    unit.parent.mkdir(parents=True)
    unit.touch()
    env = dict(HOME=str(tmp_path), PATH=f'{commands}:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(config))
    driver = 'import runpy,sys,urllib.request;sys.platform="darwin";sys.argv.pop(0);runpy.run_path(sys.argv[0],run_name="__main__")'
    invocation = ([sys.executable, '-c', driver, str(CLI)] if platform == 'darwin' else [sys.executable, str(CLI)])
    result = subprocess.run(invocation + ['--user', 'stop'], env=env, capture_output=True, timeout=15)
    assert result.returncode != 0, (result.stdout, result.stderr)
    assert record.read_bytes() == record_before
    assert resume.read_bytes() == resume_before


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
def test_shell_only_update_retains_unverified_reader_intent(tmp_path):
    configure(tmp_path, 'INSTALL_HUB=true\nINSTALL_SHELLMCP=true\nHUB_PORT=9001\n', managed=True)
    config = tmp_path / 'config'
    shutil.copyfile(tmp_path / 'published.env', config / 'gptadmin.env')
    shutil.copyfile(tmp_path / 'published.toml', config / 'frpc.toml')
    key = '11' * 32
    (config / 'reader.key').write_text(key)
    origin = 'https://u-' + hashlib.sha256(bytes.fromhex(key)).hexdigest()[:32] + '.t.became.bezrabotnyi.com'
    lines = (config / 'gptadmin.env').read_text().splitlines()
    (config / 'gptadmin.env').write_text('\n'.join(
        line.split('=', 1)[0] + '=' + origin if line.startswith(('HUB_PUBLIC_URL=', 'PUBLIC_ORIGIN=', 'MCP_RESOURCE='))
        else 'FRP_SUBDOMAIN=' + origin.split('//', 1)[1].split('.', 1)[0] if line.startswith('FRP_SUBDOMAIN=') else line
        for line in lines) + '\n')
    (tmp_path / '.config/systemd/user/gptadmin-tunnel-frpc.service').touch()
    (tmp_path / 'wrong-issuer').touch()
    identity = config.stat()
    (config / '.reader-resume').write_text(json.dumps({'directory': [identity.st_dev, identity.st_ino], 'tunnel': True}))
    curl = tmp_path / 'bin/curl'
    curl.write_text('''#!/bin/sh
case "$*" in *oauth-authorization-server*) exit 7 ;; esac
echo '{"ok":true,"name":"gptadmin_hub"}'
''')
    package = tmp_path / 'client.tar.gz'
    with tarfile.open(package, 'w:gz') as archive:
        archive.add(package_stub(tmp_path, 'shellmcp'), 'bin/shellmcp')
    (tmp_path / 'bezhands-release-matrix.json').write_text(json.dumps({
        'build_version': 1248, 'artifacts': [{'file': package.name, 'size': package.stat().st_size,
                                              'sha256': hashlib.sha256(package.read_bytes()).hexdigest()}]}))
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}/bin:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(config),
               GPTADMIN_CLI_PATH=str(tmp_path / 'bin/gptadmin'))
    result = subprocess.run([sys.executable, str(CLI), '--user', 'update', '--force', '--no-hub', '--no-grepmesh',
                             '--pkg-shellmcp', str(package)], env=env, capture_output=True, timeout=60)
    assert 'адрес FRP не прошёл проверку' in result.stderr.decode(), (result.stdout[-1000:], result.stderr[-1000:])
    assert b'Bez Hands updated in-place.' not in result.stdout
    assert result.returncode and (config / '.reader-resume').exists()
    retry = [sys.executable, str(CLI), '--user', 'update', '--no-hub', '--no-grepmesh', '--pkg-shellmcp', str(package)]
    result = subprocess.run(retry, env=env, capture_output=True, timeout=60)
    assert result.returncode and (config / '.reader-resume').exists()
    assert b'Bez Hands updated in-place.' not in result.stdout
    prior_env = (config / 'gptadmin.env').read_bytes()
    prior_binary = tmp_path / 'bin/shellmcp'
    shutil.copyfile('/bin/echo', prior_binary)
    prior_bytes = prior_binary.read_bytes()
    curl.write_text('''#!/bin/sh
case "$*" in
  *oauth-authorization-server*)
    test ! -f "$HOME/issuer-already-verified" || exit 7
    touch "$HOME/issuer-already-verified"
    sed -n 's/^HUB_PUBLIC_URL=\\(.*\\)$/{{"issuer":"\\1"}}/p' "$GPTADMIN_CONFIG_DIR/gptadmin.env" ;;
  *) echo '{"ok":true,"name":"gptadmin_hub"}' ;;
esac
'''.replace('{{', '{').replace('}}', '}'))
    result = subprocess.run(retry, env=env, capture_output=True, timeout=60)
    assert result.returncode and (config / '.reader-resume').exists()
    assert prior_binary.read_bytes() == prior_bytes
    assert b'Bez Hands updated in-place.' not in result.stdout
    assert (config / 'gptadmin.env').read_bytes() == prior_env
    curl.write_text('''#!/bin/sh
case "$*" in
  *oauth-authorization-server*) sed -n 's/^HUB_PUBLIC_URL=\\(.*\\)$/{{"issuer":"\\1"}}/p' "$GPTADMIN_CONFIG_DIR/gptadmin.env" ;;
  *) echo '{"ok":true,"name":"gptadmin_hub"}' ;;
esac
'''.replace('{{', '{').replace('}}', '}'))
    result = subprocess.run(retry, env=env, capture_output=True, timeout=60)
    assert result.returncode == 0, (result.stdout[-1000:], result.stderr[-1000:])
    assert not (config / '.reader-resume').exists()
    assert not (config / '.reader-activation').exists()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('mode', ['current', 'broken-current', 'repair', 'auto-repair', 'interrupt-restart'])
def test_current_update_restores_interrupted_active_tunnel(tmp_path, mode):
    configure(tmp_path, 'INSTALL_HUB=true\nINSTALL_SHELLMCP=false\nHUB_PORT=9001\n', managed=True)
    initial = (tmp_path / 'published.env').read_text()
    units = tmp_path / '.config/systemd/user'
    (units / 'gptadmin-tunnel-frpc.service').touch()
    (tmp_path / 'interrupt').touch()
    configure(tmp_path, initial, managed=True)
    (tmp_path / 'interrupt').unlink()
    (tmp_path / 'events').write_text('')
    (tmp_path / 'wrong-issuer').touch()
    (tmp_path / 'bin/curl').write_text('''#!/bin/sh
case "$*" in
  *oauth-authorization-server*)
    grep -q 'restart gptadmin-tunnel-frpc.service' "$HOME/events" || exit 7
    echo public-check >> "$HOME/events"
    sed -n 's/^HUB_PUBLIC_URL=\\(.*\\)$/{"issuer":"\\1"}/p' "$GPTADMIN_CONFIG_DIR/gptadmin.env" ;;
  *) echo '{"ok":true,"name":"gptadmin_hub"}' ;;
esac
''')
    package = tmp_path / 'server.tar.gz'
    package.write_bytes(b'candidate')
    (tmp_path / 'bezhands-release-matrix.json').write_text(json.dumps({
        'build_version': 1247, 'artifacts': [{'file': package.name, 'size': 9,
                                             'sha256': hashlib.sha256(b'candidate').hexdigest()}]}))
    (tmp_path / 'gptadmin_installed_build.json').write_text('{"build_version":9999}')
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}/bin:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'))
    args = [sys.executable, str(CLI), '--user', 'update', '--pkg-hub', str(package)]
    if mode == 'auto-repair':
        env['PKG_PLATFORM_URL'] = str(package)
        args = [sys.executable, str(CLI), '--user', 'auto-update', 'run']
    if mode in ('repair', 'auto-repair'):
        (tmp_path / 'port-busy').touch()
        args.append('--force')
    if mode == 'interrupt-restart':
        marker = tmp_path / 'interrupt-restart'
        marker.touch()
        assert subprocess.run(args, env=env, capture_output=True, timeout=10).returncode == -9
        marker.unlink()
        (tmp_path / 'events').write_text('')
    if mode == 'broken-current':
        good = (tmp_path / 'bin/curl').read_text()
        (tmp_path / 'bin/curl').write_text('''#!/bin/sh
case "$*" in
  *oauth-authorization-server*) exit 7 ;;
  *) echo '{"ok":true,"name":"gptadmin_hub"}' ;;
esac
''')
    result = subprocess.run(args, env=env, capture_output=True, timeout=25)
    if mode in ('repair', 'auto-repair'):
        assert result.returncode != 0 and b'black-box testing downloaded Hub' in result.stdout, result.stderr[-200:]
        return
    if mode == 'broken-current':
        assert result.returncode != 0 and b'already up to date' not in result.stdout
        assert 'адрес FRP не прошёл проверку' in result.stderr.decode()
        retry = subprocess.run(args, env=env, capture_output=True, timeout=25)
        assert retry.returncode != 0 and 'адрес FRP не прошёл проверку' in retry.stderr.decode()
        (tmp_path / 'bin/curl').write_text(good)
        result = subprocess.run(args, env=env, capture_output=True, timeout=25)
    assert result.returncode == 0 and b'already up to date' in result.stdout
    assert 'public-check' in (tmp_path / 'events').read_text().splitlines()
    assert not (tmp_path / 'config/.reader-activation').exists()
    assert not (tmp_path / 'config/.reader-resume').exists()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('interrupted', [False, True])
def test_setup_failure_withdraws_new_reader_route(tmp_path, interrupted):
    commands = tmp_path / 'bin'
    commands.mkdir()
    for name, body in [('frpc', 'exit 0'), ('curl', '''echo '{"ok":true,"name":"gptadmin_hub"}' '''),
                       ('systemctl', 'echo "$*" >> "$HOME/events"')]:
        path = commands / name
        path.write_text('#!/bin/sh\n' + body + '\n')
        path.chmod(0o700)
    package = tmp_path / 'server.tar.gz'
    with tarfile.open(package, 'w:gz') as archive:
        archive.add(package_stub(tmp_path, 'hub'), 'bin/gptadmin-hub')
    env = dict(HOME=str(tmp_path), PATH=f'{commands}:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'))
    args = [sys.executable, str(CLI), '--user', 'setup', '--silent', '--hub', '--tunnel', 'frp', '--pkg-hub', str(package)]
    if interrupted:
        ctl = commands / 'systemctl'
        normal = ctl.read_text()
        ctl.write_text(normal + 'case "$*" in *"restart gptadmin-tunnel-frpc.service") kill -KILL "$PPID" ;; esac\n')
        assert subprocess.run(args, env=env, capture_output=True, timeout=15).returncode == -9
        ctl.write_text(normal)
        (tmp_path / 'events').write_text('')
    result = subprocess.run(args, env=env, capture_output=True, timeout=30)
    assert result.returncode and 'адрес FRP не прошёл проверку' in result.stderr.decode()
    events = (tmp_path / 'events').read_text()
    assert 'disable --now gptadmin-tunnel-frpc.service' in events.split('restart gptadmin-tunnel-frpc.service')[-1]
    assert 'FRP_ENABLE=false' in (tmp_path / 'config/gptadmin.env').read_text().splitlines()
    assert (tmp_path / 'config/reader.key').is_file()
    (tmp_path / 'events').write_text('')
    subprocess.run([sys.executable, str(CLI), '--user', 'start'], env=env, check=True, timeout=10)
    assert 'gptadmin-tunnel-frpc.service' not in (tmp_path / 'events').read_text()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
def test_interrupted_activation_then_setup_keeps_confirmed_issuer(tmp_path):
    interrupt = tmp_path / 'interrupt'
    interrupt.touch()
    doc = configure(tmp_path, 'INSTALL_HUB=true\nPUBLIC_ORIGIN=http://localhost:9001\n', managed=True)
    interrupt.unlink()
    origin = 'https://' + doc['proxies'][0]['subdomain'] + '.t.became.bezrabotnyi.com'
    commands = tmp_path / 'bin'
    (tmp_path / 'wrong-issuer').touch()  # let the simulated service start
    (commands / 'curl').write_text(f'''#!/bin/sh
case "$*" in
  *{origin}*) echo '{{"issuer":"{origin}"}}' ;;
  *127.0.0.1*) echo '{{"ok":true,"name":"gptadmin_hub"}}' ;;
  *) exit 1 ;;
esac
''')
    package = tmp_path / 'server.tar.gz'
    with tarfile.open(package, 'w:gz') as archive:
        archive.add(package_stub(tmp_path, 'hub'), 'bin/gptadmin-hub')
    env = dict(HOME=str(tmp_path), PATH=f'{commands}:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'))
    cli = [sys.executable, str(CLI), '--user']
    for command in (['setup', '--silent', '--hub', '--tunnel', 'frp', '--pkg-hub', str(package)], ['tunnel', 'disable']):
        result = subprocess.run(cli + command, env=env, capture_output=True, timeout=20)
        assert result.returncode == 0, result.stderr[-280:]
    settings = (tmp_path / 'config/gptadmin.env').read_text().splitlines()
    assert 'PUBLIC_ORIGIN=' + origin in settings
    assert 'FRP_ENABLE=false' in settings


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('interrupted', [False, True])
@pytest.mark.parametrize('saved', [False, True])
def test_failed_activation_keeps_stopped_server_off(tmp_path, interrupted, saved):
    initial = 'INSTALL_HUB=true\nPUBLIC_ORIGIN=http://localhost:9001\n'
    if saved:
        configure(tmp_path, initial, managed=True)
        initial = (tmp_path / 'published.env').read_text()
    stopped = tmp_path / 'stopped'
    stopped.touch()
    if interrupted:
        (tmp_path / 'interrupt').touch()
    configure(tmp_path, initial, managed=True)
    if interrupted:
        assert not stopped.exists()
        env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}/bin:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
                   GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'))
        subprocess.run([sys.executable, str(CLI), '--user', 'tunnel', 'disable'], env=env, check=True, timeout=8)
    assert stopped.exists()
    if not interrupted:
        assert (tmp_path / 'config/gptadmin.env').read_text() == initial
    assert not (tmp_path / 'config/.reader-activation').exists()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
def test_failed_public_check_restores_local_issuer(tmp_path):
    initial = '# keep this file intact\nINSTALL_HUB=true\nTUNNEL_MODE=none\nPUBLIC_ORIGIN="https://localhost:9001"\n'
    configure(tmp_path, initial, managed=True, wrong_issuer=True)
    assert (tmp_path / 'config/gptadmin.env').read_bytes() == initial.encode()
    assert (tmp_path / 'applied').read_text() == 'PUBLIC_ORIGIN="https://localhost:9001"\n'
    events = (tmp_path / 'events').read_text()
    assert events.index('restart gptadmin-tunnel-frpc.service') < events.index('disable --now gptadmin-tunnel-frpc.service')
    assert not (tmp_path / 'config/frpc.toml').exists()
    assert not (tmp_path / '.config/systemd/user/gptadmin-tunnel-frpc.service').exists()
    assert (tmp_path / 'config/reader.key').is_file()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
def test_per_install_reader_address_survives_reenable(tmp_path):
    labels = []
    for name in ('first', 'second'):
        home = tmp_path / name
        doc = configure(home)
        assert doc['serverAddr'] == 'became.bezrabotnyi.com' and doc['serverPort'] == 443
        assert doc['transport']['protocol'] == 'wss'
        tls = doc['transport']['tls']
        assert tls['serverName'] == doc['serverAddr'] and Path(tls['trustedCaFile']).is_file()
        key = bytes.fromhex(doc['metadatas']['reader_key'])
        assert len(key) == 32
        label = 'u-' + hashlib.sha256(key).hexdigest()[:32]
        labels.append(label)
        proxy, = doc['proxies']
        assert proxy['subdomain'] == label and proxy['name'] == 'reader-' + label
        assert proxy['localIP'] == '127.0.0.1' and proxy['localPort'] == 9001
        assert list((home / 'config').glob('frpc*.toml')) == [home / 'config/frpc.toml']
        assert configure(home)['proxies'] == [proxy]
    assert labels[0] != labels[1]


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
def test_existing_private_endpoint_is_not_migrated(tmp_path):
    doc = configure(tmp_path, 'FRP_SERVER_ENDPOINTS=primary=relay.invalid:7000\nFRP_DOMAIN=example.org\nFRP_SUBDOMAIN=keep\n')
    assert doc['serverAddr'] == 'relay.invalid'
    assert doc['proxies'][0]['subdomain'] == 'keep'
    assert 'metadatas' not in doc


@pytest.mark.skipif(sys.platform != 'linux' or not shutil.which('prlimit'), reason='Linux file-size limit')
def test_interrupted_key_write_can_retry(tmp_path):
    config = tmp_path / 'config'
    config.mkdir()
    env = dict(HOME=str(tmp_path), PATH='/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(config))
    result = subprocess.run(['prlimit', '--fsize=16:16', '--', sys.executable, '-B', str(CLI),
                             '--user', 'tunnel', 'enable'], env=env, capture_output=True, timeout=10)
    assert result.returncode and b'File too large' in result.stderr
    assert not (config / 'reader.key').exists()
    configure(tmp_path)
    assert (config / 'reader.key').stat().st_size == 64


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('preinstalled', [False, True])
def test_failed_update_removes_only_new_hook_link(tmp_path, preinstalled):
    commands = tmp_path / 'commands'
    commands.mkdir()
    ctl = commands / 'systemctl'
    ctl.write_text('#!/bin/sh\nexit 0\n')
    ctl.chmod(0o700)
    hook = commands / 'bezhook'
    if preinstalled:
        target = tmp_path / 'install/bin/bezhook'
        target.parent.mkdir(parents=True)
        target.write_bytes(b'original')
        hook.symlink_to(target)
    config = tmp_path / 'config'
    config.mkdir()
    (config / 'gptadmin.env').write_text('INSTALL_HUB=false\nINSTALL_SHELLMCP=true\nHUB_URL=http://127.0.0.1:1\n')
    package = tmp_path / 'bezhands-ubuntu-x64-client.tar.gz'
    with tarfile.open(package, 'w:gz') as archive:
        archive.add(package_stub(tmp_path, 'bezhook'), 'bin/bezhook')
    (tmp_path / 'bezhands-release-matrix.json').write_text(json.dumps({
        'build_version': 1248, 'artifacts': [{'file': package.name, 'size': package.stat().st_size,
                                             'sha256': hashlib.sha256(package.read_bytes()).hexdigest()}]}))
    env = dict(HOME=str(tmp_path), PATH=f'{commands}:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_CLI_PATH=str(commands / 'gptadmin'),
               GPTADMIN_HOME=str(tmp_path / 'install'), GPTADMIN_CONFIG_DIR=str(config))
    result = subprocess.run([sys.executable, str(CLI), '--user', 'update', '--force', '--no-grepmesh',
                             '--pkg-shellmcp', str(package)], env=env, capture_output=True, timeout=15)
    assert result.returncode and b'Stopping installed' in result.stdout, result.stderr[-260:]
    assert hook.is_symlink() == preinstalled
    if preinstalled:
        assert hook.read_bytes() == b'original'


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('existing', ['absent', 'foreign', 'interrupted'])
@pytest.mark.parametrize('colocated', [False, True])
def test_packaged_hook_on_user_path(tmp_path, existing, colocated):
    commands = tmp_path / 'install/bin' if colocated else tmp_path / 'commands'
    commands.mkdir(parents=True)
    ctl = commands / 'systemctl'
    ctl.write_text('#!/bin/sh\nexit 77\n')
    ctl.chmod(0o700)
    if existing == 'interrupted':
        # Previous setup copied the binary but never published the command.
        target = tmp_path / 'install/bin' / ('.bezhook-managed' if colocated else 'bezhook')
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2('/bin/true', target)
    elif existing == 'foreign':
        foreign = tmp_path / 'foreign-bezhook'
        foreign.write_text('#!/bin/sh\necho "$@"\n')  # runs under any name, unlike uutils /bin/echo on CI runners
        foreign.chmod(0o755)
        if colocated:
            shutil.copy2(foreign, commands / 'bezhook')
        else:
            (commands / 'bezhook').symlink_to(foreign)
    package = tmp_path / 'full.tar.gz'
    installed = commands / 'gptadmin'
    shutil.copyfile(CLI, installed)
    legacy = tmp_path / 'legacy.py'
    legacy.write_text('def cmd_autoupdate(): pass\nraise SystemExit("old CLI cannot manage the reader tunnel")\n')
    with tarfile.open(package, 'w:gz') as archive:
        archive.add(legacy, 'cli/gptadmin.py')
        archive.add(package_stub(tmp_path, 'node'), 'bin/gptadmin-node')
        archive.add(package_stub(tmp_path, 'bezhook'), 'bin/bezhook')
    env = dict(HOME=str(tmp_path), PATH=f'{commands}:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_CLI_PATH=str(commands / 'gptadmin'),
               GPTADMIN_HOME=str(tmp_path / 'install'), GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'))
    result = subprocess.run([sys.executable, str(CLI), 'setup', '--user', '--silent', '--role', 'node',
                             '--no-grepmesh', '--no-browser-use', '--no-computer-use', '--tunnel', 'manual',
                             '--hub-url', 'https://example.invalid',
                             '--pkg-hub', package.as_uri()], env=env, capture_output=True, timeout=15)
    assert result.returncode != 0 and b'daemon-reload' in result.stderr
    assert subprocess.check_output(['bezhook', 'hello'], env=env) == (b'hello\n' if existing == 'foreign' else b'')
    assert installed.read_bytes() == CLI.read_bytes(), 'component downgraded the reader CLI'
