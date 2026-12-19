"""Preserve mutation/identity gates while retrying only expired drain observation."""
import urllib.error

import pytest

from scripts import gptadmin_node_manage as manager

REASON = "approved"
COUNTERS = {"active_submissions": 0, "active_callbacks": 0, "unfinished_executions": 0, "outbox_pending": 0}


def proof(ready=False):
    return {"reason": REASON, "ready_to_stop": ready, "draining": True,
            "counters": dict(COUNTERS, active_callbacks=0 if ready else 1)}


class Clock:
    def __init__(self):
        self.now = 0.0

    def time(self):
        return self.now

    def sleep(self, duration):
        assert 0 < duration <= .1
        self.now += duration


@pytest.mark.parametrize("wrapped", [False, True])
def test_one_transient_get_timeout_then_genuine_ready(wrapped):
    clock = Clock()
    calls = []

    def get(timeout):
        calls.append((clock.time(), timeout))
        if len(calls) == 1:
            raw = TimeoutError("do not echo private transport details")
            raise urllib.error.URLError(raw) if wrapped else raw
        return 200, proof(True)

    assert manager.wait_planned_writer_drain(200, proof(), REASON, get,
                                             deadline=2, clock=clock.time, sleep=clock.sleep)
    assert calls == [(0.1, 0.5), (0.2, 0.5)]


def test_continuous_timeout_obeys_original_aggregate_limit_without_sensitive_detail():
    clock = Clock()
    calls = []

    def get(timeout):
        calls.append(timeout)
        clock.now += timeout
        raise TimeoutError("private endpoint")

    with pytest.raises(manager.RuntimeFailure, match="deadline exhausted.*status_timeouts=1|deadline exhausted.*status_timeouts=2") as exc:
        manager.wait_planned_writer_drain(200, proof(), REASON, get,
                                          deadline=0.8, clock=clock.time, sleep=clock.sleep)
    assert "private" not in str(exc.value)
    assert clock.time() == pytest.approx(.8)
    assert calls == pytest.approx([.5, .1])


@pytest.mark.parametrize("response", [
    (401, {"detail": "protected"}), (403, {}), (503, {}), (200, ["wrong"]),
    (200, dict(proof(), reason="someone_else")),
    (200, dict(proof(), ready_to_stop="true")),
    (200, dict(proof(), counters={"raw_secret_key": 1})),
    (200, dict(proof(), ready_to_stop=True)),  # Pending counters contradict ready.
])
def test_terminal_http_or_shape_refusal_is_not_retried(response):
    clock = Clock()
    calls = []

    def get(timeout):
        calls.append(timeout)
        return response

    with pytest.raises(manager.RuntimeFailure, match="status proof refused") as exc:
        manager.wait_planned_writer_drain(200, proof(), REASON, get,
                                          deadline=3, clock=clock.time, sleep=clock.sleep)
    assert calls == [.5] and "raw_secret_key" not in str(exc.value)


def test_refused_begin_is_terminal_and_does_not_observe_or_repeat_mutation():
    clock = Clock()
    with pytest.raises(manager.RuntimeFailure, match="status proof refused"):
        manager.wait_planned_writer_drain(401, None, REASON, lambda _: pytest.fail("no GET after rejected begin"),
                                          deadline=2, clock=clock.time, sleep=clock.sleep)


def test_late_valid_response_does_not_reopen_existing_deadline():
    clock = Clock()

    def get(timeout):
        clock.now += timeout + .01
        return 200, proof(True)

    with pytest.raises(manager.RuntimeFailure, match="deadline exhausted"):
        manager.wait_planned_writer_drain(200, proof(), REASON, get,
                                          deadline=.4, clock=clock.time, sleep=clock.sleep)


def test_other_transport_error_never_retried():
    clock = Clock()
    calls = []

    def get(timeout):
        calls.append(timeout)
        raise urllib.error.URLError("non-timeout connection failure")

    with pytest.raises(urllib.error.URLError):
        manager.wait_planned_writer_drain(200, proof(), REASON, get,
                                          deadline=2, clock=clock.time, sleep=clock.sleep)
    assert calls == [.5]


def test_authoritative_ready_begin_needs_no_additional_poll():
    clock = Clock()
    assert manager.wait_planned_writer_drain(200, proof(True), REASON, lambda _: pytest.fail("no GET after ready"),
                                             deadline=2, clock=clock.time, sleep=clock.sleep)
