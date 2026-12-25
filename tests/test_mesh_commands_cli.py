"""`bezhands mesh-commands` as a process against a recorded owner API."""
import json
import os
from pathlib import Path
import subprocess
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

ROOT = Path(__file__).resolve().parents[1]
OWNER, LOCAL, PEER, OTHER = 'fixture-owner', 'a' * 64, 'b' * 64, 'c' * 64


@pytest.fixture
def full(tmp_path):
    state = {'routes': {}, 'reachable': {PEER}, 'available': True, 'writes': [],
             'members': [{'name': 'vps', 'node_id': LOCAL, 'local': True},
                         {'name': 'home-pc', 'node_id': PEER}, {'name': 'laptop', 'node_id': OTHER}]}

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def reply(self, status, body):
            data = json.dumps(body).encode()
            self.send_response(status)
            self.send_header('Content-Length', str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def do_GET(self):
            assert self.headers['Authorization'] == 'Bearer ' + OWNER and self.path == '/admin/api/mesh-commands'
            self.reply(200, {'available': state['available'], 'node_id': LOCAL, 'members': state['members'], 'routes': [
                {'target': target, 'node_id': peer, 'path': {'kind': 'relay'}, 'delivered': 3, 'fallback': 1, 'unanswered': 0, 'down': False}
                for target, peer in state['routes'].items()]})

        def do_POST(self):
            body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
            if self.path == '/admin/api/mesh-commands':
                return self.reply(200 if body['probe'] in state['reachable'] else 502, {'ok': body['probe'] in state['reachable']})
            assert self.path == '/admin/api/settings' and list(body['settings']) == ['mesh_command_routes']
            state['routes'] = body['settings']['mesh_command_routes']
            state['writes'].append(state['routes'])
            self.reply(200, {'ok': True})

    server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    (tmp_path / 'gptadmin.env').write_text(f'GPTADMIN_AUTH_MODE=reader\nGPTADMIN_HUB_HOST=127.0.0.1\nGPTADMIN_HUB_PORT={server.server_port}\nCTL_TOKEN={OWNER}\n')
    env = dict(PATH=os.environ['PATH'], HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(tmp_path), GPTADMIN_HOME=str(tmp_path), GPTADMIN_ROOT=str(tmp_path))

    def run(*args):
        done = subprocess.run([sys.executable, ROOT / 'cli.py', '--user', 'mesh-commands', *args], env=env, cwd=tmp_path,
                              capture_output=True, text=True, timeout=30)
        assert OWNER not in done.stdout + done.stderr
        return done

    yield state, run
    server.shutdown()
    server.server_close()


def test_enable_status_and_rollback(full):
    state, run = full
    assert 'ничего не включено' in run('status').stdout
    done = run('enable', 'home-pc')
    assert done.returncode == 0, done.stderr
    assert state['routes'] == {'shell:home-pc': PEER}
    assert 'через релей; доставлено 3, запасным путём 1' in done.stdout
    assert 'bezhands mesh-commands disable home-pc' in done.stdout
    state['reachable'].add(OTHER)
    assert run('enable', 'shell:laptop').returncode == 0
    assert state['routes'] == {'shell:home-pc': PEER, 'shell:laptop': OTHER}
    assert run('disable', 'laptop').returncode == 0 and state['routes'] == {'shell:home-pc': PEER}
    assert run('disable').returncode == 0 and state['routes'] == {}


def test_nothing_changes_unless_the_peer_answers(full):
    state, run = full
    for args, reason in ((('enable',), 'Укажи машину'), (('enable', 'vps'), '--peer'), (('enable', 'missing'), 'home-pc=' + PEER),
                         (('enable', 'home-pc', '--peer', 'd' * 64), 'подписанном списке'), (('enable', 'laptop'), 'HTTP 502')):
        done = run(*args)
        assert done.returncode != 0 and reason in done.stderr, (args, done.stderr)
    state['available'] = False
    assert 'нет meshd' in run('enable', 'home-pc').stderr
    assert state['writes'] == []


def test_explicit_peer_names_a_member_with_another_name(full):
    state, run = full
    assert run('enable', 'desktop', '--peer', PEER).returncode == 0
    assert state['routes'] == {'shell:desktop': PEER}
