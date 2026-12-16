"""Check a fresh disposable reader guest after `disable` then `start` (not enable)."""
import hashlib
import json
from pathlib import Path
import socket
import subprocess
import time
from urllib.parse import urlencode
from urllib.request import build_opener, HTTPCookieProcessor, Request


def main():
    if socket.gethostname() != 'reader-ubuntu' or not Path('/run/reader-qa').is_file():
        raise RuntimeError('disposable reader guest only')
    config = Path.home() / '.config/gptadmin'
    env = dict(line.split('=', 1) for line in (config / 'gptadmin.env').read_text().splitlines() if '=' in line)
    key = bytes.fromhex((config / 'reader.key').read_text().strip())
    origin = 'https://u-' + hashlib.sha256(key).hexdigest()[:32] + '.t.became.bezrabotnyi.com'
    if env.get('HUB_PUBLIC_URL') != origin or env.get('GPTADMIN_AUTO_UPDATE') != 'true':
        raise RuntimeError('unexpected reader profile')
    if (Path.home() / '.config/systemd/user/gptadmin-auto-update.timer').exists():
        raise RuntimeError('expected no installed timer')

    service = 'gptadmin-auto-update.service'
    client = build_opener(HTTPCookieProcessor())
    with client.open(origin + '/admin/login', urlencode({'password': env['ADMIN_PASSWORD']}).encode(), timeout=15) as r:
        if not r.url.startswith(origin + '/admin/') or '/admin/login' in r.url or b'<script' not in r.read():
            raise RuntimeError('guest sign-in failed')
    since = f'@{time.time():.6f}'
    with client.open(Request(origin + '/admin/api/update', data=b'{}', headers={
            'Content-Type': 'application/json', 'Origin': origin}), timeout=15) as r:
        if r.status != 202 or json.load(r).get('status') != 'running':
            raise RuntimeError('manual update was not accepted')
    print('Manual update accepted by server')
    deadline = time.monotonic() + 45
    while time.monotonic() < deadline:
        logs = subprocess.check_output(['journalctl', '--user', '-u', service, '--since', since, '--no-pager',
                                        '-o', 'cat'], text=True, timeout=5)
        if 'skipping automatic update' in logs:
            raise RuntimeError('manual request was skipped')
        if 'already up to date:' in logs and 'latest build_version=' in logs:
            result = subprocess.check_output(['systemctl', '--user', 'show', service, '-p', 'Result',
                                              '-p', 'ActiveState', '-p', 'ExecMainStatus'], text=True, timeout=5)
            if {'Result=success', 'ActiveState=inactive', 'ExecMainStatus=0'} <= set(result.splitlines()):
                with client.open(origin + '/admin/api/overview', timeout=15) as response:
                    update = json.load(response)['update']
                if update['current']['status'] != 'idle' or update['last_result']['status'] != 'done':
                    raise RuntimeError('server did not record the completed update')
                result = update['last_result']
                if not result['from_version'] or result['from_version'] != result['to_version']:
                    raise RuntimeError('server did not report the current build')
                print('Installed service compared the published release and completed successfully')
                return
        time.sleep(0.5)
    raise RuntimeError('no completed current-release check after manual request')


if __name__ == '__main__':
    main()
