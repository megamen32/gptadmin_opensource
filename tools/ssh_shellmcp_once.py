#!/usr/bin/env python3
"""Run one SSH shell_exec through an existing standalone ShellMCP binary.

An authorized caller supplies SSH_PASSWORD through native secret_env (or an
existing SSH_KEY_PATH), plus SSH_HOST, SSH_USER and SSH_KNOWN_HOSTS_FILE. Read
one JSON request from stdin and write the actual JSON-RPC tool response to
stdout. No enrollment, persistent MCP registration or command retry occurs.
"""

import argparse
import json
import os
from pathlib import Path, PurePath
import select
import selectors
import signal
import subprocess
import sys
import tempfile
import time


MAX_INPUT = 64 * 1024
MAX_RESPONSE = 1024 * 1024
MAX_STDERR = 32 * 1024
PROTOCOL = "2026-07-28"
STATE_DIRS = (("SHELL_IDENTITY_DIR", "identity"), ("SHELL_SPOOL_DIR", "spool"),
              ("SHELL_OUTBOX_DIR", "outbox"), ("SHELLMCP_FILE_BACKUP_ROOT", "backups"),
              ("SHELLMCP_FILE_CHECKPOINT_ROOT", "checkpoints"), ("TMPDIR", "tmp"))


def parse_request(data, ssh_user):
    """Pure request policy; defaults always describe the remote account."""
    if len(data) > MAX_INPUT:
        raise ValueError("request exceeds 64 KiB")
    request = json.loads(data)
    if not isinstance(request, dict) or set(request) - {"cmd", "cwd", "run_as_user", "timeout"}:
        raise ValueError("request accepts only cmd, cwd, run_as_user and timeout")
    if "cmd" not in request:
        raise ValueError("cmd is required")
    for key in ("cmd", "cwd", "run_as_user"):
        if key in request and (not isinstance(request[key], str)
                               or not request[key].strip() or "\0" in request[key]):
            raise ValueError(key + " must be a nonempty string without NUL")
    request.setdefault("timeout", 30)
    if type(request["timeout"]) is not int or not 1 <= request["timeout"] <= 300:
        raise ValueError("timeout must be an integer from 1 to 300 seconds")
    request.setdefault("cwd", "/")
    request.setdefault("run_as_user", ssh_user)
    return request


def validate_ssh_config(snapshot):
    keys = ("SSH_HOST", "SSH_USER", "SSH_KNOWN_HOSTS_FILE", "SSH_PORT",
            "SSH_PASSWORD", "SSH_KEY_PATH", "SSH_KEY")
    env = {key: snapshot[key] for key in keys if key in snapshot}
    for key in ("SSH_HOST", "SSH_USER", "SSH_KNOWN_HOSTS_FILE"):
        if not env.get(key, "").strip():
            raise ValueError(key + " is required; local execution is disabled")
        env[key] = env[key].strip()
    if env.get("SSH_PORT") and (not env["SSH_PORT"].isdigit()
                                or not 1 <= int(env["SSH_PORT"]) <= 65535):
        raise ValueError("SSH_PORT must be from 1 to 65535")
    return env


def child_environment(root, ssh, timeout, snapshot):
    # Allowlist OS basics rather than inherit Hub credentials, runtime paths,
    # enrollment, child registries or settings from the authorized executor.
    root = PurePath(root)
    env = {key: value for key, value in snapshot.items()
           if key in {"PATH", "HOME", "USER", "LOGNAME", "LANG", "TZ"}
           or key.startswith("LC_")}
    env.update(ssh)  # Password remains only in process memory/environment.
    env.update({key: str(root / directory) for key, directory in STATE_DIRS})
    env.update({
        "SHELLMCP_TRANSPORT": "stdio", "SHELLMCP_MODE": "webhook",
        "SHELL_HOST": "127.0.0.1", "SHELL_PORT": "0",
        "SHELL_URL": "http://127.0.0.1:0", "SHELL_NAME": "ssh-once",
        "SHELL_TOKEN": "unused-stdio-only", "HUB_URL": "",
        "SHELLMCP_QUEUE": "0", "SHELL_HEARTBEAT": "0",
        "SHELLMCP_SELF_REPAIR_DISABLE": "1",
        "SHELLMCP_AUDIT_LOG": str(root / "execution-audit.jsonl"),
        "SHELLMCP_MCP_CONFIG": str(root / "mcp-agents.json"),
        "SHELLMCP_INSPECT_ROOTS": str(root),
        "SHELL_DEFAULT_USER": ssh["SSH_USER"],
        "SHELL_DEFAULT_HOME": "/", "SHELL_DEFAULT_CWD": "/",
        "EXEC_TIMEOUT": str(timeout), "SSH_TIMEOUT_S": str(timeout),
        "LOG_LIMIT_B": "65536", "GPTADMIN_SHUTDOWN_GRACE_SECS": "0",
        "GOMAXPROCS": "2", "GOMEMLIMIT": "256MiB",
    })
    return env


def parse_response(line, response_id, pending):
    if not line.strip():
        return None
    reply = json.loads(line)
    if not isinstance(reply, dict) or reply.get("jsonrpc") != "2.0":
        raise ValueError("invalid ShellMCP JSON-RPC response")
    if "id" not in reply and "method" in reply:
        return None
    if (reply.get("id") != response_id or pending
            or ("result" in reply) == ("error" in reply)):
        raise ValueError("unexpected ShellMCP response")
    if not isinstance(reply.get("result", reply.get("error")), dict):
        raise ValueError("ShellMCP response payload must be an object")
    if response_id == 1 and ("error" in reply or reply["result"].get("protocolVersion") != PROTOCOL):
        raise ValueError("ShellMCP initialization failed or protocol version differs")
    return reply


def result_success(response):
    result = response.get("result", {})
    structured = result.get("structuredContent")
    command = structured.get("result") if isinstance(structured, dict) else None
    return ("error" not in response and not result.get("isError", False)
            and isinstance(command, dict) and command.get("returncode") == 0)


def redact(value, password):
    if isinstance(value, str):
        return value.replace(password, "[REDACTED]") if password else value
    if isinstance(value, list):
        return [redact(item, password) for item in value]
    if isinstance(value, dict):
        return {redact(key, password): redact(item, password) for key, item in value.items()}
    return value


def read_stdin():
    deadline, data = time.monotonic() + 5, bytearray()
    while True:
        remaining = deadline - time.monotonic()
        if remaining <= 0 or not select.select([sys.stdin], [], [], remaining)[0]:
            raise ValueError("stdin must contain one JSON request and reach EOF within 5 seconds")
        chunk = os.read(sys.stdin.fileno(), min(8192, MAX_INPUT + 1 - len(data)))
        if not chunk or len(data) + len(chunk) > MAX_INPUT:
            return data + chunk  # The pure request policy rejects oversize input.
        data.extend(chunk)


def prepare_ssh(snapshot):
    env = validate_ssh_config(snapshot)
    for key in ("SSH_KNOWN_HOSTS_FILE", "SSH_KEY_PATH", "SSH_KEY"):
        if env.get(key):
            env[key] = str(Path(env[key]).expanduser().absolute())
    if not Path(env["SSH_KNOWN_HOSTS_FILE"]).is_file():
        raise ValueError("SSH_KNOWN_HOSTS_FILE must be an existing file")
    return env


def prepare_state(env):
    for key, _ in STATE_DIRS:
        Path(env[key]).mkdir(mode=0o700)
    registry = Path(env["SHELLMCP_MCP_CONFIG"])
    registry.write_text("[]\n", encoding="utf-8")
    registry.chmod(0o600)


class StdioRPC:
    def __init__(self, process):
        self.process = process
        self.selector = selectors.DefaultSelector()
        self.buffer = bytearray()
        self.stdout_bytes = self.stderr_bytes = 0
        self.pending = b""
        self.close_input = False
        for stream in (process.stdin, process.stdout, process.stderr):
            os.set_blocking(stream.fileno(), False)
        self.selector.register(process.stdout, selectors.EVENT_READ)
        self.selector.register(process.stderr, selectors.EVENT_READ)

    def pump(self, deadline):
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError("ShellMCP deadline exceeded; request will not be retried")
        for key, _ in self.selector.select(remaining):
            stream = key.fileobj
            if stream is self.process.stdin:
                try:
                    written = os.write(stream.fileno(), self.pending)
                except BlockingIOError:
                    continue
                self.pending = self.pending[written:]
                if not self.pending:
                    self.selector.unregister(stream)
                    if self.close_input:
                        stream.close()
                continue
            try:
                chunk = os.read(stream.fileno(), 8192)
            except BlockingIOError:
                continue
            if not chunk:
                self.selector.unregister(stream)
            elif stream is self.process.stdout:
                self.stdout_bytes += len(chunk)
                if self.stdout_bytes > MAX_RESPONSE:
                    raise ValueError("ShellMCP response exceeds 1 MiB")
                self.buffer.extend(chunk)
            else:
                self.stderr_bytes += len(chunk)
                if self.stderr_bytes > MAX_STDERR:
                    raise ValueError("ShellMCP stderr exceeds 32 KiB")
                # Never forward child diagnostics that might contain credentials.

    def request(self, messages, response_id, deadline, *, close_input=False):
        self.pending = b"".join(json.dumps(message).encode() + b"\n" for message in messages)
        self.close_input = close_input
        self.selector.register(self.process.stdin, selectors.EVENT_WRITE)
        while True:
            while b"\n" in self.buffer:
                line, _, rest = self.buffer.partition(b"\n")
                self.buffer = bytearray(rest)
                reply = parse_response(line, response_id, bool(self.pending))
                if reply is not None:
                    return reply
            if self.process.stdout not in self.selector.get_map():
                raise ValueError("ShellMCP closed stdout before its response")
            self.pump(deadline)

    def finish(self, deadline):
        while self.selector.get_map():
            self.pump(deadline)
        if self.buffer.strip():
            raise ValueError("unexpected data after ShellMCP tool response")
        if self.process.wait(timeout=max(0.01, deadline - time.monotonic())) != 0:
            raise ValueError("ShellMCP exited unsuccessfully after its response")

    def close(self):
        self.selector.close()


def stop_child(process):
    if process.poll() is None:
        try:
            os.killpg(process.pid, signal.SIGTERM)
        except ProcessLookupError:
            pass
        try:
            process.wait(timeout=2)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            process.wait(timeout=2)
    for stream in (process.stdin, process.stdout, process.stderr):
        stream.close()


def interrupted(_signum, _frame):
    raise KeyboardInterrupt


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", required=True, type=Path)
    args = parser.parse_args()
    signal.signal(signal.SIGTERM, interrupted)
    snapshot = dict(os.environ)
    password = snapshot.get("SSH_PASSWORD", "")
    response, may_have_run = None, False
    try:
        if not args.binary.is_absolute() or not args.binary.is_file() or not os.access(args.binary, os.X_OK):
            raise ValueError("--binary must be an absolute path to an executable file")
        ssh = prepare_ssh(snapshot)
        request = parse_request(read_stdin(), ssh["SSH_USER"])
        deadline = time.monotonic() + request["timeout"] + 15
        with tempfile.TemporaryDirectory(prefix="ssh-shellmcp-once-") as temp:
            env = child_environment(temp, ssh, request["timeout"], snapshot)
            prepare_state(env)
            process = subprocess.Popen([str(args.binary), "--mcp-stdio"], env=env,
                                       cwd=temp, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                       stderr=subprocess.PIPE, bufsize=0, start_new_session=True)
            wire = None
            try:
                wire = StdioRPC(process)
                wire.request([{"jsonrpc": "2.0", "id": 1, "method": "initialize",
                    "params": {"protocolVersion": PROTOCOL, "capabilities": {},
                               "clientInfo": {"name": "ssh-shellmcp-once", "version": "1"}}}],
                    1, min(deadline, time.monotonic() + 5))
                may_have_run = True  # A transport failure after this point must not trigger replay.
                response = wire.request([
                    {"jsonrpc": "2.0", "method": "notifications/initialized"},
                    {"jsonrpc": "2.0", "id": 2, "method": "tools/call",
                     "params": {"name": "shell_exec", "arguments": request}}],
                    2, deadline, close_input=True)
                wire.finish(deadline)
            finally:
                stop_child(process)
                if wire is not None:
                    wire.close()
        print(json.dumps(redact(response, password), ensure_ascii=False))
        return 0 if result_success(response) else 1
    except (OSError, ValueError, subprocess.SubprocessError, KeyboardInterrupt) as error:
        failure = {"error": str(error) or "interrupted", "execution_may_have_started": may_have_run}
        if response is not None:
            failure["response"] = response
        print(json.dumps(redact(failure, password), ensure_ascii=False))
        return 1


if __name__ == "__main__":
    sys.exit(main())
