"""Unit checks for the disposable retry E2E's safe cleanup and receipt handling."""
import importlib
import sys
from pathlib import Path
from types import SimpleNamespace

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent / 'e2e' / 'node'))
try:
    fixture = importlib.import_module('autoupdate_verified_retry')
finally:
    sys.path.pop(0)


def test_cleanup_removes_only_known_cpu_dropin(tmp_path):
    unit = tmp_path / 'test.service.d'
    unit.mkdir()
    dropin = unit / 'zzzzzz-node-cpu.conf'
    dropin.write_text(fixture.node.CPU_DROPIN)
    fixture.cleanup_cpu_dropin(dropin)
    assert not unit.exists()


def test_cleanup_refuses_foreign_dropin(tmp_path):
    unit = tmp_path / 'test.service.d'
    unit.mkdir()
    dropin = unit / 'zzzzzz-node-cpu.conf'
    dropin.write_text('foreign')
    with pytest.raises(RuntimeError, match='unexpected'):
        fixture.cleanup_cpu_dropin(dropin)
    assert dropin.read_text() == 'foreign'


def test_consumer_waits_on_exact_handle_without_replaying_effect(monkeypatch):
    calls = []
    def fake_rpc(hub, seq, tool, code):
        calls.append((seq, tool, code))
        if len(calls) == 1:
            return {'status': 'running', 'wait': {'args': {'taskId': 'task-1'}}}
        return {'status': 'completed', 'taskId': 'task-1', 'result': {'stdout': 'one'}}
    monkeypatch.setattr(fixture, 'rpc', fake_rpc)
    monkeypatch.setattr(fixture, 'exact_stdout', lambda result: result['stdout'])
    assert fixture.fixture_command(SimpleNamespace(target='fixture'), 1, {'cmd': 'append one'}) == 'one'
    assert len(calls) == 2
    assert 'shell_exec' in calls[0][2] and 'append one' in calls[0][2]
    assert 'idempotency_key' in calls[0][2] and 'verified-retry-fixture-1' in calls[0][2]
    assert 'mcp.tasks.wait' in calls[1][2] and 'task-1' in calls[1][2]
    assert 'append one' not in calls[1][2]


def test_fanotify_package_open_event_requires_exact_pid_and_permission():
    event = fixture.FAN_METADATA.pack(24, 3, 0, 24, fixture.FAN_OPEN_PERM, 17, 42)
    assert fixture.package_open_event(event, 42) == 17
    for malformed in (event + event, event[:-1],
                      fixture.FAN_METADATA.pack(24, 3, 0, 24, 0, 17, 42),
                      fixture.FAN_METADATA.pack(24, 3, 0, 24, fixture.FAN_OPEN_PERM, -1, 42)):
        with pytest.raises(RuntimeError, match="permission event"):
            fixture.package_open_event(malformed, 42)
    with pytest.raises(RuntimeError, match="unverified"):
        fixture.package_open_event(event, 99)


def test_manager_alarm_observation_checks_signal_is_caught_not_blocked():
    import os
    import signal
    with fixture.node.UpdateBudget(10):
        assert fixture.manager_alarm_armed(os.getpid())
        prior = signal.pthread_sigmask(signal.SIG_BLOCK, {signal.SIGALRM})
        try:
            assert not fixture.manager_alarm_armed(os.getpid())
        finally:
            signal.pthread_sigmask(signal.SIG_SETMASK, prior)


def test_candidate_start_latch_only_blocks_candidate(tmp_path):
    import subprocess
    import time
    old = tmp_path/"old"; old.mkdir()
    new = tmp_path/"new"; new.mkdir()
    current = tmp_path/"current"; current.symlink_to(old)
    latch = tmp_path/"latch"; latch.touch()
    marker = tmp_path/"started"
    script = tmp_path/"wait.sh"
    script.write_text(fixture.candidate_start_latch(latch, marker, current, old))
    subprocess.run(["sh", str(script)], check=True, timeout=2)
    assert not marker.exists()
    current.unlink(); current.symlink_to(new)
    process = subprocess.Popen(["sh", str(script)])
    try:
        deadline = time.monotonic()+2
        while not marker.exists() and time.monotonic() < deadline:
            time.sleep(.01)
        assert marker.exists() and process.poll() is None
        current.unlink(); current.symlink_to(old)
        assert process.wait(timeout=2) == 0
    finally:
        if process.poll() is None:
            latch.unlink(missing_ok=True)
            process.wait(timeout=2)


def test_native_primary_fixture_refuses_unprivileged_host(monkeypatch, tmp_path):
    monkeypatch.setattr(fixture.os, "geteuid", lambda: 1000)
    with pytest.raises(RuntimeError, match="disposable"):
        fixture.run_primary_deadlines(tmp_path/"previous", tmp_path/"candidate")
