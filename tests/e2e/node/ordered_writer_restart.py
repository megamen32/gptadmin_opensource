"""Exercise public ordered ingress during a controlled writer process restart.

The fleet scenario requires a fully enrolled successor to serve a real read
while the original writer and its observer are both stopped.
Run inside a fresh network namespace: sudo unshare -n python3 ordered_writer_restart.py NODE MESH_BIN_DIR
"""
import argparse
from contextlib import ExitStack
import json
import os
from pathlib import Path
import subprocess as sp
from tempfile import TemporaryDirectory
import threading
import time
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen

from ordered_ingress import start_ingress
from ordered_mesh import main, run, stop, wait

INGRESS = 'http://192.0.2.3:4447'
PROBES = ('resolver', 'healthz', 'call', 'state')
STEP = .25


def request(url, timeout, headers=None, body=None):
    try:
        with urlopen(Request(url, body, headers or {}), timeout=timeout) as response:
            return response.status, response.read(), response.headers
    except HTTPError as error:
        return error.code, error.read(), error.headers
    except (URLError, TimeoutError, OSError) as error:
        return 0, str(error).encode(), {}


def answered(url, timeout, headers=None, body=None):
    """(status, body bytes or the Hub's refusal reason); status 0 when no HTTP answer arrived."""
    status, payload, _ = request(url, timeout, headers, body)
    try:
        return status, json.loads(payload).get('reason') or len(payload)
    except (ValueError, AttributeError):
        return status, len(payload)


class Timeline:
    """Each probe keeps its own 250 ms cadence; a slow probe delays no other."""

    def __init__(self):
        self.done = threading.Event()
        self.started = time.monotonic()
        self.samples = []
        self.threads = []

    def at(self):
        return time.monotonic() - self.started

    def start(self, probes):
        for name, probe in probes.items():
            def poll(name=name, probe=probe):
                while not self.done.is_set():
                    at = self.at()
                    try:
                        value = probe()
                    except Exception as error:  # A refused Hub is an observation.
                        value = 'error ' + type(error).__name__
                    self.samples.append((at, name, value))
                    self.done.wait(STEP)
            thread = threading.Thread(target=poll, daemon=True)
            thread.start()
            self.threads.append(thread)

    def finish(self):
        self.done.set()
        for thread in self.threads:
            thread.join(timeout=9)
        return self.samples


def transitions(samples):
    """Latest value of every probe per tick, run-length encoded."""
    grid = {}
    for at, name, value in samples:
        grid.setdefault(round(at / STEP), {})[name] = value
    lines, latest, state, first = [], {}, None, None
    for tick in range(min(grid), max(grid) + 1):
        latest.update(grid.get(tick, {}))
        current = tuple(latest.get(name) for name in PROBES)
        if current == state:
            continue
        if state is not None:
            lines.append(f'{first * STEP:7.2f}..{(tick - 1) * STEP:7.2f}  ' + '  '.join(
                f'{name}={value}' for name, value in zip(PROBES, state)))
        state, first = current, tick
    lines.append(f'{first * STEP:7.2f}..{max(grid) * STEP:7.2f}  ' + '  '.join(
        f'{name}={value}' for name, value in zip(PROBES, state)))
    return lines


def outcome(samples, stopped, changed, bound):
    """Outage length, sustained client success after `changed`, and failures at or after the bound."""
    rows = {name: [(round(at / STEP), value[0] == 200) for at, probe, value in samples if probe == name]
            for name in ('healthz', 'call')}

    def healthy(tick):
        # Samples arrive in order: the last one at or before the tick is current.
        return all([ok for at, ok in history if at <= tick][-1] for history in rows.values())

    end = max(at for history in rows.values() for at, _ in history)
    down = [tick for tick in range(int(stopped / STEP), end + 1) if not healthy(tick)]
    ticks = list(range(int(changed / STEP), end + 1))
    sustained = [i for i in range(len(ticks)) if all(healthy(tick) for tick in ticks[i:])]
    recovery = max(0, ticks[sustained[0]] * STEP - changed) if sustained else None
    late = [round(tick * STEP - changed, 2) for tick in ticks if tick * STEP - changed >= bound and not healthy(tick)]
    outage = None if not down or recovery is None else round(changed + recovery - down[0] * STEP, 2)
    return outage, recovery, late, end * STEP - changed


def exercise(root, stack, namespaces, nodes, processes, configs, token, in_node, owner, reader_ready):
    start_ingress(root, namespaces[1][0], nodes, stack, stop, fleet=args.scenario == 'fleet')
    letter = {node['node_id']: node['name'] for node in nodes}
    admin = {'Authorization': 'Bearer ' + token, 'Content-Type': 'application/json'}
    call = lambda: answered(INGRESS + '/mcp-relay/call', 6, admin, json.dumps(dict(
        target='hub', tool='expose_service', arguments=dict(action='list'))).encode())

    def resolver():
        with in_node(1):
            status, _, headers = request(f'http://127.0.0.1:4301/_gptadmin/ingress-readyz?role=coordinator&peer={nodes[0]["node_id"]}', 3)
        return status, letter.get(headers.get('X-GPTAdmin-Writer'), headers.get('X-GPTAdmin-Writer-Reason', '-'))

    def authority(name):
        try:
            auth = json.loads((root / name / 'auth-continuity' / 'state.json').read_text())
            return f"g{auth['generation']}{'ro' if auth['read_only'] else 'w'}"
        except (OSError, ValueError, KeyError):
            return 'g-'

    def state():
        row = [f'{node["name"]}:{authority(node["name"])} {view(node["name"], root, letter)}' for node in nodes]
        with in_node(0):
            status, body, _ = request('http://127.0.0.1:4300/healthz', 2)
        if status != 200:
            row.append(f'a-hub:{status}')
        else:
            detail = json.loads(body)
            ordered = detail.get('ordered', {})
            row.append(f"a-hub:{detail.get('role')} >{letter.get(ordered.get('coordinator'), '-')} "
                       f"wr={int(bool(ordered.get('writable')))} fresh={int(bool(ordered.get('status_fresh')))} age={ordered.get('status_age_seconds')}")
        return ' | '.join(row)

    wait('production ordered ingress healthy', lambda: answered(INGRESS + '/healthz', 4)[0] == 200)
    timeline = Timeline()
    stack.callback(timeline.done.set)
    timeline.start(dict(resolver=resolver, healthz=lambda: answered(INGRESS + '/healthz', 4),
                        call=call, state=state))
    timeline.done.wait(5)

    def relaunch(*command):
        d = root / 'a'
        log = stack.enter_context((d / 'restart.log').open('ab'))
        process = sp.Popen(namespaces[0][0] + [str(part) for part in command], cwd=d, env=configs[0], stdout=log, stderr=log)
        stack.callback(stop, process)
        return process

    stopped = timeline.at()
    if args.scenario in ('autoheal', 'held', 'fleet'):
        stop(processes[0][1])
        if args.scenario in ('held', 'fleet'):
            stop(processes[0][0])
            if args.scenario == 'fleet':
                def successor():
                    if resolver() != (204, 'c'):
                        return False
                    status, raw, _ = request(INGRESS + '/healthz', 4)
                    if status != 200 or json.loads(raw).get('role') != 'writer':
                        return False
                    status, raw, _ = request(INGRESS + '/mcp-relay/call', 6, admin, json.dumps(dict(
                        target='hub', tool='expose_service', arguments=dict(action='list'))).encode())
                    if status != 200:
                        return False
                    reply = json.loads(raw)
                    return reply.get('status') == 'completed' and reply.get('response', {}).get('exposures') == []
                wait('third member did not serve the public read with the original writer down', successor)
                print(f'confirmed public read on c after {timeline.at() - stopped:.2f}s', flush=True)
            else:
                timeline.done.wait(args.outage_seconds)
            processes[0] = (relaunch(args.mesh / 'meshd', '--config', root / 'a' / 'meshd.toml'), processes[0][1])
            wait('restarted observer', (root / 'a' / 'core.sock').exists)
        else:
            timeline.done.wait(1)  # admission-autoheal restarts a stopped writer within about a second
        processes[0] = (processes[0][0], relaunch(args.binary))
    else:
        def partition(action):
            # A veth also owns a link-local IPv6 address meshd can fall back to.
            for i in range(3):
                for tool in ('iptables', 'ip6tables'):
                    for direction in ('INPUT', 'OUTPUT'):
                        run(*namespaces[i][0], tool, action, direction, '-p', 'udp', '-j', 'DROP')

        # Keep every Hub reachable while the mesh probes die, as after a meshd restart.
        partition('-I')
        wait('isolated members each keep their own coordinator', lambda: all(owner(i) == nodes[i]['node_id'] for i in range(3)))
        if args.scenario == 'partition-write':
            # A direct caller of the isolated member, as the legacy hostnames allow.
            wait('isolated member writable', lambda: authority('b').endswith('w'))
            with in_node(1):
                status, _, _ = request('http://127.0.0.1:4301/admin/api/mcp/issue-token', 5,
                                       dict(admin, Authorization='Bearer ' + configs[1]['CTL_TOKEN']),
                                       json.dumps(dict(client_id='isolated-fixture', role='admin', ttl_days=1)).encode())
            assert status == 200, ('isolated member refused a write', status)
        partition('-D')
    changed = timeline.at()
    timeline.done.wait(args.observe)
    samples = timeline.finish()
    for line in transitions(samples):
        print(line, flush=True)
    outage, recovery, late, observed = outcome(samples, stopped, changed, args.bound)
    event = 'heal' if args.scenario.startswith('partition') else 'restart'
    print(f'{args.scenario}: first failure to sustained recovery {outage} s; sustained ingress success {None if recovery is None else round(recovery, 2)} s after the {event};'
          f' observed {observed:.2f} s; failures at or after {args.bound} s: {late}', flush=True)
    assert observed >= args.observe - 3, 'probes stopped before the observation ended'
    assert recovery is not None and recovery <= args.bound and not late, (recovery, late)
    if args.scenario == 'fleet':
        assert resolver() == (204, 'a') and reader_ready() and authority('c').endswith('ro'), 'priority writer did not return'
    unfresh = [round(at - changed, 2) for at, probe, value in samples
               if event == 'restart' and probe == 'state' and at > stopped and 'fresh=0' in str(value)]
    assert not unfresh, ('restarted Hub answered before republishing its view', unfresh[:4])


def view(name, root, letter):
    """Mirror of the mesh view: coordinator, each member's liveness, mirror age."""
    path = root / name / 'status'
    mirror = json.loads(path.read_text())
    alive = ','.join(key[0] + ('+' if row['status'] == 'alive' else '-') for key, row in sorted(mirror['alive_table'].items()))
    return f">{letter.get(mirror['roles']['coordinator']['owner_node_id'], '-')}[{alive}]{time.time() - os.stat(path).st_mtime:.0f}s"


def checked_outcome():
    """The gate reads these numbers; prove them on a known timeline first."""

    def sample(healthy, ticks=range(240)):
        return [(tick * STEP + .05, name, (200 if tick in healthy else 503, size))
                for tick in ticks for name, size in (('healthz', 206), ('call', 53))]

    recovered = sample(set(range(20)) | set(range(25, 40)), range(40))
    assert outcome(sample(range(40), range(40)), 2, 5.06, 30)[:2] == (None, 0)
    assert outcome(recovered, 19 * STEP, 20 * STEP, 30) == (1.25, 1.25, [], 4.75)
    relapse = outcome(sample(set(range(20)) | set(range(25, 30)) | set(range(200, 240))), 19 * STEP, 20 * STEP, 30)
    assert relapse[:2] == (45.0, 45.0) and relapse[2][:1] == [30.0] and relapse[2][-1:] == [44.75], relapse
    unfinished = sample(set(range(20)) | set(range(25, 30)), range(40))
    assert outcome(unfinished, 19 * STEP, 20 * STEP, 30) == (None, None, [], 4.75)
    lines = transitions(recovered + [(tick * STEP, 'resolver', (204, 'a')) for tick in range(160)])
    assert [line[:16] for line in lines] == ['   0.00..   4.75', '   5.00..   6.00', '   6.25..  39.75'], lines


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('binary', type=Path)
    parser.add_argument('mesh', type=Path)
    parser.add_argument('--scenario', choices=['autoheal', 'held', 'fleet', 'partition', 'partition-write'], default='held')
    parser.add_argument('--outage-seconds', type=float, default=12)
    parser.add_argument('--observe', type=float, default=45)
    parser.add_argument('--bound', type=float, default=30)
    args = parser.parse_args()
    checked_outcome()
    args.binary, args.mesh = args.binary.resolve(strict=True), args.mesh.resolve(strict=True)
    with TemporaryDirectory(prefix='gptadmin-writer-restart-') as tmp, ExitStack() as resources:
        main(Path(tmp), resources, args.binary, args.mesh, member_recovery=True, update=exercise,
             third_member=True, fleet=args.scenario == 'fleet')
