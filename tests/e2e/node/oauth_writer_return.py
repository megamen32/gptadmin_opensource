"""Single browser consent through real ordered nginx; rotate on each writer."""
import argparse
from contextlib import ExitStack, contextmanager
import json
from pathlib import Path
import subprocess as sp
import socket
import socketserver
from threading import Event, Thread
from tempfile import TemporaryDirectory
from urllib.request import urlopen

from oauth_ordered import consent_gate
from ordered_ingress import start_ingress
from ordered_mesh import main, stop, wait


@contextmanager
def lose_witness_reply(directory):
    # Forward to the real witness, but drop its first durable acknowledgement.
    endpoint = directory / 'control.sock'
    upstream = directory / 'witness.sock'
    lost = Event()
    phases = []

    class Forward(socketserver.BaseRequestHandler):
        def handle(self):
            with socket.socket(socket.AF_UNIX) as peer:
                peer.connect(str(upstream))
                raw = self.request.makefile('rb').read()
                peer.sendall(raw)
                peer.shutdown(socket.SHUT_WR)
                reply = peer.makefile('rb').read()
                if b'"oauth-rotation-v1"' in raw:
                    phase = json.loads(raw)['body']['oauth-rotation-v1']['Phase']
                    phases.append((phase, reply.strip() not in (b'', b'false')))
                if b'"oauth-rotation-v1"' in raw and reply.strip() == b'true' and not lost.is_set():
                    lost.set()
                    return
                self.request.sendall(reply)

    endpoint.rename(upstream)
    try:
        with socketserver.ThreadingUnixStreamServer(str(endpoint), Forward) as proxy:
            Thread(target=proxy.serve_forever, daemon=True).start()
            try:
                yield
                assert lost.is_set(), 'no durable witness response intercepted'
            except Exception:
                print('OAuth witness phases and acknowledgements:', phases[-16:], 'dropped:', lost.is_set())
                for path in directory.parent.glob('*/dev.log'):
                    for line in path.read_text(errors='replace').splitlines():
                        if 'oauth rotation refused phase=' in line:
                            print(path.parent.name, line[line.index('oauth rotation refused phase='):])
                raise
            finally:
                proxy.shutdown()
    finally:
        upstream.replace(endpoint)


def exercise(root, stack, namespaces, nodes, processes, configs, token, in_node, owner, reader_ready):
    start_ingress(root, namespaces[1][0], nodes, stack, stop, fleet=True)

    def active(index):
        try:
            with urlopen('http://192.0.2.3:4447/healthz', timeout=4) as response:
                data = json.load(response)
            return data['role'] == 'writer' and data['ordered']['coordinator'] == nodes[index]['node_id']
        except OSError:
            return False

    def handoff(rotate):
        expected, digest = rotate('a')
        def synchronized():
            states = [json.loads((root / n['name'] / 'auth-continuity/state.json').read_text()) for n in nodes]
            for node, state in zip(nodes, states):
                if state['pending'] or state['generation'] != states[0]['generation']:
                    return False
                path = root / node['name'] / 'auth-continuity' / f"slot-{state['slot']}" / 'mcp_tokens_state.json'
                if not any(t.get('token_digest') == digest for t in json.loads(path.read_text())['tokens'].values()):
                    return False
            return True
        wait('initial consent on both readers', synchronized)
        stop(processes[0][1])
        stop(processes[0][0])
        wait('c promoted', lambda: active(2))
        with lose_witness_reply(root / 'b'):
            assert rotate('c')[0] == expected
        def launch(index, command):
            directory = root / nodes[index]['name']
            log = stack.enter_context((directory / 'restart.log').open('ab'))
            proc = sp.Popen(namespaces[index][0] + command, cwd=directory, env=configs[index], stdout=log, stderr=log)
            stack.callback(stop, proc)
            return proc

        def observer(index):
            directory = root / nodes[index]['name']
            proc = launch(index, [mesh / 'meshd', '--config', directory / 'meshd.toml'])
            wait('observer restarted', (directory / 'core.sock').exists)
            processes[index] = proc, processes[index][1]

        if args.third_writer:
            # Keep two witnesses: with a down, stopping c too must not promote b.
            # A signed priority change makes b lead while c still witnesses it.
            draft = json.loads((root / 'draft').read_text())
            draft['serial'] += 1
            for priority, member in enumerate(draft['nodes']):
                member['priority'] = priority
            (root / 'draft').write_text(json.dumps(draft))
            (root / 'signed').write_bytes(sp.check_output([mesh / 'mesh-roster', 'sign', root / 'draft', '--key', root / 'domain.key']))
            for index in (1, 2):
                stop(processes[index][0])
                observer(index)
            wait('b promoted with c witnessing', lambda: active(1))
            assert rotate('b')[0] == expected
        observer(0)
        launch(0, [binary])
        wait('a returned', lambda: active(0))
        assert rotate('a returned')[0] == expected

    wait('initial public writer', lambda: active(0))
    consent_gate(root, configs[0]['ADMIN_PASSWORD'], handoff)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('binary', type=Path)
    parser.add_argument('mesh', type=Path)
    parser.add_argument('--third-writer', action='store_true')
    args = parser.parse_args()
    binary, mesh = args.binary.resolve(strict=True), args.mesh.resolve(strict=True)
    with TemporaryDirectory() as tmp, ExitStack() as stack:
        main(Path(tmp), stack, binary, mesh, member_recovery=True, client_access=True,
             update=exercise, third_member=True, fleet=True)
