"""Contract for the release controller, independent of systemd and ingress adapters."""
from dataclasses import replace
from types import SimpleNamespace
import unittest

from gptadmin_planned_handoff import Handoff, HandoffFailure, transition


class HandoffTest(unittest.TestCase):
    def fixture(self):
        self.events = []
        self.prepared = SimpleNamespace(pid=42)

        def operation(name, result=True):
            def call(*args):
                self.events.append(name)
                return result
            return call

        self.operation = operation
        return Handoff(
            prepare=operation("prepare", self.prepared),
            old_serving=operation("old-mcp"),
            hold=operation("hold"),
            retire_old=operation("retire-old"),
            activate=operation("activate"),
            verify_candidate=operation("candidate-mcp-and-lock"),
            release=operation("release"),
            verify_public=operation("public-mcp"),
            cancel_candidate=operation("cancel-candidate"),
            restore_old=operation("restore-old"),
        )

    def test_exact_prepared_process_is_activated_only_behind_gate(self):
        ops = self.fixture()

        def activate(candidate):
            self.assertIs(candidate, self.prepared)
            return self.operation("activate")()

        self.assertIs(transition(replace(ops, activate=activate)), self.prepared)
        self.assertEqual(self.events, [
            "prepare", "old-mcp", "hold", "retire-old", "activate",
            "candidate-mcp-and-lock", "release", "public-mcp",
        ])

    def test_healthy_socket_without_owning_state_is_not_a_cutover(self):
        ops = self.fixture()
        with self.assertRaisesRegex(HandoffFailure, "candidate proof failed"):
            transition(replace(ops, verify_candidate=self.operation("candidate-proof-failed", False)))
        self.assertEqual(self.events, [
            "prepare", "old-mcp", "hold", "retire-old", "activate",
            "candidate-proof-failed", "cancel-candidate", "restore-old", "old-mcp", "release",
        ])

    def test_restore_failure_keeps_gate_closed(self):
        ops = self.fixture()
        with self.assertRaisesRegex(HandoffFailure, "gate kept closed"):
            transition(replace(ops, activate=self.operation("activation-refused", False),
                               restore_old=self.operation("restore-failed", False)))
        self.assertEqual(self.events, [
            "prepare", "old-mcp", "hold", "retire-old", "activation-refused",
            "cancel-candidate", "restore-failed",
        ])

    def test_bad_public_proof_recloses_gate_before_restoring(self):
        ops = self.fixture()
        with self.assertRaisesRegex(HandoffFailure, "public proof failed"):
            transition(replace(ops, verify_public=self.operation("public-mismatch", False)))
        self.assertEqual(self.events, [
            "prepare", "old-mcp", "hold", "retire-old", "activate",
            "candidate-mcp-and-lock", "release", "public-mismatch", "hold",
            "cancel-candidate", "restore-old", "old-mcp", "release",
        ])

    def test_unknown_refence_never_kills_candidate_or_restores_old(self):
        ops = self.fixture()
        holds = iter((True, False))

        def hold():
            return self.operation("hold", next(holds))()

        with self.assertRaisesRegex(HandoffFailure, "gate state unknown"):
            transition(replace(ops, hold=hold, verify_public=self.operation("public-mismatch", False)))
        self.assertEqual(self.events, [
            "prepare", "old-mcp", "hold", "retire-old", "activate",
            "candidate-mcp-and-lock", "release", "public-mismatch", "hold",
        ])

    def test_old_path_unproven_never_touches_ingress_or_stops_old(self):
        ops = self.fixture()
        with self.assertRaisesRegex(HandoffFailure, "old path is not serving"):
            transition(replace(ops, old_serving=self.operation("old-down", False)))
        self.assertEqual(self.events, ["prepare", "old-down", "cancel-candidate"])

    def test_unconfirmed_hold_never_retires_old(self):
        ops = self.fixture()
        with self.assertRaisesRegex(HandoffFailure, "hold was not confirmed"):
            transition(replace(ops, hold=self.operation("hold-unknown", False)))
        self.assertEqual(self.events, [
            "prepare", "old-mcp", "hold-unknown", "cancel-candidate", "old-mcp", "release",
        ])


if __name__ == "__main__":
    unittest.main()
