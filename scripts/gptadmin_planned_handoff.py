"""One local successor; authority, maintenance gate and public route remain caller-owned."""
from dataclasses import dataclass
import ipaddress
import json
import os
from pathlib import Path
import select
import subprocess
import time
from typing import Callable


class HandoffFailure(RuntimeError):
    pass


@dataclass(frozen=True)
class Handoff:
    prepare: Callable
    old_serving: Callable
    hold: Callable
    retire_old: Callable
    activate: Callable
    verify_candidate: Callable
    release: Callable
    verify_public: Callable
    cancel_candidate: Callable
    restore_old: Callable


def require(result, reason):
    if result is not True:
        raise HandoffFailure(reason)


def transition(ops: Handoff):
    """Drive the compatible local stop/start seam; never retry the swap."""
    candidate = ops.prepare()
    hold_attempted = retire_attempted = release_attempted = False
    try:
        require(ops.old_serving(), "old path is not serving")
        hold_attempted = True
        require(ops.hold(), "ingress hold was not confirmed")
        retire_attempted = True
        require(ops.retire_old(), "old runtime retirement was not confirmed")
        require(ops.activate(candidate), "candidate activation was not confirmed")
        require(ops.verify_candidate(candidate), "candidate proof failed")
        release_attempted = True
        require(ops.release(), "candidate route release was not confirmed")
        require(ops.verify_public(candidate), "candidate public proof failed")
        return candidate
    except Exception:
        reheld = False
        try:
            if release_attempted:
                require(ops.hold(), "candidate route could not be re-fenced")
                reheld = True
            require(ops.cancel_candidate(candidate), "candidate shutdown was not confirmed")
            if retire_attempted:
                require(ops.restore_old(), "old runtime could not be restored")
            if hold_attempted:
                require(ops.old_serving(), "restored old route is not serving")
                require(ops.release(), "old route could not be released")
        except Exception as recovery_error:
            reason = ("gate state unknown; no further cutover attempted"
                      if release_attempted and not reheld else "gate kept closed; no further cutover attempted")
            raise HandoffFailure(reason) from recovery_error
        raise


def read_prepared(fd, timeout):
    deadline = time.monotonic() + timeout
    data = b""
    while len(data) < 512:
        wait = deadline - time.monotonic()
        if wait <= 0 or not select.select([fd], [], [], wait)[0]:
            raise HandoffFailure("candidate did not report prepared")
        chunk = os.read(fd, 512 - len(data))
        if not chunk:
            break
        data += chunk
        if data.endswith(b"\n"):
            return json.loads(data)
    raise HandoffFailure("candidate preparation response was incomplete")


def prepared_address(value, pid):
    if not isinstance(value, dict) or value.get("state") != "prepared" or value.get("pid") != pid:
        raise HandoffFailure("candidate preparation does not identify the started process")
    addr = value.get("addr")
    try:
        host, port = str(addr).rsplit(":", 1)
        if ipaddress.ip_address(host) == ipaddress.ip_address("127.0.0.1") and 0 < int(port) < 65536:
            return f"http://127.0.0.1:{int(port)}"
    except ValueError:
        pass
    raise HandoffFailure("candidate preparation did not return a loopback listener")


class PreparedNode:
    def __init__(self, process, binary):
        self.process = process
        self.binary = binary
        self.pid = process.pid
        self.origin = ""
        self.activation_sent = False

    @classmethod
    def launch(cls, binary, env, *, timeout=10):
        binary = Path(binary).resolve(strict=True)
        child = dict(env, GPTADMIN_NODE_STANDBY="1", GPTADMIN_HUB_HOST="127.0.0.1", GPTADMIN_HUB_PORT="0")
        for variable in ("LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"):
            child.pop(variable, None)
        process = subprocess.Popen([binary], env=child, stdin=subprocess.PIPE, stdout=subprocess.PIPE)
        candidate = cls(process, binary)
        try:
            candidate.origin = prepared_address(read_prepared(process.stdout.fileno(), timeout), process.pid)
            require(candidate.alive(), "prepared candidate is not the expected binary")
            return candidate
        except Exception:
            candidate.stop()
            raise

    def alive(self):
        try:
            return self.process.poll() is None and Path(f"/proc/{self.pid}/exe").resolve(strict=True) == self.binary
        except OSError:
            return False

    def activate(self):
        if self.activation_sent or not self.alive():
            return False
        self.activation_sent = True
        self.process.stdin.write(b"ACTIVATE\n")
        self.process.stdin.flush()
        self.process.stdin.close()
        return True

    def stop(self):
        if self.process.poll() is None:
            self.process.terminate()
            try:
                self.process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait(timeout=2)
        self.process.stdin.close()
        self.process.stdout.close()
        return self.process.poll() is not None
