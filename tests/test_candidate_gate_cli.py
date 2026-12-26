"""The real update CLI rejects unreachable client origins without a traceback."""

import hashlib
import http.server
import json
import os
from pathlib import Path
import select
import shlex
import shutil
import socket
import subprocess
import sys
import tarfile
import threading
import pytest


ROOT = Path(__file__).resolve().parents[1]
CLI = Path(os.environ.get('GPTADMIN_TEST_CLI', ROOT / 'cli.py'))


def test_hub_update_selects_explicit_hub_archive_before_stopping(tmp_path):
    class Schema(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b'operationId: discover\noperationId: execute\n')

        def log_message(self, *_args):
            pass

    server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Schema)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        home, config = tmp_path / 'home', tmp_path / 'config'
        home.mkdir()
        config.mkdir()
        (config / 'gptadmin.env').write_text(
            'INSTALL_HUB=true\nINSTALL_SHELLMCP=false\n'
            f'TENANT_ORIGIN=http://127.0.0.1:{server.server_port}\n'
        )
        chosen, other = tmp_path / 'hub.tar.gz', tmp_path / 'all.tar.gz'
        with tarfile.open(chosen, 'w:gz'):
            pass
        other.write_bytes(b'wrong archive')
        (tmp_path / 'bezhands-release-matrix.json').write_text(json.dumps({
            'schema': 'gptadmin.release-matrix/v2', 'build_version': 1247,
            'artifacts': [{'file': p.name, 'sha256': hashlib.sha256(p.read_bytes()).hexdigest(),
                           'size': p.stat().st_size} for p in (chosen, other)],
        }))
        env = {**os.environ, 'HOME': str(home), 'GPTADMIN_USER_HOME': str(home),
               'GPTADMIN_HOME': str(tmp_path / 'install'), 'GPTADMIN_CONFIG_DIR': str(config),
               'GPTADMIN_INSTALL_MODE': 'user', 'NO_PROXY': '*', 'no_proxy': '*'}
        for key in ('HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'http_proxy', 'https_proxy', 'all_proxy',
                    'GPTADMIN_UPDATE_SKIP_MANIFEST', 'GPTADMIN_RELEASE_MATRIX_URL'):
            env.pop(key, None)
        result = subprocess.run([sys.executable, str(CLI), '--user', 'update', '--force',
                                 '--pkg-hub', str(chosen), '--pkg-all', str(other)],
                                env=env, capture_output=True, text=True, timeout=30)
        output = result.stdout + result.stderr
        assert result.returncode != 0
        assert 'candidate gate: downloaded package contains no Hub binary' in output, output
        assert 'Stopping installed Bez Hands services' not in output
    finally:
        server.shutdown()
        thread.join()
        server.server_close()


MAC_DRIVER = 'import runpy,sys,urllib.request;sys.platform="darwin";sys.argv.pop(0);runpy.run_path(sys.argv[0],run_name="__main__")'


@pytest.mark.skipif(sys.platform != 'linux', reason='isolated systemd fixture')
@pytest.mark.parametrize('other', ['disable', 'replaced', 'update', 'auto-update', 'rotate', 'launchd', 'systemd'])
def test_update_excludes_concurrent_install_changes(tmp_path, other):
    entered, release = threading.Event(), threading.Event()

    class HeldSchema(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            entered.set()
            release.wait(8)
            self.send_error(503)

        def log_message(self, *_args):
            pass

    commands = tmp_path / 'commands'
    commands.mkdir()
    ctl = commands / 'systemctl'
    ctl.write_text('#!/bin/sh\nexit 0\n')
    ctl.chmod(0o700)
    config = tmp_path / 'config'
    config.mkdir()
    settings = config / 'gptadmin.env'
    env = dict(HOME=str(tmp_path), PATH=f'{commands}:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_HOME=str(tmp_path / 'install'), GPTADMIN_CONFIG_DIR=str(config),
               GPTADMIN_INSTALL_MODE='user', NO_PROXY='*')
    package = tmp_path / 'full.tar.gz'
    package.write_bytes(b'candidate')
    (tmp_path / 'bezhands-release-matrix.json').write_text(json.dumps({
        'build_version': 1248, 'artifacts': [{'file': package.name, 'size': package.stat().st_size,
                                             'sha256': hashlib.sha256(package.read_bytes()).hexdigest()}]}))
    cli = [sys.executable, str(CLI), '--user']
    with http.server.ThreadingHTTPServer(('127.0.0.1', 0), HeldSchema) as server:
        # Disable the online version hint for the tunnel command.
        auto = 'true' if other not in ('update', 'auto-update', 'launchd', 'systemd') else 'false'
        settings.write_text(f'INSTALL_HUB=true\nINSTALL_SHELLMCP=false\nGPTADMIN_AUTO_UPDATE={auto}\n'
                            'FRP_ENABLE=true\nFRP_READER=1\nTUNNEL_MODE=frp\n'
                            f'TENANT_ORIGIN=http://127.0.0.1:{server.server_port}\n')
        threading.Thread(target=server.serve_forever, daemon=True).start()
        with subprocess.Popen(cli + ['update', '--force', '--pkg-hub', str(package)], env=env,
                              stdout=subprocess.PIPE, stderr=subprocess.STDOUT) as first:
            try:
                assert entered.wait(5), 'first updater did not reach the preflight'
                if other == 'rotate':
                    # An independent settings writer may commit while admission is pending.
                    settings.write_text(settings.read_text() + 'QA_ACCEPTED=updated\n')
                args = {'disable': ['tunnel', 'disable'], 'replaced': ['tunnel', 'disable'],
                        'rotate': ['rotate', 'shellmcp'], 'update': ['update', '--force', '--pkg-hub', str(package)],
                        'launchd': ['update', '--auto'], 'systemd': ['update', '--auto'],
                        'auto-update': ['auto-update', 'run']}[other]
                command = [sys.executable, '-c', MAC_DRIVER, str(CLI), '--user'] if other == 'launchd' else cli
                second = subprocess.Popen(command + args, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
                if other in ('disable', 'replaced', 'launchd', 'systemd'):
                    assert select.select([second.stdout], [], [], 5)[0], 'no contention notice'
                    assert b'Waiting for the current installation change' in second.stdout.readline()
                    assert second.poll() is None
                    assert 'FRP_ENABLE=true' in settings.read_text().splitlines()
                    if other == 'replaced':
                        # Replace the installation while disable is waiting on the old one.
                        config.rename(tmp_path / 'old')
                        config.mkdir()
                        replacement = b'FRP_ENABLE=true\nHUB_PORT=17173\n# replacement installation\n'
                        settings.write_bytes(replacement)
                else:
                    second.wait(timeout=5)
            finally:
                release.set()
                server.shutdown()
            output = first.communicate(timeout=10)[0]
            assert first.returncode != 0 and b'candidate gate:' in output
            if other == 'rotate':
                assert 'QA_ACCEPTED=updated' in settings.read_text().splitlines()
            output = second.communicate(timeout=10)[0]
            if other == 'disable':
                assert second.returncode == 0 and b'Tunnel disabled.' in output
                assert 'FRP_ENABLE=false' in settings.read_text().splitlines()
            elif other == 'replaced':
                assert second.returncode != 0 and b'installation changed' in output.lower()
                assert settings.read_bytes() == replacement
            elif other in ('launchd', 'systemd'):
                assert second.returncode == 0 and b'skipping automatic update' in output
            else:
                assert second.returncode != 0 and b'busy' in output.lower()


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('trigger', ['timer', 'timer-replaced', 'server', 'node-disabled'])
def test_queued_systemd_update_respects_global_disable(tmp_path, trigger):
    import fcntl

    units = tmp_path / '.config/systemd/user'
    units.mkdir(parents=True)
    (units / 'shellmcp.service').touch()
    settings = tmp_path / 'gptadmin.env'
    settings.write_text('INSTALL_HUB=false\nINSTALL_SHELLMCP=true\nGPTADMIN_AUTO_UPDATE=true\n')
    ctl = tmp_path / 'systemctl'
    ctl.write_text('''#!/bin/sh
case "$*" in
    *"disable --now shellmcp.service") echo stopping; read -r resume ;;
esac
''')
    ctl.chmod(0o700)
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_CONFIG_DIR=str(tmp_path), GPTADMIN_HOME=str(tmp_path / 'install'))
    cli = [sys.executable, str(CLI), '--user']
    package = tmp_path / 'bezhands-ubuntu-x64-client.tar.gz'
    with tarfile.open(package, 'w:gz') as archive:
        archive.add('/bin/true', 'bin/shellmcp')
    artifact = dict(file=package.name, size=package.stat().st_size, sha256=hashlib.sha256(package.read_bytes()).hexdigest())
    (tmp_path / 'bezhands-release-matrix.json').write_text(json.dumps(dict(build_version=1247, artifacts=[artifact])))
    install = tmp_path / 'install'
    install.mkdir()
    (install / 'gptadmin_installed_build.json').write_text(json.dumps(dict(build_version=1247, **artifact)))
    subprocess.run(cli + ['auto-update', 'enable'], env=env, check=True, timeout=8)
    def directive(unit, key):
        return next(line.split('=', 1)[1] for line in (units / unit).read_text().splitlines()
                    if line.startswith(key + '='))
    def command(unit):
        args = shlex.split(directive(unit, 'ExecStart'))
        return [sys.executable, str(CLI), *args[1:], '--pkg-shellmcp', str(package)]
    manual_update = command('gptadmin-auto-update.service')
    timer_update = command(directive('gptadmin-auto-update.timer', 'Unit'))
    state = install / 'update_state.json'
    running = {'current': {'status': 'running'}, 'last_result': {'started_at': 123}}
    state.write_text(json.dumps(running))
    if trigger == 'timer-replaced':
        timer = units / 'gptadmin-auto-update.timer'
        lock = os.open(tmp_path, os.O_RDONLY)
        try:
            fcntl.flock(lock, fcntl.LOCK_EX)
            queued = subprocess.Popen(timer_update, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
            assert select.select([queued.stdout], [], [], 5)[0]
            assert b'Waiting for the current installation change' in queued.stdout.readline()
            contents = timer.read_bytes()
            timer.unlink()
            timer.write_bytes(contents)
        finally:
            os.close(lock)
        output = queued.communicate(timeout=8)[0]
        assert queued.returncode == 0 and b'skipping automatic update' in output
        assert b'already up to date' not in output
        assert json.loads(state.read_text()) == running
        return
    update = timer_update if trigger == 'timer' else manual_update
    with subprocess.Popen(cli + ['disable'], env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE) as disable:
        try:
            assert select.select([disable.stdout], [], [], 5)[0] and disable.stdout.readline() == b'stopping\n'
            queued = subprocess.Popen(update, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
            assert select.select([queued.stdout], [], [], 5)[0]
            assert b'Waiting for the current installation change' in queued.stdout.readline()
            if trigger != 'timer':
                # A second server request cannot replace this queued one.
                with (install / 'update.lock').open('a') as lock, pytest.raises(BlockingIOError):
                    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            if trigger == 'node-disabled':
                settings.write_text(settings.read_text().replace('GPTADMIN_AUTO_UPDATE=true', 'GPTADMIN_AUTO_UPDATE=false'))
        finally:
            disable.communicate(b'continue\n', timeout=8)
    assert disable.returncode == 0 and not (units / 'gptadmin-auto-update.timer').exists()
    output = queued.communicate(timeout=8)[0]
    if trigger == 'node-disabled':
        assert b'already up to date' not in output and b'disabled' in output, output
        finished = json.loads(state.read_text())
        assert finished['current']['status'] == 'idle' and finished['last_result']['status'] == 'error'
        assert 'disabled' in finished['last_result']['message']
        return
    assert queued.returncode == 0, output
    if trigger == 'timer':
        assert b'skipping automatic update' in output, output
        assert json.loads(state.read_text()) == running
    else:
        assert b'already up to date' in output and b'latest build_version=1247' in output, output
        finished = json.loads(state.read_text())
        assert finished['current']['status'] == 'idle' and finished['last_result']['status'] == 'done'
        assert finished['last_result']['started_at'] == 123
    assert 'GPTADMIN_AUTO_UPDATE=true' in settings.read_text()  # enable restores the user's preference

    # After start (not enable) the Hub's manual button must still work.
    subprocess.run(cli + ['start'], env=env, check=True, timeout=8)
    manual = subprocess.run(manual_update, env=env, capture_output=True, timeout=8, check=True)
    assert b'already up to date' in manual.stdout and b'latest build_version=1247' in manual.stdout
    state.write_text(json.dumps(running))
    package.unlink()
    (tmp_path / 'bezhands-release-matrix.json').unlink()
    failed = subprocess.run(manual_update, env=env, capture_output=True, timeout=8)
    assert failed.returncode != 0
    finished = json.loads(state.read_text())
    assert finished['current']['status'] == 'idle' and finished['last_result']['status'] == 'error'


@pytest.mark.skipif(sys.platform != 'linux', reason='isolated launchctl adapter fixture')
@pytest.mark.parametrize('action', [['auto-update', 'enable'], ['enable']])
@pytest.mark.parametrize('outcome', ['started', 'timeout', 'error'])
def test_macos_immediate_update_dispatch_protects_installation(tmp_path, action, outcome):
    config = tmp_path / 'config'
    config.mkdir()
    (config / 'gptadmin.env').write_text('GPTADMIN_AUTO_UPDATE=true\n')
    launchctl = tmp_path / 'launchctl'
    launchctl.write_text(f'''#!{sys.executable}
import fcntl, os, sys, time
from pathlib import Path
if sys.argv[1] == 'kickstart' and 'update' in sys.argv[-1]:
    fd = os.open(os.environ['GPTADMIN_CONFIG_DIR'], os.O_RDONLY)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        pass
    else:
        sys.exit('installation can be replaced before launchd gets the request')
    with (Path.home() / 'started').open('a') as out:
        out.write('started\\n')
    if os.environ['QA_KICKSTART'] == 'timeout':
        time.sleep(5)
    if os.environ['QA_KICKSTART'] == 'error':
        sys.exit(17)
''')
    launchctl.chmod(0o700)
    env = dict(HOME=str(tmp_path), PATH=f'{tmp_path}:/usr/bin:/bin', GPTADMIN_USER_HOME=str(tmp_path),
               GPTADMIN_HOME=str(tmp_path / 'install'), GPTADMIN_CONFIG_DIR=str(config),
               GPTADMIN_INSTALL_MODE='user', GPTADMIN_LAUNCHCTL_KICKSTART_TIMEOUT='1', QA_KICKSTART=outcome)
    result = subprocess.run([sys.executable, '-c', MAC_DRIVER, str(CLI), '--user', *action], env=env,
                            capture_output=True, timeout=20)
    assert result.returncode == 0, result.stderr
    assert (tmp_path / 'started').read_text() == 'started\n'
    assert 'GPTADMIN_AUTO_UPDATE=true' in (config / 'gptadmin.env').read_text().splitlines()
    assert (b'immediate update not confirmed' in result.stderr) == (outcome != 'started')
    assert b'Traceback' not in result.stderr


def test_update_reports_unresolvable_client_origin_before_stopping_hub(tmp_path):
    home = tmp_path / 'home'
    config = tmp_path / 'config'
    home.mkdir()
    config.mkdir()
    (config / 'gptadmin.env').write_text(
        'INSTALL_HUB=true\nINSTALL_SHELLMCP=false\n'
        'TENANT_ORIGIN=http://127.0.0.999:1234\n'
        'HUB_URL=http://127.0.0.1:9999\n'
    )
    package = tmp_path / 'full.tar.gz'
    package.write_bytes(b'isolated candidate fixture')
    (tmp_path / 'bezhands-release-matrix.json').write_text(json.dumps({
        'schema': 'gptadmin.release-matrix/v2', 'build_version': 1247,
        'artifacts': [{'file': package.name, 'sha256': hashlib.sha256(package.read_bytes()).hexdigest(),
                       'size': package.stat().st_size}],
    }))
    env = {**os.environ, 'HOME': str(home), 'GPTADMIN_USER_HOME': str(home),
           'GPTADMIN_HOME': str(tmp_path / 'install'), 'GPTADMIN_CONFIG_DIR': str(config),
           'GPTADMIN_INSTALL_MODE': 'user', 'NO_PROXY': '*', 'no_proxy': '*'}
    for key in ('HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'http_proxy', 'https_proxy', 'all_proxy',
                'GPTADMIN_UPDATE_SKIP_MANIFEST', 'GPTADMIN_RELEASE_MATRIX_URL'):
        env.pop(key, None)
    result = subprocess.run([sys.executable, str(CLI), '--user', 'update', '--force',
                             '--pkg-hub', str(package)], env=env, capture_output=True,
                            text=True, timeout=30)
    output = result.stdout + result.stderr
    assert result.returncode != 0
    assert '[Update] black-box testing downloaded Hub before restart' in output
    assert 'candidate gate:' in output and 'client' in output and 'check' in output.lower()
    assert 'Traceback' not in output
    assert 'Stopping installed Bez Hands services' not in output


@pytest.mark.parametrize('public, local', [('refused', 'serving'), ('silent', 'serving'), ('gateway_error', 'serving'),
                                           ('refused', 'broken'), ('refused', 'node')])
def test_update_survives_public_address_that_was_already_down(tmp_path, public, local):
    """A dead tunnel must not pin an otherwise healthy installation to an old build."""
    class Hub(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            if self.server is relay:
                return self.send_error(502)
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b'broken' if local == 'broken' else b'operationId: discover\noperationId: execute\n')

        def log_message(self, *_args):
            pass

    package = tmp_path / 'full.tar.gz'
    with tarfile.open(package, 'w:gz'):
        pass
    (tmp_path / 'bezhands-release-matrix.json').write_text(json.dumps({
        'schema': 'gptadmin.release-matrix/v2', 'build_version': 1247,
        'artifacts': [{'file': package.name, 'sha256': hashlib.sha256(package.read_bytes()).hexdigest(),
                       'size': package.stat().st_size}]}))
    with http.server.ThreadingHTTPServer(('127.0.0.1', 0), Hub) as hub, \
            http.server.ThreadingHTTPServer(('127.0.0.1', 0), Hub) as relay, socket.socket() as silent:
        # Accepts connections and never answers, like a relay whose client is gone.
        silent.bind(('127.0.0.1', 0))
        silent.listen()
        for server in (hub, relay):
            threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            origin = {'refused': 'http://127.0.0.1:1', 'silent': f'http://127.0.0.1:{silent.getsockname()[1]}',
                      'gateway_error': f'http://127.0.0.1:{relay.server_port}'}[public]
            config = tmp_path / 'config'
            config.mkdir()
            (config / 'gptadmin.env').write_text(
                'INSTALL_HUB=true\nINSTALL_SHELLMCP=false\n' + ('GPTADMIN_INSTALL_ROLE=node\n' if local == 'node' else '')
                + f'HUB_PORT={hub.server_port}\nPUBLIC_ORIGIN={origin}\nHUB_PUBLIC_URL={origin}\n')
            env = dict(PATH=os.environ['PATH'], HOME=str(tmp_path), GPTADMIN_USER_HOME=str(tmp_path),
                       GPTADMIN_HOME=str(tmp_path / 'install'), GPTADMIN_CONFIG_DIR=str(config),
                       GPTADMIN_INSTALL_MODE='user', NO_PROXY='*', no_proxy='*')
            result = subprocess.run([sys.executable, str(CLI), '--user', 'update', '--force',
                                     '--pkg-hub', str(package)], env=env, capture_output=True, text=True, timeout=40)
        finally:
            hub.shutdown()
            relay.shutdown()
    output = result.stdout + result.stderr
    passed_public_check = 'candidate gate: downloaded package contains no Hub binary' in output
    assert passed_public_check == (local == 'serving'), output
    assert ('did not answer before the update' in output) == (local == 'serving'), output
    assert result.returncode != 0 and 'Stopping installed Bez Hands services' not in output


@pytest.mark.parametrize('available_origin', ['hub', 'issuer', 'bad_issuer', 'http_error', 'bad_encoding', 'pinned'])
def test_node_update_probes_configured_hub_not_unresolvable_issuer(tmp_path, available_origin):
    class Schema(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            client = self.headers.get('Host', '').startswith('localhost:')
            self.send_response(404 if client and available_origin == 'http_error' else 200 if self.path == '/actions/openapi.yaml' else 404)
            self.end_headers()
            self.wfile.write(b'\xff' if client and available_origin == 'bad_encoding' else b'invalid schema' if client else b'operationId: discover\noperationId: execute\n')

        def log_message(self, *_args):
            pass

    server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Schema)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        home, config = tmp_path / 'home', tmp_path / 'config'
        home.mkdir()
        config.mkdir()
        base = f'http://127.0.0.1:{server.server_port}'
        hub = base.replace('127.0.0.1', 'writer.invalid') if available_origin == 'pinned' else base
        pin = 'GPTADMIN_NODE_WRITER_CONNECT_TO=127.0.0.1\n' if available_origin == 'pinned' else ''
        (config / 'gptadmin.env').write_text(
            'GPTADMIN_INSTALL_ROLE=node\nINSTALL_HUB=true\nINSTALL_SHELLMCP=false\n'
            'TUNNEL_MODE=manual\nFRP_ENABLE=false\n'
            f'{pin}'
            f'PUBLIC_ORIGIN={base.replace("127.0.0.1", "localhost") if available_origin in ("bad_issuer", "http_error", "bad_encoding") else base if available_origin == "issuer" else "http://127.0.0.1:1"}\n'
            f'HUB_PUBLIC_URL={hub if available_origin != "issuer" else "http://127.0.0.1:1"}\n'
            f'HUB_URL={base if available_origin != "issuer" else "http://127.0.0.1:1"}\n'
        )
        package = tmp_path / 'full.tar.gz'
        with tarfile.open(package, 'w:gz'):
            pass
        (tmp_path / 'bezhands-release-matrix.json').write_text(json.dumps({
            'schema': 'gptadmin.release-matrix/v2', 'build_version': 1247,
            'artifacts': [{'file': package.name, 'sha256': hashlib.sha256(package.read_bytes()).hexdigest(),
                           'size': package.stat().st_size}],
        }))
        env = {**os.environ, 'HOME': str(home), 'GPTADMIN_USER_HOME': str(home),
               'GPTADMIN_HOME': str(tmp_path / 'install'), 'GPTADMIN_CONFIG_DIR': str(config),
               'GPTADMIN_INSTALL_MODE': 'user', 'NO_PROXY': '*', 'no_proxy': '*'}
        for key in ('HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'http_proxy', 'https_proxy', 'all_proxy',
                    'GPTADMIN_UPDATE_SKIP_MANIFEST', 'GPTADMIN_RELEASE_MATRIX_URL'):
            env.pop(key, None)
        result = subprocess.run([sys.executable, str(CLI), '--user', 'update', '--force',
                                 '--pkg-hub', str(package)], env=env, capture_output=True,
                                text=True, timeout=30)
        output = result.stdout + result.stderr
        assert result.returncode != 0
        expected = 'candidate gate: downloaded package contains no Hub binary' if available_origin in ('hub', 'issuer', 'pinned') else 'candidate gate:'
        assert expected in output, output
        if available_origin not in ('hub', 'issuer', 'pinned'):
            assert 'downloaded package contains no Hub binary' not in output
        assert 'Stopping installed Bez Hands services' not in output
    finally:
        server.shutdown()
        thread.join()
        server.server_close()


def _node_candidate(tmp_path, binary='gptadmin-node'):
    root = ROOT
    package = tmp_path / 'full.tar.gz'
    official = os.environ.get('GPTADMIN_TEST_FULL_PACKAGE')
    if official:
        shutil.copyfile(official, package)
    else:
        payload = tmp_path / 'payload'
        (payload / 'bin').mkdir(parents=True)
        subprocess.run(['go', 'build', '-o', str(payload / 'bin' / binary), './cmd/' + binary],
                       cwd=root / 'go-hub', check=True, timeout=180)
        (payload / 'public').mkdir()
        (payload / 'public/openapi.yaml').write_bytes((root / 'public/openapi.yaml').read_bytes())
        with tarfile.open(package, 'w:gz') as archive:
            archive.add(payload / 'bin', arcname='bin')
            archive.add(payload / 'public', arcname='public')
    (tmp_path / 'bezhands-release-matrix.json').write_text(json.dumps({
        'schema': 'gptadmin.release-matrix/v2', 'build_version': 1247,
        'artifacts': [{'file': package.name, 'sha256': hashlib.sha256(package.read_bytes()).hexdigest(),
                       'size': package.stat().st_size}],
    }))

    with tarfile.open(package, 'r:gz') as archive:
        schema_member = next(member for member in archive.getmembers()
                             if member.name.lstrip('./') == 'public/openapi.yaml')
        schema_bytes = archive.extractfile(schema_member).read()
    return package, schema_bytes


def _fixture_reader(schema, identity, events, cancel_status=200, markers=None):
    """A running reader Hub; with ``markers`` it really returns the verification marker."""
    class Reader(http.server.BaseHTTPRequestHandler):
        def reply(self, data, status=200):
            self.send_response(status)
            self.send_header('Content-Type', 'text/yaml' if isinstance(data, bytes) else 'application/json')
            self.end_headers()
            self.wfile.write(data if isinstance(data, bytes) else json.dumps(data).encode())

        def do_GET(self):
            if self.path == '/version':
                return self.reply(dict(ok=True, name='gptadmin-go-hub', build_version='1246'))
            if self.path == '/healthz':
                return self.reply(dict(ok=True, role='reader', local_executor_gate_supported=True))
            if self.path.startswith('/mcp-relay/servers'):
                return self.reply(dict(context='qa', instructions='qa', servers=[dict(status='online', meta=identity)]))
            if self.path == '/admin/api/tasks/check':
                events.append('receipt')
                result = dict(returncode=0, stdout=(markers or ['wrong marker'])[-1])
                return self.reply(dict(taskId='check', status='completed', result={
                    'structuredContent': {'response': {'structuredContent': {'result': result}}}}))
            self.reply(schema)

        def do_POST(self):
            body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
            if self.path == '/admin/api/node/drain':
                events.append(body['action'])
                if body['action'] == 'cancel':
                    return self.reply({}, cancel_status)
                return self.reply(dict(local_executor_gate=True, draining='begin' in events, ready_to_stop=True))
            if self.path == '/mcp-relay/call':
                events.append('call')
                if markers is not None:
                    markers.append(body['arguments']['cmd'].split("'")[1])
                return self.reply(dict(task_id='check'))
            self.reply({}, 404)

        def log_message(self, *_args):
            pass

    return Reader


@pytest.mark.parametrize('mode, cancel_status', [('auto', 200), ('auto', 503), ('manual', 503)])
def test_update_keeps_verification_failure_after_rollback(tmp_path, mode, cancel_status):
    package, schema = _node_candidate(tmp_path)
    identity = dict(name='fixture', server_id='local', public_key='test', fingerprint='pin')
    events = []

    Reader = _fixture_reader(schema, identity, events, cancel_status)
    with http.server.ThreadingHTTPServer(('127.0.0.1', 0), Reader) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            base = f'http://127.0.0.1:{server.server_port}'
            config = tmp_path / 'config'
            config.mkdir()
            (config / 'shellmcp_identity.json').write_text(json.dumps(identity))
            (config / 'gptadmin.env').write_text(
                'GPTADMIN_INSTALL_ROLE=node\nINSTALL_HUB=true\nINSTALL_SHELLMCP=false\n'
                'GPTADMIN_AUTH_MODE=reader\nCTL_TOKEN=fixture-local-control\nTUNNEL_MODE=manual\nFRP_ENABLE=false\n'
                'OAUTH_CLIENT_SECRET=isolated-test-signing-secret-not-real\n'
                f'HUB_PORT={server.server_port}\nHUB_PUBLIC_URL={base}\nHUB_URL={base}\nPUBLIC_ORIGIN={base}\n')
            node = tmp_path / 'install/bin/gptadmin-node'
            node.parent.mkdir(parents=True)
            node.write_bytes(b'previous')
            for name in ('systemctl', 'launchctl'):
                tool = tmp_path / name
                tool.write_text('#!/bin/sh\nexit 0\n')
                tool.chmod(0o700)
            env = dict(PATH=str(tmp_path) + ':' + os.environ['PATH'], HOME=str(tmp_path),
                       GPTADMIN_HOME=str(node.parent.parent), GPTADMIN_CONFIG_DIR=str(config),
                       GPTADMIN_INSTALL_MODE='user', NO_PROXY='*')
            cmd = [sys.executable, str(CLI), '--user', 'update', '--force', '--pkg-hub', str(package)]
            if mode == 'auto':
                cmd.append('--auto')
            result = subprocess.run(cmd, env=env, capture_output=True, text=True, timeout=60)
        finally:
            server.shutdown()
            thread.join()
    output = result.stdout + result.stderr
    assert result.returncode != 0 and 'updated in-place' not in output
    assert events[-3:] == ['call', 'receipt', 'cancel'] and events.count('call') == 1, output
    assert node.read_bytes() == b'previous'
    assert 'fixture-local-control' not in output
    assert ('writer fence release unverified' in output) == (cancel_status == 503)
    assert 'reader executor did not return its verification marker' in output, output


@pytest.mark.skipif(sys.platform != 'linux', reason='systemd fixture')
@pytest.mark.parametrize('role, before', [('node', 'down'), ('node', 'up'), ('', 'down')])
def test_reader_update_blames_the_new_build_only_for_an_address_it_broke(tmp_path, role, before):
    package, schema = _node_candidate(tmp_path, 'gptadmin-node' if role else 'gptadmin-hub')
    identity = dict(name='fixture', server_id='local', public_key='test', fingerprint='pin')
    RunningHub = _fixture_reader(schema, identity, [], markers=[])
    key = 'ab' * 32
    label = 'u-' + hashlib.sha256(bytes.fromhex(key)).hexdigest()[:32]
    origin = f'https://{label}.t.became.bezrabotnyi.com'
    config, commands = tmp_path / 'config', tmp_path / 'commands'
    installed = tmp_path / 'install/bin' / ('gptadmin-node' if role else 'gptadmin_hub')
    units = tmp_path / '.config/systemd/user'
    for directory in (config, commands, installed.parent, units):
        directory.mkdir(parents=True)
    (config / 'reader.key').write_text(key)
    (config / 'shellmcp_identity.json').write_text(json.dumps(identity))
    installed.write_bytes(b'previous')
    (units / 'gptadmin-hub.service').touch()
    # The relay answers nobody after the update; the restarted Hub is healthy.
    for name, body in (('systemctl', 'exit 0'), ('frpc', 'exit 0'), ('curl', '''case "$*" in
  *oauth-authorization-server*) exit 28 ;;
  *) echo '{"ok":true,"name":"gptadmin_hub"}' ;;
esac''')):
        (commands / name).write_text('#!/bin/sh\n' + body + '\n')
        (commands / name).chmod(0o700)
    with http.server.ThreadingHTTPServer(('127.0.0.1', 0), RunningHub) as hub:
        threading.Thread(target=hub.serve_forever, daemon=True).start()
        try:
            local = f'http://127.0.0.1:{hub.server_port}'
            (config / 'gptadmin.env').write_text(
                'INSTALL_HUB=true\nINSTALL_SHELLMCP=false\nTUNNEL_MODE=frp\nFRP_ENABLE=true\nFRP_READER=1\n'
                f'FRP_DOMAIN=t.became.bezrabotnyi.com\nFRP_SUBDOMAIN={label}\n'
                'OAUTH_CLIENT_SECRET=isolated-test-signing-secret-not-real\n'
                f'HUB_PORT={hub.server_port}\nHUB_PUBLIC_URL={origin}\n'
                f'GPTADMIN_LEGACY_PUBLIC_ORIGINS={local if before == "up" else origin}\n'
                + ('GPTADMIN_INSTALL_ROLE=node\nGPTADMIN_AUTH_MODE=reader\nCTL_TOKEN=fixture-local-control\n'
                   'PUBLIC_ORIGIN=https://writer.invalid\nMCP_RESOURCE=https://writer.invalid\n' if role else
                   f'PUBLIC_ORIGIN={origin}\nMCP_RESOURCE={origin}\n'))
            # A closed proxy port keeps the public address down without touching the network.
            env = dict(PATH=f'{commands}:{os.environ["PATH"]}', HOME=str(tmp_path), GPTADMIN_USER_HOME=str(tmp_path),
                       GPTADMIN_HOME=str(tmp_path / 'install'), GPTADMIN_CONFIG_DIR=str(config),
                       GPTADMIN_INSTALL_MODE='user', HTTPS_PROXY='http://127.0.0.1:1', NO_PROXY='127.0.0.1')
            result = subprocess.run([sys.executable, str(CLI), '--user', 'update', '--force', '--no-grepmesh',
                                     '--pkg-hub', str(package)], env=env, capture_output=True, text=True, timeout=90)
        finally:
            hub.shutdown()
    output = result.stdout + result.stderr
    if before == 'down':
        assert result.returncode == 0 and 'Bez Hands updated in-place.' in output, output
        assert 'адрес FRP не отвечал до обновления' in output
        assert installed.read_bytes() != b'previous'
    else:
        assert result.returncode != 0 and 'адрес FRP не прошёл проверку' in output, output
        assert installed.read_bytes() == b'previous'


def test_real_node_candidate_with_unreachable_issuer(tmp_path):
    package, schema_bytes = _node_candidate(tmp_path)

    class Schema(http.server.BaseHTTPRequestHandler):
        valid = True

        def do_GET(self):
            self.send_response(200)
            self.end_headers()
            self.wfile.write(schema_bytes if self.valid else b'invalid schema')

        def log_message(self, *_args):
            pass

    server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Schema)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        home, config = tmp_path / 'home', tmp_path / 'config'
        home.mkdir()
        config.mkdir()
        (config / 'ordered-mesh').mkdir()
        (config / 'ordered.json').write_text('not a candidate roster')
        registry = {'agents': {'shell:installer-candidate': {'meta': {'server_id': 'previous-rehearsal'}}}}
        (config / 'registry_state.json').write_text(json.dumps(registry))
        for path in ('ordered-mesh/core.sock', 'diagnostic.sock'):
            with socket.socket(socket.AF_UNIX) as listener:
                listener.bind(str(config / path))
                assert (config / path).is_socket()
        base = f'http://127.0.0.1:{server.server_port}'
        (config / 'gptadmin.env').write_text(
            'GPTADMIN_INSTALL_ROLE=node\nINSTALL_HUB=true\nINSTALL_SHELLMCP=false\n'
            'TUNNEL_MODE=manual\nFRP_ENABLE=false\n'
            'PUBLIC_ORIGIN=https://issuer.invalid\nMCP_RESOURCE=https://issuer.invalid\n'
            'OAUTH_CLIENT_SECRET=isolated-test-signing-secret-not-real\n'
            f'HUB_PUBLIC_URL={base}\nHUB_URL={base}\n'
        )
        tools = tmp_path / 'tools'
        tools.mkdir()
        (tools / 'systemctl').write_text('#!/bin/sh\nexit 1\n')
        (tools / 'systemctl').chmod(0o755)
        (tools / 'launchctl').write_text('#!/bin/sh\nkill -TERM "$PPID"\nexit 1\n')
        (tools / 'launchctl').chmod(0o755)
        env = {'PATH': str(tools) + ':' + os.environ['PATH'], 'HOME': str(home),
               'GPTADMIN_USER_HOME': str(home), 'GPTADMIN_HOME': str(tmp_path / 'install'),
               'GPTADMIN_CONFIG_DIR': str(config), 'GPTADMIN_INSTALL_MODE': 'user',
               'NO_PROXY': '*', 'no_proxy': '*', 'PYTHONUNBUFFERED': '1',
               'GPTADMIN_SERVICE_SUFFIX': '.candidatefixture'}
        result = subprocess.run([sys.executable, str(CLI), '--user', 'update', '--force',
                                 '--pkg-hub', str(package)], env=env, capture_output=True,
                                text=True, timeout=90)
        output = result.stdout + result.stderr
        assert 'Candidate gate passed via https://issuer.invalid (hub)' in output, output
        assert (config / 'ordered-mesh/core.sock').is_socket()
        assert (config / 'ordered.json').read_text() == 'not a candidate roster'
        assert json.loads((config / 'registry_state.json').read_text()) == registry
        Schema.valid = False
        rejected = subprocess.run([sys.executable, str(CLI), '--user', 'update', '--force',
                                   '--pkg-hub', str(package)], env=env, capture_output=True,
                                  text=True, timeout=90)
        output = rejected.stdout + rejected.stderr
        assert rejected.returncode != 0
        assert 'candidate gate: client OpenAPI does not document discover/execute' in output
        assert 'Stopping installed Bez Hands services' not in output
    finally:
        server.shutdown()
        thread.join()
        server.server_close()
