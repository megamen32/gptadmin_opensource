"""Public CLI against an isolated, unmodified Hub executable."""
import http.client
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import sys
import tempfile
import time
import unittest

ROOT = Path(__file__).resolve().parents[1]


class OAuthStatus(unittest.TestCase):
    def test_public_cli(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        binary = root / 'hub'
        subprocess.run(['go', 'build', '-o', binary, './cmd/gptadmin-hub'],
                       cwd=ROOT / 'go-hub', check=True)
        with socket.socket() as sock:
            sock.bind(('127.0.0.1', 0))
            host, port = sock.getsockname()
        owner = secrets.token_hex(32)
        env = dict(PATH=os.environ['PATH'], HOME=str(root), GPTADMIN_CONFIG_DIR=str(root),
                   GPTADMIN_HOME=str(root), GPTADMIN_ROOT=str(root))
        origin = f'http://{host}:{port}'
        hub = subprocess.Popen([binary], cwd=root, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
            env=dict(env, GPTADMIN_HUB_HOST=host, GPTADMIN_HUB_PORT=str(port), CTL_TOKEN=owner,
                     PUBLIC_ORIGIN=origin, MCP_RESOURCE=origin, OAUTH_PERMISSIVE_REDIRECTS='1',
                     OAUTH_CLIENT_SECRET=secrets.token_hex(32)))
        self.addCleanup(hub.wait, 10)
        self.addCleanup(hub.terminate)
        for _ in range(100):
            self.assertIsNone(hub.poll(), 'isolated Hub exited')
            try:
                conn = http.client.HTTPConnection(host, port, timeout=5)
                conn.connect()
                break
            except ConnectionRefusedError:
                time.sleep(.05)
        else:
            self.fail('isolated Hub did not start')
        self.addCleanup(conn.close)
        conn.request('POST', '/register', json.dumps({'redirect_uris': ['https://fixture.invalid/private-callback']}),
                     {'Content-Type': 'application/json'})
        response = conn.getresponse()
        self.assertEqual(response.status, 201)
        registration = json.load(response)
        known = registration['client_id']
        self.assertTrue(known and registration['client_secret'])
        for case, client, token, expected in [('known', known, owner, 'active'),
                ('missing', 'gptadmin-' + secrets.token_hex(16), owner, 'absent'),
                ('denied', known, secrets.token_hex(32), None),
                ('denied-missing', 'gptadmin-' + secrets.token_hex(16), secrets.token_hex(32), None)]:
            with self.subTest(case=case):
                (root / 'gptadmin.env').write_text(f'GPTADMIN_AUTH_MODE=writer\nGPTADMIN_HUB_HOST={host}\nGPTADMIN_HUB_PORT={port}\nCTL_TOKEN={token}\n')
                proc = subprocess.run([sys.executable, ROOT / 'cli.py', '--user', 'oauth-registration-status', client],
                                      cwd=root, env=env, capture_output=True, text=True, timeout=20)
                output = proc.stdout + proc.stderr
                self.assertFalse(any(x in output for x in (owner, token, registration['client_secret'],
                                 'private-callback', client)), 'unredacted CLI output')
                if expected:
                    self.assertEqual(proc.returncode, 0, 'status command failed')
                    self.assertEqual(proc.stderr, '')
                    self.assertEqual(json.loads(proc.stdout), {'status': expected, 'recovery_eligibility': 'unavailable'})
                else:
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertEqual(proc.stdout, '')
                    self.assertRegex(proc.stderr, r'^ERROR: Node API returned HTTP 40[13]; no redirect or fallback was attempted\n$')
                    self.assertFalse(any(x in output for x in ('active', 'absent', 'revoked', 'Traceback')))


if __name__ == '__main__':
    unittest.main()
