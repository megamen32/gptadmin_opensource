"""Continuous standby requests during real replacement and rollback in disposable Ubuntu."""
import hashlib
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request


def check_rollback():
    if socket.gethostname() != 'reader-ubuntu' or not Path('/run/reader-qa').is_file():
        raise RuntimeError('disposable reader guest only')
    config = Path.home() / '.config/gptadmin/gptadmin.env'
    cli = Path.home() / '.local/bin/bezhands'
    installed = cli.read_bytes()
    assert 'FRP_READER=1' in config.read_text().splitlines()
    assert 'QA_ACCEPTED=' not in config.read_text()
    with tempfile.TemporaryDirectory() as td:
        # Model an independent atomic settings write after the new server is running.
        curl = Path(td) / 'curl'
        curl.write_text('''#!/bin/sh
set -eu
case "$*" in
  *'/.well-known/oauth-authorization-server')
    file="$HOME/.config/gptadmin/gptadmin.env"
    if ! grep -q '^QA_ACCEPTED=' "$file"; then
        systemctl --user is-active --quiet gptadmin-hub.service
        umask 077
        { cat "$file"; echo QA_ACCEPTED=updated; } > "$file.qa"
        mv "$file.qa" "$file"
        touch "${0%/*}/accepted"
    fi
    exit 7 ;;
esac
exec /usr/bin/curl "$@"
''')
        curl.chmod(0o700)
        result = subprocess.run([cli, '--user', 'update', '--force'], capture_output=True,
                                env=dict(os.environ, PATH=td + ':' + os.environ['PATH']), timeout=240)
        output = result.stdout + result.stderr
        if not (Path(td) / 'accepted').exists():
            for marker in ('candidate gate:', 'Candidate gate passed', 'Stopping installed', 'local Hub health',
                           'manifest', 'Traceback', 'local ShellMCP', 'ERROR:', 'HTTP Error'):
                if marker.encode() in output:
                    print('QA: observed', marker)
            raise RuntimeError('update did not reach final validation')
        assert result.returncode and 'адрес FRP не прошёл проверку'.encode() in output
    assert cli.read_bytes() == installed, 'old runtime not restored'
    assert 'QA_ACCEPTED=updated' in config.read_text().splitlines(), 'accepted write lost'
    print('QA: restored previous CLI and retained concurrent settings after late failure')
    key = bytes.fromhex((config.parent / 'reader.key').read_text().strip())
    origin = 'https://u-' + hashlib.sha256(key).hexdigest()[:32] + '.t.became.bezrabotnyi.com'
    deadline = time.monotonic() + 45
    while time.monotonic() < deadline:
        try:
            with urllib.request.urlopen(origin + '/.well-known/oauth-authorization-server', timeout=5) as r:
                assert json.load(r)['issuer'] == origin
        except OSError:
            time.sleep(1)
            continue
        for unit in ('gptadmin-hub.service', 'gptadmin-tunnel-frpc.service'):
            subprocess.run(['systemctl', '--user', 'is-active', '--quiet', unit], check=True, timeout=5)
        print('QA: previous issuer reachable through active server and tunnel after rollback')
        return
    raise RuntimeError('public Reader did not recover after rollback')


def check_standby():
    if socket.gethostname() != 'reader-ubuntu' or not Path('/run/reader-qa').is_file():
        raise RuntimeError('disposable reader guest only')
    unit = Path.home() / '.config/systemd/user/gptadmin-hub-standby.service'
    ctl = ['systemctl', '--user']
    standby = Path.home() / 'standby-hub'
    nginx = Path.home() / 'nginx-qa/usr/sbin/nginx'
    assert standby.is_file() and nginx.is_file(), 'stage the candidate Hub and unpack nginx in the guest'
    with tempfile.TemporaryDirectory() as root:
        # Only the EnvironmentFile is shared. The standby has its own state.
        config = Path.home() / '.config/gptadmin/gptadmin.env'
        with unit.open('x') as f:
            f.write(f'''[Service]
EnvironmentFile={config}
WorkingDirectory={root}
ExecStart=/usr/bin/env GPTADMIN_HUB_HOST=127.0.0.1 GPTADMIN_HUB_PORT=19001 HUB_PORT=19001 GPTADMIN_HOME={root} GPTADMIN_CONFIG_DIR={root}/config GPTADMIN_ENV_FILE={config} GPTADMIN_OUTPUT_DIR={root}/outputs GPTADMIN_AUDIT_LOG={root}/audit.jsonl {standby}
''')
        try:
            subprocess.run(ctl + ['daemon-reload'], check=True)
            subprocess.run(ctl + ['start', unit.name], check=True)
            continuous_requests(nginx, check_rollback)
        finally:
            subprocess.run(ctl + ['stop', unit.name], check=True)
            unit.unlink()
            subprocess.run(ctl + ['daemon-reload'], check=True)


def continuous_requests(nginx, exercise):
    with tempfile.TemporaryDirectory() as root:
        with socket.socket() as sock:
            sock.bind(('127.0.0.1', 0))
            port = sock.getsockname()[1]
        proxy_config = Path(root) / 'nginx.conf'
        proxy_config.write_text(f'''pid {root}/nginx.pid;
error_log stderr;
events {{}}
http {{
    access_log off;
    client_body_temp_path {root}/body;
    proxy_temp_path {root}/proxy;
    fastcgi_temp_path {root}/fastcgi;
    uwsgi_temp_path {root}/uwsgi;
    scgi_temp_path {root}/scgi;
    upstream standby {{ server 127.0.0.1:19001; }}
    server {{ listen 127.0.0.1:{port}; location / {{ proxy_pass http://standby; }} }}
}}
''')
        def request():
            with urllib.request.urlopen(f'http://127.0.0.1:{port}/version', timeout=2) as response:
                assert 'env-directory-lock-v1' in json.load(response)['capabilities']

        stop = threading.Event()
        errors = []
        served = 0
        def monitor():
            nonlocal served
            while not stop.wait(0.1):
                try:
                    request()
                    served += 1
                except Exception as e:
                    errors.append(type(e).__name__)

        proxy = subprocess.Popen([nginx, '-p', root, '-c', proxy_config, '-g', 'daemon off;', '-e', 'stderr'])
        try:
            for _ in range(50):
                try:
                    request()
                    break
                except OSError:
                    time.sleep(.1)
            else:
                raise RuntimeError('standby fixture not serving')
            worker = threading.Thread(target=monitor)
            worker.start()
            try:
                exercise()
            finally:
                stop.set()
                worker.join()
            request()
            assert served and not errors, f'standby: {served} successful, {len(errors)} failed requests'
            print(f'QA: nginx to standby during {exercise.__name__}: {served} successful, zero failed')
        finally:
            proxy.terminate()
            proxy.wait(timeout=10)


def systemd_candidate(package):
    if not Path('/run/reader-qa').is_file() or Path('/etc/gptadmin').exists() or os.geteuid() != 0:
        raise RuntimeError('requires a clean disposable systemd fixture')
    cli = Path('/usr/local/bin/bezhands')
    subprocess.run([sys.executable, '/work/cli.py', '--system', 'setup', '--silent', '--hub',
                    '--tunnel', 'none', '--pkg-hub', package], stdout=subprocess.DEVNULL, check=True, timeout=180)
    update = [cli, '--system', 'update', '--force', '--pkg-hub', package]
    unit = 'gptadmin-hub.service'

    def replace_primary():
        subprocess.run(update, stdout=subprocess.DEVNULL, check=True, timeout=180)

    def rollback():
        # Fail the new primary exactly once. The restored primary must start normally.
        dropin = Path('/run/systemd/system') / (unit + '.d')
        dropin.mkdir(parents=True, exist_ok=True)
        fail = Path('/run/qa-fail-first-start')
        fail.touch()
        (dropin / 'qa.conf').write_text(f"[Service]\nExecStartPre=/bin/sh -c 'if test -f {fail}; then rm {fail}; exit 1; fi'\n")
        subprocess.run(['systemctl', 'daemon-reload'], check=True)
        with cli.open('ab') as out:
            out.write(b'\n# QA rollback marker\n')
        before = cli.read_bytes()
        result = subprocess.run(update, capture_output=True, timeout=180)
        assert result.returncode and not fail.exists(), 'did not reach primary replacement'
        assert cli.read_bytes() == before, 'failed to restore the previous CLI'

    for operation in (replace_primary, rollback):
        continuous_requests('nginx', operation)
        subprocess.run(['systemctl', 'is-active', '--quiet', unit], check=True)
        subprocess.run(['curl', '-fsS', '--retry', '5', '--retry-connrefused', '--max-time', '3',
                        'http://127.0.0.1:9001/version'], check=True, stdout=subprocess.DEVNULL)
    check_inactive_standby(update)


def check_inactive_standby(update):
    if not Path('/run/reader-qa').is_file():
        raise RuntimeError('disposable systemd fixture only')
    standby = 'gptadmin-hub-standby.service'
    subprocess.run(['systemctl', 'disable', '--now', standby], check=True, capture_output=True)
    subprocess.run(update, stdout=subprocess.DEVNULL, check=True, timeout=180)
    assert subprocess.run(['systemctl', 'is-active', standby], capture_output=True).stdout.strip() == b'inactive'
    assert subprocess.run(['systemctl', 'is-enabled', standby], capture_output=True).stdout.strip() == b'disabled'
    print('QA: inactive standby stayed inactive and disabled')


if __name__ == '__main__':
    if sys.argv[1:2] == ['--systemd-candidate']:
        systemd_candidate(sys.argv[2])
    else:
        check_standby()
