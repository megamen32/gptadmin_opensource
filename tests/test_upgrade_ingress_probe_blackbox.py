"""Exercise the upgrade prober through an isolated HTTP ingress."""
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest


@pytest.mark.parametrize('failure', ['none', 'read', 'write'])
@pytest.mark.skipif(shutil.which('nginx') is None, reason='nginx unavailable')
def test_ingress_probe_rejects_read_and_write_failures(failure, tmp_path):
    counts = {'read': 0, 'write': 0}

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            kind = self.path.strip('/')
            counts[kind] += 1
            self.send_response(503 if kind == failure else 200)
            self.end_headers()

        def log_message(self, *_):
            pass

    server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
    thread = threading.Thread(target=server.serve_forever)
    thread.start()
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        port = sock.getsockname()[1]
    config = tmp_path / 'nginx.conf'
    config.write_text(f'pid {tmp_path}/nginx.pid; error_log {tmp_path}/error.log; '
                      f'events {{}} http {{ access_log off; server {{ listen 127.0.0.1:{port}; '
                      f'location / {{ proxy_pass http://127.0.0.1:{server.server_port}; }} }} }}')
    nginx = subprocess.Popen([shutil.which('nginx'), '-c', str(config), '-g', 'daemon off; master_process off;'],
                             stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
    try:
        deadline = time.monotonic() + 3
        while True:
            try:
                with socket.create_connection(('127.0.0.1', port), timeout=.1):
                    break
            except OSError:
                assert nginx.poll() is None and time.monotonic() < deadline, 'nginx did not start'
                time.sleep(.01)
        program = r'''
import sys, time
from urllib.request import urlopen
from ordered_ws_recovery import UpgradeProber
class Recovery:
    transport_error = OSError
    def upgrade_read(self, task):
        with urlopen(sys.argv[1] + '/read', timeout=2): pass
        return {'taskId': task}
    def start(self, phase, nonce=None):
        with urlopen(sys.argv[1] + '/write', timeout=2): pass
        return 'task'
    def receipt(self, task, phase, read_task=None):
        return read_task(task)
probe = UpgradeProber(Recovery(), 'task')
deadline = time.monotonic() + 3
while (probe.reads < 2 or probe.writes < 2) and time.monotonic() < deadline: time.sleep(.01)
probe.judge('isolated ingress')
'''
        env = dict(os.environ, PYTHONPATH=str(Path(__file__).parent / 'e2e/node'), PYTHONDONTWRITEBYTECODE='1')
        result = subprocess.run([sys.executable, '-c', program, f'http://127.0.0.1:{port}'],
                                env=env, capture_output=True, text=True, timeout=15)
        assert counts['read'] and counts['write'], result.stderr
        if failure == 'none':
            assert result.returncode == 0, result.stderr
        else:
            assert result.returncode != 0
            assert ('reads failed during the upgrade' if failure == 'read' else 'writes failed during upgrade') in result.stderr
    finally:
        nginx.terminate()
        nginx.communicate(timeout=3)
        server.shutdown()
        server.server_close()
        thread.join()
