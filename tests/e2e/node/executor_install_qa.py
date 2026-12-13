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

from topology_fixture import Hub, execute, wait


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
        hub = Hub(stack, root, 'fixture-hub', Path(sys.argv[1]))
        hub.start()
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(cert, key)

        class Forward(socketserver.BaseRequestHandler):
            def handle(self):
                try:
                    with tls.wrap_socket(self.request, server_side=True) as client, socket.create_connection(
                            ('127.0.0.1', int(hub.origin.rsplit(':', 1)[1])), timeout=5) as upstream:
                        client.settimeout(None)
                        upstream.settimeout(None)
                        while True:
                            for source in select.select([client, upstream], [], [], 60)[0]:
                                data = source.recv(65536)
                                if not data:
                                    return
                                (upstream if source is client else client).sendall(data)
                except (OSError, ssl.SSLError):
                    return

        proxy = socketserver.ThreadingTCPServer(('127.0.0.1', 0), Forward)
        proxy.daemon_threads = True
        threading.Thread(target=proxy.serve_forever, daemon=True).start()
        stack.callback(proxy.server_close)
        stack.callback(proxy.shutdown)
        env = os.environ.copy()
        env.update(GPTADMIN_INSTALL_MODE='user', GPTADMIN_INSTALL_ROLE='executor',
                   GPTADMIN_SETUP_HUB_URL=f'https://localhost:{proxy.server_address[1]}',
                   GPTADMIN_SETUP_GREPMESH='0', SSL_CERT_FILE=str(ca_bundle), NO_PROXY='localhost,127.0.0.1')
        if sys.platform == 'darwin':
            subprocess.run(['launchctl', 'setenv', 'SSL_CERT_FILE', str(ca_bundle)], check=True)
        else:
            subprocess.run(['systemctl', '--user', 'import-environment', 'SSL_CERT_FILE'], env=env, check=True)
        subprocess.run(['bash', str(repo / 'deploy/install.sh')], env=env, stdin=subprocess.DEVNULL, check=True)
        config = Path.home() / '.config/gptadmin/shellmcp_identity.json'
        import json
        identity = json.loads(config.read_text())
        name = identity['name']
        wait('executor pending', lambda: hub.registered(name, 'awaiting_approval'))
        target = next(row['server_id'] for row in hub.api('/servers')['servers']
                      if row['name'] == name and row['status'] == 'awaiting_approval')
        hub.api('/mcp-relay/call', {'target': 'hub', 'tool': 'approve_pending_server',
                                   'arguments': {'server_id': target}})
        wait('executor online', lambda: hub.registered(name, 'online'))
        class Worker:
            pass
        worker = Worker()
        worker.target, worker.path = target, Path.home()
        try:
            execute(hub, hub, worker)
        except Exception:
            log = Path.home() / '.local/share/gptadmin/logs/shellmcp.log'
            if log.is_file():
                print(log.read_text(errors='replace')[-10000:], flush=True)
            print('server states:', hub.api('/servers'), flush=True)
            raise
        print(f'first_command_seconds={time.monotonic() - started:.2f}', flush=True)


if __name__ == '__main__':
    main()
