import importlib.util
from pathlib import Path

import pytest

spec = importlib.util.spec_from_file_location('exec_context_e2e', Path(__file__).resolve().parents[1] / 'scripts' / 'exec_context_e2e.py')
e2e = importlib.util.module_from_spec(spec)
spec.loader.exec_module(e2e)


def test_schema_reference_is_resolved_and_validated():
    calls = []
    class Client:
        def call(self, name, args, label):
            calls.append((name, args))
            return {'status': 'completed', 'response': {'tools': [{'name': 'fixture', 'inputSchema': {'type': 'object', 'properties': {'text': {'type': 'string'}}}}]}}
    hit = {'name': 'fixture', 'schema_ref': {'target': 'stable', 'tool': 'fixture'}}
    result = e2e.resolve_schema(Client(), hit, 'fixture', 'label')
    assert result['response']['tools'][0]['inputSchema']['properties']['text']['type'] == 'string'
    assert calls == [('schema', {'target': 'stable', 'tool': 'fixture', 'detail': 'full'})]


def test_schema_reference_rejects_wrong_or_missing_definition():
    class Client:
        def call(self, *args):
            return {'status': 'completed', 'tool': 'other', 'inputSchema': {}}
    with pytest.raises(AssertionError):
        e2e.resolve_schema(Client(), {'name': 'fixture', 'schema_ref': {'target': 'stable', 'tool': 'fixture'}}, 'fixture', 'label')
