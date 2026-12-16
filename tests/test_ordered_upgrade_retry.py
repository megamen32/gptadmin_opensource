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
