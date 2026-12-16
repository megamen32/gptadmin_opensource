"""Exercise reader admission at the only boundary that sees the source IP."""
from contextlib import ExitStack
from pathlib import Path
import select
import shutil
import socket
import subprocess
import sys
import time

import pytest


@pytest.mark.skipif(sys.platform != 'linux' or not shutil.which('nginx'), reason='requires Linux loopback and nginx')
def test_reader_connections_share_source_budget_not_identity(tmp_path):
    sample = Path(__file__).resolve().parents[1] / 'bezhook' / 'reader-ingress.conf'
    with ExitStack() as stack:
        upstream = stack.enter_context(socket.socket())
        upstream.bind(('127.0.0.1', 0))
        upstream.listen()
        upstream.settimeout(3)
        with socket.socket() as port:
            port.bind(('127.0.0.1', 0))
            address = port.getsockname()
        # Keep the real admission key and location; scale down the test quota.
        conf = sample.read_text().replace('127.0.0.1:26470', '127.0.0.1:%d' % upstream.getsockname()[1])
        conf = conf.replace('limit_conn bh_reader_clients 64;', 'limit_conn bh_reader_clients 2;')
        conf = conf.replace('listen 443 ssl;', 'listen 127.0.0.1:%d;' % address[1])
        (tmp_path / 'nginx.conf').write_text(
            'daemon off; master_process off; pid nginx.pid; error_log stderr; events {}\n'
            'http { access_log off; client_body_temp_path body; proxy_temp_path proxy;\n'
            'fastcgi_temp_path fastcgi; uwsgi_temp_path uwsgi; scgi_temp_path scgi;\n' + conf + '\n}')
        proc = stack.enter_context(subprocess.Popen(['nginx', '-p', str(tmp_path), '-c', 'nginx.conf']))
        stack.callback(proc.terminate)

        def connect(source, expected):
            deadline = time.monotonic() + 3
            while True:
                try:
                    conn = stack.enter_context(socket.create_connection(address, 3, (source, 0)))
                    break
                except ConnectionRefusedError:
                    if proc.poll() is not None or time.monotonic() >= deadline:
                        raise
                    time.sleep(.02)
            conn.sendall(b'GET /~!frp HTTP/1.1\r\nHost: became.bezrabotnyi.com\r\n'
                         b'Connection: Upgrade\r\nUpgrade: websocket\r\n\r\n')
            ready, _, _ = select.select([upstream, conn], [], [], 3)
            assert ready
            if upstream in ready:
                peer = stack.enter_context(upstream.accept()[0])
                peer.settimeout(3)
                assert peer.recv(4096).startswith(b'GET /~!frp ')
                peer.sendall(b'HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n')
            assert conn.recv(4096).split()[1] == str(expected).encode()

        connect('127.0.0.1', 101)
        connect('127.0.0.1', 101)
        connect('127.0.0.1', 503)
        connect('127.0.0.2', 101)
