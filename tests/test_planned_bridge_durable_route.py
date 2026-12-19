"""Public CLI regression: a restart may not resurrect the former bridge route."""
import json
from pathlib import Path
import socket
import subprocess
import sys
import time

ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "scripts/gptadmin_socket_bootstrap.py"


def reserved_port():
    with socket.create_server(("127.0.0.1", 0)) as bound:
        return bound.getsockname()[1]


def bridge_control(path, command):
    with socket.socket(socket.AF_UNIX) as control:
        control.settimeout(1)
        control.connect(str(path))
        control.sendall(command.encode("ascii") + b"\n")
        return json.load(control.makefile("rb"))


def run_bridge(path, state, old):
    process = subprocess.Popen(
        [sys.executable, str(SCRIPT), "bridge-serve", "--listen", f"127.0.0.1:{reserved_port()}",
         "--upstream", old, "--control", str(path), "--route-state", str(state), "--deadline", "3"],
        stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True,
    )
    until = time.monotonic() + 4
    while time.monotonic() < until:
        if process.poll() is not None:
            raise AssertionError(process.stderr.read())
        try:
            bridge_control(path, "status")
            return process
        except (OSError, ValueError):
            time.sleep(.02)
    stop_bridge(process)
    raise AssertionError("durable bridge did not start")


def stop_bridge(process):
    process.terminate()
    process.wait(timeout=4)
    process.stderr.close()


def test_bridge_restart_does_not_forget_hold_or_activated_target(tmp_path):
    path = tmp_path / "bridge.sock"
    state = tmp_path / "route.json"
    old = f"127.0.0.1:{reserved_port()}"
    with socket.create_server(("127.0.0.1", 0)) as successor:
        new = f"127.0.0.1:{successor.getsockname()[1]}"
        process = run_bridge(path, state, old)
        try:
            assert bridge_control(path, "hold")["mode"] == "hold"
            assert bridge_control(path, "upstream " + new)["upstream"] == new
        finally:
            stop_bridge(process)
        process = run_bridge(path, state, old)
        try:
            status = bridge_control(path, "status")
            assert (status["mode"], status["upstream"]) == ("hold", new)
            assert bridge_control(path, "release")["mode"] == "forward"
        finally:
            stop_bridge(process)
        process = run_bridge(path, state, old)
        try:
            status = bridge_control(path, "status")
            assert (status["mode"], status["upstream"]) == ("forward", new)
        finally:
            stop_bridge(process)
