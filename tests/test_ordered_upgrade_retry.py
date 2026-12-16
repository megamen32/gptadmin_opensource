import importlib.util
from pathlib import Path


spec = importlib.util.spec_from_file_location('ordered_ws_recovery', Path(__file__).parent / 'e2e/node/ordered_ws_recovery.py')
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)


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
    probe = object.__new__(module.UpgradeProber)
    probe.recovery, probe.started_at, probe.healthy_at = Recovery(), module.time.monotonic(), None
    probe.writes = probe.write_failures = 0
    probe.write_gap, probe.error = [None, None], None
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

    probe = object.__new__(module.UpgradeProber)
    probe.recovery, probe.started_at, probe.healthy_at = Recovery(), module.time.monotonic(), None
    probe.writes = probe.write_failures = 0
    probe.write_gap, probe.error = [None, None], None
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
    probe = object.__new__(module.UpgradeProber)
    probe.recovery, probe.started_at, probe.healthy_at = Recovery(), module.time.monotonic(), None
    probe.writes = probe.write_failures = 0
    probe.write_gap, probe.error = [None, None], None
    probe.task_id = 'task'
    probe.read_failures = 0
    probe.read_failures_detail = []
    probe.healthy_at = None
    probe.write()
    assert probe.recovery.nonces[0] == probe.recovery.nonces[1]
    assert probe.write_failures == 0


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
    probe = object.__new__(module.UpgradeProber)
    probe.recovery, probe.started_at, probe.healthy_at = Recovery(), module.time.monotonic(), None
    probe.writes = probe.write_failures = 0
    probe.write_gap, probe.error = [None, None], None
    probe.write()
    assert probe.recovery.calls == 1
    assert probe.write_failures == 1
