"""Ask through the public entry while one member's disk is slow.

Three members, the entry on the reader, and every fsync of one Hub delayed.
Rights keep changing; a routed request and the OAuth discovery document must
never be refused.
With --freeze the coordinator's disk stops instead: its Hub still answers its
peers from memory. Nothing at the entry may hang, what any member can serve must
be served, and another member must take the role over before the disk returns.
With --pauses the disk stops several times for a few seconds: the role must stay.
With --busy the coordinator's machine is overloaded: its disk writes, but every
fsync takes --delay-ms, and its Hub and mesh daemon share one core with
--spinners other programs. Commands must work again long before the load ends.
Needs strace. Run inside a fresh network namespace:
sudo unshare -n python3 ordered_slow_commit.py NODE MESH_BIN_DIR [--slow-member a]
"""
import argparse
from collections import Counter
from contextlib import ExitStack
import json
import os
from pathlib import Path
import re
import socket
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
        with urlopen(request, timeout=150) as reply:
            return reply.status
    except HTTPError as error:
        return error.code


def daemon(directory, method, path, body=None):
    """One request to a member's mesh daemon."""
    data = b'' if body is None else json.dumps(body).encode()
    head = f'{method} {path} HTTP/1.1\r\nContent-Type: application/json\r\nContent-Length: {len(data)}\r\n\r\n'
    with socket.socket(socket.AF_UNIX) as peer:
        peer.settimeout(3)
        peer.connect(str(directory / 'core.sock'))
        peer.sendall(head.encode() + data)
        reply = b''.join(iter(lambda: peer.recv(65536), b''))
    assert b' 200 ' in reply.split(b'\r\n', 1)[0], reply[:200]
    return json.loads(reply.split(b'\r\n\r\n', 1)[1])


def follow_any_coordinator(root, stack, namespaces, nodes, processes, configs):
    """Enroll every member, the first coordinator too, behind an entry that follows the role.

    A former coordinator can only return after it caught up with its successor.
    """
    from gptadmin_node_manage import http_json, perform_join
    directories = [root / node['name'] for node in nodes]
    source = json.loads((directories[0] / 'shellmcp_identity.json').read_text())['server_id']

    def restart(member):
        stop(processes[member][1])
        log = stack.enter_context((directories[member] / 'dev.log').open('ab'))
        hub = sp.Popen(namespaces[member][0] + [str(args.binary)], cwd=directories[member],
                       env=configs[member], stdout=log, stderr=log)
        stack.callback(stop, hub)
        processes[member] = processes[member][0], hub

    def coordinates(member):
        wanted = nodes[member]['node_id']
        return lambda: all(daemon(directory, 'GET', '/v1/status')['owner_node_id'] == wanted for directory in directories)
    config = root / 'nginx.conf'
    fixed = 'location / { proxy_pass http://192.0.2.2:4300; }'
    text = config.read_text()
    assert text.count(fixed) == 1
    config.write_text(text.replace(fixed, 'location / { proxy_pass http://192.0.2.3:4447; }'))
    sp.run(['nginx', '-c', str(config), '-s', 'reload'], check=True)
    for env in configs:
        env.update(GPTADMIN_LEGACY_MEMBER_CONTROL_SOURCE_ID=source, GPTADMIN_NODE_PUBLIC_URL='https://localhost:4444')
    for member in range(3):
        restart(member)
    daemon(directories[0], 'POST', '/v1/withdraw', dict(for_ms=600000))
    wait('the successor coordinates', coordinates(2))
    granted = []

    def grant():
        status, answer = http_json('POST', 'https://localhost:4446/admin/api/nodes/grant',
                                   token=configs[0]['CTL_TOKEN'], body=dict(name='shell:first', ttl_minutes=5))
        granted.append(answer.get('grant') if status == 200 else None)
        return granted[-1]
    wait('the successor grants enrollment', grant)
    perform_join('https://localhost:4446', granted[-1], directories[0] / 'node-identity.json', 'first',
                 ['https://localhost:4444'], '192.0.2.1', None)
    # Its enrollment names its executor; the name it had before is already taken.
    executor = directories[0] / 'shellmcp_identity.json'
    executor.write_text(json.dumps(dict(json.loads(executor.read_text()), name='first')))
    for directory in directories:
        path = directory / 'node-identity.json'
        path.write_text(json.dumps(dict(json.loads(path.read_text()), writer_url='https://localhost:4444', writer_id=source)))
    for member in range(3):
        restart(member)
    daemon(directories[0], 'POST', '/v1/withdraw', dict(for_ms=0))
    wait('the first coordinator returns', coordinates(0))


def entry_requests(token):
    initialize = dict(jsonrpc='2.0', id=1, method='initialize', params=dict(
        protocolVersion='2025-03-26', capabilities={}, clientInfo=dict(name='slow-disk', version='1')))
    return {
        'discovery': lambda: status_of(ENTRY + '/.well-known/oauth-authorization-server'),
        'initialize': lambda: status_of(ENTRY + '/mcp', initialize, token),
        'authorize': lambda: status_of(ENTRY + '/oauth/authorize?client_id=none'),
        'call': lambda: status_of(ENTRY + '/mcp-relay/call', LIST, token)}


def ask_until(end, requests):
    """Repeat each request in its own thread; rows of (second, status, duration)."""
    answers = {name: [] for name in requests}
    begin = time.monotonic()

    def ask(name, request):
        while time.monotonic() < end:
            started = time.monotonic()
            status = request()
            answers[name].append((round(started - begin), status, round(time.monotonic() - started, 1)))
            time.sleep(1)
    threads = [threading.Thread(target=ask, args=pair) for pair in requests.items()]
    for thread in threads:
        thread.start()
    return answers, threads


def summary(answers):
    for name, rows in answers.items():
        print(f'{name}: {dict(Counter(status for _, status, _ in rows))}, slowest {max(took for _, _, took in rows)} s', flush=True)


def overload(stack, member):
    """Give the member's programs one core with many others and a disk that writes slowly."""
    core = {min(os.sched_getaffinity(0))}
    for process in member:
        for task in Path(f'/proc/{process.pid}/task').iterdir():
            os.sched_setaffinity(int(task.name), core)
    load = [sp.Popen(['sh', '-c', 'while :; do :; done'], preexec_fn=lambda: os.sched_setaffinity(0, core))
            for _ in range(args.spinners)]
    load.append(sp.Popen(['strace', '-f', '-qq', '-o', '/dev/null', '-e', 'trace=fsync,fdatasync', '-e',
                          f'inject=fsync,fdatasync:delay_enter={args.delay_ms * 1000}', '-p', str(member[1].pid)]))
    for process in load:
        stack.callback(stop, process)
    time.sleep(3)
    assert load[-1].poll() is None, f'strace did not attach: exit {load[-1].returncode}'
    return load


def stop_disk(stack, pid, seconds):
    disk = sp.Popen(['strace', '-f', '-qq', '-o', '/dev/null', '-e', 'trace=fsync', '-e',
                     f'inject=fsync:delay_enter={seconds * 1000000}', '-p', str(pid)])
    stack.callback(stop, disk)
    wait('the disk stops', lambda: all('TracerPid:\t0\n' not in (task / 'status').read_text()
                                       for task in Path(f'/proc/{pid}/task').iterdir()))
    return disk


def frozen(root, stack, nodes, processes, token, control, in_node):
    coordinator = processes[0][1].pid
    directories = [root / node['name'] for node in nodes]
    requests = entry_requests(token)
    grant = dict(client_id='frozen-disk', role='admin', ttl_days=1)

    def owners():
        return {daemon(directory, 'GET', '/v1/status')['owner_node_id'] for directory in directories}

    def grant_from(member):
        with in_node(member):
            return status_of(f'http://127.0.0.1:{4300 + member}/admin/api/mcp/issue-token', grant, control)

    def register_at_the_coordinator():
        with in_node(0):
            return status_of('http://127.0.0.1:4300/register', CLIENT)

    def authorities():
        states = [json.loads((directory / 'auth-continuity/state.json').read_text()) for directory in directories]
        return {(state['generation'], state['digest'], bool(state.get('pending'))) for state in states}
    first, second = nodes[0]['node_id'], nodes[2]['node_id']
    wait('entry opens', lambda: requests['call']() == 200)
    wait('members agree', lambda: owners() == {first})
    if args.busy:
        end = time.monotonic() + args.busy
        load = overload(stack, processes[0])

        def write():
            while time.monotonic() < end:
                register_at_the_coordinator()
        for _ in range(3):
            threading.Thread(target=write, daemon=True).start()
        begin, moved = time.monotonic(), None
        answers, threads = ask_until(end, requests)
        while time.monotonic() < end:
            if moved is None and owners() == {second}:
                moved = round(time.monotonic() - begin)
            time.sleep(1)
        for thread in threads:
            thread.join()
        summary(answers)
        served = [at for at, status, _ in answers['call'] if status == 200]
        print(f'role moved after {moved} s, first command served at {min(served, default=None)} s', flush=True)
        for process in load:
            stop(process)
        assert all(status == 200 for _, status, _ in answers['discovery']), answers
        assert moved is not None, 'the overloaded coordinator kept the role'
        assert answers['call'][-1][1] == 200, answers['call']
        wait('the former coordinator follows', lambda: len(authorities()) == 1)
        assert owners() == {second}, 'the role returned with the load gone'
        assert grant_from(2) == 200
        return
    for _ in range(args.pauses):
        disk = stop_disk(stack, coordinator, 60)
        held = threading.Thread(target=register_at_the_coordinator, daemon=True)
        held.start()
        time.sleep(args.pause_seconds)
        assert held.is_alive(), 'the disk did not stop'
        stop(disk)
        assert owners() == {first}, 'a short pause moved the role'
        time.sleep(3)
        assert owners() == {first}, 'a short pause moved the role'
        wait('entry stays open', lambda: requests['call']() == 200)
    if args.pauses:
        print(f'{args.pauses} pauses of {args.pause_seconds} s: the role stayed', flush=True)
        return
    disk = stop_disk(stack, coordinator, args.freeze)
    late = []
    threading.Thread(target=lambda: late.append(register_at_the_coordinator()), daemon=True).start()
    time.sleep(1)  # requests already inside the coordinator wait for its disk
    assert not late, f'the disk did not stop, the write returned: {late}'
    answers, threads = ask_until(time.monotonic() + args.freeze - 1, requests)
    time.sleep(args.freeze - 8)
    successor, issued = owners(), grant_from(2)
    for thread in threads:
        thread.join()
    summary(answers)
    # The coordinator notices its disk with the first write that does not return.
    refused = [at for at, status, _ in answers['call'] if status != 200]
    gap = max(refused) - min(refused) if refused else 0
    print(f'commands refused for {gap} s, rights issued by the successor: {issued}', flush=True)
    stop(disk)
    # One question of each kind may still wait: it was inside the coordinator when
    # the disk stopped, or the disk could still be merely slow.
    assert all(status == 200 for _, status, _ in answers['discovery']), answers
    assert sum(status != 200 for _, status, _ in answers['initialize']) <= 1, answers
    assert all(sum(took > 1 for _, _, took in rows) <= 1 for rows in answers.values()), answers
    assert successor == {second} and issued == 200, (successor, issued)
    assert gap < 20, answers['call']
    wait('late commit ends', lambda: late)
    print(f'the registration the former coordinator was writing: HTTP {late[0]}', flush=True)
    assert late[0] >= 400, 'the successor does not know this registration'
    wait('the former coordinator follows', lambda: len(authorities()) == 1)
    assert owners() == {second}, 'the role returned with the disk'
    assert requests['call']() == 200
    # Five minutes pass here: the disk stayed well, so the role may return.
    daemon(directories[0], 'POST', '/v1/withdraw', dict(for_ms=0))
    wait('the role returns', lambda: owners() == {first})
    wait('entry serves again', lambda: requests['call']() == 200)
    assert grant_from(0) == 200
    wait('members agree on rights', lambda: len(authorities()) == 1)
    print(f'after the return: {authorities()}', flush=True)


def exercise(root, stack, namespaces, nodes, processes, configs, token, in_node, owner, reader_ready):
    if args.freeze or args.pauses or args.busy:
        start_ingress(root, namespaces[1][0], nodes, stack, stop, fleet=True)
        follow_any_coordinator(root, stack, namespaces, nodes, processes, configs)
        return frozen(root, stack, nodes, processes, token, configs[0]['CTL_TOKEN'], in_node)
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
    parser.add_argument('--freeze', type=int, default=0, help='stop the disk of the coordinator for this many seconds')
    parser.add_argument('--pauses', type=int, default=0, help='stop the disk of the coordinator this many times for a moment')
    parser.add_argument('--busy', type=int, default=0, help='overload the machine of the coordinator for this many seconds')
    parser.add_argument('--spinners', type=int, default=16)
    parser.add_argument('--pause-seconds', type=int, default=7)
    parser.add_argument('--delay-ms', type=int, default=1000)
    parser.add_argument('--calls', default='fsync', help='system calls to delay; fsync,renameat also slows files that are only replaced')
    parser.add_argument('--seconds', type=float, default=30)
    args = parser.parse_args()
    args.binary, args.mesh = args.binary.resolve(strict=True), args.mesh.resolve(strict=True)
    with TemporaryDirectory(prefix='gptadmin-slow-') as tmp, ExitStack() as resources:
        main(Path(tmp), resources, args.binary, args.mesh, member_recovery=True, update=exercise, third_member=True,
             fleet=bool(args.freeze or args.pauses or args.busy))
