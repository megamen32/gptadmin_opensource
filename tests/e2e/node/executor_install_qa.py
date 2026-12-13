#!/usr/bin/env python3
"""Disposable runner: install the public executor and run one command via HTTPS."""
from contextlib import ExitStack
import os
from pathlib import Path
import select
import socket
import socketserver
import ssl
import subprocess
import sys
import tempfile
import threading
import time

from topology_fixture import Hub, command, secret, wait
import json
import pty
import signal
from types import SimpleNamespace
from urllib.request import urlopen


def interactive(origin, cert):
    # Literal clipboard captured from the candidate and the live Unix landing.
    line = 'curl -s https://became.bezrabotnyi.com/install.sh | bash'
    prompts = [('Ваш выбор', '3' if sys.platform == 'darwin' else '2'),
               ('Введите публичный HTTPS URL', origin), ('Включить автообновление', 'n')]
    pid, fd = pty.fork()
    if not pid:
        os.execl('/bin/bash', 'bash', '-o', 'pipefail', '-c', line)
    output = b''
    deadline = time.monotonic() + 240
    while time.monotonic() < deadline:
        if not select.select([fd], [], [], 1)[0]:
            continue
        try:
            chunk = os.read(fd, 8192)
        except OSError:
            break
        if not chunk:
            break
        output += chunk
        if prompts and prompts[0][0].encode() in output:
            prompt, answer = prompts.pop(0)
            print('PTY:', prompt)
            os.write(fd, (answer + '\n').encode())
            output = b''
    else:
        os.killpg(pid, signal.SIGKILL)
        raise TimeoutError('PTY install')
    status = os.waitpid(pid, 0)[1]
    if status or prompts or b'Local runtime execution verified:' not in output:
        print('diagnostic:', [s for s in ('HTTP Error', 'not found', 'timeout', 'failed', 'Permission denied', 'verification', 'RuntimeError', 'Traceback', 'checksum', 'SSL', 'unable', 'GrepMesh') if s.encode() in output])
        raise AssertionError(f'PTY exit={status}, remaining prompts={len(prompts)}')
    with urlopen(origin + '/version', context=ssl.create_default_context(cafile=str(cert)), timeout=10) as r:
        assert r.status == 200 and r.read()
    print('PTY installer verified local shell_exec random marker; HTTPS version readback')


def main():
    started = time.monotonic()
    repo = Path(__file__).resolve().parents[3]
    with tempfile.TemporaryDirectory() as tmp, ExitStack() as stack:
        root = Path(tmp)
        cert, key = root / 'cert.pem', root / 'key.pem'
        subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1',
                        '-subj', '/CN=localhost', '-addext', 'subjectAltName=DNS:localhost',
                        '-keyout', str(key), '-out', str(cert)], check=True, capture_output=True)
        ca_bundle = root / 'ca-bundle.pem'
        system_ca = Path('/etc/ssl/cert.pem') if sys.platform == 'darwin' else Path('/etc/ssl/certs/ca-certificates.crt')
        ca_bundle.write_bytes(system_ca.read_bytes() + b'\n' + cert.read_bytes())
        full = sys.argv[1] == 'interactive'
        port = 9001
        if not full:
            hub = Hub(stack, root, 'fixture-hub', Path(sys.argv[1]))
            hub.start()
            port = int(hub.origin.rsplit(':', 1)[1])
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(cert, key)

        class Forward(socketserver.BaseRequestHandler):
            def handle(self):
                try:
                    with tls.wrap_socket(self.request, server_side=True) as client, socket.create_connection(
                            ('127.0.0.1', port), timeout=5) as upstream:
                        client.settimeout(100)
                        upstream.settimeout(100)
                        while True:
                            ready = [client] if client.pending() else select.select([client, upstream], [], [], 100)[0]
                            if not ready:
                                return
                            for source in ready:
                                data = source.recv(65536)
                                if not data:
                                    return
                                if data.startswith((b'GET ', b'POST ')):
                                    path = data.split(b' ')[1].split(b'?')[0]
                                    kind = next((k for k in ('result','progress','heartbeat','queue') if k.encode() in path), 'other')
                                    print(round(time.monotonic()-started, 2), 'request', kind)
                                elif data.startswith(b'HTTP/'):
                                    status = data.split(b' ')[1]
                                    print(round(time.monotonic()-started, 2), 'response', int(status), 'bytes', len(data))
                                (upstream if source is client else client).sendall(data)
                except (OSError, ssl.SSLError):
                    return

        proxy = socketserver.ThreadingTCPServer(('127.0.0.1', 0), Forward)
        proxy.daemon_threads = True
        origin = f'https://localhost:{proxy.server_address[1]}'
        threading.Thread(target=proxy.serve_forever, daemon=True).start()
        stack.callback(proxy.server_close)
        stack.callback(proxy.shutdown)
        if full:
            interactive(origin, cert)
            print(f'first_command_seconds={time.monotonic() - started:.2f}')
            return
        env = os.environ.copy()
        env.update(CLI_URL=(repo / 'cli.py').as_uri(), GPTADMIN_INSTALL_SILENT='1',
                   GPTADMIN_INSTALL_MODE='user', GPTADMIN_INSTALL_ROLE='executor',
                   GPTADMIN_SETUP_HUB_URL=f'https://localhost:{proxy.server_address[1]}',
                   GPTADMIN_SETUP_GREPMESH='0', SSL_CERT_FILE=str(ca_bundle), NO_PROXY='localhost,127.0.0.1')
        if sys.platform == 'darwin':
            subprocess.run(['launchctl', 'setenv', 'SSL_CERT_FILE', str(ca_bundle)], check=True)
        else:
            subprocess.run(['systemctl', '--user', 'import-environment', 'SSL_CERT_FILE'], env=env, check=True)
        print('installing executor')
        subprocess.run(['bash', str(repo / 'deploy/install.sh')], env=env, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True, timeout=180)
        config = Path.home() / '.config/gptadmin/shellmcp_identity.json'
        identity = json.loads(config.read_text())
        name = identity['name']
        wait('executor pending', lambda: hub.registered(name, 'awaiting_approval'))
        row = next(row for row in hub.api('/servers')['servers']
                   if row['name'] == name and row['status'] == 'awaiting_approval')
        target = row['server_id']
        assert identity['fingerprint'] and identity['fingerprint'] in json.dumps(row)
        print('pending identity matched')
        hub.api('/mcp-relay/call', {'target': 'hub', 'tool': 'approve_pending_server',
                                   'arguments': {'server_id': target}})
        wait('executor online', lambda: hub.registered(name, 'online'))
        marker = secret()
        request = command(SimpleNamespace(target=target), marker)
        request['args']['cwd'] = str(Path.home())
        result = hub.api('/mcp-relay/call', request)
        job = result.get('job_id') or result.get('task_id')
        deadline = time.monotonic() + 65
        previous = None
        while result.get('status') != 'completed':
            state = result.get('status')
            if state != previous:
                print('receipt:', state if state in ('pending','queued','running','failed','cancelled','timeout','expired') else 'other')
                previous = state
            if not job or state in ('failed','cancelled','timeout','expired') or time.monotonic() >= deadline:
                log = Path.home() / ('Library/Logs/gptadmin/shellmcp.log' if sys.platform == 'darwin' else '.local/state/gptadmin/logs/shellmcp.log')
                text = (log.read_text(errors='replace')[-8000:] if log.exists() else '') + json.dumps(result)
                print('file exists:', (Path.home() / marker).is_file(), 'claims:',len(list((config.parent/'shellmcp-dispatch').glob('*.v2'))))
                import re
                for line in text.splitlines()[-12:]:
                    print('diagnostic:', re.findall(r'queue poll failed|dispatch admission failed|receipt|x509|permission denied|not found|timeout|forbidden|unauthorized|invalid|connection refused|sync|operation not permitted|HTTP [0-9]{3}|EOF|reset by peer|broken pipe|certificate|unsupported|mkdir|no such file|heartbeat|context canceled|signature|denied|address already in use|expired|self-repair|retry',line.lower(),re.I)[:12])
                raise AssertionError('no successful receipt')
            time.sleep(.25)
            result = hub.api('/mcp-relay/job/' + job)
        assert marker in json.dumps(result.get('response', result))
        assert (Path.home() / marker).read_text() == marker
        if sys.platform == 'darwin':
            update_log = Path.home() / 'Library/Logs/gptadmin/auto-update.log'
            assert not update_log.exists() or not update_log.stat().st_size
            print('no auto-update during setup; received first result and checked marker file')
        print(f'first_command_seconds={time.monotonic() - started:.2f}', flush=True)


if __name__ == '__main__':
    main()
