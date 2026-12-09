#!/usr/bin/env python3
"""Local logic checks for the modern conformance gate, not integration evidence."""
import unittest

import mcp_modern_conformance as gate


class ModernGateTest(unittest.TestCase):
    def test_discovery_rejects_legacy_and_false_positive_responses(self):
        for response in (
            {"jsonrpc": "2.0", "id": 1, "error": {"code": -32601}},
            {"jsonrpc": "2.0", "id": 1, "result": {}},
            {"jsonrpc": "2.0", "id": 2, "result": {"resultType": "complete", "supportedVersions": ["2026-07-28"], "capabilities": {}, "_meta": {"io.modelcontextprotocol/serverInfo": {"name": "x", "version": "1"}}}},
        ):
            with self.subTest(response=response), self.assertRaises(AssertionError):
                gate.check_discovery(response)

    def test_discovery_accepts_valid_response(self):
        gate.check_discovery({"jsonrpc": "2.0", "id": 1, "result": {"resultType": "complete", "supportedVersions": ["2026-07-28"], "capabilities": {}, "_meta": {"io.modelcontextprotocol/serverInfo": {"name": "x", "version": "1"}}}})
        gate.check_discovery({"jsonrpc": "2.0", "id": 1, "result": {"resultType": "complete", "supportedVersions": ["2026-07-28"], "capabilities": {}}})

    def test_gate_requires_both_roles_cap_and_every_negative_check(self):
        good = {"cgroup_memory_limit_bytes": 1024 ** 3, "roles": [
            {"role": "node", "checks": dict.fromkeys(gate.CHECKS, True)},
            {"role": "standalone", "checks": dict.fromkeys(gate.CHECKS, True)},
        ]}
        self.assertTrue(gate.gate_passes(good))
        good["roles"][1]["checks"]["modern_header_mismatch_rejected"] = False
        self.assertFalse(gate.gate_passes(good))
        good["roles"][1]["checks"]["modern_header_mismatch_rejected"] = True
        good["cgroup_memory_limit_bytes"] = None
        self.assertFalse(gate.gate_passes(good))
        good["cgroup_memory_limit_bytes"] = 1024 ** 3
        good["roles"].pop()
        self.assertFalse(gate.gate_passes(good))

    def test_modern_result_is_strict(self):
        self.assertFalse(gate.modern_success({"jsonrpc": "2.0", "id": 6, "result": {"content": []}}, 6))
        self.assertFalse(gate.modern_success({"jsonrpc": "2.0", "id": 7, "result": {"resultType": "complete", "content": []}}, 6))
        self.assertTrue(gate.modern_success({"jsonrpc": "2.0", "id": 6, "result": {"resultType": "complete", "content": []}}, 6))

    def test_read_requires_actual_completed_result(self):
        self.assertFalse(gate.read_succeeded({"content": [{"text": "conformance-read-ok"}]}, "node"))
        self.assertFalse(gate.read_succeeded({"structuredContent": {"status": "failed", "result": "conformance-read-ok"}}, "node"))
        self.assertTrue(gate.read_succeeded({"structuredContent": {"status": "completed", "result": "conformance-read-ok"}}, "node"))


if __name__ == "__main__":
    unittest.main()
