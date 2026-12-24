"""Measure what three idle ordered members tell each other, then time one change.

A socket proxy stands between every meshd and its Hub and counts requests by
kind. Records travel only after a change: an idle domain sends no record list,
and one change reaches both readers within the bound.
Run inside a fresh network namespace:
sudo unshare -n python3 ordered_sync_traffic.py NODE MESH_BIN_DIR [--old-node NODE --old-member c]
"""
import argparse
from collections import Counter
from contextlib import ExitStack
import json
from pathlib import Path
import shutil
import socket
import subprocess as sp
from tempfile import TemporaryDirectory
import threading
import time
from urllib.error import HTTPError
from urllib.request import Request, urlopen

from ordered_mesh import main, stop, wait

LIST = 'record list'


def kind(raw):
    """Name a control request by its body: the old record list is a JSON array."""
    body = json.loads(raw)['body']
    if isinstance(body, list):
        return LIST
    return body if isinstance(body, str) else next(iter(body), 'empty')


class Counted:
    """Forward one control socket and remember (time, kind, request + reply bytes)."""

    def __init__(self, front, back):
        self.back, self.seen = str(back), []
        self.listener = socket.socket(socket.AF_UNIX)
        self.listener.bind(str(front))
        self.listener.listen(64)
        threading.Thread(target=self.accept, daemon=True).start()

    def accept(self):
        while True:
            try:
                client, _ = self.listener.accept()
            except OSError:
                return
            threading.Thread(target=self.forward, args=(client,), daemon=True).start()

    def forward(self, client):
        def drain(source):
            chunks = []
            while chunk := source.recv(65536):
                chunks.append(chunk)
            return b''.join(chunks)
        try:
            with client, socket.socket(socket.AF_UNIX) as hub:
                request = drain(client)
                hub.connect(self.back)
                hub.sendall(request)
                hub.shutdown(socket.SHUT_WR)
                reply = drain(hub)
                self.seen.append((time.monotonic(), kind(request), len(request) + len(reply)))
                client.sendall(reply)
        except (OSError, ValueError):
            pass  # A restarting Hub or meshd is not traffic.

    def since(self, start):
        return [row for row in self.seen if row[0] >= start]


def totals(rows):
    count, size = Counter(), Counter()
    for _, name, length in rows:
        count[name] += 1
        size[name] += length
    return {name: (count[name], size[name]) for name in sorted(count)}


def exercise(root, stack, namespaces, nodes, processes, configs, token, in_node, owner, reader_ready):
    counters = []
    for i, node in enumerate(nodes):
        directory = root / node['name']
        stop(processes[i][0])
        toml = directory / 'meshd.toml'
        toml.write_text(toml.read_text().replace('control.sock', 'counted.sock'))
        counters.append(Counted(directory / 'counted.sock', directory / 'control.sock'))
        (directory / 'core.sock').unlink(missing_ok=True)
        log = stack.enter_context((directory / 'counted.log').open('ab'))
        meshd = sp.Popen(namespaces[i][0] + [str(args.mesh / 'meshd'), '--config', str(toml)], cwd=directory,
                         env=configs[i], stdout=log, stderr=log)
        stack.callback(stop, meshd)
        processes[i] = (meshd, processes[i][1])
    if args.old_node:
        i = [node['name'] for node in nodes].index(args.old_member)
        stop(processes[i][1])
        log = stack.enter_context((root / nodes[i]['name'] / 'old-node.log').open('ab'))
        old = sp.Popen(namespaces[i][0] + [str(args.old_node)], cwd=root / nodes[i]['name'], env=configs[i], stdout=log, stderr=log)
        stack.callback(stop, old)
        processes[i] = (processes[i][0], old)
    wait('counted observers agree', lambda: all(owner(i) == nodes[0]['node_id'] for i in range(3)))

    def call(arguments):
        body = json.dumps(dict(target='hub', tool='expose_service', arguments=arguments)).encode()
        request = Request('http://127.0.0.1:4300/mcp-relay/call', body,
                          {'Authorization': 'Bearer ' + token, 'Content-Type': 'application/json'})
        with in_node(0), urlopen(request, timeout=8) as response:
            reply = json.load(response)
        assert reply['status'] == 'completed', reply
        return reply['response']

    def routes(i):
        records = json.loads((root / nodes[i]['name'] / 'ordered-control.json').read_text())['records']
        return {row['key'] for row in records.values() if row['namespace'] == 'expose_route' and not row.get('deleted')}

    def create(port):
        return call(dict(action='create', target='a', port=port))

    def accepted():
        try:
            return create(9100) is not None
        except HTTPError as error:
            assert error.code == 503, error.code  # the restarted observers still confirm a majority
            return False
    wait('writer accepts a record', accepted)
    for port in range(9101, 9100 + args.records):
        create(port)
    wait('records replicated', lambda: len(routes(0)) >= args.records and routes(1) == routes(0) == routes(2))
    time.sleep(args.settle)
    start = time.monotonic()
    time.sleep(args.idle)
    lists = 0
    for i, counter in enumerate(counters):
        seen = totals(counter.since(start))
        lists += seen.get(LIST, (0, 0))[0]
        print(f"idle {args.idle:.0f}s into {nodes[i]['name']}: " +
              ', '.join(f'{name} {count}x {size} B' for name, (count, size) in seen.items()), flush=True)
    before = routes(0)
    started = time.monotonic()
    create(9100 + args.records)
    arrival = {}
    while len(arrival) < 2 and time.monotonic() - started < 15:
        for i in (1, 2):
            if i not in arrival and routes(i) - before:
                arrival[i] = round(time.monotonic() - started, 2)
        time.sleep(.02)
    print(f'idle record lists: {lists}; one change reached b and c in {sorted(arrival.values())} s', flush=True)
    assert len(arrival) == 2 and max(arrival.values()) <= args.bound, arrival
    if not args.old_node:
        assert lists == 0, f'an idle domain sent {lists} record lists'


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('binary', type=Path)
    parser.add_argument('mesh', type=Path)
    parser.add_argument('--old-node', type=Path, help='previous release for one member; only delivery is then required')
    parser.add_argument('--old-member', choices=['a', 'b', 'c'], default='c')
    parser.add_argument('--records', type=int, default=40)
    parser.add_argument('--settle', type=float, default=5)
    parser.add_argument('--idle', type=float, default=20)
    parser.add_argument('--bound', type=float, default=4)
    args = parser.parse_args()
    args.binary, args.mesh = args.binary.resolve(strict=True), args.mesh.resolve(strict=True)
    if args.old_node:
        args.old_node = args.old_node.resolve(strict=True)
    with TemporaryDirectory(prefix='gptadmin-sync-') as tmp, ExitStack() as resources:
        main(Path(tmp), resources, args.binary, args.mesh, member_recovery=True, update=exercise, third_member=True)
