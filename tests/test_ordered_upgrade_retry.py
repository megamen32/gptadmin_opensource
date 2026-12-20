import importlib.util
from pathlib import Path

import pytest


spec = importlib.util.spec_from_file_location('ordered_ws_recovery', Path(__file__).parent / 'e2e/node/ordered_ws_recovery.py')
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)


def bare_probe(recovery, **extra):
    """A prober without its loops, for calling one write() at a time."""
    probe = object.__new__(module.UpgradeProber)
    probe.recovery, probe.started_at, probe.healthy_at = recovery, module.time.monotonic(), None
    probe.lock = module.threading.Lock()
    probe.writes = probe.write_failures = probe.refusals = 0
    probe.write_gap, probe.error, probe.refusal_details = [None, None], None, {}
    for name, value in extra.items():
        setattr(probe, name, value)
    return probe


def test_only_explicit_unexecuted_refusals_are_retried():
    decide = module.upgrade_retry_allowed
    receipt = {'http_status': 503, 'detail': 'executor WebSocket is reconnecting', 'executed': False, 'retryable': True}
    assert decide('write', receipt, 10, 0, None)
    assert decide('write', {**receipt, 'detail': 'node is draining; retry after drain completes'}, 10, 0, None)
    assert not decide('write', {**receipt, 'executed': True}, 10, 0, None)
    # A pre-#314 base (1247) refuses before dispatch with the same fence detail and
    # retryable:true but no executed marker; it was never handed to an executor.
    legacy = {k: v for k, v in receipt.items() if k != 'executed'}
    assert decide('write', legacy, 10, 0, None)
    assert decide('write', {**legacy, 'detail': 'node is draining; retry after drain completes'}, 10, 0, None)
    assert not decide('write', {**legacy, 'retryable': False}, 10, 0, None)
    assert not decide('write', {**legacy, 'http_status': 500}, 10, 0, None)
    assert not decide('write', {**receipt, 'outcome': 'unknown'}, 10, 0, None)
    assert not decide('write', {**receipt, 'detail': 'other'}, 10, 0, None)
    assert not decide('write', {}, 10, 0, None)
    assert decide('read', {'code': 'owner_unavailable', 'retryable': True}, 10, 0, None)
    assert not decide('read', {'code': 'not_found', 'retryable': True}, 10, 0, None)
    assert not decide('write', receipt, 195, 0, None)
    assert not decide('write', receipt, 40, 0, 10)


def test_write_retry_reuses_nonce_and_checks_receipt(monkeypatch):
    class Recovery:
        def __init__(self):
            self.nonces = []
            self.receipts = []

        def start(self, phase, nonce):
            self.nonces.append(nonce)
            if len(self.nonces) == 1:
                raise AssertionError((phase, 'failed', {'receipt': {'http_status': 503,
                    'detail': 'executor WebSocket is reconnecting', 'executed': False, 'retryable': True}}))
            return nonce

        def receipt(self, task, phase, read_task):
            self.receipts.append(task)

    monkeypatch.setattr(module.time, 'sleep', lambda _: None)
    probe = bare_probe(Recovery())
    probe.write()
    assert len(probe.recovery.nonces) == 2
    assert len(set(probe.recovery.nonces)) == 1
    assert probe.recovery.receipts == [probe.recovery.nonces[0]]
    assert probe.write_failures == 0


def test_unknown_write_outcome_is_never_replayed():
    class Recovery:
        calls = 0

        def start(self, phase, nonce):
            self.calls += 1
            raise AssertionError((phase, 'failed', {'receipt': {'outcome': 'unknown'}}))

    probe = bare_probe(Recovery())
    probe.write()
    assert probe.recovery.calls == 1
    assert probe.write_failures == 1


def test_unknown_owner_retry_policy_retried_same_nonce_once_writer_healthy(monkeypatch):
    receipt = {'outcome': 'unknown', 'http_status': 502,
               'detail': 'node connection closed or returned no valid receipt',
               'retry_policy': 'inspect owner or retry the same idempotency_key at owner; never replay elsewhere'}
    decide = module.upgrade_retry_allowed
    # The writer is healthy again (healthy_at set, now >= healthy_at): the receipt's
    # own retry_policy sends the same idempotency key back to the owner.
    now = module.time.monotonic()
    assert decide('write', receipt, now, now - 100, now - 5)
    # Before the writer is healthy the outcome stays unknown and fails closed.
    assert not decide('write', receipt, now - 8, now - 100, now - 5)
    # Without a healthy writer there is no owner to retry against.
    assert not decide('write', receipt, now, now - 100, None)
    # Past the bounded window it fails closed like every other retry.
    assert not decide('write', receipt, now + 40, now - 100, now - 5)
    # A different retry_policy is not an owner-retry instruction.
    assert not decide('write', {**receipt, 'retry_policy': 'never replay elsewhere'}, now, now - 100, now - 5)
    # Reads are never retried on an unknown outcome.
    assert not decide('read', receipt, now, now - 100, now - 5)

    class CanaryFailureWithReceipt(Exception):
        def __init__(self, message, receipt):
            super().__init__(message)
            self.receipt = receipt

    class Recovery:
        transport_error = CanaryFailureWithReceipt
        calls = 0
        nonces = []

        def start(self, phase, nonce=None):
            self.calls += 1
            self.nonces.append(nonce)
            if self.calls < 3:
                raise CanaryFailureWithReceipt('native MCP HTTP 502', dict(receipt))
            return nonce

        def receipt(self, task, phase, read_task=None):
            return read_task

    monkeypatch.setattr(module.time, 'sleep', lambda _: None)
    probe = object.__new__(module.UpgradeProber)
    probe.recovery, probe.started_at, probe.healthy_at = Recovery(), module.time.monotonic() - 100, module.time.monotonic() - 5
    probe.writes = probe.write_failures = 0
    probe.write_gap, probe.error = [None, None], None
    probe.task_id = 'task'
    probe.read_failures = 0
    probe.read_failures_detail = []
    probe.write()
    assert probe.recovery.nonces[0] == probe.recovery.nonces[1] == probe.recovery.nonces[2]
    assert probe.write_failures == 0


def test_transport_level_drain_refusal_is_retried_with_the_same_nonce(monkeypatch):
    class Failure(Exception):
        def __init__(self, receipt):
            super().__init__('native MCP HTTP 503')
            self.receipt = receipt

    class Recovery:
        transport_error = Failure

        def __init__(self):
            self.nonces = []

        def start(self, phase, nonce=None):
            self.nonces.append(nonce)
            if len(self.nonces) == 1:
                raise Failure({'http_status': 503, 'retryable': True,
                               'detail': 'node is draining; retry after drain completes'})
            return nonce

        def receipt(self, task, phase, read_task=None):
            return read_task

    monkeypatch.setattr(module.time, 'sleep', lambda _: None)
    probe = bare_probe(Recovery())
    probe.write()
    assert probe.recovery.nonces[0] == probe.recovery.nonces[1]
    assert probe.write_failures == 0
    assert probe.refusals == 1
    assert probe.refusal_details == {'node is draining; retry after drain completes': 1}


def test_bodyless_transport_503_stays_unknown(monkeypatch):
    class Failure(Exception):
        receipt = None

    class Recovery:
        transport_error = Failure

        def __init__(self):
            self.calls = 0

        def start(self, phase, nonce):
            self.calls += 1
            raise Failure('native MCP HTTP 503')

    monkeypatch.setattr(module.time, 'sleep', lambda _: None)
    probe = bare_probe(Recovery())
    probe.write()
    assert probe.recovery.calls == 1
    assert probe.write_failures == 1
    assert probe.refusals == 0


def test_real_transport_receipt_feeds_the_retry_rule():
    import importlib.util
    import json
    spec = importlib.util.spec_from_file_location('live_canary_native', Path(__file__).parents[1] / 'scripts/live_canary_native.py')
    native = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(native)
    decide = module.upgrade_retry_allowed
    # The answer a draining 1247 writer gives through the public ingress.
    envelope = json.dumps({'jsonrpc': '2.0', 'id': 7, 'error': {'code': -32000, 'data': {
        'detail': 'node is draining; retry after drain completes',
        'owner_endpoint': '', 'owner_target': 'hub', 'retryable': True}}}).encode()
    receipt = native._refusal_receipt(503, envelope, 7)
    assert decide('write', receipt, 10, 0, None)
    # The same deadlines apply to the real shape.
    assert not decide('write', receipt, 195, 0, None)
    assert not decide('write', receipt, 40, 0, 10)
    # Not a known fence, another request's answer, a bare 503 and any 502 stay unknown.
    fence = json.dumps({'detail': 'ordered writer changed', 'reason': 'writer_changed', 'executed': False}).encode()
    assert not decide('write', native._refusal_receipt(503, fence, 7), 10, 0, None)
    assert not decide('write', native._refusal_receipt(503, envelope, 8), 10, 0, None)
    assert not decide('write', native._refusal_receipt(503, b'', 7), 10, 0, None)
    assert not decide('write', native._refusal_receipt(502, envelope, 7), 10, 0, None)


def test_three_concurrent_writers_each_retry_once_and_execute_once(monkeypatch):
    import threading

    class Failure(Exception):
        def __init__(self, receipt):
            super().__init__('native MCP HTTP 503')
            self.receipt = receipt

    drain = {'http_status': 503, 'detail': 'node is draining; retry after drain completes',
             'owner_target': 'hub', 'retryable': True}

    class Recovery:
        transport_error = Failure

        def __init__(self):
            self.guard = threading.Lock()
            self.attempts, self.done = [], []

        def start(self, phase, nonce=None):
            with self.guard:
                first = nonce not in self.attempts
                self.attempts.append(nonce)
            if first:
                raise Failure(drain)
            return nonce

        def receipt(self, task, phase, read_task=None):
            with self.guard:
                self.done.append(task)

    monkeypatch.setattr(module.time, 'sleep', lambda _: None)
    recovery = Recovery()
    probe = bare_probe(recovery)
    threads = [threading.Thread(target=probe.write) for _ in range(3)]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join(15)
    assert not any(thread.is_alive() for thread in threads)
    assert probe.writes == 3 and probe.write_failures == 0
    assert probe.refusals == 3
    assert probe.refusal_details == {'node is draining; retry after drain completes': 3}
    assert sorted(recovery.attempts) == sorted(recovery.attempts[1::2] + recovery.attempts[0::2])
    assert len(set(recovery.attempts)) == 3 and sorted(recovery.done) == sorted(set(recovery.attempts))


def test_judge_without_a_refusal_cannot_claim_the_window_was_exercised(monkeypatch):
    class Recovery:
        def upgrade_read(self, task_id):
            return {'taskId': task_id}

        def start(self, phase, nonce=None):
            return nonce

        def receipt(self, task, phase, read_task=None):
            return None

    monkeypatch.setattr(module.time, 'sleep', lambda _: None)
    probe = module.UpgradeProber(Recovery(), 'task')
    probe.stop.set()
    assert probe.judge('window') == 0
    with pytest.raises(AssertionError, match='no explicit refusal observed'):
        module.UpgradeProber.judge(probe, 'window', require_refusal=True)


def test_writer_drain_fence_never_replaces_without_a_verified_drain():
    def adapter(answer, calls):
        def call(name, *args):
            calls.append((name,) + args)
            return answer(name)
        return call

    def answer(value):
        return lambda name: {'begin': True, 'wait_ready': {'ready_to_stop': True, 'draining': True},
                             'cancel': True}[name] if name != 'wait_ready' or value is None else value

    calls = []
    with module.writer_drain_fence(adapter(answer(None), calls), 45):
        calls.append('replaced the legacy reader')
    assert calls == [('begin',), ('wait_ready', 45), 'replaced the legacy reader', ('cancel',)]

    # No drain endpoint or a refused begin: nothing is replaced.
    calls = []
    refused = lambda name: False if name == 'begin' else answer(None)(name)
    with pytest.raises(RuntimeError, match='begin was refused'):
        with module.writer_drain_fence(adapter(refused, calls)):
            calls.append('replaced the legacy reader')
    assert calls == [('begin',)]

    # Not ready in time: nothing is replaced and the drain is still cancelled.
    calls = []
    not_ready = lambda name: {'ready_to_stop': False} if name == 'wait_ready' else answer(None)(name)
    with pytest.raises(RuntimeError, match='ready_to_stop'):
        with module.writer_drain_fence(adapter(not_ready, calls)):
            calls.append('replaced the legacy reader')
    assert calls == [('begin',), ('wait_ready', 75), ('cancel',)]   # the default wait is the supported one

    # A failure inside the fenced section still cancels the drain; a lost cancel is reported.
    calls = []
    with pytest.raises(ValueError, match='reader failed'):
        with module.writer_drain_fence(adapter(answer(None), calls)):
            raise ValueError('reader failed')
    assert calls == [('begin',), ('wait_ready', 75), ('cancel',)]   # the default wait is the supported one
    lost = lambda name: False if name == 'cancel' else answer(None)(name)
    with pytest.raises(RuntimeError, match='cancel failed'):
        with module.writer_drain_fence(adapter(lost, [])):
            pass


def test_planned_upgrade_reports_first_timeout_even_if_next_read_would_succeed(monkeypatch):
    import io
    import itertools
    import json
    import sys
    import urllib.request
    from scripts import live_canary_native

    monkeypatch.setitem(sys.modules, 'live_canary_native', live_canary_native)
    calls = []

    class Opener:
        def open(self, request, timeout):
            payload = json.loads(request.data)
            calls.append(payload['params']['taskId'])
            if len(calls) == 1:
                raise TimeoutError('admitted receipt read timed out during handoff')
            return io.BytesIO(json.dumps({
                'jsonrpc': '2.0', 'id': payload['id'], 'result': {'taskId': calls[-1]},
            }).encode())

    monkeypatch.setattr(urllib.request, 'build_opener', lambda *args: Opener())
    recovery = object.__new__(module.Recovery)
    recovery.serial = itertools.count(100)
    recovery.shell_url = 'http://127.0.0.1:4443/mcp'
    recovery.bearer = 'synthetic'
    recovery.metadata = lambda: {}
    probe = bare_probe(recovery, task_id='retained-task', reads=0, read_failures=0,
                       read_failures_detail=[])
    probe.read()
    assert probe.read_failures == 1, 'continuity gate hid a first-attempt timeout'
    assert calls == ['retained-task']
    assert probe.read_failures_detail == ['await_headers:timeout']


def test_planned_upgrade_diagnostics_are_bounded_and_do_not_log_receipts(capsys):
    class Recovery:
        def upgrade_read(self, task_id):
            raise module.UpgradeReadFailure({
                "code": "owner_unavailable", "retryable": True,
                "message": "must-not-appear-private-provider-text",
            })

    probe = bare_probe(Recovery(), task_id="must-not-appear-task-id",
                       reads=0, read_failures=0, read_failures_detail=[],
                       diagnostic_samples=[], diagnostic_phase="reader-upgrade",
                       diagnostic_topology=lambda: {"members": [{"name": "b", "hub_up": False}]})
    for _ in range(10):
        probe.read()
    rows = [module.json.loads(line.removeprefix("upgrade-observation "))
            for line in capsys.readouterr().out.splitlines() if line.startswith("upgrade-observation ")]
    assert len(rows) == 6, "first six failures must preserve diagnostic evidence"
    assert all(row["phase"] == "reader-upgrade" and row["reason"] == "owner_unavailable"
               and row["stage"] == "rpc_result" and row["elapsed_ms"] >= 0
               and row["topology"]["members"][0]["hub_up"] is False for row in rows)
    assert "must-not-appear" not in repr(rows) + repr(probe.read_failures_detail)
