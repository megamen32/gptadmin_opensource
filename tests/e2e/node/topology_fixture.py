"""Loopback-only fixtures for real relay calls and executor file readback."""
import errno
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import time
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen


def secret():
    return secrets.token_hex(24)


def wait(label, check):
    deadline = time.monotonic() + 35
    while time.monotonic() < deadline:
        try:
            if check():
                return
        except URLError as exc:
            if getattr(exc.reason, "errno", None) != errno.ECONNREFUSED:
                raise
        time.sleep(.15)
    raise AssertionError(label)


class Service:
    def __init__(self, stack, root, name, binary):
        self.stack = stack
        self.name = name
        self.target = "shell:" + name
        self.path = root / name
        self.path.mkdir(mode=0o700)
        self.binary = binary.resolve()
        self.env = dict(PATH=os.environ["PATH"], HOME=str(self.path), NO_PROXY="*", SHELL_NAME=name,
                        SHELL_IDENTITY_DIR=str(self.path), SHELL_SPOOL_DIR=str(self.path / "spool"),
                        SHELL_DEFAULT_HOME=str(self.path), SHELL_DEFAULT_CWD=str(self.path),
                        SHELLMCP_MCP_CONFIG=str(self.path / "absent.json"), SHELLMCP_SELF_REPAIR_DISABLE="1")

    def start(self):
        log = self.stack.enter_context((self.path / "runtime.log").open("ab"))
        self.proc = subprocess.Popen([self.binary], env=self.env, cwd=self.path, stdout=log, stderr=log)
        self.stack.callback(self.stop)

    def stop(self):
        if self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=12)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait()
                raise


class Hub(Service):
    def __init__(self, stack, root, name, binary):
        super().__init__(stack, root, name, binary)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        self.origin = f"http://127.0.0.1:{port}"
        self.owner = secret()
        self.env.update(GPTADMIN_CONFIG_DIR=str(self.path), GPTADMIN_ROOT=str(self.path),
                        GPTADMIN_ENV_FILE=str(self.path / "absent.env"), GPTADMIN_HUB_HOST="127.0.0.1",
                        GPTADMIN_HUB_PORT=str(port), PUBLIC_ORIGIN=self.origin, CTL_TOKEN=self.owner,
                        SHELL_TOKEN=secret(), OAUTH_CLIENT_SECRET=secret())

    def request(self, path, body=None, token=None, method=None, headers=None):
        headers = dict(headers or {}, Authorization="Bearer " + (token or self.owner))
        headers["Content-Type"] = "application/json"
        for _ in range(2):
            req = Request(self.origin + path, headers=headers, method=method,
                          data=None if body is None else json.dumps(body).encode())
            try:
                response = urlopen(req, timeout=15)
            except HTTPError as exc:
                response = exc
            with response:
                data = json.load(response)
                if response.status == 428 and data.get("executed") is False and data.get("context"):
                    headers["X-GPTAdmin-Context"] = data["context"]
                    continue
                return response.status, data
        raise AssertionError("instruction context rejected")

    def api(self, path, *args, **kwargs):
        status, data = self.request(path, *args, **kwargs)
        assert status == 200, (self.name, path, status, data)
        return data

    def registered(self, name, status):
        return any(row["name"] == name and row["status"] == status for row in self.api("/servers")["servers"])

    def start(self):
        super().start()
        wait(self.name, lambda: self.registered(self.name, "online"))

    def worker(self, root, name, binary):
        worker = Service(self.stack, root, name, binary)
        worker.env.update(HUB_URL=self.origin, SHELLMCP_TOKEN=secret(), SHELLMCP_MODE="long_poll",
                          SHELLMCP_QUEUE="1", SHELLMCP_HEARTBEAT="0")
        worker.start()
        wait(name, lambda: self.registered(name, "awaiting_approval"))
        self.api("/mcp-relay/call", {"target":"hub", "tool":"approve_pending_server",
                                     "arguments":{"server_id":worker.target}})
        wait(name, lambda: self.registered(name, "online"))
        return worker


def command(worker, marker):
    return {"target":worker.target, "tool":"shell_exec", "detail":"full",
            "args":{"cmd":f"printf {marker} > {marker}; cat {marker}", "timeout":5}}


def execute(entry, destination, worker, token=None):
    marker = secret()
    result = entry.api("/mcp-relay/call", command(worker, marker), token)
    job = result.get("job_id") or result.get("task_id")
    if result.get("status") != "completed":
        assert job
        def completed():
            nonlocal result
            result = destination.api("/mcp-relay/job/" + job, token=token)
            return result.get("status") == "completed"
        wait("executor receipt", completed)
    assert marker in json.dumps(result.get("response", result))
    assert (worker.path / marker).read_text() == marker
    return worker.target
