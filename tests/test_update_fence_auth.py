"""The update fence must be reachable for the article installation (role node, owner password, no
CTL_TOKEN), a refused fence must never restart a service, and a reader of a REMOTE writer whose Hub has
no local executor gate may stop services only after the writer has seen its drain.

The Hub here is a stand-in over real local HTTP; the same three cases were first observed on a real
1247 article installation (see the task evidence): admin login + drain with the owner password works
on the real node, and a fence refusal restarted the Hub through the rollback path.
"""
from __future__ import annotations

import json
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer
from types import SimpleNamespace

import pytest

import cli


@pytest.fixture(autouse=True)
def _clear_update_fences():
    getattr(cli, '_update_fences', []).clear()
    yield
    getattr(cli, '_update_fences', []).clear()


class _Hub:
    """Stand-in unified Hub: owner login, drain endpoint (CTL bearer or owner session), /healthz."""

    def __init__(self, events, role='writer'):
        self.events = events
        hub = self

        class Handler(BaseHTTPRequestHandler):
            def _send(self, status, payload=None, headers=()):
                data = json.dumps(payload or {}).encode()
                self.send_response(status)
                self.send_header('Content-Type', 'application/json')
                for name, value in headers:
                    self.send_header(name, value)
                self.send_header('Content-Length', str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def do_GET(self):
                if self.path in ('/mcp-relay/servers?detail=full', '/admin/api/tasks/job-a'):
                    if self.headers.get('Cookie') != 'gptadmin_session=ok':
                        self._send(401)
                    elif self.path.startswith('/admin'):
                        self._send(200, {'taskId': 'job-a', 'status': 'completed', 'result': {'structuredContent': {
                            'response': {'structuredContent': {'result': {'returncode': 0, 'stdout': hub.marker}}}}}})
                    else:
                        self._send(200, {'context': 'ctx', 'instructions': 'test', 'servers': [
                            {'server_id': 'alias', 'status': state, 'meta': hub.identity} for state in ('stale', 'online')]})
                    return
                if self.path == '/healthz':
                    self._send(200, {'ok': True, 'role': hub.role, 'writer_id': 'writer-x' if hub.role == 'reader' else 'self',
                                     'node_id': 'node-reader' if hub.role == 'reader' else 'node-self',
                                     'local_executor_gate_supported': getattr(hub, 'local_gate', False)})
                elif self.path == '/admin/logout':
                    hub.events.append(('cookie', 'logout'))
                    self._send(302, headers=[('Set-Cookie', 'gptadmin_session=; Path=/; Max-Age=0')])
                elif self.path == '/admin/api/nodes/membership':
                    # The writer's own membership, read with this node's key. The writer leases nothing to
                    # a member it has seen draining; before that the member still looks ready here.
                    if getattr(hub, 'no_membership', False):
                        self._send(404)
                    elif self.headers.get('Authorization') != 'Bearer node-key':
                        self._send(401)
                    else:
                        hub.events.append(('node', 'membership'))
                        seen_draining = hub.draining and getattr(hub, 'writer_ack', False)
                        fault = getattr(hub, 'fault', '') if seen_draining else ''
                        revision = 2 if seen_draining and fault != 'stale' else 1
                        self._send(200, {'revision': revision, 'membership': {'revision': revision,
                            'writer_id': 'other' if fault == 'writer' else 'writer-x', 'nodes': [
                            {'node_id': 'other' if fault == 'node' else 'node-reader', 'name': 'node-reader-full',
                             'state': 'draining' if seen_draining else 'ready'}]}})
                else:
                    self._send(404)

            def do_POST(self):
                length = int(self.headers.get('Content-Length', 0))
                body = self.rfile.read(length)
                if self.path == '/mcp-relay/call':
                    req = json.loads(body)
                    if (self.headers.get('Cookie') != 'gptadmin_session=ok' or req.get('target') != 'shell:reader'
                            or req.get('context') != 'ctx' or req.get('tool') != 'shell_exec'):
                        self._send(403)
                        return
                    hub.marker = req['arguments']['cmd'].split("'")[1]
                    self._send(200, {'job_id': 'job-a', 'status': 'running'})
                    return
                if self.path == '/admin/login':
                    ok = b'password=owner-secret' in body
                    hub.events.append(('cookie' if ok else 'anonymous', 'login'))
                    if not ok:
                        self._send(401)
                        return
                    # The real Hub marks the session Secure whenever its configured origin is https (the reader
                    # public URL), even for a loopback login: a browser cookie jar then never returns it over http.
                    self._send(302, headers=[('Set-Cookie', 'gptadmin_session=ok; Path=/; HttpOnly; Secure; SameSite=Lax'), ('Location', '/')])
                    return
                if self.path != '/admin/api/node/drain':
                    self._send(404)
                    return
                if self.headers.get('Authorization') == 'Bearer ctl-token':
                    auth = 'ctl'
                elif 'gptadmin_session=ok' in (self.headers.get('Cookie') or ''):
                    auth = 'cookie'
                else:
                    auth = 'anonymous'
                action = json.loads(body or b'{}').get('action')
                hub.events.append((auth, action))
                if auth == 'anonymous':
                    self._send(401)
                elif action == 'status':
                    self._send(200, {'draining': hub.draining and getattr(hub, 'fault', '') != 'cancelled',
                                     'ready_to_stop': hub.draining and getattr(hub, 'fault', '') != 'busy', 'reason': '', 'counters': {},
                                     'local_executor_gate': getattr(hub, 'local_gate', False)})
                elif action == 'begin':
                    hub.draining = True
                    self._send(200, {})
                elif action == 'cancel':
                    hub.draining = False
                    self._send(200, {})
                else:
                    self._send(400)

            def log_message(self, *_args):
                pass

        self.server = HTTPServer(('127.0.0.1', 0), Handler)
        self.port = self.server.server_address[1]
        self.role = role
        self.draining = False
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    def stop(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=5)


def _patch_update(monkeypatch, events, env_lines, port):
    """Same isolation as tests/test_update_drain_guard.py, plus the HTTP clock."""
    monkeypatch.setenv('GPTADMIN_UPDATE_SKIP_MANIFEST', '1')
    env_file = _tmp(monkeypatch)
    env_file.write_text('\n'.join(env_lines) + '\n')
    monkeypatch.setattr(cli, 'ENV_FILE', env_file)
    monkeypatch.setattr(cli, 'UNIT_PATH_HUB', env_file.parent / 'hub.unit')
    monkeypatch.setattr(cli, 'UNIT_PATH_SHELLMCP', env_file.parent / 'shell.unit')
    monkeypatch.setattr(cli, 'UNIT_PATH_GREPMESH', env_file.parent / 'grepmesh.unit')
    monkeypatch.setattr(cli, 'BIN_DIR', env_file.parent / 'bin')
    monkeypatch.setattr(cli, 'INSTALL_DIR', env_file.parent / 'install')
    monkeypatch.setattr(cli, 'CLI_PATH', env_file.parent / 'bin' / 'gptadmin')
    monkeypatch.setattr(cli, 'need_root', lambda: None)
    monkeypatch.setattr(cli, 'download', lambda *_a, **_k: events.append('download'))
    monkeypatch.setattr(cli, 'install_component_from_pkg', lambda *_a: None)
    monkeypatch.setattr(cli, '_remote_artifact_build_info', lambda *_a: {})
    monkeypatch.setattr(cli, '_installed_build_info', lambda *_a, **_k: {})
    monkeypatch.setattr(cli, 'svc_stop_multi', lambda _pairs: events.append('stop'))
    monkeypatch.setattr(cli, 'svc_enable_start', lambda *_a: events.append('start'))
    monkeypatch.setattr(cli, 'svc_restart', lambda *_a: events.append('restart'))
    monkeypatch.setattr(cli, 'svc_disable_stop', lambda *_a: events.append('disable'))
    monkeypatch.setattr(cli, 'run', lambda *_a, **_k: 0)
    monkeypatch.setattr(cli, '_write_installed_build_marker', lambda *_a: None)
    monkeypatch.setattr(cli, '_cleanup_obsolete_runtime_files', lambda: None)
    monkeypatch.setattr(cli, 'write_hub_unit', lambda *_a: None)
    monkeypatch.setattr(cli, 'write_shellmcp_unit', lambda *_a: None)
    monkeypatch.setattr(cli, 'write_grepmesh_unit', lambda *_a: None)
    monkeypatch.setattr(cli, '_configure_builtin_grepmesh', lambda *_a: False)
    monkeypatch.setattr(cli, 'svc_daemon_reload', lambda: None)
    monkeypatch.setattr(cli, 'wait_local_hub_health', lambda *_a, **_k: True)
    monkeypatch.setattr(cli, 'svc_autoupdate_enable_start', lambda *_a: None)
    monkeypatch.setattr(cli, 'auto_configure_ai_mcp_clients', lambda *_a: None)
    monkeypatch.setattr(cli, 'maybe_autoapprove_local_shellmcp', lambda *_a: None)
    monkeypatch.setattr(cli, '_require_real_local_shell_exec', lambda *_a, **_k: {'target': 'shell:test'})
    monkeypatch.setattr(cli, '_require_reader_origin', lambda *_a: None)
    monkeypatch.setattr(cli, '_require_coordinated_standby', lambda: None)
    monkeypatch.setattr(cli, '_run_hub_candidate_pre_restart_gate',
                        lambda *_a, **_k: events.append('gate') or {'status': 'passed', 'client_origin': 'https://client.example', 'target': 'shell:test'})
    monkeypatch.setattr(cli, '_update_runtime_paths', lambda: [])
    monkeypatch.setattr(cli, '_restart_update_services_after_rollback', lambda: events.append('rollback-restart'))
    monkeypatch.setattr(cli, '_local_unified_node_enabled', lambda: True)
    monkeypatch.setattr(cli, '_reject_legacy_update_for_unified_node', lambda: None)
    monkeypatch.setattr(cli, 'DRAIN_READY_TIMEOUT_S', 0.5)


def _tmp(monkeypatch):
    import tempfile
    from pathlib import Path
    directory = Path(tempfile.mkdtemp(prefix='fence-auth-'))
    monkeypatch.setenv('FENCE_AUTH_TMP', str(directory))
    return directory / 'gptadmin.env'


def test_reader_verifies_executor_through_owner_task_receipt(tmp_path):
    hub = _Hub([], role='reader')
    hub.identity = {'name': 'reader', 'public_key': 'local-key', 'server_id': 'local-id'}
    (tmp_path / 'shellmcp_identity.json').write_text(json.dumps(hub.identity))
    try:
        result = cli._require_real_local_shell_exec({'HUB_PORT': str(hub.port), 'ADMIN_PASSWORD': 'owner-secret',
            'GPTADMIN_AUTH_MODE': 'reader', 'SHELLMCP_IDENTITY_DIR': str(tmp_path)}, timeout_s=2)
        assert result['target'] == 'shell:reader' and result['status'] == 'passed'
    finally:
        hub.stop()


def test_reader_uses_enrolled_seed_when_public_ingress_unavailable(monkeypatch):
    hub = _Hub([], role='reader')
    hub.writer_ack = True
    try:
        _patch_update(monkeypatch, hub.events, ['INSTALL_HUB=true', 'INSTALL_SHELLMCP=true', 'CTL_TOKEN=ctl-token',
            _identity(monkeypatch, 1), f'HUB_PORT={hub.port}', 'GPTADMIN_AUTH_SOURCE_ID=writer-x',
            f'GPTADMIN_NODE_SEED=http://127.0.0.1:{hub.port}'], hub.port)
        cli.cmd_update(_args(auto=True))
        assert 'stop' in hub.events
    finally:
        hub.stop()


def _identity(monkeypatch, port):
    """This node's identity file: its key and the writer URL, as an env line for the installation."""
    import json
    directory = _tmp(monkeypatch).parent
    path = directory / 'node-identity.json'
    path.write_text(json.dumps({'schema': 'gptadmin.node-identity/v1', 'node_id': 'node-reader',
                                'writer_id': 'writer-x', 'node_key': 'node-key', 'writer_url': f'http://127.0.0.1:{port}'}))
    return f'GPTADMIN_NODE_IDENTITY={path}'


def _args(auto=False):
    return SimpleNamespace(hub=False, shellmcp=False, no_hub=False, no_shellmcp=False,
                           pkg_all='https://example.test/all.tgz', pkg_hub='https://example.test/hub.tgz',
                           pkg_shellmcp=None, force=True, auto=auto)


def test_fence_uses_owner_admin_session_when_ctl_token_absent(monkeypatch):
    """Article installation: no CTL_TOKEN, owner ADMIN_PASSWORD: login, fence, stop, start, cancel, logout."""
    events: list = []
    hub = _Hub(events, role='writer')
    try:
        _patch_update(monkeypatch, events, [
            'INSTALL_HUB=true', 'INSTALL_SHELLMCP=true', 'ADMIN_PASSWORD=owner-secret',
            f'HUB_PORT={hub.port}',
        ], hub.port)
        cli.cmd_update(_args())
    finally:
        hub.stop()
    assert ('cookie', 'login') in events
    drain = [event for event in events if isinstance(event, tuple) and event[1] in ('status', 'begin', 'cancel')]
    assert [event[1] for event in drain] == ['status', 'begin', 'status', 'cancel']
    assert {event[0] for event in drain} == {'cookie'}, drain
    assert ('anonymous', 'status') not in events
    assert events.index(('cookie', 'begin')) < events.index('stop') < events.index(('cookie', 'cancel'))
    assert ('cookie', 'logout') in events
    assert cli._update_fences == []


def test_fence_refusal_without_owner_credential_never_restarts(monkeypatch):
    """No CTL_TOKEN and no ADMIN_PASSWORD: refuse before the stop and leave every service alone."""
    events: list = []
    hub = _Hub(events, role='writer')
    try:
        _patch_update(monkeypatch, events, [
            'INSTALL_HUB=true', 'INSTALL_SHELLMCP=true', f'HUB_PORT={hub.port}',
        ], hub.port)
        with pytest.raises(SystemExit) as stopped:
            cli.cmd_update(_args())
    finally:
        hub.stop()
    assert 'cannot fence' in str(stopped.value.code or '') or stopped.value.code != 0
    assert 'stop' not in events and 'rollback-restart' not in events and 'restart' not in events
    assert hub.draining is False
    assert cli._update_fences == []


def test_wrong_owner_password_refuses_without_restart(monkeypatch):
    events: list = []
    hub = _Hub(events, role='writer')
    try:
        _patch_update(monkeypatch, events, [
            'INSTALL_HUB=true', 'INSTALL_SHELLMCP=true', 'ADMIN_PASSWORD=not-the-password',
            f'HUB_PORT={hub.port}',
        ], hub.port)
        with pytest.raises(SystemExit):
            cli.cmd_update(_args())
    finally:
        hub.stop()
    assert 'stop' not in events and 'rollback-restart' not in events
    assert ('anonymous', 'begin') not in events and ('anonymous', 'status') not in events


def test_reader_uses_its_own_executor_gate(monkeypatch):
    events = []
    hub = _Hub(events, role='reader')
    hub.local_gate = True
    try:
        _patch_update(monkeypatch, events, ['INSTALL_HUB=true', 'INSTALL_SHELLMCP=true',
                      'CTL_TOKEN=ctl-token', f'HUB_PORT={hub.port}'], hub.port)
        cli.cmd_update(_args(auto=True))
    finally:
        hub.stop()
    assert events.index(('ctl', 'begin')) < events.index('stop') < events.index(('ctl', 'cancel'))


def test_reader_timer_can_confirm_same_live_release_without_stopping(monkeypatch, capsys):
    events = []
    hub = _Hub(events, role='reader')
    try:
        _patch_update(monkeypatch, events, ['INSTALL_HUB=true', 'INSTALL_SHELLMCP=false', f'HUB_PORT={hub.port}'], hub.port)
        same = {'build_version':1260, 'git_commit':'a'*40, 'sha256':'b'*64, 'size':123}
        monkeypatch.setattr(cli, '_remote_artifact_build_info', lambda *_: same)
        monkeypatch.setattr(cli, '_installed_build_info', lambda *_: dict(same, sha256='c'*64))
        monkeypatch.setattr(cli, '_local_hub_build', lambda *_: same, raising=False)
        args = _args(auto=True)
        args.force = False
        cli.cmd_update(args)
        assert 'already up to date' in capsys.readouterr().out
        assert 'download' not in events and 'stop' not in events
    finally:
        hub.stop()


@pytest.mark.parametrize('credential', ['CTL_TOKEN=ctl-token', 'ADMIN_PASSWORD=owner-secret'])
def test_reader_without_local_gate_proceeds_once_writer_sees_drain(monkeypatch, credential):
    """A Hub before the local executor gate, reading a remote writer. Its own drain proves nothing
    about jobs the writer may still lease. The update stops services only after the writer's view
    shows this node draining, and only with a fresh ready_to_stop after that."""
    events: list = []
    hub = _Hub(events, role='reader')
    hub.writer_ack = True
    try:
        _patch_update(monkeypatch, events, [
            'INSTALL_HUB=true', 'INSTALL_SHELLMCP=true', credential, _identity(monkeypatch, hub.port),
            f'HUB_PORT={hub.port}',
        ], hub.port)
        cli.cmd_update(_args(auto=True))
    finally:
        hub.stop()
    kind = 'ctl' if credential.startswith('CTL_TOKEN') else 'cookie'
    begun = events.index((kind, 'begin'))
    nodes = [i for i, event in enumerate(events) if event == ('node', 'membership') and i > begun]
    statuses = [i for i, event in enumerate(events) if event == (kind, 'status') and i > begun]
    assert nodes and begun < nodes[0]
    # A ready_to_stop observed before the acknowledgement does not count.
    assert nodes[-1] < max(statuses) < events.index('stop') < events.index((kind, 'cancel'))
    assert 'download' in events and 'gate' in events


@pytest.mark.parametrize('auto', [False, True])
def test_reader_without_gate_is_refused_when_writer_never_sees_drain(monkeypatch, auto):
    """The writer never reports this node draining: the drain is cancelled and no service is stopped,
    restarted or rolled back."""
    events: list = []
    hub = _Hub(events, role='reader')
    try:
        _patch_update(monkeypatch, events, [
            'INSTALL_HUB=true', 'INSTALL_SHELLMCP=true', 'ADMIN_PASSWORD=owner-secret',
            _identity(monkeypatch, hub.port), f'HUB_PORT={hub.port}',
        ], hub.port)
        with pytest.raises(SystemExit) as stopped:
            cli.cmd_update(_args(auto=auto))
    finally:
        hub.stop()
    assert stopped.value.code != 0
    assert ('cookie', 'cancel') in events and events.index(('cookie', 'begin')) < events.index(('cookie', 'cancel'))
    assert 'stop' not in events and 'rollback-restart' not in events and 'restart' not in events
    assert hub.draining is False and cli._update_fences == []


def test_reader_without_gate_and_membership_view_is_refused_before_download(monkeypatch):
    """Nothing can prove the writer stopped leasing: refuse before any download, drain or stop."""
    events: list = []
    hub = _Hub(events, role='reader')
    hub.no_membership = True
    try:
        _patch_update(monkeypatch, events, [
            'INSTALL_HUB=true', 'INSTALL_SHELLMCP=true', 'ADMIN_PASSWORD=owner-secret',
            _identity(monkeypatch, hub.port), f'HUB_PORT={hub.port}',
        ], hub.port)
        with pytest.raises(SystemExit) as stopped:
            cli.cmd_update(_args(auto=True))
    finally:
        hub.stop()
    assert stopped.value.code != 0
    assert 'download' not in events and 'stop' not in events
    assert not [event for event in events if isinstance(event, tuple) and event[1] in ('status', 'begin', 'cancel')]


@pytest.mark.parametrize('fault', ['stale', 'writer', 'node', 'cancelled', 'busy'])
def test_reader_requires_fresh_matching_drain(monkeypatch, fault):
    events = []
    hub = _Hub(events, role='reader')
    hub.writer_ack = True
    hub.fault = fault
    try:
        _patch_update(monkeypatch, events, ['INSTALL_HUB=true', 'INSTALL_SHELLMCP=true',
                      'CTL_TOKEN=ctl-token', _identity(monkeypatch, hub.port), f'HUB_PORT={hub.port}'], hub.port)
        with pytest.raises(SystemExit):
            cli.cmd_update(_args(auto=True))
    finally:
        hub.stop()
    assert ('ctl', 'begin') in events and ('ctl', 'cancel') in events
    assert 'stop' not in events and 'restart' not in events


def test_reader_with_local_gate_does_not_wait_for_the_writer(monkeypatch):
    """With the local executor gate the drain itself is the proof: no membership read."""
    events = []
    hub = _Hub(events, role='reader')
    hub.local_gate = True
    try:
        _patch_update(monkeypatch, events, ['INSTALL_HUB=true', 'INSTALL_SHELLMCP=true',
                      'CTL_TOKEN=ctl-token', f'HUB_PORT={hub.port}'], hub.port)
        cli.cmd_update(_args(auto=True))
    finally:
        hub.stop()
    assert ('node', 'membership') not in events
    assert events.index(('ctl', 'begin')) < events.index('stop') < events.index(('ctl', 'cancel'))
