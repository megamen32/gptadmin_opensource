"""Stop before an unsupported legacy writer transition; never promote a reader."""
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
import fcntl
import hashlib
import http.client
import json
from pathlib import Path
import re
import secrets
import ssl
import subprocess
from threading import Event
import time

from gptadmin_node_manage import HANDOFF_ENDPOINT, http_json
from live_canary_native import metadata
from ordered_ingress import start_ingress
from ordered_node_replacement import streams, traffic, validate_authority
from ordered_ws_recovery import wait_event


def begin_allowed(legacy_fenced, status, payload, expected_operation):
    # Readiness is not authority: the caller must independently prove a fence.
    if not legacy_fenced or status != 200 or not isinstance(payload, dict):
        return False
    lease = payload.get('lease_id')
    if payload.get('operation_id') != expected_operation or payload.get('socket_inherited') is not True or payload.get('ready') is not True or payload.get('state') != 'ready' or not isinstance(lease, str) or re.fullmatch('[0-9a-f]{32}', lease) is None:
        return False
    return True


def handoff_decision(status, payload):
    if status != 200 or not isinstance(payload, dict):
        return 'stop'
    return 'preflight' if payload.get('socket_inherited') is True and payload.get('state') == 'idle' else 'stop'


def reconcile(samples, actual):
    writes = [s for s in samples if s.kind == 'write']
    acknowledged = {s.nonce for s in writes if s.outcome == 'ok'}
    unknown = {s.nonce for s in writes if s.outcome.startswith('native MCP transport')}
    denied = {s.nonce for s in writes if s.outcome == 'denied' or s.outcome.startswith('native MCP HTTP') or s.outcome.startswith('native MCP RPC')}
    effects = set(actual)
    if len(actual) != len(effects) or not acknowledged.issubset(effects) or effects & denied or not effects.issubset(acknowledged | unknown):
        return False
    return all(s.outcome in ('ok', 'denied') or s.outcome.startswith(('native MCP transport','native MCP HTTP','native MCP RPC')) for s in writes)


def exercise(root, stack, recovery, processes, configs, nodes, candidate, previous,
             launch, stop, owner, auth_state, source, namespaces, retained, mesh, gate, settings):
    assert previous != candidate
    start_ingress(root, namespaces[1][0], nodes, stack, stop)
    (root/'a'/'executor-name').write_text('a')
    baseline = recovery.start('legacy-baseline', executor='a')
    recovery.receipt(baseline, 'legacy-baseline', 'a')
    pending = recovery.start('legacy-inflight', gated=True, executor='a')
    wait_event('legacy task running', pending[2].exists, 30)
    assert not pending[4].exists()
    routes = {'shared': recovery.shell_url, 'fixed': settings.origin+'/mcp',
              'staged': 'https://localhost:4448/mcp', 'reader': 'https://localhost:4445/mcp'}
    samples, stopped = [], Event()
    with ThreadPoolExecutor(max_workers=8) as pool:
        clients = [pool.submit(traffic, route, routes[route], kind, recovery.bearer, baseline,
                               root/(route+'.ledger'), settings, stopped, samples)
                   for route, kind in streams(routes)]
        try:
            wait_event('all authenticated routes observed', lambda: set((s.route,s.kind) for s in samples)==streams(routes), 30)
            existing = http.client.HTTPSConnection('localhost', 4444, timeout=12, context=ssl.create_default_context())
            stack.callback(existing.close)
            body = json.dumps({'jsonrpc':'2.0','id':7,'method':'tasks/get','params':{'taskId':baseline[0], '_meta':metadata()}})
            headers = {'Authorization':'Bearer '+recovery.bearer,'Content-Type':'application/json','Accept':'application/json','MCP-Protocol-Version':'2026-07-28','Mcp-Method':'tasks/get','Mcp-Name':baseline[0]}
            existing.request('POST','/mcp',body,headers)
            response = existing.getresponse()
            result = json.loads(response.read())
            assert response.status == 200 and result['result']['taskId'] == baseline[0]
            original_socket = existing.sock
            assert original_socket is not None
            status, state = http_json('GET', settings.origin+HANDOFF_ENDPOINT, token=recovery.ctl, timeout=12)
            print('LEGACY HANDOFF PREFLIGHT',status, state,flush=True)
            assert status == 200 and state['state'] == 'idle' and state['socket_inherited'] is True
            assert handoff_decision(status, state) == 'preflight'
            print('LEGACY EXECUTABLES',Path(f'/proc/{processes[0][1].pid}/exe').resolve()==previous,
                  Path(f'/proc/{processes[1][1].pid}/exe').resolve()==candidate,flush=True)
            assert Path(f'/proc/{processes[0][1].pid}/exe').resolve()==previous
            assert Path(f'/proc/{processes[1][1].pid}/exe').resolve()==candidate
            assert validate_authority(nodes[0]['node_id'], (owner(0),owner(1)),auth_state(0),auth_state(1),source)
            image = root/'a'/'ordered-control.json'
            hold = (root/'a'/'auth-continuity/runtime.lock').open('rb')
            stack.callback(hold.close)
            try:
                fcntl.flock(hold,fcntl.LOCK_EX|fcntl.LOCK_NB)
            except BlockingIOError:
                print('FIRST UNSUPPORTED', 'exclusive state lock belongs to unchanged writer; durable epoch not installed',flush=True)
            else:
                raise AssertionError('writer did not hold runtime lock')
            assert not Path(str(image)+'.epoch').exists()
            hold_image = (root/'a'/'ordered-control.json.commit.lock').open('a+b')
            stack.callback(hold_image.close)
            fcntl.flock(hold_image,fcntl.LOCK_EX)
            digest = hashlib.sha256(image.read_bytes()).hexdigest()
            fcntl.flock(hold_image,fcntl.LOCK_UN)
            fenced = subprocess.run([mesh/'writer-1','commit',image,'1',digest], input=b'{}',capture_output=True,timeout=8)
            assert fenced.returncode != 0 and not Path(str(image)+'.epoch').exists()
            print('STAGED WRITER', 'fails closed without authority record',flush=True)
            operation = secrets.token_hex(16)
            hypothetical = {'socket_inherited':True, 'ready':True, 'state':'ready',
                            'operation_id':operation, 'lease_id':'a'*32}
            assert not begin_allowed(False, 200, hypothetical, operation)
            print('STOP before handoff begin: unchanged writer cannot enforce commit epoch',flush=True)
            pending[3].touch()
            recovery.receipt(pending, 'legacy-original', 'a')
            existing.request('POST','/mcp',body,headers)
            response = existing.getresponse()
            result = json.loads(response.read())
            assert response.status == 200 and result['result']['taskId'] == baseline[0]
            assert existing.sock is original_socket
            recovery.receipt(retained, 'legacy-retained')
            assert processes[0][1].poll() is None and processes[1][1].poll() is None
            assert validate_authority(nodes[0]['node_id'], (owner(0),owner(1)),auth_state(0),auth_state(1),source)
        finally:
            stopped.set()
            for client in clients:
                client.result()
    for route in routes:
        ledger = root/(route+'.ledger')
        actual = ledger.read_text().splitlines() if ledger.exists() else []
        attempts = [s for s in samples if s.route == route and s.kind == 'write']
        assert reconcile(attempts, actual)
        assert any(s.kind=='read' for s in samples if s.route==route)
        assert attempts
        print('ROUTE',route,'outcomes',dict(Counter((s.kind,s.outcome) for s in samples if s.route==route)), 'effects',len(actual),flush=True)
    assert all(s.end - s.start <= settings.deadline for s in samples)
    for route in ('shared', 'fixed'):
        assert all(s.outcome == 'ok' for s in samples if s.route == route)
    assert all(s.outcome == 'native MCP HTTP 503' for s in samples if s.route == 'staged')
    assert all(s.outcome == ('denied' if s.kind == 'write' else 'native MCP RPC failure -32002')
               for s in samples if s.route == 'reader')
    print('MAX latency ms',round(max(s.end-s.start for s in samples)*1000),flush=True)


if __name__ == '__main__':
    import unittest
    from ordered_node_replacement import Sample

    class Contract(unittest.TestCase):
        def test_handoff_requires_fenced_source_and_exact_lease(self):
            valid = {'socket_inherited': True, 'ready': True, 'state': 'ready',
                     'operation_id': 'same', 'lease_id': 'a'*32}
            self.assertTrue(begin_allowed(True, 200, valid, 'same'))
            self.assertFalse(begin_allowed(False, 200, valid, 'same'))
            for value in (None, '', 'z'*32):
                self.assertFalse(begin_allowed(True, 200, dict(valid, lease_id=value), 'same'))
            self.assertFalse(begin_allowed(True, 200, valid, 'different'))
            self.assertEqual(handoff_decision(200, {'socket_inherited':True, 'state':'idle'}), 'preflight')
            self.assertEqual(handoff_decision(404, None), 'stop')

        def test_unknown_effect_is_reconciled_without_replay(self):
            def sample(nonce, outcome):
                return Sample('shared', 'write', nonce, outcome, 0, 1)
            rows = [sample('ok', 'ok'), sample('denied', 'denied'),
                    sample('unknown', 'native MCP transport TimeoutError')]
            self.assertTrue(reconcile(rows, ['ok', 'unknown']))
            self.assertFalse(reconcile(rows, ['ok', 'denied']))
            self.assertFalse(reconcile(rows, ['ok', 'ok']))
            self.assertFalse(reconcile(rows, []))

    unittest.main()
