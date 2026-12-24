"""A real Hub behind real FRP: what can the relay read?

Usage: frp_passthrough.py HUB FRPS FRPC [PEBBLE]. With PEBBLE, a local ACME
server that must resolve home.relay.test to 127.0.0.1, the Hub also obtains its
certificate through the same unopened tunnel. PEBBLE has to name the order in
Location when finalizing, as Let's Encrypt does; stock Pebble 2.10 does not. The public side of the relay is
recorded in both modes. The ordinary HTTP route is the control: it proves that
the recorder does see the text whenever the relay could.
"""
import http.client
import json
import os
from pathlib import Path
import secrets
import socket
import ssl
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request
from contextlib import ExitStack

ROOT = Path(__file__).resolve().parents[3]
sys.path.insert(0, str(ROOT))
HOST = 'home.relay.test'


def free_port():
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        return sock.getsockname()[1]


def until(label, check, seconds=20):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        try:
            if check():
                return
        except (OSError, ValueError, http.client.HTTPException):
            pass
        time.sleep(.1)
    raise AssertionError('deadline: ' + label)


class Recorder:
    """The relay's public port. It keeps every byte it forwards."""

    def __init__(self, upstream):
        self.upstream, self.seen = upstream, bytearray()
        self.listener = socket.create_server(('127.0.0.1', 0))
        self.port = self.listener.getsockname()[1]
        threading.Thread(target=self.accept, daemon=True).start()

    def accept(self):
        while True:
            try:
                client, _ = self.listener.accept()
            except OSError:
                return
            relay = socket.create_connection(('127.0.0.1', self.upstream))
            for source, sink in ((client, relay), (relay, client)):
                threading.Thread(target=self.copy, args=(source, sink), daemon=True).start()

    def copy(self, source, sink):
        try:
            while data := source.recv(65536):
                self.seen += data
                sink.sendall(data)
            sink.shutdown(socket.SHUT_WR)
        except OSError:
            pass


def main(hub, frps, frpc, pebble=None):
    with tempfile.TemporaryDirectory(prefix='gptadmin-tls-') as tmp, ExitStack() as stack:
        root = Path(tmp)
        hub_port, tls_port, bind, web, web_tls = (free_port() for _ in range(5))
        subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1', '-subj', '/CN=' + HOST,
                        '-addext', 'subjectAltName=DNS:' + HOST, '-keyout', root / 'key', '-out', root / 'crt'],
                       check=True, capture_output=True)
        token, secret = secrets.token_hex(24), 'visible-text-' + secrets.token_hex(12)

        def start(name, *command, env=None):
            log = stack.enter_context((root / (name + '.log')).open('ab'))
            process = subprocess.Popen(command, env=env, stdout=log, stderr=log, cwd=root)
            stack.callback(process.wait, 15)
            stack.callback(process.terminate)
            return process

        certificate = dict(GPTADMIN_ORIGIN_TLS_CERT=str(root / 'crt'), GPTADMIN_ORIGIN_TLS_KEY=str(root / 'key'))
        if pebble:
            acme, manage = free_port(), free_port()
            subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1', '-subj', '/CN=localhost',
                            '-addext', 'subjectAltName=DNS:localhost', '-keyout', root / 'acme.key', '-out', root / 'acme.crt'],
                           check=True, capture_output=True)
            (root / 'pebble.json').write_text(json.dumps({'pebble': {
                'listenAddress': f'127.0.0.1:{acme}', 'managementListenAddress': f'127.0.0.1:{manage}', 'certificate': str(root / 'acme.crt'),
                'privateKey': str(root / 'acme.key'), 'httpPort': 1, 'tlsPort': web_tls}}))
            start('pebble', pebble, '-config', root / 'pebble.json', env=dict(os.environ, PEBBLE_VA_NOSLEEP='1', PEBBLE_WFE_NONCEREJECT='0'))
            certificate = dict(GPTADMIN_ORIGIN_TLS_ACME_TERMS='accepted', SSL_CERT_FILE=str(root / 'acme.crt'),
                               GPTADMIN_ORIGIN_TLS_ACME_DIRECTORY=f'https://localhost:{acme}/dir')
        start('hub', hub, env=dict(
            certificate,
            PATH=os.environ['PATH'], HOME=tmp, GPTADMIN_CONFIG_DIR=tmp, GPTADMIN_ROOT=tmp, GPTADMIN_MESH_MODE='off',
            GPTADMIN_HUB_HOST='127.0.0.1', GPTADMIN_HUB_PORT=str(hub_port), CTL_TOKEN=token, OAUTH_CLIENT_SECRET=token,
            PUBLIC_ORIGIN='https://' + HOST, MCP_RESOURCE=f'https://{HOST}/mcp', GPTADMIN_ORIGIN_TLS_PORT=str(tls_port),
            GPTADMIN_ORIGIN_TLS_HOSTS=HOST))
        (root / 'frps.toml').write_text(f'bindAddr = "127.0.0.1"\nbindPort = {bind}\nproxyBindAddr = "127.0.0.1"\nvhostHTTPPort = {web}\n'
                                        f'vhostHTTPSPort = {web_tls}\nsubDomainHost = "relay.test"\nauth.token = "{token}"\n')
        start('frps', frps, '-c', root / 'frps.toml')
        until('Hub', lambda: socket.create_connection(('127.0.0.1', tls_port), 1))
        until('relay', lambda: socket.create_connection(('127.0.0.1', bind), 1))
        if pebble:
            issuer = ssl.create_default_context(cafile=str(root / 'acme.crt'))
            until('ACME server', lambda: socket.create_connection(('127.0.0.1', manage), 1))
            with urllib.request.urlopen(f'https://localhost:{manage}/roots/0', context=issuer, timeout=5) as reply:
                (root / 'crt').write_bytes(reply.read())
        trust = ssl.create_default_context(cafile=str(root / 'crt'))

        def call(port, tls):
            sock = socket.create_connection(('127.0.0.1', port), 5)
            conn = http.client.HTTPConnection(HOST)
            conn.sock = trust.wrap_socket(sock, server_hostname=HOST) if tls else sock
            body = dict(jsonrpc='2.0', id=secret, method='tools/list', params={})
            conn.request('POST', '/mcp', json.dumps(body), {'Authorization': 'Bearer ' + token, 'Content-Type': 'application/json',
                                                           'Accept': 'application/json, text/event-stream'})
            reply = conn.getresponse()
            answer = json.loads(reply.read())
            conn.close()
            return reply.status == 200 and answer.get('id') == secret and bool(answer['result']['tools'])

        for mode, upstream in (('', web), ('1', web_tls)):
            # The shipped generator writes the client side of the tunnel.
            import cli
            cli.FRPC_CONF = root / f'frpc{mode}.toml'
            env = dict(HUB_PORT=str(hub_port), FRP_SUBDOMAIN='home', FRP_DOMAIN='relay.test', FRP_TOKEN=token, FRP_ORIGIN_TLS=mode,
                       GPTADMIN_ORIGIN_TLS_PORT=str(tls_port), FRP_SERVER_ENDPOINTS=f'primary=127.0.0.1:{bind}')
            cli.write_frpc_conf(env)
            tunnel = start('frpc' + mode, frpc, '-c', next(root.glob(f'frpc{mode}*.toml')))
            until(f'route {mode!r}', lambda: call(upstream, bool(mode)))
            recorder = Recorder(upstream)
            assert call(recorder.port, bool(mode)), 'the recorded call failed'
            time.sleep(.2)
            readable = [name for name, value in (('question and answer', secret), ('credential', token), ('tool names', 'inputSchema'))
                        if value.encode() in recorder.seen]
            print(f'relay with FRP_ORIGIN_TLS={mode or 0}: {len(recorder.seen)} bytes, readable: {readable or "nothing"}', flush=True)
            assert bool(readable) == (not mode), (mode, readable)
            if not mode:
                tunnel.terminate()  # one tunnel owns the name at a time
                tunnel.wait(15)
        # The passthrough address has no plain HTTP answer and no other names.
        with socket.create_connection(('127.0.0.1', web_tls), 3) as sock:
            sock.sendall(b'GET / HTTP/1.1\r\nHost: ' + HOST.encode() + b'\r\n\r\n')
            assert b' 200 ' not in sock.recv(1024)
        print('TLS ends on the Hub; the relay forwards ciphertext' + ('; certificate issued through the tunnel' if pebble else ''), flush=True)


if __name__ == '__main__':
    main(*(str(Path(arg).resolve(strict=True)) for arg in sys.argv[1:5]))
