"""Fault injection for the real ordered Node fixture; not a product transport.

Only the HTTP upgrade path is routed through this proxy. Heartbeats, polling,
auth snapshots and public MCP keep their ordinary routes while it is cut.
"""
import contextlib
import hashlib
import itertools
import json
import select
import shlex
import socket
import socketserver
import sys
import threading
import time
from pathlib import Path
from urllib.error import HTTPError, URLError

CHILD = r'''import json, sys
from pathlib import Path
for line in sys.stdin:
    request = json.loads(line)
    if "id" not in request:
        continue
    method = request.get("method")
    if method == "initialize":
        result = {"protocolVersion": "2025-03-26", "capabilities": {"tools": {}},
                  "serverInfo": {"name": "ordered-child-fixture", "version": "1"}}
    elif method == "tools/list":
        result = {"tools": [{"name": "echo", "inputSchema": {"type": "object",
                  "properties": {"value": {"type": "string"}}, "required": ["value"]}}]}
    elif method == "tools/call":
        value = request["params"]["arguments"]["value"]
        identity_file = Path(sys.argv[1])
        identity = identity_file.read_text()
        with identity_file.with_name("child-invocations").open("a") as out:
            out.write(value + "\n")
        result = {"content": [{"type": "text", "text": value + " " + identity}]}
    else:
        result = {}
    print(json.dumps({"jsonrpc": "2.0", "id": request["id"], "result": result}), flush=True)
'''


def child_config(directory):
    identity = directory / "executor-name"
    identity.write_text("b")
    config = directory / "shellmcp-mcp.json"
    config.write_text(json.dumps([{"ref": "agent-herder", "name": "agent-herder",
                                  "transport": "stdio", "command": sys.executable,
                                  "args": ["-u", "-c", CHILD, str(identity)],
                                  "enabled": True}]))
    return config


class UpgradeLink(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True

    def __init__(self, listen, upstream):
        self.upstream = upstream
        self.lock = threading.Lock()
        self.blocked = False
        self.pairs = set()
        super().__init__(listen, UpgradeHandler)
        self.thread = threading.Thread(target=self.serve_forever, daemon=True)
        self.thread.start()

    def cut(self):
        with self.lock:
            self.blocked = True
            assert self.pairs, "fault proxy has no live upgrade connection"
            for pair in list(self.pairs):
                for sock in pair:
                    try:
                        sock.shutdown(socket.SHUT_RDWR)
                    except OSError:
                        pass

    def restore(self):
        with self.lock:
            self.blocked = False

    def route(self, upstream):
        # TCP ingress chooses once per connection; existing pairs retain their
        # original backend after the coordinator becomes reachable again.
        with self.lock:
            self.upstream = upstream

    def close(self):
        self.shutdown()
        self.server_close()
        self.thread.join(timeout=3)


class UpgradeHandler(socketserver.BaseRequestHandler):
    def handle(self):
        link = self.server
        with link.lock:
            if link.blocked:
                return
            endpoint = link.upstream
        try:
            with socket.create_connection(endpoint, timeout=3) as upstream:
                pair = (self.request, upstream)
                with link.lock:
                    if link.blocked:
                        return
                    link.pairs.add(pair)
                try:
                    for sock in pair:
                        sock.settimeout(3)
                    while True:
                        readable, _, _ = select.select(pair, [], [], 1)
                        for source in readable:
                            chunk = source.recv(65536)
                            if not chunk:
                                return
                            destination = upstream if source is self.request else self.request
                            destination.sendall(chunk)
                finally:
                    with link.lock:
                        link.pairs.discard(pair)
        except OSError:
            return


def upgrade_retry_allowed(kind, receipt, now, started, healthy):
    if now >= started + 195 or (healthy is not None and now >= healthy + 30):
        return False
    if not isinstance(receipt, dict):
        return False
    if receipt.get('outcome') == 'unknown':
        # The Hub's node-connection fail-closed answer says the write MAY have
        # reached the owner and points the caller at the owner itself with the
        # same idempotency key. Once the writer is healthy again that policy is
        # an explicit same-key retry instruction; before that, and for any
        # unknown without it, the outcome stays unknown and fails closed.
        return (kind == 'write'
                and 'retry the same idempotency_key at owner' in str(receipt.get('retry_policy'))
                and healthy is not None and now >= healthy)
    if kind == 'read':
        return receipt.get('code') == 'owner_unavailable' and receipt.get('retryable') is True
    if kind != 'write' or receipt.get('http_status') != 503 or receipt.get('retryable') is not True:
        return False
    if receipt.get('executed') not in (False, None):
        return False
    # Both fence details are produced only before dispatch (drain admission and the
    # outbound-WebSocket fence). A base older than the executed marker omits it; such
    # a write was never handed to an executor, so a replay with the same nonce cannot
    # duplicate it.
    return receipt.get('detail') in ('node is draining; retry after drain completes',
                                     'executor WebSocket is reconnecting')


class UpgradeReadFailure(Exception):
    def __init__(self, receipt):
        self.receipt = receipt
        super().__init__(repr(receipt))


def upgrade_fixture_topology(nodes, processes, owner):
    # Local, nonblocking observations only. Never log response bodies or tokens.
    names = {node['node_id']: node['name'] for node in nodes}
    members = []
    for index, node in enumerate(nodes):
        try:
            coordinator = names.get(owner(index), 'unknown')
        except (OSError, ValueError, KeyError, TypeError):
            coordinator = 'unreadable'
        mesh, hub = processes[index]
        members.append({'name': node['name'], 'coordinator': coordinator,
                        'mesh_up': mesh.poll() is None, 'hub_up': hub.poll() is None})
    return {'members': members}


def upgrade_read_error(error):
    if isinstance(error, UpgradeReadFailure):
        code = error.receipt.get('code') if isinstance(error.receipt, dict) else None
        return 'rpc_result', code if code in ('owner_unavailable', 'coordinator_in_transition') else 'rpc_error', None
    if isinstance(error, HTTPError):
        return 'http_status', 'http_error', error.code
    stage = getattr(error, 'upgrade_stage', None)
    if stage not in ('await_headers', 'read_body'):
        stage = 'request'
    cause = error.reason if isinstance(error, URLError) else error
    if isinstance(cause, TimeoutError):
        return stage, 'timeout', None
    if isinstance(cause, OSError):
        return stage, 'transport_error', None
    return stage, 'invalid_response', None


class UpgradeProber:
    """Keeps using the public ingress while an upgrade replaces Nodes.

    Only explicit not-executed refusals may be retried; every write is checked.
    `writers` write loops run next to the one read loop; every counter update
    takes one lock, so concurrent writers cannot lose a failure.
    """

    def __init__(self, recovery, read_task, writer_down=False, writers=1, phase=None, topology=None):
        import threading
        self.recovery = recovery
        self.task_id = read_task
        self.writer_down = writer_down
        self.started_at = time.monotonic()
        self.healthy_at = None
        self.stop = threading.Event()
        self.lock = threading.Lock()
        self.reads = self.read_failures = self.writes = self.write_failures = self.refusals = 0
        self.write_gap = [None, None]
        self.read_failures_detail = []
        self.diagnostic_samples = []
        self.diagnostic_phase, self.diagnostic_topology = phase, topology
        self.refusal_details = {}
        loops = [self.read] + [self.write] * writers
        self.started = [threading.Event() for _ in loops]
        self.threads = [threading.Thread(target=self.loop, args=(probe, started), daemon=True)
                        for probe, started in zip(loops, self.started)]
        self.error = None
        for thread in self.threads:
            thread.start()
        for started in self.started:
            assert started.wait(15), 'prober did not start'

    def loop(self, probe, started):
        started.set()
        while not self.stop.is_set():
            probe()

    def mark(self, event):
        if self.diagnostic_topology is not None:
            print('upgrade-transition ' + json.dumps({
                'phase': self.diagnostic_phase, 'event': event,
                'elapsed_ms': round((time.monotonic() - self.started_at) * 1000),
                'topology': self.diagnostic_topology(),
            }, sort_keys=True), flush=True)

    def read(self):
        self.reads += 1
        started = time.monotonic()
        try:
            # The continuity gate measures what the first public read sees,
            # not what a second request might recover after the handoff.
            value = self.recovery.upgrade_read(self.task_id)
            assert value.get("taskId") == self.task_id, value
        except Exception as error:  # noqa: BLE001 - recorded, judged at the end
            self.read_failures += 1
            stage, reason, status = upgrade_read_error(error)
            if len(self.read_failures_detail) < 6:
                self.read_failures_detail.append(f'{stage}:{reason}' + (f':{status}' if status is not None else ''))
            topology = getattr(self, 'diagnostic_topology', None)
            if topology is not None and len(self.diagnostic_samples) < 6:
                row = {'phase': self.diagnostic_phase, 'stage': stage, 'reason': reason,
                       'http_status': status, 'elapsed_ms': round((time.monotonic() - started) * 1000),
                       'since_phase_ms': round((time.monotonic() - self.started_at) * 1000),
                       'task': hashlib.sha256(self.task_id.encode()).hexdigest()[:12],
                       'topology': topology()}
                self.diagnostic_samples.append(row)
                print('upgrade-observation ' + json.dumps(row, sort_keys=True), flush=True)

    def retry_read(self, task_id, deadline=None):
        while True:
            try:
                return self.recovery.upgrade_read(task_id)
            except UpgradeReadFailure as error:
                now = time.monotonic()
                if (deadline is not None and now >= deadline) or not upgrade_retry_allowed('read', error.receipt, now, self.started_at, self.healthy_at):
                    raise
                time.sleep(0.2)

    def refused(self, receipt):
        with self.lock:
            self.refusals += 1
            detail = receipt.get('detail') if isinstance(receipt, dict) else None
            self.refusal_details[detail] = self.refusal_details.get(detail, 0) + 1

    def write(self):
        with self.lock:
            self.writes += 1
        try:
            import secrets
            nonce = 'probe-' + secrets.token_hex(8)
            while True:
                try:
                    task = self.recovery.start('probe', nonce=nonce)
                    break
                except AssertionError as error:
                    failure = error.args[0] if error.args else None
                    detail = failure[2] if isinstance(failure, tuple) and len(failure) > 2 else None
                    receipt = detail.get('receipt') if isinstance(detail, dict) else None
                    if not upgrade_retry_allowed('write', receipt, time.monotonic(), self.started_at, self.healthy_at):
                        raise
                    self.refused(receipt)
                    time.sleep(0.2)
                except self.recovery.transport_error as error:
                    # A transport-level 503 is an explicit not-executed answer only when its
                    # body is the structured drain refusal; a body-less 503 stays unknown.
                    if not upgrade_retry_allowed('write', getattr(error, 'receipt', None), time.monotonic(),
                                                self.started_at, self.healthy_at):
                        raise
                    self.refused(error.receipt)
                    time.sleep(0.2)
            self.recovery.receipt(task, 'probe', read_task=self.retry_read)
            with self.lock:
                self.write_gap[1] = None
        except Exception as error:  # noqa: BLE001 - recorded, judged at the end
            with self.lock:
                self.write_failures += 1
                moment = time.monotonic()
                if self.write_gap[0] is None:
                    self.write_gap[0] = moment
                self.write_gap[1] = moment
                if isinstance(error, AssertionError):
                    self.error = repr(error)[:300]

    def judge(self, label, require_refusal=False):
        self.stop.set()
        for thread in self.threads:
            thread.join(timeout=225)
        assert not any(thread.is_alive() for thread in self.threads), (label, 'prober did not stop')
        assert self.error is None, (label, "prober assertion", self.error)
        assert self.reads and self.writes, (label, 'prober did not exercise reads and writes')
        assert self.read_failures == 0, (label, "reads failed during the upgrade",
                                         self.read_failures, self.read_failures_detail[:6])
        assert self.write_failures == 0, (label, 'writes failed during upgrade', self.write_failures)
        # Without an observed refusal the window was never met and the check proves nothing.
        if require_refusal:
            assert self.refusals >= 1, (label, 'no explicit refusal observed during the upgrade', self.refusal_details)
        print(f"{label}: prober reads={self.reads} failures=0, writes={self.writes} "
              f"failures={self.write_failures}, explicit refusals retried={self.refusals} {self.refusal_details}"
              + (f", write failures observed" if self.write_failures else ""),
              flush=True)
        return self.write_failures


@contextlib.contextmanager
def writer_drain_fence(call, wait_secs=75):
    """Hold the public writer drain around the legacy reader's replacement.

    `call(name, *args)` reaches the writer's drain endpoint (begin, wait_ready,
    cancel). The side effects are gated by explicit checks, never by `assert`,
    which `python -O` removes. A drain that is refused or not ready stops the
    caller before anything is replaced; a lost cancel is reported, not hidden.

    75 s is the supported command's wait: a 1247 writer reports ready_to_stop
    only when its in-flight member queue long-poll ends, and that long-poll is
    55 s by default. The other deadlines do not move: no retry limit is extended.
    """
    if call('begin') is not True:
        raise RuntimeError('writer drain begin was refused')
    try:
        ready = call('wait_ready', wait_secs)
        if not isinstance(ready, dict) or ready.get('ready_to_stop') is not True:
            raise RuntimeError('writer drain did not reach ready_to_stop')
        yield
    finally:
        if call('cancel') is not True:
            raise RuntimeError('writer drain cancel failed')


def wait_event(label, predicate, timeout=45):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        value = predicate()
        if value:
            return value
        time.sleep(0.2)
    raise AssertionError("deadline: " + label)


class Recovery:
    def __init__(self, root, bearer, ctl, ingress, reader_process, writer_process, link):
        from live_canary_native import native_rpc, metadata, exact_stdout, CanaryFailure
        self.rpc, self.metadata, self.exact_stdout = native_rpc, metadata, exact_stdout
        self.transport_error = CanaryFailure
        self.root, self.bearer, self.ctl, self.ingress = root, bearer, ctl, ingress
        self.reader_process, self.writer_process = reader_process, writer_process
        self.link = link
        self.serial = itertools.count(100)   # next() is atomic: concurrent writers never share an id
        self.origin = "https://localhost:4443"
        self.shell_url = self.origin + "/mcp"
        self.child_url = self.origin + "/server/agent-herder/mcp"

    def request(self, url, method, params):
        return self.rpc(url, self.bearer, method, {**params, "_meta": self.metadata()}, next(self.serial))

    def upgrade_read(self, task_id):
        from urllib.request import Request, build_opener
        from live_canary_native import NoRedirect, MAX_RESPONSE, PROTOCOL
        request_id = next(self.serial)
        method = 'tasks/get'
        body = json.dumps({'jsonrpc': '2.0', 'id': request_id, 'method': method,
                           'params': {'taskId': task_id, '_meta': self.metadata()}}).encode()
        request = Request(self.shell_url, data=body, method='POST', headers={
            'Authorization': 'Bearer ' + self.bearer, 'Content-Type': 'application/json',
            'Accept': 'application/json', 'MCP-Protocol-Version': PROTOCOL,
            'Mcp-Method': method, 'Mcp-Name': task_id})
        stage = 'await_headers'
        try:
            with build_opener(NoRedirect()).open(request, timeout=4.0) as response:
                stage = 'read_body'
                raw = response.read(MAX_RESPONSE + 1)
        except OSError as error:
            error.upgrade_stage = stage
            raise
        assert len(raw) <= MAX_RESPONSE, 'oversized native MCP response'
        value = json.loads(raw)
        assert value.get('jsonrpc') == '2.0' and value.get('id') == request_id, 'invalid native MCP response identity'
        if value.get('error'):
            error = value['error']
            raise UpgradeReadFailure(error.get('data') if error.get('code') == -32002 else {})
        assert isinstance(value.get('result'), dict), 'native MCP result missing'
        return value['result']

    def start(self, phase, gated=False, executor='b', nonce=None):
        import secrets
        nonce = nonce or phase + "-" + secrets.token_hex(8)
        directory = self.root / executor
        marker = directory / (nonce + ".invocations")
        release = directory / (nonce + ".release")
        finished = directory / (nonce + ".finished")
        q = lambda path: shlex.quote(str(path))
        cmd = "printf '%s\\n' " + shlex.quote(nonce) + " >> " + q(marker)
        if gated:
            cmd += "; while [ ! -f " + q(release) + " ]; do sleep 0.1; done"
        cmd += "; printf '%s ' " + shlex.quote(nonce) + "; cat " + q(directory / "executor-name")
        cmd += "; : > " + q(finished)
        call = {"target": "shell:" + executor, "tool": "shell_exec", "args": {"cmd": cmd, "timeout": 90}}
        opts = ', ' + json.dumps({'idempotency_key': nonce}) if executor == 'a' else ''
        code = "return await mcp.tasks.start(" + json.dumps(call["target"]) + ", 'shell_exec', " + json.dumps(call["args"]) + opts + ");"
        outcome = self.request(self.shell_url, "tools/call", {"name": "exec", "arguments": {"code": code}})
        detail = outcome.get("structuredContent") or {}
        assert not outcome.get("isError") and detail.get("status") == "completed", (phase, detail.get("status"), detail.get("error"))
        task_id = (detail.get("result") or {}).get("taskId")
        assert isinstance(task_id, str) and task_id, (phase, "no native task identity")
        return task_id, nonce, marker, release, finished

    def receipt(self, task, phase, executor='b', read_task=None):
        task_id, nonce, marker, _, finished = task
        deadline = time.monotonic() + 45
        def completed():
            # Read the accepted ID only; never resubmit a command.
            value = read_task(task_id, deadline) if read_task else self.request(self.shell_url, "tasks/get", {"taskId": task_id})
            assert value.get("taskId") == task_id, (phase, "task identity changed")
            if value.get("status") == "working":
                return False
            assert value.get("status") == "completed", (phase, value.get("status"))
            assert self.exact_stdout(value) == nonce + " " + executor, (phase, "wrong stdout or return code")
            return True
        wait_event(phase + " accepted task receipt", completed, 45)
        assert finished.exists() and marker.read_text().splitlines() == [nonce], (phase, "execution count")
        print(f"WS {phase}: exact stdout, executor={executor}, rc=0, taskId={task_id}, executions=1", flush=True)

    def shell(self, phase):
        self.receipt(self.start(phase), phase)

    def connected(self):
        from gptadmin_node_manage import http_json
        try:
            status, mesh = http_json("GET", "https://localhost:4444/admin/api/nodes",
                                     token=self.ctl, timeout=5)
        except (URLError, ConnectionError, TimeoutError):
            return False
        if status in (502, 503):
            return False
        assert status == 200, ("writer membership read", status)
        rows = [row for row in mesh["nodes"] if row["name"] == "shell:b"]
        if not rows or rows[0].get("outbound_ws") is not True:
            return False
        assert len(rows) == 1, "duplicate enrolled member"
        # Ordered memberRoutingReady requires a live connection in nodeConns,
        # not merely a ready lease, for an outbound WS member.
        return rows[0]["routing_ready"]

    def child(self, phase, wait=False):
        if wait:
            def listed():
                try:
                    listing = self.request(self.child_url, "tools/list", {})
                    return any(t["name"] == "echo" for t in listing.get("tools", []))
                except self.transport_error:
                    return False
            wait_event("public child tool catalog", listed, 45)
        value = "ws-child-" + phase
        reply = self.request(self.child_url, "tools/call", {"name": "echo", "arguments": {"value": value}})
        assert reply.get("resultType") == "task", (phase, "child did not return a native task")
        if reply.get("resultType") == "task":
            task_id = reply["taskId"]
            def completed():
                nonlocal reply
                task = self.request(self.child_url, "tasks/get", {"taskId": task_id})
                assert task.get("taskId") == task_id, (phase, "child task identity changed")
                if task.get("status") == "working":
                    return False
                assert task.get("status") == "completed", (phase, "child task", task.get("status"))
                reply = task["result"]
                return True
            try:
                wait_event(phase + " child receipt", completed, 45)
            except AssertionError:
                invocation = self.root / "b" / "child-invocations"
                print("child invocation on reader:", invocation.read_text().splitlines() if invocation.exists() else [], flush=True)
                access = self.root / "access.log"
                if access.exists():
                    print("member queue HTTP observations:", [line for line in access.read_text().splitlines()
                          if "/admin/api/nodes/executor/queue/" in line][-12:], flush=True)
                reader_log = self.root / "b" / "dev.log"
                if reader_log.exists():
                    print("reader queue errors:", [line.split("queue poll failed:", 1)[-1][:300]
                          for line in reader_log.read_text().splitlines() if "queue poll failed:" in line][-8:], flush=True)
                raise
        assert not reply.get("isError"), (phase, "child isError")
        # A native Tasks receipt for a child tool contains the existing
        # shell job envelope, not the direct legacy child content.
        payload = reply.get("structuredContent") or {}
        if payload.get("status") == "completed":
            assert payload.get("server_id") == "shell:b", (phase, "wrong child executor")
            assert payload.get("task_id") == task_id, (phase, "wrong child task receipt")
            child = payload["response"]["structuredContent"]["result"]["structuredContent"]
            assert child["ref"] == "agent-herder" and child["name"] == "echo"
            reply = child["result"]
        assert not reply.get("isError"), (phase, "child upstream isError")
        assert reply.get("content") == [{"type": "text", "text": value + " b"}], (phase, "wrong child response")
        invocations = (self.root / "b" / "child-invocations").read_text().splitlines()
        assert invocations.count(value) == 1, (phase, "child executed more or less than once")
        print(f"WS {phase}: unchanged /server/agent-herder/mcp reached child on b, executions=1", flush=True)

    def bind_child(self):
        before = self.ingress({}, target="hub", tool="settings_get")
        ack = self.ingress({"settings": {"public_app_bindings": {"agent-herder": "mcp:shell:b:agent-herder"}},
                            "expected_revision": before["revision"]}, target="hub", tool="settings_set")
        assert ack.get("ok") is True, "fixture binding was not persisted"

    def cycle(self, phase):
        wait_event(phase + " initial websocket", self.connected, 45)
        self.shell(phase + "-before")
        self.child(phase + "-before", wait=True)
        accepted = self.start(phase + "-inflight", gated=True)
        _, _, marker, release, finished = accepted
        try:
            wait_event("accepted command actually running on reader", marker.exists, 30)
            self.link.cut()
            wait_event("writer removed disconnected websocket", lambda: not self.connected(), 20)
            assert self.reader_process().poll() is None and self.writer_process().poll() is None, "fault stopped a Node"
            release.touch()
            wait_event("accepted command finished during disconnected websocket", finished.exists, 30)
        finally:
            release.touch()
            self.link.restore()
        wait_event(phase + " automatic websocket reconnection", self.connected, 75)
        self.receipt(accepted, phase + "-retained")
        self.shell(phase + "-after")
        self.child(phase + "-after", wait=True)


    def sticky_ingress_cycle(self, ingress_link):
        phase = "sticky-reader-route"
        wait_event(phase + " initial websocket", self.connected, 45)
        accepted = self.start(phase + "-inflight", gated=True)
        _, _, marker, release, finished = accepted
        access = self.root / "access.log"
        def refused():
            return sum("192.0.2.3:4301 503 /admin/api/nodes/connect 503 " in line
                       for line in access.read_text().splitlines())
        before = refused()
        try:
            wait_event("sticky route command actually running", marker.exists, 30)
            ingress_link.route(("127.0.0.1", 4445))
            self.link.cut()
            self.link.restore()
            wait_event("demoted reader rejected the real member upgrade", lambda: refused() > before, 45)
            release.touch()
            wait_event("accepted command finished on its original executor", finished.exists, 30)
        finally:
            release.touch()
            self.link.restore()
            ingress_link.route(("127.0.0.1", 4443))
        # The old TLS connection is deliberately retained at the ingress. A
        # caller which merely retries on it keeps receiving 503 indefinitely.
        wait_event("new TCP connection recovered the writer route", self.connected, 75)
        assert self.reader_process().poll() is None and self.writer_process().poll() is None
        self.receipt(accepted, phase + "-retained")
        self.shell(phase + "-after")
        self.child(phase + "-after", wait=True)
        print("WS sticky ingress: real TLS route recovered without Node restart or command replay", flush=True)
