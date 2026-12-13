"""Black-box report contract; uses real isolated OAuth scenarios and HTTP probe."""
import json
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import subprocess
import sys
from threading import Thread
import pytest


@pytest.mark.parametrize(('status', 'detail'), [(409, 'HTTP 409'), (200, 'fixture cannot prove execution')])
def test_schema_success_never_hides_execution_conflict(status, detail):
    class Endpoint(BaseHTTPRequestHandler):
        def do_POST(self):
            data = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
            assert data['probe'] == 'hostname'
            self.send_response(status)
            self.send_header('Content-Type', 'application/json')
            self.end_headers()
            self.wfile.write(json.dumps({'hostname': 'synthetic'}).encode())

        def log_message(self, *_):
            pass

    server = ThreadingHTTPServer(('127.0.0.1', 0), Endpoint)
    thread = Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        binaries = Path(os.environ['OAUTH_ACCEPTANCE_BIN_DIR'])
        runner = Path(__file__).with_name('oauth_onboarding_run.py')
        result = subprocess.run([sys.executable, str(runner), str(binaries / 'retro-node'), str(binaries / 'retro-shell'),
                                 '--acceptance-report', '--execution-url', f'http://127.0.0.1:{server.server_port}'],
                                capture_output=True, text=True, timeout=180, env=os.environ.copy())
        report = json.loads(result.stdout)
        assert result.returncode != 0
        assert report['first_owner_login'] == 'passed'
        assert report['reconnect'] == 'passed'
        assert report['delegation'] == 'passed'
        assert report['execution'] == 'failed'
        assert report['execution_detail'] == detail
        assert report['execution_schema'] == 'passed'
    finally:
        server.shutdown()
        server.server_close()
        thread.join()
