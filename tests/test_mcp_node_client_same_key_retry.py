"""The node client repeats a keyed mutation under the SAME operation key until it holds the receipt.

During the reader-path upgrade the connection can break before a valid receipt
(node_conn fail-closed: outcome unknown, HTTP 502). The durable dedup at the node
executes a keyed mutation once per idempotency key, so repeating the same request
is safe and is the only way the client can honor "executed exactly once, receipt
present" instead of dying on "unknown, not executed".
"""
import io
import json
import unittest
import urllib.error

import cli


class FakeNodeOpener:
    """Executes a keyed mutation once per idempotency key; the first receipt is lost."""

    def __init__(self, break_status, break_body):
        self.break_status = break_status
        self.break_body = break_body
        self.executions = {}
        self.sent_keys = []

    def open(self, request, timeout=None):
        data = json.loads(request.data.decode()) if request.data else {}
        if request.full_url.endswith('/mcp-relay/tools'):
            return self._body({'response': {'tools': [{'name': 'mcp_manage',
                                                       'inputSchema': {'type': 'object'}}],
                                            'context': 'ctx'}})
        if request.full_url.endswith('/mcp-relay/call'):
            key = data.get('idempotency_key')
            self.sent_keys.append(key)
            if key in self.executions:
                return self._body({'status': 'completed',
                                   'response': {'action': data['arguments']['action'], 'ok': True}})
            self.executions[key] = self.executions.get(key, 0) + 1
            if self.break_status:
                status, self.break_status = self.break_status, None
                error = urllib.error.HTTPError(request.full_url, status, 'refusal', {},
                                               io.BytesIO(json.dumps(self.break_body).encode()))
                raise error
            return self._body({'status': 'completed',
                               'response': {'action': data['arguments']['action'], 'ok': True}})
        return self._body({'error': 'unexpected path'})

    @staticmethod
    def _body(payload):
        return io.BytesIO(json.dumps(payload).encode())


class SameKeyRetryTest(unittest.TestCase):
    def test_call_repeats_the_same_idempotency_key_until_the_receipt(self):
        node = cli._MCPNodeClient('http://127.0.0.1:4300', 'token', 'shell:b')
        opener = FakeNodeOpener(502, {'detail': 'node connection closed or returned no valid receipt',
                                      'outcome': 'unknown',
                                      'retry_policy': 'inspect owner or retry the same idempotency_key at owner; '
                                                      'never replay elsewhere'})
        node.opener = opener

        result = node.call('mcp_manage', {'action': 'restart'})

        assert result.get('action') == 'restart' and result.get('ok') is True
        assert len(opener.sent_keys) >= 2, 'the client must repeat by itself'
        assert len(set(opener.sent_keys)) == 1, 'the repeat must carry the SAME operation key'
        assert opener.executions[opener.sent_keys[0]] == 1, 'the node must execute it exactly once'

    def test_call_without_a_break_stays_single_shot(self):
        node = cli._MCPNodeClient('http://127.0.0.1:4300', 'token', 'shell:b')
        opener = FakeNodeOpener(None, None)
        node.opener = opener

        result = node.call('mcp_manage', {'action': 'restart'})

        assert result.get('ok') is True
        assert len(opener.sent_keys) == 1
        assert opener.executions[opener.sent_keys[0]] == 1


if __name__ == '__main__':
    unittest.main()
