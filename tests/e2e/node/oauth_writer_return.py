"""Single browser consent through real ordered nginx; refresh on each writer.

The access snapshot goes only from the enrolled writer to its readers. The last
refresh of a connection is a shared record as well, so it also comes back from a
temporary coordinator. The Hubs agree on nothing else about it.
"""
import argparse
from contextlib import ExitStack
import json
from pathlib import Path
import subprocess as sp
from tempfile import TemporaryDirectory
from urllib.request import urlopen

from oauth_ordered import consent_gate
from ordered_ingress import start_ingress
from ordered_mesh import main, stop, wait


def exercise(root, stack, namespaces, nodes, processes, configs, token, in_node, owner, reader_ready):
    start_ingress(root, namespaces[1][0], nodes, stack, stop, fleet=True)

    def active(index):
        try:
            with urlopen('http://192.0.2.3:4447/healthz', timeout=4) as response:
                data = json.load(response)
            return data['role'] == 'writer' and data['ordered']['coordinator'] == nodes[index]['node_id']
        except OSError:
            return False

    def shared(digest, *names):
        images = [json.loads((root / name / 'ordered-control.json').read_text()) for name in names]
        return all(any(r['namespace'] == 'oauth_refresh' and r['value']['Digest'] == digest
                       for r in image['records'].values()) for image in images)

    def synchronized():
        # The refresh changed the snapshot too. A reader left behind may not lead.
        states = [json.loads((root / n['name'] / 'auth-continuity/state.json').read_text()) for n in nodes]
        return all(not s['pending'] and s['generation'] == states[0]['generation'] for s in states)

    def handoff(rotate):
        def refresh(phase, *names):
            tools, digest = rotate(phase)
            wait(f'refresh on {phase} shared with {names}', lambda: shared(digest, *names))
            return tools

        expected = refresh('a', 'a', 'b', 'c')
        wait('refreshed access snapshot on both readers', synchronized)
        stop(processes[0][1])
        stop(processes[0][0])
        wait('c promoted', lambda: active(2))
        assert refresh('c', 'c', 'b') == expected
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
            assert refresh('b', 'b', 'c') == expected
        observer(0)
        launch(0, [binary])
        wait('a returned', lambda: active(0))
        assert refresh('a returned', 'a', 'b') == expected
        for node in nodes:
            assert not (root / node['name'] / 'oauth-rotation').exists(), 'a refresh was agreed separately'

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
