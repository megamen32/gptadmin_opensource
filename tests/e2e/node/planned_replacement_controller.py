"""Real local Bridge, previous Node, successor and authenticated receipt across a planned swap."""
import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import json
from itertools import count
import os
from pathlib import Path
import shlex
import socket
import subprocess
import sys
import tempfile
from threading import Thread
import time
from urllib.error import HTTPError
from urllib.request import ProxyHandler, Request, build_opener

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "scripts"))
from gptadmin_node_manage import writer_handoff
from gptadmin_planned_handoff import Handoff, HandoffFailure, PreparedNode, transition
from gptadmin_socket_bootstrap import Bridge
from planned_replacement_startup import prepare, require_owned_lock, stop, verify_public_mcp, wait_version

TOKEN = "fixture-only-ctl"
PROTOCOL = "2026-07-28"
QUEUE_CAPACITY = 3
CLIENT = build_opener(ProxyHandler({}))


def wait(check, timeout=3):
    until = time.monotonic() + timeout
    while time.monotonic() < until:
        if result := check():
            return result
        time.sleep(0.01)
    raise AssertionError("bounded condition was not observed")


def call(origin, path, body=None, headers=None, timeout=4):
    request = Request(origin + path, data=json.dumps(body).encode() if body is not None else None,
                      headers={"Authorization": "Bearer " + TOKEN, "Content-Type": "application/json",
                               "Accept": "application/json, text/event-stream", **(headers or {})})
    with CLIENT.open(request, timeout=timeout) as response:
        return json.load(response)


def rpc_receipt(origin, task_id, serial):
    meta = {"io.modelcontextprotocol/protocolVersion": PROTOCOL,
            "io.modelcontextprotocol/clientInfo": {"name": "native-swap", "version": "1"},
            "io.modelcontextprotocol/clientCapabilities": {
                "extensions": {"io.modelcontextprotocol/tasks": {}}}}
    reply = call(origin, "/mcp", {
        "jsonrpc": "2.0", "id": serial, "method": "tasks/get",
        "params": {"taskId": task_id, "_meta": meta},
    }, {"MCP-Protocol-Version": PROTOCOL, "Mcp-Method": "tasks/get", "Mcp-Name": task_id})
    assert reply["id"] == serial and "error" not in reply, reply
    result = reply["result"]
    assert result["taskId"] == task_id, result
    return result


def control(path, operation):
    with socket.socket(socket.AF_UNIX) as sock:
        sock.settimeout(1)
        sock.connect(str(path))
        sock.sendall(operation.encode() + b"\n")
        with sock.makefile("rb") as stream:
            return json.loads(stream.readline())


def start_ingress(stack, root, port):
    with socket.create_server(("127.0.0.1", 0)) as bound:
        public_port = bound.getsockname()[1]
    conf = root / "nginx.conf"
    conf.write_text(f"""pid {root}/nginx.pid;
error_log {root}/nginx.log;
events {{ worker_connections 32; }}
http {{
    access_log {root}/access.log;
    client_body_temp_path {root}/body;
    proxy_temp_path {root}/proxy;
    fastcgi_temp_path {root}/fastcgi;
    uwsgi_temp_path {root}/uwsgi;
    scgi_temp_path {root}/scgi;
    server {{
        listen 127.0.0.1:{public_port};
        location / {{
            proxy_request_buffering on;
            proxy_http_version 1.1;
            proxy_set_header Connection close;
            proxy_set_header Host $http_host;
            proxy_next_upstream off;
            proxy_pass http://127.0.0.1:{port};
        }}
    }}
}}
""")
    nginx = subprocess.Popen(["nginx", "-c", str(conf), "-g", "daemon off;"])
    stack.callback(stop, nginx)
    origin = f"http://127.0.0.1:{public_port}"
    wait_version(origin)
    return origin


def old_writer(previous, root, topology):
    env = dict(GPTADMIN_NODE_STANDBY="", GPTADMIN_AUTH_MODE="writer",
               GPTADMIN_INSTRUCTION_CONTEXT_REQUIRED="0", SHELL_NAME="planned-fixture")
    if topology == "process-owned":
        # No reserved parent socket or pass_fds: Node itself binds the port.
        return prepare(previous, root, GPTADMIN_HUB_PORT="0", **env), None
    with socket.create_server(("127.0.0.1", 0), backlog=16) as listener:
        return prepare(previous, root, listener, **env), os.fstat(listener.fileno()).st_ino


def listening_socket(process, expected_inherited_inode, executable):
    """Prove mode using owned kernel listener inode and actual process startup."""
    assert process.poll() is None, "previous writer exited before binding"
    proc = Path(f"/proc/{process.pid}")
    try:
        # The inherited-fd launcher briefly exists before exec; it is not Node.
        if (proc/"exe").resolve(strict=True) != Path(executable).resolve(strict=True):
            return False
        # This is our isolated process; inspect keys only, never log env values.
        keys = {item.split(b"=", 1)[0] for item in (proc/"environ").read_bytes().split(b"\0")}
        inodes = set()
        for fd in (proc/"fd").iterdir():
            try:
                link = os.readlink(fd)
            except FileNotFoundError:
                continue
            if link.startswith("socket:[") and link.endswith("]"):
                inodes.add(int(link[8:-1]))
        matches = []
        for line in (proc/"net/tcp").read_text().splitlines()[1:]:
            fields = line.split()
            if fields[3] != "0A" or int(fields[9]) not in inodes:
                continue
            ip_hex, port_hex = fields[1].split(":")
            if ip_hex == "0100007F":
                matches.append((int(fields[9]), int(port_hex, 16)))
        if not matches:
            return False
    except FileNotFoundError:
        return False
    assert len(matches) == 1, "fixture did not find one unambiguous Node listener"
    inode, port = matches[0]
    systemd_keys = {b"LISTEN_FDS", b"LISTEN_PID", b"LISTEN_FDNAMES"}
    if expected_inherited_inode is None:
        assert not keys & systemd_keys, "process-owned fixture silently supplied activation fds"
    else:
        assert inode == expected_inherited_inode and b"LISTEN_FDS" in keys and b"LISTEN_PID" in keys, (
            "socket-activated fixture did not adopt its parent's exact listener")
    return {"pid": process.pid, "inode": inode, "address": f"127.0.0.1:{port}",
            "inherited_listener": expected_inherited_inode is not None}


def exercise(previous, candidate, revision, previous_version, topology, expect_refusal=False):
    with tempfile.TemporaryDirectory(prefix="planned-native-") as work, ExitStack() as stack:
        root = Path(work)
        old, inherited_inode = old_writer(previous, root, topology)
        # Drain the process log continuously; a full stderr pipe can block MCP.
        old_log = stack.enter_context((root / "old.log").open("w"))
        def drain_old_log():
            for line in old.stderr:
                old_log.write(line)
                old_log.flush()
        drain = Thread(target=drain_old_log, daemon=True)
        drain.start()
        stack.callback(drain.join, 3)
        stack.callback(stop, old)
        listener = wait(lambda: listening_socket(old, inherited_inode, previous))
        print("fixture listener " + json.dumps(dict(listener, topology=topology)), flush=True)
        old_upstream = listener["address"]
        old_url = "http://" + old_upstream
        old_version = wait_version(old_url)
        assert old_version["git_commit"] != revision and old_version["build_version"] == previous_version
        marker = root / "executor-marker"
        admission = call(old_url, "/mcp-relay/call", {
            "target": "shell:planned-fixture", "tool": "shell_exec",
            "arguments": {"cmd": "echo effect >> " + shlex.quote(str(marker))},
            "background": True, "idempotency_key": "planned-controller-one-effect",
        })
        task_id = admission["job_id"]
        serial = count(1000)
        original = wait(lambda: (result if (result := rpc_receipt(old_url, task_id, next(serial)))["status"]
                                 == "completed" else False), timeout=8)
        assert marker.read_text().splitlines() == ["effect"]

        path = root / "control.sock"
        bridge = Bridge("127.0.0.1:0", old_upstream, str(path), 32768, 3, QUEUE_CAPACITY, 4096)
        thread = Thread(target=bridge.run, daemon=True)
        thread.start()
        stack.callback(thread.join, 5)
        stack.callback(bridge.close)
        wait(path.exists)
        public = start_ingress(stack, root, bridge.listener.getsockname()[1])
        assert rpc_receipt(public, task_id, 200) == original
        pool = stack.enter_context(ThreadPoolExecutor(max_workers=QUEUE_CAPACITY))
        known = []
        active = []
        lock = root / "state/auth-continuity/runtime.lock"

        def create():
            env = dict(PATH=os.environ["PATH"], HOME=str(root), GPTADMIN_ROOT=str(root),
                       GPTADMIN_CONFIG_DIR=str(root / "state"), GPTADMIN_AUTH_MODE="writer",
                       CTL_TOKEN=TOKEN, SHELL_TOKEN="fixture-only-shell", SHELL_NAME="planned-fixture",
                       GPTADMIN_INSTRUCTION_CONTEXT_REQUIRED="0")
            prepared = PreparedNode.launch(candidate, env)
            stack.callback(prepared.stop)
            active.append(prepared)
            require_owned_lock(lock)
            assert old.poll() is None
            return prepared

        def old_serving():
            verify_public_mcp(old_url)
            return old.poll() is None

        def hold():
            status = control(path, "hold")
            return status["mode"] == "hold" and status["dialing"] == status["forwarding"] == 0

        def timed_receipt(serial):
            started = time.monotonic()
            receipt = rpc_receipt(public, task_id, serial)
            return receipt, time.monotonic() - started

        def retire():
            started = time.monotonic()
            before = control(path, "status")["rejected"]
            known.extend(pool.submit(timed_receipt, 201 + index) for index in range(QUEUE_CAPACITY))
            wait(lambda: control(path, "status")["held"] == QUEUE_CAPACITY)
            # A fourth MCP read may not consume another held worker or dispatch.
            # nginx reports the connection refused by the full Bridge as 502.
            try:
                rpc_receipt(public, task_id, 299)
            except HTTPError as error:
                with error:
                    assert error.code == 502, error.code
            else:
                raise AssertionError("an overflow request was not refused")
            bounded = control(path, "status")
            assert bounded["held"] == QUEUE_CAPACITY and bounded["rejected"] == before + 1
            assert bounded["forwarding"] == bounded["dialing"] == 0
            assert marker.read_text().splitlines() == ["effect"]
            if topology == "socket-activated":
                assert writer_handoff(old_url, TOKEN, operation_id="planned-native-replacement",
                                      wait_seconds=2, lease_seconds=20)["ready"]
            # The process-owned deployed shape has no inherited listener. All
            # new calls are already held outside A; use its ordinary SIGTERM
            # shutdown, never request a socket-activation-only handoff.
            stop(old)
            assert old.returncode == 0
            return time.monotonic() - started < 3

        def prove_candidate(prepared):
            assert wait_version(prepared.origin)["git_commit"] == revision and prepared.alive()
            require_owned_lock(lock)
            verify_public_mcp(prepared.origin)
            upstream = prepared.origin.removeprefix("http://")
            return control(path, "upstream " + upstream)["upstream"] == upstream

        def release():
            return control(path, "release")["mode"] == "forward"

        def public_proof(prepared):
            assert prepared.alive()
            # Ordinary MCP supplies the serving version; the original receipt
            # and task metadata must be unchanged except for this responder.
            old_receipt = dict(original, _meta=dict(original["_meta"]))
            information = "io.modelcontextprotocol/serverInfo"
            assert old_receipt["_meta"].pop(information)["version"] == previous_version
            elapsed = []
            for pending in known:
                received, duration = pending.result(timeout=4)
                new_receipt = dict(received, _meta=dict(received["_meta"]))
                assert new_receipt["_meta"].pop(information)["version"] == "1251"
                assert old_receipt == new_receipt
                elapsed.append(round(duration * 1000))
            # Probe version after the three held connections give back their
            # slots. An extra request at saturation is intentionally refused.
            wait(lambda: control(path, "status")["active"] == 0, timeout=1)
            assert call(public, "/version")["git_commit"] == revision
            print(f"{topology}: first MCP receipt ms={elapsed}; overflow rejected before dispatch", flush=True)
            return max(elapsed) < 3000 and marker.read_text().splitlines() == ["effect"]

        ops = Handoff(create, old_serving, hold, retire, PreparedNode.activate, prove_candidate,
                      release, public_proof, PreparedNode.stop, lambda: False)
        if expect_refusal:
            try:
                transition(ops)
            except HandoffFailure as failure:
                assert "preparation response was incomplete" in str(failure), failure
                assert not active and not known and old.poll() is None
                assert control(path, "status")["mode"] == "forward"
                assert rpc_receipt(public, task_id, 202) == original
                assert marker.read_text().splitlines() == ["effect"]
                print(f"PASS {topology} incompatible candidate refused; old MCP path and original result untouched")
                return
            raise AssertionError("incompatible candidate was not refused")
        assert transition(ops) is active[0]
        print(f"PASS {topology}: previous Node → same prepared PID through real Bridge; first held original receipts, one executor effect")


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("previous")
    cli.add_argument("candidate")
    cli.add_argument("revision")
    cli.add_argument("--previous-version", choices=("1249", "1250"), default="1250")
    cli.add_argument("--expect-refusal", action="store_true")
    args = cli.parse_args()
    for topology in ("socket-activated", "process-owned"):
        exercise(args.previous, args.candidate, args.revision, args.previous_version,
                 topology, args.expect_refusal)
