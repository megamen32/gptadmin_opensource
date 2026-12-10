"""Pure policy tables only; real SSH acceptance is a separate release check.

No temporary files, environment access, clocks, processes, sockets or mocks.
Run with: python3 -m unittest discover -s tests -p test_ssh_shellmcp_once.py
"""

import copy
import json
import unittest

from tools import ssh_shellmcp_once as helper


class OneShotPolicyTests(unittest.TestCase):
    def test_request_defaults_and_explicit_remote_values(self):
        cases = [
            ({"cmd": "ubus call system board"}, "root",
             {"cmd": "ubus call system board", "cwd": "/", "run_as_user": "root", "timeout": 30}),
            ({"cmd": "pwd", "timeout": 1}, "operator",
             {"cmd": "pwd", "cwd": "/", "run_as_user": "operator", "timeout": 1}),
            ({"cmd": "printf '%s' 'текст'", "cwd": "relative dir", "run_as_user": "other", "timeout": 300},
             "root", {"cmd": "printf '%s' 'текст'", "cwd": "relative dir", "run_as_user": "other", "timeout": 300}),
        ]
        for request, ssh_user, expected in cases:
            with self.subTest(request=request, ssh_user=ssh_user):
                self.assertEqual(helper.parse_request(json.dumps(request).encode(), ssh_user), expected)

    def test_request_rejects_invalid_or_additional_capabilities(self):
        cases = [
            ("empty", b""), ("malformed", b"{"), ("two requests", b'{}\n{}'),
            ("array", b"[]"), ("null", b"null"), ("no command", b"{}"),
            ("oversize", b" " * (helper.MAX_INPUT + 1)),
        ]
        for key in ("argv", "stdin", "secret_env", "background", "method"):
            cases.append(("extra " + key, json.dumps({"cmd": "true", key: "unused"}).encode()))
        for key in ("cmd", "cwd", "run_as_user"):
            for value in (None, False, 4, [], "", " \t", "x\0y"):
                cases.append((key + "=" + repr(value), json.dumps({"cmd": "true", key: value}).encode()))
        for value in (None, True, 0, -1, 301, 1.5, "10"):
            cases.append(("timeout=" + repr(value), json.dumps({"cmd": "true", "timeout": value}).encode()))
        for label, raw in cases:
            with self.subTest(case=label), self.assertRaises(ValueError):
                helper.parse_request(raw, "root")

    def test_ssh_snapshot_is_filtered_and_not_mutated(self):
        base = {"SSH_HOST": "203.0.113.10", "SSH_USER": "root", "SSH_KNOWN_HOSTS_FILE": "~/known_hosts"}
        cases = [
            (base, base),
            ({**base, "SSH_HOST": " host ", "SSH_USER": " operator ", "SSH_KNOWN_HOSTS_FILE": " /keys/known ",
              "SSH_PORT": "22", "SSH_PASSWORD": "  unit-password  ", "HUB_URL": "https://hub.invalid"},
             {"SSH_HOST": "host", "SSH_USER": "operator", "SSH_KNOWN_HOSTS_FILE": "/keys/known",
              "SSH_PORT": "22", "SSH_PASSWORD": "  unit-password  "}),
            ({**base, "SSH_PORT": "65535", "SSH_KEY_PATH": "relative-key", "SSH_KEY": "~/key", "SSH_AUTH_SOCK": "/parent/agent"},
             {**base, "SSH_PORT": "65535", "SSH_KEY_PATH": "relative-key", "SSH_KEY": "~/key"}),
            ({**base, "SSH_PORT": ""}, {**base, "SSH_PORT": ""}),
        ]
        for snapshot, expected in cases:
            with self.subTest(snapshot=snapshot):
                before = copy.deepcopy(snapshot)
                self.assertEqual(helper.validate_ssh_config(snapshot), expected)
                self.assertEqual(snapshot, before)

    def test_ssh_snapshot_rejects_missing_intent_and_invalid_ports(self):
        base = {"SSH_HOST": "router", "SSH_USER": "root", "SSH_KNOWN_HOSTS_FILE": "/keys/known"}
        cases = []
        for key in base:
            cases.append(("missing " + key, {name: value for name, value in base.items() if name != key}))
            for value in ("", " \t"):
                cases.append(("empty " + key, {**base, key: value}))
        for port in ("0", "65536", "-1", "x", "22.0", " 22"):
            cases.append(("port " + port, {**base, "SSH_PORT": port}))
        for label, snapshot in cases:
            with self.subTest(case=label), self.assertRaises(ValueError):
                helper.validate_ssh_config(snapshot)

    def test_child_environment_isolated_plan(self):
        snapshot = {"HOME": "/home/local", "PATH": "/usr/bin", "USER": "local", "LANG": "C.UTF-8",
                    "LC_TIME": "C", "TZ": "UTC", "HUB_URL": "https://parent.invalid",
                    "HUB_TOKEN": "parent-secret", "SHELLMCP_MCP_CONFIG": "/parent/registry",
                    "SHELL_IDENTITY_DIR": "/parent/identity", "SHELLMCP_SELF_REPAIR_DISABLE": "0",
                    "GPTADMIN_MCP_CONFIG": "/other/registry", "SHELL_HEARTBEAT": "1",
                    "SHELLMCP_QUEUE": "1", "LD_PRELOAD": "/parent/library", "UNRELATED_SECRET": "parent-secret"}
        paths = {"SHELL_IDENTITY_DIR": "identity", "SHELL_SPOOL_DIR": "spool", "SHELL_OUTBOX_DIR": "outbox",
                 "SHELLMCP_AUDIT_LOG": "execution-audit.jsonl", "SHELLMCP_MCP_CONFIG": "mcp-agents.json",
                 "SHELLMCP_FILE_BACKUP_ROOT": "backups", "SHELLMCP_FILE_CHECKPOINT_ROOT": "checkpoints", "TMPDIR": "tmp"}
        for root, user, timeout in (("/isolated/one", "root", 10), ("/isolated/two space", "operator", 300)):
            with self.subTest(root=root, user=user):
                ssh = {"SSH_HOST": "router", "SSH_USER": user, "SSH_KNOWN_HOSTS_FILE": "/keys/known",
                       "SSH_PASSWORD": "unit-password", "SSH_KEY_PATH": "/keys/existing"}
                before = copy.deepcopy((snapshot, ssh))
                env = helper.child_environment(root, ssh, timeout, snapshot)
                for key in ("HOME", "PATH", "USER", "LANG", "LC_TIME", "TZ"):
                    self.assertEqual(env[key], snapshot[key])
                for key in ("HUB_TOKEN", "GPTADMIN_MCP_CONFIG", "LD_PRELOAD", "UNRELATED_SECRET"):
                    self.assertNotIn(key, env)
                for key, value in ssh.items():
                    self.assertEqual(env[key], value)
                for key, suffix in paths.items():
                    self.assertEqual(env[key], root + "/" + suffix)
                for key, value in {"HUB_URL": "", "SHELLMCP_TRANSPORT": "stdio", "SHELLMCP_MODE": "webhook",
                                   "SHELL_HOST": "127.0.0.1", "SHELL_PORT": "0", "SHELLMCP_QUEUE": "0",
                                   "SHELL_HEARTBEAT": "0", "SHELLMCP_SELF_REPAIR_DISABLE": "1",
                                   "SHELL_DEFAULT_USER": user, "SHELL_DEFAULT_HOME": "/", "SHELL_DEFAULT_CWD": "/",
                                   "SHELLMCP_INSPECT_ROOTS": root, "EXEC_TIMEOUT": str(timeout),
                                   "SSH_TIMEOUT_S": str(timeout)}.items():
                    self.assertEqual(env[key], value)
                self.assertEqual((snapshot, ssh), before)

    def test_rpc_response_decisions(self):
        initialized = {"jsonrpc": "2.0", "id": 1, "result": {"protocolVersion": helper.PROTOCOL}}
        completed = {"jsonrpc": "2.0", "id": 2, "result": {"structuredContent": {"result": {"returncode": 0}}}}
        failed = {"jsonrpc": "2.0", "id": 2, "error": {"code": -32000, "message": "SSH unavailable"}}
        notification = {"jsonrpc": "2.0", "method": "notifications/message", "params": {}}
        cases = [(" \n", 2, False, None), (json.dumps(notification), 2, True, None),
                 (json.dumps(initialized), 1, False, initialized),
                 (json.dumps(completed), 2, False, completed), (json.dumps(failed), 2, False, failed)]
        for line, response_id, pending, expected in cases:
            with self.subTest(line=line):
                self.assertEqual(helper.parse_response(line, response_id, pending), expected)

    def test_rpc_rejects_incomplete_ambiguous_and_incompatible_replies(self):
        valid = {"jsonrpc": "2.0", "id": 2, "result": {}}
        cases = [("{", 2, False), ("[]", 2, False), ("null", 2, False),
                 (json.dumps(valid), 2, True), (json.dumps(valid), 3, False),
                 (json.dumps({**valid, "jsonrpc": "1.0"}), 2, False),
                 (json.dumps({**valid, "result": None}), 2, False),
                 (json.dumps({**valid, "result": []}), 2, False),
                 (json.dumps({**valid, "error": {}}), 2, False),
                 (json.dumps({"jsonrpc": "2.0", "id": 2}), 2, False),
                 (json.dumps({"jsonrpc": "2.0", "id": 1, "error": {"message": "denied"}}), 1, False),
                 (json.dumps({"jsonrpc": "2.0", "id": 1, "result": {"protocolVersion": "different"}}), 1, False)]
        for line, response_id, pending in cases:
            with self.subTest(line=line, response_id=response_id, pending=pending), self.assertRaises(ValueError):
                helper.parse_response(line, response_id, pending)

    def test_result_success_uses_real_remote_returncode(self):
        good = {"structuredContent": {"result": {"returncode": 0, "stdout": "remote output"}}}
        cases = [({"result": good}, True), ({"result": {**good, "isError": True}}, False),
                 ({"result": good, "error": {"message": "failure"}}, False),
                 ({"error": {"message": "SSH unavailable"}}, False), ({"result": {}}, False),
                 ({"result": {"structuredContent": []}}, False),
                 ({"result": {"structuredContent": {"result": {}}}}, False)]
        for returncode in (127, -1, 124, None, "0"):
            cases.append(({"result": {"structuredContent": {"result": {"returncode": returncode}}}}, False))
        for response, expected in cases:
            with self.subTest(response=response):
                before = copy.deepcopy(response)
                self.assertEqual(helper.result_success(response), expected)
                self.assertEqual(response, before)

    def test_redaction_is_recursive_exact_and_not_mutating(self):
        cases = [("unit-secret", "unit-secret", "[REDACTED]"),
                 ("prefix unit-secret suffix", "unit-secret", "prefix [REDACTED] suffix"),
                 ({"unit-secret": ["unit-secret", 0, None, False]}, "unit-secret",
                  {"[REDACTED]": ["[REDACTED]", 0, None, False]}),
                 ({"stdout": "public"}, "unit-secret", {"stdout": "public"}),
                 (["unchanged", 5, None], "", ["unchanged", 5, None]),
                 (" value ", " value ", "[REDACTED]")]
        for value, password, expected in cases:
            with self.subTest(value=value):
                before = copy.deepcopy(value)
                self.assertEqual(helper.redact(value, password), expected)
                self.assertEqual(value, before)


if __name__ == "__main__":
    unittest.main()
