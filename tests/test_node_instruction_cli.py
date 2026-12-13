import json
from types import SimpleNamespace

import pytest

from scripts import gptadmin_node_manage as node


def test_instruction_rpc_retries_only_explicit_unexecuted_context(monkeypatch):
    requests = []
    class Response:
        def __init__(self, value): self.data = json.dumps(value).encode()
        def __enter__(self): return self
        def __exit__(self, *args): pass
        def read(self, size): return self.data
    class Opener:
        def open(self, request, timeout):
            payload = json.loads(request.data); requests.append(payload)
            if len(requests) == 1:
                result = {'status': 'failed', 'executed': False, 'error': {'code': 'instructions_required'}, 'instructions': 'fixture', 'context': 'receipt'}
            else:
                assert payload['params']['arguments']['context'] == 'receipt'
                result = {'status': 'completed', 'result': {'id': 'personal'}}
            return Response({'jsonrpc': '2.0', 'id': 1, 'result': {'structuredContent': result}})
    monkeypatch.setattr(node.urllib.request, 'build_opener', lambda *args: Opener())
    assert node.instruction_set_rpc('http://127.0.0.1:1234', 'fixture', {'action': 'get'})['id'] == 'personal'
    assert len(requests) == 2


def test_instruction_append_uses_exact_revision_and_is_idempotent(monkeypatch, tmp_path, capsys):
    state = {'content': 'Existing', 'etag': 'v1'}
    calls = []
    monkeypatch.setattr(node, 'require_root', lambda: None)
    monkeypatch.setattr(node, 'read_installed_env', lambda *args: {})
    monkeypatch.setattr(node, 'read_admin_token', lambda *args: 'owner')
    monkeypatch.setattr(node, 'resolve_instance_name', lambda *args: 'fixture')
    def call(origin, token, arguments):
        calls.append(arguments.copy())
        if arguments['action'] == 'update':
            assert arguments['etag'] == state['etag']
            state.update(content=arguments['content'], etag='v2')
        return {'id': 'personal', **state}
    monkeypatch.setattr(node, 'instruction_set_rpc', call)
    args = SimpleNamespace(name='fixture', action='append', set_id='personal', text='Reminder', yes=True)
    node.cmd_instruction_set(args, node.Layout(config_root=tmp_path), None)
    assert state['content'] == 'Existing\n\nReminder'
    assert [c['action'] for c in calls] == ['get', 'update', 'get']
    calls.clear()
    node.cmd_instruction_set(args, node.Layout(config_root=tmp_path), None)
    assert [c['action'] for c in calls] == ['get']
    args.set_id = 'default'
    with pytest.raises(node.UsageError):
        node.cmd_instruction_set(args, node.Layout(config_root=tmp_path), None)
