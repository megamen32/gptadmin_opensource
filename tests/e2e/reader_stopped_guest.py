"""Run inside a disposable Ubuntu VM after the public Reader installation."""
import errno
import hashlib
import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile
import time
import urllib.error
import urllib.request


CONFIG = Path.home() / '.config/gptadmin'
ENV = CONFIG / 'gptadmin.env'
SERVER = 'gptadmin-hub.service'
TUNNEL = 'gptadmin-tunnel-frpc.service'
CLI = [Path.home() / '.local/bin/bezhands', '--user', 'tunnel']
SYSTEMCTL = ['systemctl', '--user']


def settings():
    return dict(line.split('=', 1) for line in ENV.read_text().splitlines() if '=' in line)


def published(url):
    try:
        with urllib.request.urlopen(url + '/.well-known/oauth-authorization-server', timeout=5) as response:
            assert json.load(response)['issuer'] == url
            return True
    except urllib.error.HTTPError as error:
        if error.code != 404:
            raise
        return False


def assert_stopped(url, before):
    for unit in (SERVER, TUNNEL):
        state = subprocess.check_output(SYSTEMCTL + ['show', unit, '-p', 'ActiveState', '-p', 'MainPID'], text=True)
        assert {'ActiveState=inactive', 'MainPID=0'} <= set(state.splitlines()), unit
    with socket.socket() as probe:
        probe.settimeout(2)
        assert probe.connect_ex(('127.0.0.1', int(before['HUB_PORT']))) == errno.ECONNREFUSED
    assert not published(url), 'tunnel still published'
    after = settings()
    for field in ('PUBLIC_ORIGIN', 'HUB_PUBLIC_URL', 'MCP_RESOURCE', 'HUB_PORT'):
        assert after[field] == before[field], field
    assert not (CONFIG / '.reader-activation').exists()


def interrupt(url, fault):
    with subprocess.Popen(CLI + ['enable'], env=fault, stdout=subprocess.DEVNULL) as child:
        try:
            deadline = time.monotonic() + 30
            while child.poll() is None and time.monotonic() < deadline:
                if (CONFIG / '.reader-activation/record.json').exists() and published(url):
                    child.kill()
                    assert child.wait(timeout=5) == -9
                    return
                time.sleep(0.2)
            raise RuntimeError('activation was not observed before interruption')
        finally:
            if child.poll() is None:
                child.kill()


def main():
    if socket.gethostname() != 'reader-ubuntu' or not Path('/run/reader-qa').is_file():
        raise RuntimeError('disposable reader guest only')
    key = bytes.fromhex((CONFIG / 'reader.key').read_text().strip())
    url = 'https://u-' + hashlib.sha256(key).hexdigest()[:32] + '.t.became.bezrabotnyi.com'
    assert settings()['HUB_PUBLIC_URL'] == url and published(url)
    # Only the CLI fails to reach the issuer. The observer uses real HTTPS.
    fault = dict(os.environ, https_proxy='http://127.0.0.1:1', no_proxy='127.0.0.1,localhost')
    for saved in (True, False):
        if not saved:
            subprocess.run(CLI + ['disable'], check=True)
        subprocess.run(SYSTEMCTL + ['stop', TUNNEL, SERVER], check=True)
        before = settings()
        assert before['FRP_ENABLE'] == str(saved).lower()
        assert_stopped(url, before)
        original = ENV.read_bytes()
        result = subprocess.run(CLI + ['enable'], env=fault, capture_output=True, timeout=75)
        assert result.returncode == 1 and 'адрес FRP не прошёл проверку'.encode() in result.stderr
        assert_stopped(url, before)
        assert ENV.read_bytes() == original
        print('QA: issuer failure, inactive units, closed port, HTTPS 404, restored config; saved:', saved)
        interrupt(url, fault)
        subprocess.run(CLI + ['disable'], check=True, timeout=30)
        assert_stopped(url, before)
        print('QA: interrupted, recovered issuer, inactive units, closed port, HTTPS 404; saved:', saved)
        subprocess.run(CLI + ['enable'], check=True, timeout=75, stdout=subprocess.DEVNULL)
        assert published(url)
    print('QA: same issuer republished')
    interrupt(url, fault)
    # Fail issuer discovery only; release downloads and local health stay real.
    with tempfile.TemporaryDirectory() as root:
        curl = Path(root) / 'curl'
        curl.write_text('''#!/bin/sh
case "$*" in *'/.well-known/oauth-authorization-server') exit 7 ;; esac
exec /usr/bin/curl "$@"
''')
        curl.chmod(0o700)
        for action in (['auto-update', 'run'], ['update']):
            failed = subprocess.run(CLI[:2] + action, capture_output=True, timeout=120,
                                    env=dict(os.environ, PATH=root + ':' + os.environ['PATH']))
            assert failed.returncode and b'already up to date' not in failed.stdout
            assert 'адрес FRP не прошёл проверку'.encode() in failed.stderr
        print('QA: automatic and manual retries both refused an unverified issuer')
    result = subprocess.run(CLI[:2] + ['update'], capture_output=True, timeout=120)
    assert result.returncode == 0 and b'already up to date' in result.stdout
    assert not (CONFIG / '.reader-activation').exists()
    assert not (CONFIG / '.reader-resume').exists()
    assert published(url)
    print('QA: interrupted active profile recovered by current-version update')


if __name__ == '__main__':
    main()
