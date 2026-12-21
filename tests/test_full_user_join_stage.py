"""Stage a Full user Node join through the actual CLI and a loopback owner API."""

from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import shutil
import socket
import ssl
import stat
import subprocess
import sys
import tempfile
from threading import Thread
import unittest


CLI = Path(__file__).resolve().parents[1] / "cli.py"
GRANT = "0" * 64
BUILD = {"build_version": "1260", "git_commit": "a" * 40}


@contextmanager
def local_server(handler, cert=None, key=None):
    service = ThreadingHTTPServer(("127.0.0.1", 0), handler)
    if cert is not None:
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(cert, key)
        service.socket = context.wrap_socket(service.socket, server_side=True)
    thread = Thread(target=service.serve_forever, daemon=True)
    thread.start()
    try:
        yield service.server_address[1]
    finally:
        service.shutdown()
        thread.join(timeout=3)
        service.server_close()


class QuietJson(BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def send_json(self, status, value):
        data = json.dumps(value).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


class LocalFull(QuietJson):
    def do_GET(self):
        if self.path != "/version":
            self.send_json(404, {"ok": False})
            return
        self.send_json(200, {"ok": True, **BUILD})


@unittest.skipUnless(shutil.which("openssl"), "TLS fixture requires openssl")
class FullUserJoinStage(unittest.TestCase):
    def run_attempt(self, root, response_status, writer_build=BUILD, expect_grant=True, wrong_member=False, wrong_pin=False, revoke=False, activate=None):
        settings = root / ".config" / "gptadmin"
        install = root / ".local" / "share" / "gptadmin"
        settings.mkdir(parents=True)
        install.mkdir(parents=True)
        marker = {
            **BUILD,
            "sha256": "b" * 64,
            "package_url": (
                "https://github.com/megamen32/gptadmin_opensource/releases/download/"
                "v1260/gptadmin-ubuntu-x64-full.tar.gz"
            ),
        }
        metadata = install / "gptadmin_installed_build.json"
        metadata.write_text(json.dumps(marker))
        metadata.chmod(0o644)
        cert, key = root / "writer.crt", root / "writer.key"
        subprocess.run(
            ["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
             "-days", "1", "-subj", "/CN=127.0.0.1", "-addext",
             "subjectAltName=IP:127.0.0.1", "-keyout", str(key), "-out", str(cert)],
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True, timeout=10,
        )
        seen = []
        preflights = []
        joined = {}

        class Service(LocalFull):
            draining = False
            marker = ''

            def do_GET(self):
                if self.path == '/version':
                    return self.send_json(200, {'name': 'gptadmin-go-hub', 'ok': True, **BUILD})
                if self.path == '/healthz':
                    return self.send_json(200, {'ok': True, 'role': 'reader', 'node_id': joined['node_id'], 'writer_id': 'test-writer'})
                if self.path.startswith('/mcp-relay/servers'):
                    return self.send_json(200, {'context': 'qa', 'instructions': 'qa', 'servers': [{
                        'status': 'online', 'meta': json.loads((settings / 'shellmcp_identity.json').read_text())}]})
                if self.path == '/admin/api/tasks/check':
                    output = self.marker if activate == 'success' else 'incorrect'
                    return self.send_json(200, {'taskId': 'check', 'status': 'completed', 'result': {'structuredContent': {
                        'response': {'structuredContent': {'result': {'returncode': 0, 'stdout': output}}}}}})
                self.send_json(404, {})

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
                if self.path == '/admin/api/node/drain':
                    if body['action'] != 'status':
                        Service.draining = body['action'] == 'begin'
                    return self.send_json(200, {'draining': self.draining, 'local_executor_gate': True, 'ready_to_stop': self.draining})
                if self.path == '/mcp-relay/call' and body['target'] == 'shell:tdd-full-user-88':
                    Service.marker = body['arguments']['cmd'].split("'")[1]
                    return self.send_json(200, {'task_id': 'check'})
                self.send_json(404, {})

        class OwnerWriter(QuietJson):
            def do_GET(self):
                if self.path == '/admin/api/nodes/membership' and joined:
                    if self.headers.get('Authorization') != 'Bearer ' + joined['node_key']:
                        return self.send_json(401, {})
                    return self.send_json(200, {'revision': 10, 'membership': {'revision': 10, 'writer_id': 'test-writer', 'nodes': [{
                        'node_id': 'different' if wrong_member else joined['node_id'], 'name': joined['name'],
                        'local_id': joined['local_id'], 'local_fingerprint': 'changed' if wrong_pin or (
                            activate == 'changed-pin' and (root / 'started').exists()) else joined['local_fingerprint'],
                        'endpoints': joined['endpoints'], 'state': 'ready' if (root / 'started').exists() else 'joining'}]}})
                preflights.append((self.path, self.headers.get("Authorization") is None))
                self.send_json(200, {"ok": True, **writer_build})

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                seen.append({
                    "path": self.path,
                    "grant_matches": self.headers.get("Authorization") == "Bearer " + GRANT,
                    "build": body.get("build"),
                    "name": body.get("name"),
                    "pin": (body.get("local_id"), body.get("local_fingerprint")),
                })
                if response_status is None:
                    self.connection.shutdown(socket.SHUT_RDWR)
                    self.connection.close()
                elif response_status == 200:
                    joined.update(body)
                    self.send_json(200, {
                        "writer_id": "test-writer",
                        "writer_url": "https://127.0.0.1:%d" % self.server.server_address[1],
                        "node_id": body["node_id"], "name": body["name"], "state": "joining",
                        "membership_revision": 9,
                    })
                elif response_status == 302:
                    self.send_response(302)
                    self.send_header("Location", "/unexpected-redirect")
                    self.end_headers()
                else:
                    self.send_json(response_status, {"detail": "fixture rejected " + GRANT})

        with local_server(Service) as local, local_server(OwnerWriter, cert, key) as writer:
            active = "GPTADMIN_INSTALL_ROLE=node\nINSTALL_HUB=true\nHUB_PORT=%d\n" % local
            if activate:
                active += 'CTL_TOKEN=fixture-local-control\n'
                units = root / '.config/systemd/user'
                units.mkdir(parents=True)
                (units / 'gptadmin-hub.service').touch()
                ctl = root / 'systemctl'
                ctl.write_text('''#!/bin/sh
case "$2" in
  is-active) if test -f "$HOME/stopped"; then echo inactive; exit 3; fi; echo active ;;
  stop) rm -f "$HOME/started"; touch "$HOME/stopped"; if test -f "$HOME/stop-error"; then exit 47; fi ;;
  restart) touch "$HOME/started"; rm -f "$HOME/stopped"
    if grep '^GPTADMIN_AUTH_MODE=' "$GPTADMIN_CONFIG_DIR/gptadmin.env" >> "$HOME/log"; then
      echo changed > "$GPTADMIN_CONFIG_DIR/instruction_sets_state.json"
    else echo original >> "$HOME/log"; fi ;;
  *) exit 77 ;;
esac
''')
                ctl.chmod(0o700)
            (settings / "gptadmin.env").write_text(active)
            (settings / "gptadmin.env").chmod(0o600)
            (settings / "node-identity.json").write_text("unchanged live identity")
            (settings / 'shellmcp_identity.json').write_text(json.dumps({
                'name': 'tdd-full-user-88', 'server_id': 'fixture-executor', 'public_key': 'fixture-public', 'fingerprint': 'fixture-fingerprint'}))
            original = {p.name: p.read_bytes() for p in settings.iterdir()}
            env = {
                "PATH": str(root) + os.pathsep + os.defpath,
                "HOME": str(root),
                "GPTADMIN_INSTALL_MODE": "user",
                "GPTADMIN_CONFIG_DIR": str(settings),
                "GPTADMIN_HOME": str(install),
                "SSL_CERT_FILE": str(cert),
                "PYTHONDONTWRITEBYTECODE": "1",
            }
            result = subprocess.run(
                [sys.executable, str(CLI), "node", "join", "--stage-user",
                 "--name", "tdd-full-user-88", "--url", "https://127.0.0.1:%d" % writer,
                 "--endpoint", "https://127.0.0.1:%d" % writer, "--join-grant-stdin"],
                input=GRANT + "\n", text=True, capture_output=True,
                env=env, timeout=12, check=False,
            )
            if activate or revoke:
                self.assertEqual(result.returncode, 0, result.stderr)
                stage = json.loads(result.stdout)['stage']
                wrong_pin = revoke
                if activate == 'stop-error':
                    (root / 'stop-error').touch()
                result = subprocess.run(
                    [sys.executable, str(CLI), 'node', 'join', '--activate-user', stage],
                    stdin=subprocess.DEVNULL, text=True, capture_output=True, env=env, timeout=12)
                if activate:
                    self.assertEqual(bool(Service.marker), activate in ('success', 'wrong-output'), result.stderr)
                    self.assertFalse((root / 'stopped').exists())
                    self.assertFalse(Service.draining)
                    self.assertEqual(len(seen), 1)
                    if activate == 'success':
                        self.assertEqual(result.returncode, 0, result.stderr)
                        self.assertTrue(json.loads(result.stdout)['activated'])
                        self.assertEqual(json.loads((settings / 'node-identity.json').read_text())['node_id'], joined['node_id'])
                        return result
                    self.assertNotEqual(result.returncode, 0)
                    expected = ['original'] if activate == 'stop-error' else ['GPTADMIN_AUTH_MODE=reader', 'original']
                    self.assertEqual((root / 'log').read_text().splitlines(), expected)
                    self.assertFalse(json.loads((Path(stage) / 'receipt.json').read_text())['activated'])
                else:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn('writer no longer confirms', result.stderr)
        self.assertEqual(original, {p.name: p.read_bytes() for p in settings.iterdir()})
        self.assertNotIn(GRANT, result.stdout + result.stderr)
        self.assertEqual(preflights, [("/version", True)] * (2 if activate else 1), result.stderr)
        self.assertEqual(seen, [{
            "path": "/admin/api/nodes/join-user", "grant_matches": True,
            "name": "shell:tdd-full-user-88", "build": BUILD,
            "pin": ('fixture-executor', 'fixture-fingerprint'),
        }] if expect_grant else [], result.stderr)
        return result

    def test_activation_rechecks_live_owner_pin_before_stopping_local_service(self):
        with tempfile.TemporaryDirectory() as root:
            self.run_attempt(Path(root), 200, revoke=True)

    def test_activation_requires_exact_execution_and_restores_old_service_on_mismatch(self):
        for outcome in ('success', 'wrong-output', 'changed-pin', 'stop-error'):
            with self.subTest(outcome=outcome), tempfile.TemporaryDirectory() as root:
                self.run_attempt(Path(root), 200, activate=outcome)

    def test_owner_rejection_does_not_change_live_identity_or_stage_an_acceptance(self):
        with tempfile.TemporaryDirectory() as root:
            result = self.run_attempt(Path(root), 403)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("HTTP 403", result.stderr)
            self.assertFalse(list(Path(root).glob(".local/state/gptadmin/join-staging/*/receipt.json")))

    def test_accepted_owner_receipt_only_stages_private_identity(self):
        with tempfile.TemporaryDirectory() as root:
            result = self.run_attempt(Path(root), 200)
            self.assertEqual(result.returncode, 0, result.stderr)
            receipt = json.loads(result.stdout)
            self.assertEqual(receipt["status"], "staged")
            self.assertFalse(receipt["activated"])
            self.assertEqual(receipt["writer_id"], "test-writer")
            self.assertEqual(receipt['local_id'], 'fixture-executor')
            self.assertEqual(receipt['local_fingerprint'], 'fixture-fingerprint')
            self.assertTrue(receipt['endpoint'].startswith('https://127.0.0.1:'))
            stage = Path(receipt["stage"])
            self.assertEqual(stat.S_IMODE(stage.stat().st_mode), 0o700)
            self.assertEqual(stat.S_IMODE((stage / "node-identity.json").stat().st_mode), 0o600)
            self.assertEqual(stat.S_IMODE((stage / "receipt.json").stat().st_mode), 0o600)

    def test_writer_must_confirm_the_executor_pin_before_activation(self):
        with tempfile.TemporaryDirectory() as root:
            result = self.run_attempt(Path(root), 200, wrong_pin=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse(list(Path(root).glob('.local/state/gptadmin/join-staging/*/receipt.json')))

    def test_another_member_cannot_confirm_a_successful_post(self):
        with tempfile.TemporaryDirectory() as root:
            result = self.run_attempt(Path(root), 200, wrong_member=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse(list(Path(root).glob('.local/state/gptadmin/join-staging/*/receipt.json')))
            self.assertEqual(len(list(Path(root).glob('.local/state/gptadmin/join-staging/*/outcome-unknown.json'))), 1)

    def test_unknown_owner_outcome_is_not_replayed_or_activated(self):
        with tempfile.TemporaryDirectory() as root:
            result = self.run_attempt(Path(root), None)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("outcome unknown", result.stderr)
            self.assertFalse(list(Path(root).glob(".local/state/gptadmin/join-staging/*/receipt.json")))
            self.assertEqual(len(list(Path(root).glob(".local/state/gptadmin/join-staging/*/outcome-unknown.json"))), 1)


    def test_unproven_writer_version_is_refused_before_sending_grant(self):
        with tempfile.TemporaryDirectory() as root:
            result = self.run_attempt(Path(root), 200, {"build_version": "1250", "git_commit": "c" * 40},
                                      expect_grant=False)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("writer must match the verified Full build", result.stderr)
            self.assertFalse((Path(root) / ".local/state/gptadmin/join-staging").exists())

    def test_grant_is_not_redirected_and_local_activation_remains_unstarted(self):
        with tempfile.TemporaryDirectory() as root:
            result = self.run_attempt(Path(root), 302)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("outcome unknown", result.stderr)
            self.assertFalse(list(Path(root).glob(".local/state/gptadmin/join-staging/*/receipt.json")))


if __name__ == "__main__":
    unittest.main()
