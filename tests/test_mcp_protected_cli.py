"""CLI roundtrip checks for redacted, endpoint-bound protected headers."""

import argparse
import contextlib
import copy
import io
from pathlib import Path
import tempfile
import unittest

import cli


class ProtectedNode:
    target = "control:unit"

    def __init__(self):
        self.agent = {"ref": "private", "name": "Private", "enabled": True,
                      "url": "https://example.test/mcp", "transport": "streamable-http",
                      "owner_profile_id": "existing-owner"}
        self.writes = []

    def call(self, tool, args):
        assert tool == "mcp_manage"
        if args["action"] == "list":
            return {"agents": [dict(self.agent, config_revision="a" * 64,
                                     has_protected_headers=True)]}
        if args["action"] == "config":
            return {"agent": copy.deepcopy(self.agent), "config_revision": "a" * 64,
                    "has_protected_headers": True}
        assert args["action"] == "upsert"
        self.writes.append(copy.deepcopy(args))
        return {"action": "upsert", "ref": "private", "config_revision": "b" * 64}


def force_args(**changes):
    values = dict(name="private", url="https://example.test/mcp", command=None,
                  args=[], env=[], cwd=None, disabled=False, force=True, status=False,
                  header_file=None, header_secret=[], bearer_secret=None,
                  owner_profile=None, oauth=False, transport=None)
    values.update(changes)
    return argparse.Namespace(**values)


class ProtectedHeaderRoundtripTests(unittest.TestCase):
    def run_add(self, node, args):
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            return cli._mcp_node_add(node, args)

    def test_same_endpoint_roundtrip_omits_internal_credential_fields(self):
        node = ProtectedNode()
        self.run_add(node, force_args())
        self.assertEqual(len(node.writes), 1)
        self.assertEqual(node.writes[0]["expected_revision"], "a" * 64)
        config = node.writes[0]["config"]
        for field in ("header_credential", "admin_attached", "has_protected_headers"):
            self.assertNotIn(field, config)

    def test_endpoint_change_with_hidden_auth_is_refused(self):
        node = ProtectedNode()
        with self.assertRaises(SystemExit):
            self.run_add(node, force_args(url="https://example.test/different-path"))
        self.assertEqual(node.writes, [])

    def test_ordinary_header_replacement_cannot_drop_protected_auth(self):
        node = ProtectedNode()
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "headers"
            path.write_text("Authorization: Bearer unit-replacement\n")
            path.chmod(0o600)
            with self.assertRaises(SystemExit):
                self.run_add(node, force_args(header_file=str(path)))
        self.assertEqual(node.writes, [])

    def test_oauth_mode_change_with_hidden_headers_is_refused(self):
        node = ProtectedNode()
        with self.assertRaises(SystemExit):
            self.run_add(node, force_args(oauth=True))
        self.assertEqual(node.writes, [])


if __name__ == "__main__":
    unittest.main()
