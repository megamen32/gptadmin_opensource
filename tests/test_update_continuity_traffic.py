import importlib.util
import re
from pathlib import Path
import sys
from threading import Event

import pytest

NODE = Path(__file__).resolve().parent / 'e2e' / 'node'
sys.path.insert(0, str(NODE))
spec = importlib.util.spec_from_file_location('update_continuity', NODE / 'update_continuity.py')
continuity = importlib.util.module_from_spec(spec)
spec.loader.exec_module(continuity)


def test_idle_polls_are_sent_after_canary_and_before_real_handoff():
    from concurrent.futures import ThreadPoolExecutor
    from types import SimpleNamespace
    from unittest.mock import patch
    events = []
    class Connection:
        def __init__(self, origin, timeout):
            assert timeout == 15
        def request(self, method, path, headers):
            events.append(path)
        def getresponse(self):
            assert released.wait(2)
            return SimpleNamespace(status=200, read=lambda: b'{}')
        def close(self):
            pass
    released = Event()
    hub = SimpleNamespace(origin='http://localhost', env={'SHELL_TOKEN':'a', 'MCP_RELAY_AGENT_TOKEN':'b'})
    def begin():
        events.append('begin')
        released.set()
        return 'ready'
    with ThreadPoolExecutor(2) as pool, patch.object(continuity, 'HTTPConnection', Connection), patch.object(continuity.node, 'writer_handoff', begin):
        with continuity.idle_polls(hub, pool) as polls:
            events.append('canary')
            assert continuity.node.writer_handoff() == 'ready'
            assert [p.result(timeout=2) for p in polls] == [{}, {}]
    assert events == ['canary', '/queue/idle?timeout=45', '/mcp-relay/poll/idle?timeout=45', 'begin']


def test_write_probe_requires_ack_and_records_unique_persisted_content(tmp_path):
    calls = []
    done = Event()
    def call(seq, tool, code):
        calls.append((seq, tool, code))
        done.set()
        return {'stdout': re.search(r'content=([a-f0-9]+)', code).group(1), 'returncode': 0}
    records = continuity.traffic(call, 'write', tmp_path, Event(), done)
    assert len(records) == 1
    assert records[0]['path'].parent == tmp_path
    assert records[0]['content'] in calls[0][2]
    assert 'idempotency_key' in calls[0][2]


def test_write_probe_does_not_hide_failed_ack(tmp_path):
    with pytest.raises(AssertionError):
        continuity.traffic(lambda *args: {'stdout': 'bad', 'returncode': 1}, 'write', tmp_path, Event(), Event())


def test_probe_requires_real_overlap_and_bounded_latency():
    good = [{'start': 1, 'end': 2}, {'start': 3, 'end': 5}, {'start': 7, 'end': 8}]
    continuity.check_traffic(good, 2.5, 6, 15)
    with pytest.raises(AssertionError):
        continuity.check_traffic(good, 5.5, 6, 15)
    with pytest.raises(AssertionError):
        continuity.check_traffic(good, 2.5, 6, 1)


def test_probe_signals_completed_post_switch_request(tmp_path):
    done, after = Event(), Event()
    def call(*args):
        done.set()
        return re.search(r'"([a-f0-9]+)"', args[2]).group(1)
    continuity.traffic(call, 'read', tmp_path, Event(), done, after_switch=[0], after_complete=after)
    assert after.is_set()


def test_socket_preflight_checks_canonical_length_and_visibility(tmp_path):
    alias = tmp_path / 'alias'
    long_dir = tmp_path / ('x' * 90)
    long_dir.mkdir()
    alias.symlink_to(long_dir, target_is_directory=True)
    with pytest.raises(RuntimeError, match='socket.*too long'):
        continuity.socket_preflight(alias, tmp_path)
    with pytest.raises(RuntimeError, match='service.*namespace'):
        continuity.socket_preflight(tmp_path, tmp_path / 'missing')


def test_observer_wait_is_bounded_and_reports_timeout(tmp_path):
    with pytest.raises(RuntimeError, match='observer.*did not become ready'):
        continuity.wait_observer(tmp_path / 'missing', timeout=0)
    status = tmp_path / 'status'
    status.write_text('{}')
    continuity.wait_observer(status, timeout=1)


def test_socket_preflight_rejects_short_symlink_even_when_target_fits(tmp_path):
    alias = tmp_path.parent / (tmp_path.name + '-link')
    alias.symlink_to(tmp_path, target_is_directory=True)
    with pytest.raises(RuntimeError, match='socket.*symlink'):
        continuity.socket_preflight(alias, alias)


@pytest.mark.parametrize("terminal", ["completed", "working", "failed"])
def test_write_probe_reads_durable_receipt_without_resubmitting(tmp_path, terminal):
    import json
    calls, done = [], Event()
    handle = {"taskId": "fixture-task", "owner_target": "shell:remote", "owner_endpoint": "https://fixture.invalid"}
    def call(seq, tool, code):
        calls.append(code)
        if len(calls) == 1:
            return {"status": "running", "wait": {"args": handle}}
        done.set()
        marker = re.search(r'content=([a-f0-9]+)', calls[0]).group(1)
        return {"status": terminal, "result": {"stdout": marker, "returncode": 0}}
    if terminal == "completed":
        records = continuity.traffic(call, "write", tmp_path, Event(), done)
        assert len(records) == 1
    else:
        with pytest.raises(AssertionError, match="receipt not completed"):
            continuity.traffic(call, "write", tmp_path, Event(), done)
    assert len(calls) == 2
    assert "shell_exec" in calls[0] and "shell_exec" not in calls[1]
    assert calls[1].startswith("return await mcp.tasks.wait(")
    args = json.loads(calls[1].removeprefix("return await mcp.tasks.wait(").removesuffix(");"))
    assert args == {**handle, "timeout_ms": 8000}


@pytest.mark.parametrize("scenario,expected_calls", [
    ("completed", 3), ("working", 4), ("malformed", 2),
    ("unknown", 2), ("second_refusal", 3), ("initial_refusal", 1),
    ("wrong_identity", 3), ("receipt_unavailable", 3),
])
def test_context_change_after_accepted_write_reads_only_exact_receipt_and_fails_continuity(
        tmp_path, scenario, expected_calls):
    """Real loopback HTTP with the current MCP structured refusal envelope."""
    import json
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
    from threading import Thread
    from types import SimpleNamespace

    calls = []
    handle = {"taskId": "fixture-task", "owner_target": "shell:remote",
              "owner_endpoint": "https://fixture.invalid"}
    marker = []
    done = Event()

    def refusal(context="fixture-new-context", executed=False):
        detail = {"status": "failed", "calls": 0, "executed": executed,
                  "error": {"code": "instructions_required", "calls_completed": 0},
                  "context": context, "instructions": "synthetic instructions",
                  "instructions_status": "delivered", "instruction_version": "fixture-v2"}
        return {"isError": True, "structuredContent": detail}

    class Handler(BaseHTTPRequestHandler):
        def do_POST(self):
            request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            arguments = request["params"]["arguments"]
            calls.append(arguments.copy())
            n = len(calls)
            if n == 3 and scenario == "receipt_unavailable":
                self.send_response(503)
                self.send_header("Content-Length", "0")
                self.end_headers()
                return
            if n == 1 and scenario == "initial_refusal":
                result = refusal()
            elif n == 1:
                marker.append(re.search(r'content=([a-f0-9]+)', arguments["code"]).group(1))
                (tmp_path / marker[0]).write_text(marker[0])
                result = {"structuredContent": {"status": "completed", "result": {
                    "status": "running", "wait": {"args": handle}}}}
            elif n == 2:
                result = refusal(context="" if scenario == "malformed" else "fixture-new-context",
                                 executed=None if scenario == "unknown" else False)
            elif scenario == "second_refusal":
                result = refusal(context="fixture-third-context")
            elif n == 3 and scenario in ("working", "wrong_identity"):
                result = {"structuredContent": {"status": "completed", "result": {
                    "status": "working", "taskId": "foreign-task" if scenario == "wrong_identity" else handle["taskId"]}}}
            else:
                result = {"structuredContent": {"status": "completed", "result": {
                    "status": "completed", "taskId": handle["taskId"],
                    "result": {"stdout": marker[0], "returncode": 0}}}}
            done.set() if n >= expected_calls else None
            body = json.dumps({"jsonrpc": "2.0", "id": request["id"], "result": result}).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *_):
            pass

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        thread = Thread(target=server.serve_forever)
        thread.start()
        try:
            hub = SimpleNamespace(origin=f"http://127.0.0.1:{server.server_port}", owner="fixture")
            call = continuity.strict_rpc(hub, "fixture-old-context", timeout=3)
            with pytest.raises(AssertionError) as error:
                continuity.traffic(call, "write", tmp_path, Event(), done)
            if scenario in ("completed", "working"):
                assert "receipt context refusal" in str(error.value)
                assert "recovered" in str(error.value)
            if scenario == "receipt_unavailable":
                assert "receipt context refusal" in str(error.value)
                assert "recovery failed" in str(error.value)
            assert "fixture-new-context" not in str(error.value) or scenario in ("malformed", "unknown")
        finally:
            server.shutdown()
            thread.join(3)

    assert len(calls) == expected_calls, calls
    assert sum("shell_exec" in a["code"] for a in calls) == 1
    assert calls[0]["context"] == "fixture-old-context"
    if expected_calls >= 2:
        assert calls[1]["context"] == "fixture-old-context"
        assert calls[1]["code"] == f'return await mcp.tasks.wait({json.dumps({**handle, "timeout_ms": 8000})});'
        assert (tmp_path / marker[0]).read_text() == marker[0]
    else:
        assert not marker
    if expected_calls >= 3:
        assert calls[2]["context"] == "fixture-new-context"
        assert calls[2]["code"] == f'return await mcp.tasks.get({json.dumps(handle)});'
    if expected_calls == 4:
        assert calls[3]["context"] == "fixture-new-context"
        assert calls[3]["code"] == f'return await mcp.tasks.wait({json.dumps({**handle, "timeout_ms": 8000})});'
