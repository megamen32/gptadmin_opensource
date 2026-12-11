#!/usr/bin/env python3
"""Real protected-stdio SSH acceptance. Test driver only, never production runtime.

Runs a private parent ShellMCP and a real SSH child, checks reuse, child restart,
parent restart without resubmitting credentials, redacted readback and removal.
The only remote command is 'ubus call system board'. Supply the password through
PERSISTENT_SSH_TEST_PASSWORD (native secret_env), never a CLI argument.
"""
import argparse
import pwd
import hashlib
import json
import os
from pathlib import Path
import selectors
import signal
import subprocess
import time

PROTOCOL = "2026-07-28"
STATE_DIRS = {"SHELL_IDENTITY_DIR": "identity", "SHELL_SPOOL_DIR": "spool",
              "SHELL_OUTBOX_DIR": "outbox", "SHELLMCP_FILE_BACKUP_ROOT": "backups",
              "SHELLMCP_FILE_CHECKPOINT_ROOT": "checkpoints", "TMPDIR": "tmp"}


def prepare_environment(root, name, default_user):
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    env = {k: v for k, v in os.environ.items()
           if k in {"PATH", "HOME", "USER", "LOGNAME", "LANG", "TZ"} or k.startswith("LC_")}
    for key, directory in STATE_DIRS.items():
        path = root / directory
        path.mkdir(mode=0o700, exist_ok=True)
        env[key] = str(path)
    registry = root / "mcp-agents.json"
    if not registry.exists():
        registry.write_text("[]\n")
        registry.chmod(0o600)
    env.update({
        "SHELLMCP_TRANSPORT": "stdio", "SHELLMCP_MODE": "webhook",
        "SHELL_HOST": "127.0.0.1", "SHELL_PORT": "0", "SHELL_URL": "http://127.0.0.1:0",
        "SHELL_NAME": name, "SHELL_TOKEN": "unused-stdio-only", "HUB_URL": "",
        "SHELLMCP_QUEUE": "0", "SHELL_HEARTBEAT": "0",
        "SHELLMCP_SELF_REPAIR_DISABLE": "1", "SHELLMCP_AUDIT_LOG": str(root / "execution-audit.jsonl"),
        "SHELLMCP_MCP_CONFIG": str(registry), "SHELLMCP_INSPECT_ROOTS": str(root),
        "SHELL_DEFAULT_USER": default_user, "SHELL_DEFAULT_HOME": "/", "SHELL_DEFAULT_CWD": "/",
        "EXEC_TIMEOUT": "30", "SSH_TIMEOUT_S": "15", "LOG_LIMIT_B": "65536",
        "GPTADMIN_SHUTDOWN_GRACE_SECS": "0", "GOMAXPROCS": "2", "GOMEMLIMIT": "256MiB",
    })
    return env


class Parent:
    def __init__(self, binary, env, root):
        self.stderr = open(root / "parent-stderr.log", "ab", buffering=0)
        os.chmod(root / "parent-stderr.log", 0o600)
        self.process = subprocess.Popen([str(binary)], env=env, stdin=subprocess.PIPE,
                                        stdout=subprocess.PIPE, stderr=self.stderr,
                                        start_new_session=True)
        self.selector = selectors.DefaultSelector()
        self.selector.register(self.process.stdout, selectors.EVENT_READ)
        self.buffer = b""
        self.next_id = 0
        try:
            self.request("initialize", {"protocolVersion": PROTOCOL, "capabilities": {},
                                       "clientInfo": {"name": "protected-stdio-acceptance", "version": "1"}})
            self.send({"jsonrpc": "2.0", "method": "notifications/initialized"})
        except BaseException:
            self.close()
            raise

    def send(self, message):
        self.process.stdin.write(json.dumps(message).encode() + b"\n")
        self.process.stdin.flush()

    def request(self, method, params):
        self.next_id += 1
        expected = self.next_id
        self.send({"jsonrpc": "2.0", "id": expected, "method": method, "params": params})
        deadline = time.monotonic() + 40
        while True:
            while b"\n" in self.buffer:
                line, _, self.buffer = self.buffer.partition(b"\n")
                if not line.strip():
                    continue
                reply = json.loads(line)
                if "id" not in reply:
                    continue
                if reply.get("id") != expected or "error" in reply:
                    raise RuntimeError("parent RPC failed: " + method)
                result = reply.get("result")
                if not isinstance(result, dict):
                    raise RuntimeError("parent RPC returned no object")
                return result
            remaining = deadline - time.monotonic()
            if remaining <= 0 or not self.selector.select(remaining):
                raise RuntimeError("parent RPC timed out: " + method)
            chunk = os.read(self.process.stdout.fileno(), 65536)
            if not chunk:
                raise RuntimeError("parent RPC closed output: " + method)
            self.buffer += chunk
            if len(self.buffer) > 1024 * 1024:
                raise RuntimeError("parent RPC exceeded bounded response")

    def tool(self, name, args):
        result = self.request("tools/call", {"name": name, "arguments": args})
        if result.get("isError"):
            raise RuntimeError("tool failed: " + name)
        return result

    def close(self):
        try:
            self.process.stdin.close()
            try:
                self.process.wait(timeout=15)
            except subprocess.TimeoutExpired:
                os.killpg(self.process.pid, signal.SIGTERM)
                self.process.wait(timeout=5)
        finally:
            if self.process.poll() is None:
                os.killpg(self.process.pid, signal.SIGKILL)
                self.process.wait(timeout=5)
            self.selector.close()
            self.process.stdout.close()
            self.stderr.close()


def maps_in(value):
    if isinstance(value, dict):
        yield value
        for child in value.values():
            yield from maps_in(child)
    elif isinstance(value, list):
        for child in value:
            yield from maps_in(child)


def child_pid(parent, ref):
    reply = parent.tool("mcp_manage", {"action": "status", "ref": ref})
    for item in maps_in(reply):
        if item.get("running") and isinstance(item.get("pid"), int) and item["pid"] > 0:
            return item["pid"]
    raise RuntimeError("child status has no running process")


def board(parent, ref):
    reply = parent.tool("mcp_call", {"ref": ref, "name": "shell_exec", "arguments": {
        "cmd": "ubus call system board", "cwd": "/", "run_as_user": "root", "timeout": 20}})
    for item in maps_in(reply):
        if item.get("returncode") == 0 and isinstance(item.get("stdout"), str):
            result = json.loads(item["stdout"])
            if result.get("model") and result.get("release", {}).get("distribution") == "OpenWrt":
                return {"model": result["model"], "release": result["release"].get("version")}
    raise RuntimeError("no successful real OpenWrt board response")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--candidate", required=True, type=Path)
    parser.add_argument("--candidate-sha256", required=True)
    parser.add_argument("--source-commit", required=True)
    parser.add_argument("--child", required=True, type=Path)
    parser.add_argument("--state", required=True, type=Path)
    parser.add_argument("--ssh-host", required=True)
    parser.add_argument("--known-hosts", required=True, type=Path)
    args = parser.parse_args()
    secret = os.environ.pop("PERSISTENT_SSH_TEST_PASSWORD")
    if not secret:
        raise RuntimeError("the saved router credential is empty")
    digest = hashlib.sha256(args.candidate.read_bytes()).hexdigest()
    if digest != args.candidate_sha256:
        raise RuntimeError("candidate digest does not match the build receipt")
    if not args.state.is_absolute() or args.state.exists():
        raise RuntimeError("state must be a new absolute test directory")
    args.state.mkdir(mode=0o700)
    owner = pwd.getpwuid(os.geteuid()).pw_name
    parent_env = prepare_environment(args.state / "parent", "protected-stdio-acceptance", owner)
    child_env = prepare_environment(args.state / "child", "server01-ssh-acceptance", "root")
    child_env.update({"SSH_HOST": args.ssh_host, "SSH_PORT": "22", "SSH_USER": "root",
                      "SSH_KNOWN_HOSTS_FILE": str(args.known_hosts)})
    config = {"ref": "server01-ssh-acceptance", "name": "OpenWrt SSH acceptance",
              "command": str(args.child), "args": [], "cwd": str(args.state / "child"),
              "user": owner, "transport": "stdio", "protocol_version": PROTOCOL,
              "env": child_env, "tool_allowlist": ["shell_exec"], "enabled": True,
              "protected_env": {"SSH_PASSWORD": secret}}
    report = {"candidate_sha256": digest, "source_commit": args.source_commit, "checks": {}}
    parent = None
    try:
        parent = Parent(args.candidate, parent_env, args.state / "parent")
        report["first_parent_pid"] = parent.process.pid
        parent.tool("mcp_manage", {"action": "upsert", "config": config, "expected_revision": "absent"})
        parent.tool("mcp_tools", {"ref": config["ref"]})
        report["board"] = board(parent, config["ref"])
        pid = child_pid(parent, config["ref"])
        board(parent, config["ref"])
        assert child_pid(parent, config["ref"]) == pid, "child was not reused"
        report["checks"]["same_child_reused"] = True
        registry = json.loads(Path(parent_env["SHELLMCP_MCP_CONFIG"]).read_text())
        record = next(row for row in maps_in(registry)
                      if row.get("ref") == config["ref"] and "env_credential" in row)
        credential_id = record["env_credential"]
        assert not any(isinstance(v, str) and secret in v
                       for row in maps_in(registry) for v in row.values()), "credential entered ordinary registry"
        for action in ("list", "config", "status"):
            readback = parent.tool("mcp_manage", {"action": action, "ref": config["ref"]})
            serialized = json.dumps(readback)
            assert credential_id not in serialized, "credential ID entered readback"
            assert not any(isinstance(v, str) and secret in v
                           for row in maps_in(readback) for v in row.values()), "credential entered readback"
        report["checks"]["registry_and_readback_redacted"] = True
        parent.tool("mcp_manage", {"action": "restart", "ref": config["ref"]})
        board(parent, config["ref"])
        assert child_pid(parent, config["ref"]) != pid, "restart retained old PID"
        report["checks"]["child_restart"] = True
        parent.close()
        parent = None
        parent = Parent(args.candidate, parent_env, args.state / "parent")
        assert parent.process.pid != report["first_parent_pid"]
        parent.tool("mcp_tools", {"ref": config["ref"]})
        assert board(parent, config["ref"]) == report["board"]
        report["checks"]["parent_restart_without_resubmitting_secret"] = True
        secret_files = [path for path in (args.state / "parent").rglob("*.json")
                        if any(v == secret for row in maps_in(json.loads(path.read_text()))
                               for v in row.values())]
        assert len(secret_files) == 1, "credential was not isolated to one protected state file"
        assert secret_files[0].stat().st_mode & 0o777 == 0o600, "credential file is not private"
        report["checks"]["durable_store_mode_0600"] = True
        parent.tool("mcp_manage", {"action": "remove", "ref": config["ref"]})
        assert not any(v == secret for row in maps_in(json.loads(secret_files[0].read_text()))
                       for v in row.values()), "removed child retained credential"
        report["checks"]["removal_retires_secret"] = True
        report["status"] = "passed"
    finally:
        if parent is not None:
            parent.close()
    evidence = args.state / "acceptance.json"
    evidence.write_text(json.dumps(report, indent=2) + "\n")
    evidence.chmod(0o600)
    print(json.dumps(report))


if __name__ == "__main__":
    main()
