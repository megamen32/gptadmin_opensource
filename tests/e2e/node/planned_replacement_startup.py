"""Black-box process-boundary check for opt-in local standby startup."""
import json
import os
from pathlib import Path
import select
import socket
import subprocess
import sys
import tempfile
import time
from urllib.request import Request, urlopen


def prepare(binary, root, listener=None, **overrides):
    env = dict(PATH=os.environ["PATH"], HOME=str(root), GPTADMIN_ROOT=str(root),
               GPTADMIN_CONFIG_DIR=str(root / "state"), GPTADMIN_HUB_PORT="0",
               CTL_TOKEN="fixture-only-ctl", SHELL_TOKEN="fixture-only-shell",
               GPTADMIN_NODE_STANDBY="1")
    env.update(overrides)
    command, fds = [binary], ()
    if listener is not None:
        # PID is preserved across exec so the native socket adapter accepts fd 3.
        adapter = """import os, sys
fd = int(sys.argv[1])
if fd != 3:
    os.dup2(fd, 3)
    os.close(fd)
os.set_inheritable(3, True)
os.environ.update(LISTEN_PID=str(os.getpid()), LISTEN_FDS='1')
os.execv(sys.argv[2], [sys.argv[2]])"""
        fds = (listener.fileno(),)
        command = [sys.executable, "-IB", "-c", adapter, str(fds[0]), binary]
    return subprocess.Popen(command, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                            stderr=subprocess.PIPE, text=True, pass_fds=fds)


def prepared_address(proc):
    readable, _, _ = select.select([proc.stdout], [], [], 3)
    assert readable, "standby did not report prepared on parent pipe"
    line = proc.stdout.readline()
    assert line, "standby exited before reporting prepared"
    event = json.loads(line)
    assert event == {"state": "prepared", "pid": proc.pid, "addr": event["addr"]}
    assert event["addr"].startswith("127.0.0.1:")
    return "http://" + event["addr"]


def ready(proc, root):
    addr = prepared_address(proc)
    assert not (root / "state").exists(), "standby touched live config before activation"
    return addr


def wait_version(url, *, process=None):
    stop = time.monotonic() + 8
    last = 'no response'
    while time.monotonic() < stop:
        if process is not None and process.poll() is not None:
            raise AssertionError(f'Node exited before /version: exit={process.returncode}, last={last}')
        try:
            with urlopen(url + "/version", timeout=0.25) as response:
                return json.load(response)
        except OSError as error:
            last = f'{type(error).__name__}: {getattr(error, "code", None) or getattr(error, "reason", error)}'
            time.sleep(0.05)
    raise AssertionError(f'activated process never served on its prepared listener: {last}')


def verify_public_mcp(addr):
    body = {"jsonrpc": "2.0", "id": 41, "method": "initialize",
            "params": {"protocolVersion": "2025-03-26", "capabilities": {},
                       "clientInfo": {"name": "standby-test", "version": "1"}}}
    request = Request(addr + "/mcp", data=json.dumps(body).encode(), headers={
        "Authorization": "Bearer fixture-only-ctl", "Content-Type": "application/json",
        "Accept": "application/json, text/event-stream"})
    with urlopen(request, timeout=1) as response:
        reply = json.load(response)
    assert reply["id"] == body["id"] and "serverInfo" in reply["result"], reply


def expect_not_serving(addr):
    host, port = addr.removeprefix("http://").split(":")
    with socket.create_connection((host, int(port)), timeout=1) as probe:
        probe.sendall(b"GET /version HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
        probe.settimeout(0.15)
        try:
            data = probe.recv(1)
        except TimeoutError:
            return
        assert not data, "standby returned a response before activation"


def stop(proc):
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()


def exercise(binary):
    with tempfile.TemporaryDirectory(prefix="planned-replacement-") as work:
        root = Path(work)
        proc = prepare(binary, root)
        try:
            addr = ready(proc, root)
            expect_not_serving(addr)
            proc.stdin.write("ACTIVATE\n")
            proc.stdin.flush()
            assert wait_version(addr)["name"] == "gptadmin-go-hub"
            verify_public_mcp(addr)
            assert proc.poll() is None
            assert (root / "state").exists(), "activated runtime failed to open config"
        finally:
            stop(proc)

    for command in ("", "INVALID\n"):
        with tempfile.TemporaryDirectory(prefix="planned-cancel-") as work:
            root = Path(work)
            proc = prepare(binary, root)
            try:
                ready(proc, root)
                if command:
                    proc.stdin.write(command)
                proc.stdin.close()
                assert proc.wait(timeout=5) != 0, "unauthorized standby activated"
                assert not (root / "state").exists()
            finally:
                stop(proc)

    with tempfile.TemporaryDirectory(prefix="planned-endpoint-refused-") as work:
        root = Path(work)
        proc = prepare(binary, root, GPTADMIN_HUB_HOST="0.0.0.0")
        try:
            assert proc.wait(timeout=5) != 0
            assert not (root / "state").exists()
        finally:
            stop(proc)


def require_owned_lock(path):
    import fcntl

    with path.open("r+") as check:
        try:
            fcntl.flock(check, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return
        raise AssertionError("running Node does not hold its real runtime lock")


def exercise_shared_state(previous, binary):
    with tempfile.TemporaryDirectory(prefix="planned-owned-state-") as work:
        root = Path(work)
        with socket.create_server(("127.0.0.1", 0), backlog=16) as listener:
            old_url = "http://127.0.0.1:" + str(listener.getsockname()[1])
            old = prepare(previous, root, listener, GPTADMIN_NODE_STANDBY="",
                          GPTADMIN_AUTH_MODE="writer")
        try:
            assert wait_version(old_url)["name"] == "gptadmin-go-hub"
            lock = root / "state/auth-continuity/runtime.lock"
            state = lock.with_name("state.json")
            require_owned_lock(lock)
            before = state.read_bytes()
            new = prepare(binary, root, GPTADMIN_AUTH_MODE="writer")
            try:
                new_url = prepared_address(new)
                expect_not_serving(new_url)
                assert state.read_bytes() == before
                require_owned_lock(lock)
                verify_public_mcp(old_url)
                assert old.poll() is None
                stop(old)
                new.stdin.write("ACTIVATE\n")
                new.stdin.flush()
                assert wait_version(new_url)["name"] == "gptadmin-go-hub"
                verify_public_mcp(new_url)
                require_owned_lock(lock)
                assert new.poll() is None
            finally:
                stop(new)
        finally:
            stop(old)
    print("PASS old MCP stays live during preparation; same successor acquires the original runtime lock")


if __name__ == "__main__":
    if len(sys.argv) not in (2, 3):
        raise SystemExit("usage: planned_replacement_startup.py CANDIDATE [PREVIOUS]")
    if len(sys.argv) == 3:
        exercise_shared_state(sys.argv[2], sys.argv[1])
    exercise(sys.argv[1])
    print("PASS prepared process activates on the same listener; invalid or lost controller leaves state untouched")
