"""Ask through the public entry while one member's disk is slow.

Three members, the entry on the reader, and every fsync of one Hub delayed.
Rights keep changing; a routed request and the OAuth discovery document must
never be refused.
Needs strace. Run inside a fresh network namespace:
sudo unshare -n python3 ordered_slow_commit.py NODE MESH_BIN_DIR [--slow-member a]
"""
import argparse
from collections import Counter
from contextlib import ExitStack
import json
from pathlib import Path
import re
import subprocess as sp
from tempfile import TemporaryDirectory
import threading
import time
from urllib.error import HTTPError
from urllib.request import Request, urlopen

from ordered_ingress import start_ingress
from ordered_mesh import main, stop, wait

ENTRY = 'http://192.0.2.3:4447'
LIST = dict(target='hub', tool='expose_service', arguments=dict(action='list'))
CLIENT = dict(redirect_uris=['http://127.0.0.1:49173/callback'], client_name='slow-commit')


def status_of(url, body=None, token=''):
    request = Request(url, body and json.dumps(body).encode(),
                      {'Content-Type': 'application/json', 'Authorization': 'Bearer ' + token})
    try:
        with urlopen(request, timeout=60) as reply:
            return reply.status
    except HTTPError as error:
        return error.code


def exercise(root, stack, namespaces, nodes, processes, configs, token, in_node, owner, reader_ready):
    slowed = 'ab'.index(args.slow_member)
    directory = root / nodes[slowed]['name']
    stop(processes[slowed][1])
    log = stack.enter_context((directory / 'slow.log').open('ab'))
    slow = ['strace', '-f', '--seccomp-bpf', '-qq', '-o', '/dev/null', '-e', 'trace=' + args.calls,
            '-e', f'inject={args.calls}:delay_exit={args.delay_ms * 1000}', str(args.binary)]
    hub = sp.Popen(namespaces[slowed][0] + slow, cwd=directory, env=configs[slowed], stdout=log, stderr=log)
    stack.callback(stop, hub)
    processes[slowed] = (processes[slowed][0], hub)
    start_ingress(root, namespaces[1][0], nodes, stack, stop)

    def call():
        return status_of(ENTRY + '/mcp-relay/call', LIST, token)

    def commit():
        with in_node(0):
            return status_of('http://127.0.0.1:4300/register', CLIENT)

    def discovery():
        return status_of(ENTRY + '/.well-known/oauth-authorization-server')
    wait('entry opens', lambda: call() == 200)
    wait('members agree', lambda: all(owner(i) == nodes[0]['node_id'] for i in range(3)))
    done, answers = threading.Event(), {'commit': [], 'call': [], 'discovery': []}

    def ask(name, request, pause):
        while not done.is_set():
            started = time.monotonic()
            status = request()
            answers[name].append((status, time.monotonic() - started))
            time.sleep(pause)
    threads = [threading.Thread(target=ask, args=row) for row in (
        ('commit', commit, .3), ('call', call, .2), ('discovery', discovery, .2))]
    for thread in threads:
        thread.start()
    time.sleep(args.seconds)
    done.set()
    for thread in threads:
        thread.join()
    for name, rows in answers.items():
        print(f'{name}: {dict(Counter(status for status, _ in rows))}, slowest {max(took for _, took in rows):.1f} s', flush=True)
    reasons = re.findall(r'ordered ingress refused reason=(\S+)', (directory / 'slow.log').read_text())
    print(f'refusals by the slow member: {dict(Counter(reasons))}', flush=True)
    refused = {name: [status for status, _ in answers[name] if status != 200] for name in ('call', 'discovery')}
    assert not any(refused.values()), refused


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('binary', type=Path)
    parser.add_argument('mesh', type=Path)
    parser.add_argument('--slow-member', choices=['a', 'b'], default='b', help='a coordinates, b owns the entry')
    parser.add_argument('--delay-ms', type=int, default=1000)
    parser.add_argument('--calls', default='fsync', help='system calls to delay; fsync,renameat also slows files that are only replaced')
    parser.add_argument('--seconds', type=float, default=30)
    args = parser.parse_args()
    args.binary, args.mesh = args.binary.resolve(strict=True), args.mesh.resolve(strict=True)
    with TemporaryDirectory(prefix='gptadmin-slow-') as tmp, ExitStack() as resources:
        main(Path(tmp), resources, args.binary, args.mesh, member_recovery=True, update=exercise, third_member=True)
