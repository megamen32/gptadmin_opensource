"""One strict retirement boundary: no stopped writer without durable proof."""
from pathlib import Path
import sys
import types

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "scripts"))
import gptadmin_node_manage as manager


def test_manager_does_not_retire_when_prepared_slot_receipt_cannot_be_persisted(tmp_path):
    trace = []
    candidate = object()

    def save(phase, _):
        trace.append(phase)
        if phase == "retiring":
            raise OSError("test journal failure")

    steps = types.SimpleNamespace(
        prepare=lambda: candidate,
        old_serving=lambda: True,
        hold=lambda: True,
        retire_old=lambda: trace.append("STOP") or True,
        activate=lambda _: True,
        verify_candidate=lambda _: True,
        release=lambda: True,
        verify_public=lambda _: True,
        cancel_candidate=lambda _: trace.append("CANCEL") or True,
        restore_old=lambda: trace.append("RESTORE") or True,
    )
    with pytest.raises(OSError, match="journal failure"):
        manager.managed_planned_transaction(steps, save)
    assert "STOP" not in trace and "RESTORE" not in trace
    assert trace == ["prepared", "holding", "retiring", "CANCEL", "rolled-back"]


def test_manager_keeps_the_old_route_and_never_prepares_if_drain_refuses():
    trace = []
    steps = types.SimpleNamespace(
        old_serving=lambda: trace.append("old-serves") or True,
        pre_drain=lambda: trace.append("drain") or False,
        undo_drain=lambda: trace.append("undo") or True,
    )
    with pytest.raises(manager.RuntimeFailure, match="did not drain before cutover"):
        manager.managed_planned_transaction(steps, lambda phase, candidate: trace.append((phase, candidate)))
    assert trace == ["old-serves", ("draining", None), "drain", "undo", ("rolled-back", None)]


@pytest.mark.parametrize("arguments", [
    {"planned_receipt": "existing"},
    {"planned_profile": Path("/unused")},
])
def test_planned_argument_cannot_fall_back_to_ordinary_update(arguments):
    args = types.SimpleNamespace(**arguments)
    with pytest.raises(manager.UsageError, match="require both"):
        manager.cmd_update(args, None, None)
    with pytest.raises(manager.UsageError, match="require both"):
        manager.cmd_rollback(args, None, None)


def test_planned_channel_request_is_refused_before_any_channel_dispatch():
    args = types.SimpleNamespace(planned_receipt="existing", planned_profile=Path("/unused"))
    with pytest.raises(manager.UsageError, match="refusing channel fallback"):
        manager.cmd_update(args, None, None)


def test_reader_refusal_has_stable_machine_reason_and_does_not_assert_compatibility():
    with pytest.raises(manager.PlannedReaderIncompatibility) as refusal:
        manager.require_planned_update_role({"GPTADMIN_AUTH_MODE": "reader"})
    diagnostic = refusal.value.diagnostic()
    assert diagnostic["code"] == "planned_reader_history_fence_unverified"
    assert diagnostic["phase"] == "preflight"
    assert diagnostic["state_changed"] is False
    manager.require_planned_update_role({"GPTADMIN_AUTH_MODE": "writer"})


def capability_response(challenge, **overs):
    request = challenge.request()
    return {"schema": "gptadmin.planned-capability/v1", "nonce": request["nonce"],
            "expires_unix": request["expires_unix"], "identity": request["expected"],
            "exact_local_completed_receipt": True, "local_write_admission_fence": True, **overs}


def test_planned_capability_requires_fresh_one_use_challenge():
    values = {"wall": 100, "mono": 33}
    challenge = manager.PlannedCapabilityChallenge({"pid": 42, "authority_generation": 1},
                                                    wall=lambda: values["wall"],
                                                    monotonic=lambda: values["mono"])
    proof = capability_response(challenge)
    assert challenge.consume(proof)
    with pytest.raises(manager.PreflightError, match="already consumed"):
        challenge.consume(proof)
    stale = manager.PlannedCapabilityChallenge({"pid": 42}, wall=lambda: values["wall"],
                                               monotonic=lambda: values["mono"])
    values["mono"] += 8
    with pytest.raises(manager.PreflightError, match="live challenge"):
        stale.consume(capability_response(stale))


@pytest.mark.parametrize("change", [
    {"identity": {"pid": 43, "authority_generation": 1}},
    {"identity": {"pid": 42, "authority_generation": True}},
    {"exact_local_completed_receipt": False},
    {"local_write_admission_fence": False},
    {"schema": ""},
    {"nonce": "previous-nonce"},
])
def test_planned_capability_refuses_wrong_or_legacy_response(change):
    challenge = manager.PlannedCapabilityChallenge({"pid": 42, "authority_generation": 1})
    with pytest.raises(manager.PreflightError, match="live challenge"):
        challenge.consume(capability_response(challenge, **change))
    with pytest.raises(manager.PreflightError, match="already consumed"):
        challenge.consume(capability_response(challenge))


def _writer_ack_expected():
    return {
        "writer": {"node_id": "writer-a", "pid": 1100, "invocation": "a" * 32,
                   "git_commit": "a" * 40, "authority_generation": 15},
        "member": {"node_id": "member-b", "pid": 2210, "invocation": "b" * 32,
                    "git_commit": "b" * 40, "authority_generation": 15,
                    "executor_id": "executor-b", "executor_fingerprint": "fingerprint-b"},
        "drain_nonce": "3" * 32,
    }


@pytest.mark.parametrize("failure", ["absent", "new-writer", "new-generation", "new-member",
                                      "wrong-invocation", "old-observation", "wrong-drain", "too-late"])
@pytest.mark.parametrize("after_hold", [False, True])
def test_planned_reader_writer_ack_preserves_old_on_unproven_retirement(failure, after_hold):
    trace, calls = [], []
    now = [100.0]
    expected = _writer_ack_expected()

    def obtain(challenge):
        calls.append(challenge)
        proof = {"schema": "gptadmin.planned-writer-drain-ack/v1", "challenge":challenge["challenge"],
                 "expectation":challenge["expected"], "observed_at":100,
                 "member_state":"draining", "write_admission_closed":True,
                 "lease_expires_at":110}
        if after_hold and len(calls) == 1:
            return proof
        if failure == "absent":
            return None
        if failure == "new-writer":
            proof["expectation"]["writer"]["node_id"] = "writer-other"
        if failure == "new-generation":
            proof["expectation"]["writer"]["authority_generation"] = 16
        if failure == "new-member":
            proof["expectation"]["member"]["node_id"] = "member-other"
        if failure == "wrong-invocation":
            proof["expectation"]["member"]["invocation"] = "c" * 32
        if failure == "wrong-drain":
            proof["expectation"]["drain_nonce"] = "4" * 32
        if failure == "old-observation":
            proof["observed_at"] = 95
        if failure == "too-late":
            now[0] += 3
        return proof

    steps = types.SimpleNamespace(
        old_serving=lambda: True, pre_drain=lambda:trace.append("DRAIN") or True,
        undo_drain=lambda:trace.append("UNDO") or True, prepare=lambda:trace.append("PREPARE") or object(),
        hold=lambda:trace.append("HOLD") or True, release=lambda:trace.append("RELEASE") or True,
        retire_old=lambda:trace.append("STOP") or True, activate=lambda _:trace.append("SWAP") or True,
        cancel_candidate=lambda _:trace.append("CANCEL") or True,
    )
    gate = manager.PlannedWriterDrainAck(expected, obtain, wall=lambda:now[0], monotonic=lambda:now[0])
    with pytest.raises(manager.RuntimeFailure, match="writer drain acknowledgement"):
        manager.managed_reader_planned_transaction(steps, lambda k, _ : trace.append(k), gate)
    assert "STOP" not in trace and "SWAP" not in trace
    assert "UNDO" in trace and trace[-1] == "rolled-back"
    assert ("PREPARE" in trace) == after_hold
    assert ("HOLD" in trace) == after_hold
    assert ("RELEASE" in trace) == after_hold
    assert len(calls) == 1 + after_hold
    if after_hold:
        assert calls[0]["challenge"] != calls[1]["challenge"]


def test_planned_writer_ack_for_first_barrier_is_not_reusable_at_retirement():
    observed = []

    def replay_first(challenge):
        observed.append(challenge)
        return {"schema": "gptadmin.planned-writer-drain-ack/v1", "challenge":observed[0]["challenge"],
                "expectation":observed[0]["expected"], "observed_at":100,
                "member_state":"draining", "write_admission_closed":True,
                "lease_expires_at":110}

    gate = manager.PlannedWriterDrainAck(_writer_ack_expected(), replay_first, wall=lambda:100.0,
                                        monotonic=lambda:7.0)
    gate.verify()
    with pytest.raises(manager.RuntimeFailure, match="writer drain acknowledgement"):
        gate.verify()
    assert observed[0]["deadline_monotonic"] == observed[1]["deadline_monotonic"] == 9.0
    assert observed[0]["challenge"] != observed[1]["challenge"]
