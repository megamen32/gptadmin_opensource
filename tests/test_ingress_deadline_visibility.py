"""Keep the deadline local to the ingress test client (from PR #301)."""
import json
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
from threading import Event, Thread
from types import SimpleNamespace
import unittest
from unittest.mock import patch

NODE = Path(__file__).resolve().parent / 'e2e' / 'node'
sys.path.insert(0, str(NODE))
import update_continuity as continuity


class IngressDeadlineTest(unittest.TestCase):
    def test_deadlines_do_not_alter_the_request_received_by_ingress(self):
        requests = []
        deadlines = []
        open_url = continuity.urlopen

        class Ingress(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def do_POST(self):
                body = self.rfile.read(int(self.headers['Content-Length']))
                requests.append((self.path, tuple(self.headers.items()), body))
                reply = json.dumps({
                    'id': json.loads(body)['id'],
                    'result': {'structuredContent': {'result': 'ok'}},
                }).encode()
                self.send_response(200)
                self.send_header('Content-Length', str(len(reply)))
                self.end_headers()
                self.wfile.write(reply)

        def observed_open(request, *, timeout):
            deadlines.append(timeout)
            return open_url(request, timeout=timeout)

        with HTTPServer(('127.0.0.1', 0), Ingress) as ingress:
            address, port = ingress.server_address
            hub = SimpleNamespace(origin=f'http://{address}:{port}', owner='fixture')
            thread = Thread(target=ingress.serve_forever)
            thread.start()
            try:
                with patch.object(continuity, 'urlopen', observed_open):
                    for timeout in (1, 15):
                        call = continuity.strict_rpc(hub, 'fixture-context', timeout=timeout)
                        self.assertEqual(call(7, 'ro', 'return 1'), 'ok')
            finally:
                ingress.shutdown()
                thread.join(timeout=3)
                self.assertFalse(thread.is_alive())

        self.assertEqual(deadlines, [1, 15])
        self.assertEqual(len(requests), 2)
        self.assertEqual(requests[0], requests[1])


    def test_write_probe_detects_duplicate_execution_of_one_submission(self):
        calls = []

        def executor(seq, tool, code):
            calls.append((seq, tool))
            request, _ = json.JSONDecoder().raw_decode(code.split('"shell_exec",', 1)[1])
            # Emulate duplicate execution at the boundary, not a second RPC.
            for _ in range(2):
                result = subprocess.run(['/bin/sh', '-c', request['cmd']], check=True,
                                        capture_output=True, text=True, timeout=5)
            done.set()
            return {'stdout': result.stdout, 'returncode': result.returncode}

        done = Event()
        with TemporaryDirectory() as path:
            with self.assertRaises(AssertionError):
                continuity.traffic(executor, 'write', Path(path), Event(), done)
            self.assertEqual(calls, [(0, 'exec')])
