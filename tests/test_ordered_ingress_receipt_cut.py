"""A public receipt read accepted by the writer must survive its planned handoff."""
import concurrent.futures
import contextlib
import http.server
import json
import shutil
import socket
import subprocess
import threading
import time
import urllib.request
from scripts.live_canary_native import native_rpc
from scripts.gptadmin_node_probe import retry_known_task_read

import pytest


TASK = "retained-task-owned-by-reader"


@contextlib.contextmanager
def endpoint(respond):
    class Handler(http.server.BaseHTTPRequestHandler):
        def do_POST(self):
            value = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            reply = respond(value)
            if reply is None:
                self.connection.shutdown(socket.SHUT_RDWR)
                return
            body = json.dumps(reply).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *_):
            pass

    with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield server.server_port
        finally:
            server.shutdown()
            thread.join(3)


@pytest.mark.skipif(not shutil.which("nginx"), reason="requires the local ordered-ingress test executable")
def test_accepted_receipt_read_survives_writer_connection_cut(tmp_path):
    writer_saw_read = threading.Event()
    lose_reply = threading.Event()
    calls = []

    def writer(value):
        calls.append(("writer", value["method"], value.get("params", {}).get("taskId")))
        writer_saw_read.set()
        assert lose_reply.wait(5)
        return None

    def reader(value):
        calls.append(("reader", value["method"], value.get("params", {}).get("taskId")))
        assert value["method"] == "tasks/get" and value["params"]["taskId"] == TASK
        return {"jsonrpc": "2.0", "id": value["id"],
                "result": {"taskId": TASK, "status": "completed", "result": "original owner receipt"}}

    with endpoint(writer) as writer_port, endpoint(reader) as reader_port:
        with socket.socket() as reservation:
            reservation.bind(("127.0.0.1", 0))
            ingress = reservation.getsockname()[1]
        configuration = tmp_path / "nginx.conf"
        # This is the unclassified public route in ordered_mesh.py. It is
        # deliberately not configured to replay arbitrary POST requests.
        configuration.write_text(f"""
pid {tmp_path}/nginx.pid;
error_log {tmp_path}/error.log;
events {{ worker_connections 32; }}
http {{
    access_log off;
    client_body_temp_path {tmp_path}/body;
    proxy_temp_path {tmp_path}/proxy;
    fastcgi_temp_path {tmp_path}/fastcgi;
    uwsgi_temp_path {tmp_path}/uwsgi;
    scgi_temp_path {tmp_path}/scgi;
    upstream nodes {{ server 127.0.0.1:{writer_port}; server 127.0.0.1:{reader_port} backup; }}
    server {{ listen 127.0.0.1:{ingress}; location / {{ proxy_pass http://nodes; }} }}
}}
""")
        nginx = subprocess.Popen([shutil.which("nginx"), "-p", str(tmp_path), "-c", str(configuration),
                                  "-g", "daemon off;"])
        try:
            deadline = time.monotonic() + 5
            while True:
                assert nginx.poll() is None
                try:
                    with socket.create_connection(("127.0.0.1", ingress), timeout=0.2):
                        break
                except OSError:
                    if time.monotonic() >= deadline:
                        raise AssertionError("isolated ordered ingress failed to start")
                    time.sleep(0.01)

            def read():
                return native_rpc(f"http://127.0.0.1:{ingress}/mcp", "synthetic",
                                  "tasks/get", {"taskId": TASK}, 41)

            with concurrent.futures.ThreadPoolExecutor(1) as pool:
                reading = pool.submit(read)
                assert writer_saw_read.wait(5), "failure was not injected after receipt-read admission"
                lose_reply.set()
                receipt = reading.result(timeout=5)
            assert receipt == {"taskId": TASK, "status": "completed", "result": "original owner receipt"}
            assert calls == [("writer", "tasks/get", TASK), ("reader", "tasks/get", TASK)]
        finally:
            lose_reply.set()
            nginx.terminate()
            try:
                nginx.wait(timeout=3)
            except subprocess.TimeoutExpired:
                nginx.kill()
                nginx.wait(timeout=3)



@pytest.mark.parametrize("code", [400, 401, 403, 404, 429, 500, 503])
def test_read_backoff_never_repeats_a_definitive_response(code):
    calls = []

    def read(task_id, timeout):
        calls.append(task_id)
        raise urllib.error.HTTPError("http://127.0.0.1", code, "", {}, None)

    with pytest.raises(urllib.error.HTTPError):
        retry_known_task_read(TASK, read, sleep=lambda _: pytest.fail("definitive response retried"))
    assert calls == [TASK]


def test_timeout_reads_same_task_with_bounded_backoff():
    clock = [0.0]
    calls, pauses = [], []

    def read(task_id, timeout):
        calls.append((task_id, timeout))
        if len(calls) < 3:
            raise TimeoutError("synthetic read cut")
        return {"taskId": task_id}

    def sleep(delay):
        pauses.append(delay)
        clock[0] += delay

    assert retry_known_task_read(TASK, read, timeout=1, clock=lambda: clock[0], sleep=sleep) == {"taskId": TASK}
    assert [task for task, _ in calls] == [TASK, TASK, TASK]
    assert pauses == [0.10, 0.25]
    assert [timeout for _, timeout in calls] == pytest.approx([1.0, 0.9, 0.65])
