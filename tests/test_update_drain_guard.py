"""cmd_update must fence (drain) the local unified Hub before stopping it."""
from __future__ import annotations

import json
import threading
import time
from http.server import BaseHTTPRequestHandler, HTTPServer
from types import SimpleNamespace

import pytest

import cli


@pytest.fixture(autouse=True)
def _clear_update_fences():
    getattr(cli, '_update_fences', []).clear()
    yield
    getattr(cli, '_update_fences', []).clear()


class _DrainStandIn:
    """Stand-in Hub answering POST /admin/api/node/drain over real HTTP."""

    def __init__(self, responder, events):
        self.events = events
        stand_in = self

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                if self.path != '/healthz':
                    return self.send_error(404)
                self.send_response(200)
                self.send_header('Content-Type', 'application/json')
                self.end_headers()
                self.wfile.write(b'{"ok":true,"role":"writer"}')

            def do_POST(self):
                length = int(self.headers.get('Content-Length', 0))
                body = json.loads(self.rfile.read(length) or b'{}')
                self.events.append(body.get('action'))
                status, payload = stand_in.respond(body.get('action'))
                data = json.dumps(payload).encode()
                self.send_response(status)
                self.send_header('Content-Type', 'application/json')
                self.send_header('Content-Length', str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def log_message(self, *_args):
                pass

        Handler.events = events
        self.server = HTTPServer(('127.0.0.1', 0), Handler)
        self.port = self.server.server_address[1]
        self.responder = responder
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    def respond(self, action):
        return self.responder(action)

    def stop(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=5)


def _status_body(count):
    if count == 1:
        return {'draining': False, 'ready_to_stop': False, 'reason': '', 'counters': {}}
    return {'draining': True, 'ready_to_stop': True, 'reason': 'drained', 'counters': {}}


def _happy_responder(ready_after_begin=True):
    state = {'status_calls': 0}

    def respond(action):
        if action == 'status':
            state['status_calls'] += 1
            if state['status_calls'] == 1:
                return 200, {'draining': False, 'ready_to_stop': False, 'reason': '', 'counters': {}}
            return 200, {'draining': True, 'ready_to_stop': ready_after_begin,
                         'reason': 'draining', 'counters': {}}
        if action == 'begin':
            return 200, {}
        if action == 'cancel':
            return 200, {}
        return 500, {}

    return respond


def _already_draining_responder():
    def respond(action):
        if action == 'status':
            return 200, {'draining': True, 'ready_to_stop': False,
                         'reason': 'another writer holds the fence', 'counters': {}}
        return 500, {}

    return respond


def _never_ready_responder():
    return _happy_responder(ready_after_begin=False)


def _not_found_responder():
    def respond(_action):
        return 404, {'error': 'unsupported'}

    return respond


class _FakeClock:
    """Advances 10s per monotonic() call so the 75s deadline elapses quickly."""

    def __init__(self, step=10.0):
        self.now = 0.0
        self.step = step

    def monotonic(self):
        self.now += self.step
        return self.now

    def sleep(self, _seconds):
        pass

    def __getattr__(self, name):
        return getattr(time, name)


def _patch_update(monkeypatch, tmp_path, events, env_lines, enable_start=None):
    """Isolate cmd_update like the auth-material test in test_update_semantics.py."""
    monkeypatch.setenv('GPTADMIN_UPDATE_SKIP_MANIFEST', '1')
    env_file = tmp_path / 'gptadmin.env'
    env_file.write_text('\n'.join(env_lines) + '\n')
    monkeypatch.setattr(cli, 'ENV_FILE', env_file)
    monkeypatch.setattr(cli, 'UNIT_PATH_HUB', tmp_path / 'hub.unit')
    monkeypatch.setattr(cli, 'UNIT_PATH_SHELLMCP', tmp_path / 'shell.unit')
    monkeypatch.setattr(cli, 'UNIT_PATH_GREPMESH', tmp_path / 'grepmesh.unit')
    monkeypatch.setattr(cli, 'BIN_DIR', tmp_path / 'bin')
    monkeypatch.setattr(cli, 'INSTALL_DIR', tmp_path / 'install')
    monkeypatch.setattr(cli, 'CLI_PATH', tmp_path / 'bin' / 'gptadmin')
    monkeypatch.setattr(cli, 'need_root', lambda: None)
    monkeypatch.setattr(cli, 'download', lambda _url, path: path.write_bytes(b'package'))
    monkeypatch.setattr(cli, 'install_component_from_pkg', lambda _pkg, _component: None)
    monkeypatch.setattr(cli, '_remote_artifact_build_info', lambda _url: {})
    monkeypatch.setattr(cli, '_installed_build_info', lambda _env, _hub: {})
    monkeypatch.setattr(cli, 'svc_stop_multi', lambda _pairs: events.append('stop'))
    monkeypatch.setattr(cli, '_write_installed_build_marker', lambda _info, _pkg: None)
    monkeypatch.setattr(cli, '_cleanup_obsolete_runtime_files', lambda: None)
    monkeypatch.setattr(cli, 'write_hub_unit', lambda *_args: None)
    monkeypatch.setattr(cli, 'write_shellmcp_unit', lambda *_args: None)
    monkeypatch.setattr(cli, 'write_grepmesh_unit', lambda *_args: None)
    monkeypatch.setattr(cli, '_configure_builtin_grepmesh', lambda _env, _enabled: False)
    monkeypatch.setattr(cli, 'svc_daemon_reload', lambda: None)
    monkeypatch.setattr(cli, 'svc_enable_start', enable_start or (lambda *_args: None))
    monkeypatch.setattr(cli, 'svc_restart', lambda *_args: None)
    monkeypatch.setattr(cli, 'svc_disable_stop', lambda *_args: None)
    monkeypatch.setattr(cli, 'wait_local_hub_health', lambda *_args, **_kwargs: True)
    monkeypatch.setattr(cli, 'svc_autoupdate_enable_start', lambda *_args: None)
    monkeypatch.setattr(cli, 'auto_configure_ai_mcp_clients', lambda *_args: None)
    monkeypatch.setattr(cli, 'maybe_autoapprove_local_shellmcp', lambda *_args: None)
    monkeypatch.setattr(cli, '_require_real_local_shell_exec', lambda *_args, **_kwargs: {'target': 'shell:test'})
    monkeypatch.setattr(cli, '_require_reader_origin', lambda *_args: None)
    monkeypatch.setattr(cli, '_require_coordinated_standby', lambda: None)
    monkeypatch.setattr(cli, '_run_hub_candidate_pre_restart_gate',
                        lambda *_args, **_kwargs: {'status': 'passed', 'client_origin': 'https://client.example', 'target': 'shell:test'})
    monkeypatch.setattr(cli, '_update_runtime_paths', lambda: [])
    monkeypatch.setattr(cli, 'run', lambda *_args, **_kwargs: 0)
    monkeypatch.setattr(cli, '_restart_update_services_after_rollback', lambda: events.append('rollback-restart'))
    return env_file


def _update_args(**overrides):
    args = dict(hub=False, shellmcp=False, no_hub=False, no_shellmcp=False,
                pkg_all='https://example.test/all.tgz', pkg_hub='https://example.test/hub.tgz',
                pkg_shellmcp=None, force=True, auto=False)
    args.update(overrides)
    return SimpleNamespace(**args)


def test_update_fences_before_stop_and_releases_after(monkeypatch, tmp_path):
    """begin -> status ready -> stop ... -> cancel, with the stop strictly after ready."""
    events: list[str] = []
    hub = _DrainStandIn(_happy_responder(), events)
    try:
        _patch_update(monkeypatch, tmp_path, events, [
            'INSTALL_HUB=true', 'INSTALL_SHELLMCP=true',
            'CTL_TOKEN=ctl-token', f'HUB_PORT={hub.port}',
        ])
        monkeypatch.setattr(cli, '_local_unified_node_enabled', lambda: True)
        monkeypatch.setattr(cli, '_reject_legacy_update_for_unified_node', lambda: None)

        cli.cmd_update(_update_args())
    finally:
        hub.stop()

    assert events == ['status', 'begin', 'status', 'stop', 'cancel']
    assert cli._update_fences == []


def test_update_refuses_when_hub_already_draining(monkeypatch, tmp_path):
    """An owned fence must abort before the stop and must not cancel a foreign drain."""
    events: list[str] = []
    hub = _DrainStandIn(_already_draining_responder(), events)
    try:
        _patch_update(monkeypatch, tmp_path, events, [
            'INSTALL_HUB=true', 'INSTALL_SHELLMCP=true',
            'CTL_TOKEN=ctl-token', f'HUB_PORT={hub.port}',
        ])
        monkeypatch.setattr(cli, '_local_unified_node_enabled', lambda: True)
        monkeypatch.setattr(cli, '_reject_legacy_update_for_unified_node', lambda: None)

        with pytest.raises(SystemExit) as excinfo:
            cli.cmd_update(_update_args())
    finally:
        hub.stop()

    assert excinfo.value.code == 1
    assert events == ['status']  # a refused fence restarts nothing: the runtime was not marked stopped
    assert cli._update_fences == []


def test_update_cancels_fence_when_drain_never_readies(monkeypatch, tmp_path):
    """Never ready -> cancel our begin, never stop, non-zero exit."""
    events: list[str] = []
    hub = _DrainStandIn(_never_ready_responder(), events)
    try:
        _patch_update(monkeypatch, tmp_path, events, [
            'INSTALL_HUB=true', 'INSTALL_SHELLMCP=true',
            'CTL_TOKEN=ctl-token', f'HUB_PORT={hub.port}',
        ])
        monkeypatch.setattr(cli, '_local_unified_node_enabled', lambda: True)
        monkeypatch.setattr(cli, '_reject_legacy_update_for_unified_node', lambda: None)
        monkeypatch.setattr(cli, 'time', _FakeClock())

        with pytest.raises(SystemExit) as excinfo:
            cli.cmd_update(_update_args())
    finally:
        hub.stop()

    assert excinfo.value.code == 1
    assert events[0:2] == ['status', 'begin']
    assert 'stop' not in events
    assert 'cancel' in events
    assert cli._update_fences == []


def test_manual_update_without_drain_endpoint_warns_once(monkeypatch, tmp_path, capsys):
    """404 drain endpoint: a manual update continues with exactly one warning."""
    events: list[str] = []
    hub = _DrainStandIn(_not_found_responder(), events)
    try:
        _patch_update(monkeypatch, tmp_path, events, [
            'INSTALL_HUB=true', 'INSTALL_SHELLMCP=true',
            'CTL_TOKEN=ctl-token', f'HUB_PORT={hub.port}',
        ])
        monkeypatch.setattr(cli, '_local_unified_node_enabled', lambda: True)
        monkeypatch.setattr(cli, '_reject_legacy_update_for_unified_node', lambda: None)

        cli.cmd_update(_update_args())
        out = capsys.readouterr().out
    finally:
        hub.stop()

    assert events == ['status', 'stop']
    assert out.count('WARNING') == 1
    assert cli._update_fences == []


def test_auto_update_dies_without_drain_endpoint(monkeypatch, tmp_path):
    """404 drain endpoint: an automatic update must not stop the Hub unfenced."""
    events: list[str] = []
    hub = _DrainStandIn(_not_found_responder(), events)
    try:
        _patch_update(monkeypatch, tmp_path, events, [
            'INSTALL_HUB=true', 'INSTALL_SHELLMCP=true',
            'CTL_TOKEN=ctl-token', f'HUB_PORT={hub.port}',
        ])
        monkeypatch.setattr(cli, '_local_unified_node_enabled', lambda: True)
        monkeypatch.setattr(cli, '_reject_legacy_update_for_unified_node', lambda: None)

        with pytest.raises(SystemExit) as excinfo:
            cli.cmd_update(_update_args(auto=True))
    finally:
        hub.stop()

    assert excinfo.value.code == 1
    assert events == ['status']  # a refused fence restarts nothing: the runtime was not marked stopped


def test_failed_update_rolls_back_then_releases_fence(monkeypatch, tmp_path):
    """svc_enable_start failure: rollback runs first, then the fence cancel is sent."""
    events: list[str] = []
    hub = _DrainStandIn(_happy_responder(), events)

    def failing_enable_start(*_args):
        raise RuntimeError('start failed')

    try:
        _patch_update(monkeypatch, tmp_path, events, [
            'INSTALL_HUB=true', 'INSTALL_SHELLMCP=true',
            'CTL_TOKEN=ctl-token', f'HUB_PORT={hub.port}',
        ], enable_start=failing_enable_start)
        monkeypatch.setattr(cli, '_local_unified_node_enabled', lambda: True)
        monkeypatch.setattr(cli, '_reject_legacy_update_for_unified_node', lambda: None)

        with pytest.raises(RuntimeError, match='start failed'):
            cli.cmd_update(_update_args())
    finally:
        hub.stop()

    assert events == ['status', 'begin', 'status', 'stop', 'rollback-restart', 'cancel']
    assert cli._update_fences == []


def test_hub_only_update_without_unified_node_skips_drain(monkeypatch, tmp_path):
    """A plain Hub-only install makes no drain call at all."""
    events: list[str] = []
    hub = _DrainStandIn(_happy_responder(), events)
    try:
        _patch_update(monkeypatch, tmp_path, events, [
            'INSTALL_HUB=true', 'INSTALL_SHELLMCP=false',
            'CTL_TOKEN=ctl-token', f'HUB_PORT={hub.port}',
        ])
        monkeypatch.setattr(cli, '_local_unified_node_enabled', lambda: False)

        cli.cmd_update(_update_args(no_shellmcp=True))
    finally:
        hub.stop()

    assert events == ['stop']
    assert cli._update_fences == []


def test_update_without_ctl_token_dies_before_stop(monkeypatch, tmp_path):
    """Fencing without a CTL token must die with an actionable message."""
    events: list[str] = []
    _patch_update(monkeypatch, tmp_path, events, [
        'INSTALL_HUB=true', 'INSTALL_SHELLMCP=true', 'HUB_PORT=9001',
    ])
    monkeypatch.setattr(cli, '_local_unified_node_enabled', lambda: True)
    monkeypatch.setattr(cli, '_reject_legacy_update_for_unified_node', lambda: None)

    with pytest.raises(SystemExit) as excinfo:
        cli.cmd_update(_update_args())

    assert excinfo.value.code == 1
    assert events == []  # a refused fence restarts nothing: the runtime was not marked stopped
