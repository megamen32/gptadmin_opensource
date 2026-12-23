import http.server
import json
import os
import shutil
import subprocess
import sys
import threading
from pathlib import Path


def test_bezhands_role_help():
    cli = Path(__file__).resolve().parents[1] / 'cli.py'
    for command in ('client', 'server', 'full'):
        help_text = subprocess.check_output([sys.executable, str(cli), command, '--help'], text=True)
        assert help_text.startswith('usage: bezhands ' + command + ' ')
        if command == 'server':
            assert 'Перезапустить Server' in help_text


def test_installed_cli_reports_running_node_version(tmp_path):
    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            assert self.path == '/version'
            self.send_response(200)
            self.end_headers()
            self.wfile.write(json.dumps({'build_version': '1248'}).encode())

        def log_message(self, *_):
            pass

    server = http.server.HTTPServer(('127.0.0.1', 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        home = tmp_path / 'home'
        binary = home / '.local/bin/bezhands'
        binary.parent.mkdir(parents=True)
        shutil.copyfile(Path(__file__).resolve().parents[1] / 'cli.py', binary)
        config = home / '.config/gptadmin/gptadmin.env'
        config.parent.mkdir(parents=True)
        config.write_text(f'HUB_PORT={server.server_port}\n')
        result = subprocess.run(['python3', str(binary), '--user', 'version'],
                                env={**os.environ, 'HOME': str(home)},
                                text=True, capture_output=True, check=True)
        assert 'Bez Hands 1248' in result.stdout
    finally:
        server.shutdown()
        thread.join()
        server.server_close()


def test_installed_cli_reports_saved_version_offline(tmp_path):
    home = tmp_path / 'home'
    binary = home / '.local/bin/bezhands'
    binary.parent.mkdir(parents=True)
    shutil.copyfile(Path(__file__).resolve().parents[1] / 'cli.py', binary)
    marker = home / '.local/share/gptadmin/gptadmin_installed_build.json'
    marker.parent.mkdir(parents=True)
    marker.write_text(json.dumps({'build_version': 1248}))
    result = subprocess.run(['python3', str(binary), '--user', 'version'],
                            env={**os.environ, 'HOME': str(home)},
                            text=True, capture_output=True, check=True)
    assert 'Bez Hands 1248' in result.stdout
