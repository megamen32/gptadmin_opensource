"""Opt-in real node/CLI smoke; set GPTADMIN_MCP_ADD_TEST_NODE to a candidate binary."""
import json
import http.server
import os
import socket
import subprocess
import sys
import time
import threading
import urllib.request
from pathlib import Path

import pytest

import cli


@pytest.mark.skipif(not os.environ.get('GPTADMIN_MCP_ADD_TEST_NODE'), reason='candidate node not supplied')
def test_real_cli_add_list_tools_remove(tmp_path, monkeypatch):
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        port = sock.getsockname()[1]
    host = 'cli-canary'
    config = tmp_path / 'config'
    config.mkdir()
    home = tmp_path / 'home'
    home.mkdir()
    proxies = list((Path.home() / '.npm' / '_npx').glob('*/node_modules/mcp-remote/dist/proxy.js'))
    if not proxies:
        pytest.skip('installed mcp-remote package required for bearer canary')
    bin_dir = tmp_path / 'bin'
    bin_dir.mkdir()
    npx = bin_dir / 'npx'
    npx.write_text('#!/bin/bash\nshift 2\nargs=()\nfor arg in "$@"; do [[ "$arg" == --silent ]] || args+=("$arg"); done\nexec node ' + str(proxies[0]) + ' "${args[@]}" 2>' + str(tmp_path / 'proxy.stderr') + '\n')
    npx.chmod(0o755)
    token = 'isolated-cli-test-token'
    (config / 'gptadmin.env').write_text(f'HUB_PORT={port}\nCTL_TOKEN={token}\n')
    child = tmp_path / 'child.py'
    child.write_text('import json,sys\nfor line in sys.stdin:\n r=json.loads(line); m=r.get("method");\n if m=="notifications/initialized": continue\n result={"protocolVersion":"2025-03-26","capabilities":{}} if m=="initialize" else {"tools":[{"name":"canary","inputSchema":{"type":"object"}}]}\n print(json.dumps({"jsonrpc":"2.0","id":r.get("id"),"result":result}),flush=True)\n')
    env = dict(os.environ, PATH=str(bin_dir) + os.pathsep + os.environ.get('PATH', ''), HOME=str(home), GPTADMIN_CONFIG_DIR=str(config), GPTADMIN_HUB_HOST='127.0.0.1',
               GPTADMIN_HUB_PORT=str(port), GPTADMIN_ROOT=str(tmp_path), CTL_TOKEN=token,
               GPTADMIN_AUTH_MODE='legacy', PUBLIC_ORIGIN=f'http://127.0.0.1:{port}',
               MCP_RESOURCE=f'http://127.0.0.1:{port}', OAUTH_CLIENT_SECRET='isolated-only-secret',
               SHELL_TOKEN='isolated-only-shell', SHELL_NAME=host, SHELL_DEFAULT_USER=os.environ.get('USER', 'admin'),
               SHELL_DEFAULT_HOME=str(home), SHELL_DEFAULT_CWD=str(home), SHELL_IDENTITY_DIR=str(tmp_path / 'identity'),
               SHELL_SPOOL_DIR=str(tmp_path / 'spool'), SHELLMCP_MCP_CONFIG=str(tmp_path / 'supervisor.json'))
    log_path = tmp_path / 'node.log'
    log = log_path.open('wb')
    process = subprocess.Popen([os.environ['GPTADMIN_MCP_ADD_TEST_NODE']], env=env, cwd=tmp_path,
                               stdout=log, stderr=subprocess.STDOUT)
    try:
        url = f'http://127.0.0.1:{port}/version'
        for _ in range(150):
            try:
                urllib.request.urlopen(url, timeout=1).close()
                break
            except OSError:
                if process.poll() is not None: pytest.fail('candidate node exited')
                time.sleep(.1)
        else:
            pytest.fail('candidate node did not start')
        command = [sys.executable, str(Path(cli.__file__)), 'mcp', 'add', '--host', host,
                   '--name', 'canary', '--', sys.executable, '-u', str(child)]
        result = subprocess.run(command, env=env, capture_output=True, text=True, timeout=90)
        monkeypatch.setattr(cli, 'env_read', lambda: {'HUB_PORT': str(port), 'CTL_TOKEN': token})
        debug_hosts = cli._MCPAddControl().hosts()
        assert result.returncode == 0, (result.stdout, result.stderr, debug_hosts)
        assert 'canary: ready' in result.stdout
        control = cli._MCPAddControl()
        control.hosts()
        listing = control.call('control:' + host, 'mcp_manage', {'action': 'list'})
        assert any(row.get('ref') == 'canary' for row in listing['agents'])
        control.call('control:' + host, 'mcp_manage', {'action': 'remove', 'ref': 'canary'})
        assert all(row.get('ref') != 'canary' for row in control.call('control:' + host, 'mcp_manage', {'action': 'list'})['agents'])

        bearer = 'isolated-bearer-canary-123456'
        seen = []

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *_): pass
            def do_POST(self):
                seen.append(self.headers.get('Authorization'))
                request = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
                if request.get('method') == 'notifications/initialized':
                    self.send_response(202); self.end_headers(); return
                value = {'protocolVersion': '2025-03-26', 'capabilities': {}, 'serverInfo': {'name': 'canary', 'version': '1'}} if request['method'] == 'initialize' else {'tools': [{'name': 'safe', 'inputSchema': {'type': 'object'}}]}
                body = json.dumps({'jsonrpc': '2.0', 'id': request['id'], 'result': value}).encode()
                self.send_response(200); self.send_header('Content-Type', 'application/json'); self.send_header('Content-Length', str(len(body))); self.end_headers(); self.wfile.write(body)

        server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            remote = f'http://127.0.0.1:{server.server_port}/mcp'
            result = subprocess.run([sys.executable, str(Path(cli.__file__)), 'mcp', 'add', '--host', host,
                                     '--name', 'remote-canary', remote, '--bearer', bearer],
                                    env=env, capture_output=True, text=True, timeout=90)
            assert bearer not in result.stdout + result.stderr
            assert result.returncode == 0, (result.stdout, result.stderr)
            assert 'remote-canary: ready' in result.stdout
            assert seen and all(value == 'Bearer ' + bearer for value in seen)
            assert bearer not in (tmp_path / 'supervisor.json').read_text()
            header = home / '.local/share/gptadmin/mcp-headers/remote-canary.headers'
            assert header.stat().st_mode & 0o777 == 0o600
            assert header.read_text() == 'Authorization: Bearer ' + bearer + '\n'
            assert bearer not in (tmp_path / 'proxy.stderr').read_text()
            assert bearer.encode() not in log_path.read_bytes()
            for audit in tmp_path.rglob('*audit*'):
                if audit.is_file(): assert bearer.encode() not in audit.read_bytes()
            control.call('control:' + host, 'mcp_manage', {'action': 'remove', 'ref': 'remote-canary'})
            header.unlink()
        finally:
            server.shutdown()
            thread.join()
    finally:
        process.terminate()
        process.wait(timeout=10)
        log.close()
