"""Full cooperative Node replacement in the disposable ordered-mesh fixture."""
import os
import json
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass
import fcntl
import hashlib
import json
from pathlib import Path
import secrets
import select
import shlex
import socket
import subprocess
import sys
from threading import Event
import time

from gptadmin_node_manage import HANDOFF_ENDPOINT, http_json, writer_handoff
from live_canary_native import CanaryFailure, exact_stdout, metadata, native_rpc
from ordered_ingress import start_ingress
from ordered_ws_recovery import wait_event


@dataclass(frozen=True)
class Settings:
    interval: float = 0.1
    deadline: float = 12
    stop_timeout: float = 15
    reconnect_timeout: float = 75
    gate_timeout: float = 8
    command_timeout: int = 8
    handoff_wait: int = 5
    origin: str = 'https://localhost:4444'


@dataclass(frozen=True)
class Sample:
    route: str
    kind: str
    nonce: str
    outcome: str
    start: float
    end: float


def streams(routes):
    return {(route, kind) for route in routes for kind in ('read', 'write')}


def overlaps(samples, start, end):
    return Counter((s.route, s.kind) for s in samples if s.start < end and s.end > start)


def covered(samples, routes, since):
    successful = {(s.route, s.kind) for s in samples if s.start >= since and s.outcome == 'ok'}
    return successful == streams(routes)


def evaluate(samples, ledgers, windows, deadline):
    """No transport errors, hidden effects, missing streams or latency exclusions."""
    errors = []
    if not samples or not ledgers or not windows:
        errors.append('missing observations')
    for label, start, end in windows:
        if start >= end or set(overlaps(samples, start, end)) != streams(ledgers):
            errors.append(label + ': incomplete traffic')
    for route, actual in ledgers.items():
        attempted = [s for s in samples if s.route == route and s.kind == 'write']
        expected = [s.nonce for s in attempted if s.outcome == 'ok']
        if Counter(actual) != Counter(expected) or len(set(actual)) != len(actual):
            errors.append(f'{route}: {len(actual)} effects for {len(expected)} acknowledgements')
    if any(s.outcome != 'ok' for s in samples):
        errors.append('interrupted requests')
    if any(not 0 <= s.end - s.start <= deadline for s in samples):
        errors.append('request outside deadline')
    return errors


def evaluate_replacement(samples, ledgers, transitions, deadline):
    windows = [(label, exited, launched) for label, _, exited, launched, _ in transitions]
    errors = evaluate(samples, ledgers, windows, deadline)
    if [row[0] for row in transitions] != ['upgrade', 'rollback']:
        errors.append('both directions required')
    for label, start, exited, launched, opened in transitions:
        if not start < exited < launched < opened:
            errors.append(label + ': invalid process timeline')
        pending = {(s.route, s.kind) for s in samples
                   if s.start < exited and s.end >= opened and s.outcome == 'ok'}
        if pending != streams(ledgers):
            errors.append(label + ': missing original response after reopening')
        arrivals = {(s.route, s.kind) for s in samples
                    if exited <= s.start < launched and s.end >= opened and s.outcome == 'ok'}
        if arrivals != streams(ledgers):
            errors.append(label + ': no fresh arrivals while Node absent')
    return errors


def request_body(kind, task_id, nonce, ledger, timeout):
    if kind == 'read':
        return 'tasks/get', {'taskId': task_id}
    cmd = f"printf '%s\\n' {nonce} >> {shlex.quote(str(ledger))} && printf %s {nonce}"
    args = json.dumps({'cmd': cmd, 'timeout': timeout})
    opts = json.dumps({'idempotency_key': nonce})
    code = f'return await mcp.call("shell:a", "shell_exec", {args}, {opts});'
    return 'tools/call', {'name': 'exec', 'arguments': {'code': code}}


def classify(result, kind, nonce, task_id, task_output):
    if result.get('isError') or (result.get('structuredContent') or {}).get('status') == 'failed':
        return 'denied'
    if kind == 'read':
        if result.get('taskId') != task_id or result.get('status') != 'completed':
            return 'wrong task'
        if exact_stdout(result) != task_output:
            return 'wrong receipt'
    elif exact_stdout(result) != nonce:
        return 'wrong output'
    return 'ok'


def reservation(image, task_id):
    rows = [r for r in image['records'].values() if r['namespace'] == 'idempotency'
            and r.get('value', {}).get('job_id') == task_id]
    assert len(rows) == 1, ('original reservation count', len(rows))
    row = rows[0]
    return row['key'], row['value']['witness'], row['value'].get('expires', 0)


def same_reservation(before, after):
    return before[:2] == after[:2] and after[2] > 0 and (not before[2] or before[2] == after[2])


def validate_authority(coordinator, owners, writer, reader, source):
    return (bool(source) and owners == (coordinator, coordinator)
            and writer['writer_id'] == reader['writer_id'] == source
            and writer['read_only'] is False and reader['read_only'] is True
            and not writer['pending'] and not reader['pending'])


def summary(samples, windows):
    lines = []
    for label, start, exited, launched, opened in windows:
        counts = overlaps(samples, exited, launched)
        elapsed = round((opened-start)*1000)
        gap = round((launched-exited)*1000)
        lines.append(f'{label}: {elapsed} ms, no process {gap} ms, overlapping {dict(counts)}')
        fresh = [s for s in samples if exited <= s.start < launched]
        if fresh:
            slowest = max(s.end - s.start for s in fresh)
            lines.append(f'{label}: {len(fresh)} arrivals without Node, max {round(slowest*1000)} ms')
    counts = Counter((s.route, s.kind, s.outcome) for s in samples)
    lines.append(f'OUTCOMES {dict(counts)}')
    if samples:
        maximum = max(s.end - s.start for s in samples)
        lines.append(f'MAX latency {round(maximum*1000)} ms')
    return lines


def activated_command(executable, fd):
    # exec preserves the PID advertised to the Node's systemd adapter.
    wrapper = '''import os,sys
fd = int(sys.argv[1])
if fd != 3:
    os.dup2(fd, 3)
    os.close(fd)
os.set_inheritable(3, True)
os.environ.update(LISTEN_PID=str(os.getpid()), LISTEN_FDS='1')
os.execv(sys.argv[2], [sys.argv[2]])'''
    return [sys.executable, '-IB', '-c', wrapper, str(fd), executable], (fd,)


def start_listeners(stack, in_node, binary, stop, settings):
    with in_node(0):
        listener = stack.enter_context(socket.socket())
        listener.bind(('0.0.0.0', 4300))
        listener.listen(128)
        gate_socket = stack.enter_context(socket.create_server(('192.0.2.2', 4302)))
    # Reader nginx needs a live peer for writer resolution. Hold arrivals
    # before its auth_request, never substitute a cached coordinator.
    staged_socket = stack.enter_context(socket.create_server(('127.0.0.1', 4449)))
    writer = start_gate(stack, gate_socket, binary, stop, settings.gate_timeout)
    staged = start_gate(stack, staged_socket, binary, stop, settings.gate_timeout, 'staged')

    def control(action):
        first = writer(action)
        second = staged(action)
        if action == 'pending':
            return first + second

    return listener, control


def start_gate(stack, listener, binary, stop, timeout, *args):
    """The existing QA proxy holds requests outside the retiring Node."""
    if os.environ.get('GPTADMIN_QA_REAL_BRIDGE'):
        return real_bridge(stack, listener, stop, timeout, bool(args))
    fd = listener.fileno()
    proc = subprocess.Popen([binary, str(fd), *args], pass_fds=(fd,), text=True,
                            stdin=subprocess.PIPE, stdout=subprocess.PIPE)
    stack.callback(stop, proc)

    def control(action):
        if action != 'closed':
            print(action, file=proc.stdin, flush=True)
        ready, _, _ = select.select([proc.stdout], [], [], timeout)
        assert ready, ('gate timeout', action)
        reply = proc.stdout.readline().strip()
        if action == 'pending':
            return int(reply)
        assert reply == action, ('gate failed', action)

    control('closed')
    control('open')
    return control


def traffic(route, url, kind, bearer, baseline, ledger, settings, stopped, observations,
            once=False):
    serial = 0
    while not stopped.is_set():
        serial += 1
        nonce = secrets.token_hex(12)
        method, params = request_body(kind, baseline[0], nonce, ledger, settings.command_timeout)
        started = time.monotonic()
        try:
            result = native_rpc(url, bearer, method, {**params, '_meta': metadata()}, serial)
            outcome = classify(result, kind, nonce, baseline[0], baseline[1] + ' a')
        except CanaryFailure as exc:
            outcome = str(exc)
        observations.append(Sample(route, kind, nonce, outcome, started, time.monotonic()))
        if once:
            return
        stopped.wait(settings.interval)


def verify_process(proc, binary, lock, directory, settings, token):
    status, info = http_json('GET', settings.origin + HANDOFF_ENDPOINT,
                             token=token, timeout=settings.deadline)
    assert proc.poll() is None and Path(f'/proc/{proc.pid}/exe').resolve() == binary
    assert status == 200 and info['socket_inherited'] and info['state'] == 'idle', status
    path = directory/'auth-continuity/runtime.lock'
    assert path.samefile(f'/proc/self/fd/{lock.fileno()}')
    try:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        return
    raise AssertionError('writer runtime lock unowned')


def advance(mesh, image, epoch, lock, timeout):
    # The outgoing process must be gone before the supervisor takes its lock.
    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    try:
        subprocess.run([mesh/'writer-controller', 'advance', image, str(epoch)],
                       check=True, timeout=timeout)
        assert Path(str(image)+'.epoch').read_text() == str(epoch+1)
        digest = hashlib.sha256(image.read_bytes()).hexdigest()
        stale = subprocess.run([mesh/f'writer-{epoch%2}', 'commit', image, str(epoch), digest],
                               input=b'{}', capture_output=True, timeout=timeout)
        assert stale.returncode != 0 and b'stale generation' in stale.stderr
        assert hashlib.sha256(image.read_bytes()).hexdigest() == digest
    finally:
        fcntl.flock(lock, fcntl.LOCK_UN)


def wait_for_executor(settings, token):
    def online():
        status, inventory = http_json('GET', settings.origin+'/servers', token=token,
                                      timeout=settings.gate_timeout)
        assert status == 200
        return any(row['server_id'] == 'shell:a' and row['status'] == 'online'
                   for row in inventory['servers'])
    wait_event('successor local executor', online, settings.gate_timeout)


def exercise(root, stack, recovery, processes, configs, nodes, candidate, previous,
             launch, stop, owner, auth_state, source, namespaces, retained, mesh, gate, settings):
    assert previous.read_bytes() != candidate.read_bytes()
    directory = root/'a'
    image = directory/'ordered-control.json'
    lock = stack.enter_context((directory/'auth-continuity/runtime.lock').open('rb'))
    start_ingress(root, namespaces[1][0], nodes, stack, stop)
    (directory/'executor-name').write_text('a')
    verify_process(processes[0][1], previous, lock, directory, settings, recovery.ctl)
    baseline = recovery.start('original', executor='a')
    recovery.receipt(baseline, 'original', 'a')
    routes = {'shared': recovery.shell_url, 'fixed': settings.origin+'/mcp',
              'staged': 'https://localhost:4448/mcp'}
    stopped = Event()
    samples = []
    windows = []

    def record(task):
        return reservation(json.loads(image.read_bytes()), task[0])

    def authority():
        assert validate_authority(nodes[0]['node_id'], (owner(0), owner(1)),
                                  auth_state(0), auth_state(1), source)

    authority()
    tasks = [(baseline, record(baseline))]
    since = time.monotonic()
    with ThreadPoolExecutor(max_workers=4*len(routes)) as pool:
        clients = [pool.submit(traffic, route, routes[route], kind, recovery.bearer, baseline,
                               root/(route+'.ledger'), settings, stopped, samples)
                   for route, kind in streams(routes)]
        try:
            wait_event('authenticated baseline', lambda: covered(tuple(samples), routes, since), settings.deadline)
            for epoch, binary in enumerate((candidate, previous), 1):
                label = 'upgrade' if epoch == 1 else 'rollback'
                old = processes[0][1]
                task = recovery.start(label, gated=True, executor='a')
                wait_event('writer task running', task[2].exists, settings.deadline)
                assert not task[4].exists()
                initial = record(task)
                start = time.monotonic()
                gate('close')
                writer_handoff(settings.origin, recovery.ctl, secrets.token_hex(16), wait_seconds=settings.handoff_wait)
                task[3].touch()
                wait_event('terminal reservation before stop',
                           lambda: task[4].exists() and same_reservation(initial, record(task)),
                           settings.gate_timeout)
                tasks.append((task, record(task)))
                wait_event('all original streams at proxy', lambda: gate('pending') == len(streams(routes)),
                           settings.gate_timeout)
                old.terminate()
                exit_code = old.wait(timeout=settings.stop_timeout)
                exited = time.monotonic()
                assert exit_code == 0, ('Node stop', exit_code)
                authority()
                for route, kind in streams(routes):
                    clients.append(pool.submit(traffic, route, routes[route], kind, recovery.bearer,
                                               baseline, root/(route+'.ledger'), settings, stopped,
                                               samples, once=True))
                wait_event('new requests at proxy with Node stopped',
                           lambda: gate('pending') == 2*len(streams(routes)), settings.gate_timeout)
                advance(mesh, image, epoch, lock, settings.gate_timeout)
                launched = time.monotonic()
                new = launch([binary], directory, configs[0], index=0)
                processes[0] = (processes[0][0], new)
                assert new.pid != old.pid
                verify_process(new, binary, lock, directory, settings, recovery.ctl)
                wait_for_executor(settings, recovery.ctl)
                authority()
                since = time.monotonic()
                gate('open')
                windows.append((label, start, exited, launched, since))
                wait_event('member reattached', recovery.connected, settings.reconnect_timeout)
                for accepted, original in tasks:
                    recovery.receipt(accepted, label, 'a')
                    assert same_reservation(original, record(accepted))
                recovery.receipt(retained, label)
                wait_event('authenticated '+label, lambda: covered(tuple(samples), routes, since), settings.deadline)
                print('PASS', label, 'exclusive lock, stale refusal, original receipts', flush=True)
        finally:
            stopped.set()
            for client in clients:
                client.result()
            for line in summary(samples, windows):
                print(line, flush=True)
    ledgers = {route: (root/(route+'.ledger')).read_text().splitlines() for route in routes}
    errors = evaluate_replacement(samples, ledgers, windows, settings.deadline)
    print('LEDGERS', {route: len(rows) for route, rows in ledgers.items()}, flush=True)
    assert not errors, errors


if __name__ == '__main__':
    import unittest

    class ReplacementContract(unittest.TestCase):
        windows = [('upgrade', 1, 2, 4, 5), ('rollback', 6, 7, 9, 10)]
        samples = tuple(Sample('shared', kind, f'{kind}-{start}', 'ok', start, end)
                        for start, end in [(1, 5), (3, 5), (6, 10), (8, 10)]
                        for kind in ('read', 'write'))
        effects = ['write-1', 'write-3', 'write-6', 'write-8']

        def check(self, samples, effects, deadline=12):
            return evaluate_replacement(samples, {'shared': effects}, self.windows, deadline)

        def test_both_existing_and_new_clients_required_in_both_directions(self):
            self.assertFalse(self.check(self.samples, self.effects))
            for missing in self.samples:
                remaining = [s for s in self.samples if s != missing]
                effects = [item for item in self.effects if item != missing.nonce]
                self.assertTrue(self.check(remaining, effects), missing)

        def test_concurrent_effects_can_reorder_but_never_repeat_or_disappear(self):
            self.assertFalse(self.check(self.samples, self.effects[::-1]))
            for effects in (self.effects[:-1], self.effects * 2, self.effects + ['unknown']):
                self.assertTrue(self.check(self.samples, effects))

        def test_denial_and_missed_deadline_still_fail_with_exact_ledger(self):
            denied = Sample('shared', 'write', 'extra', 'denied', 1, 2)
            self.assertTrue(self.check((*self.samples, denied), self.effects))
            self.assertTrue(self.check(self.samples, self.effects, deadline=1))

        def test_reader_cannot_change_source_or_become_writer(self):
            writer = dict(writer_id='origin', read_only=False, pending=False)
            reader = dict(writer, read_only=True)
            self.assertTrue(validate_authority('a', ('a', 'a'), writer, reader, 'origin'))
            for state in (writer, dict(reader, pending=True), dict(reader, writer_id='other')):
                self.assertFalse(validate_authority('a', ('a', 'a'), writer, state, 'origin'))

        def test_terminal_receipt_cannot_be_substituted(self):
            original = ('key', 'witness', 0)
            self.assertTrue(same_reservation(original, ('key', 'witness', 1)))
            for after in (original, ('key', 'new', 1), ('other', 'witness', 1)):
                self.assertFalse(same_reservation(original, after))

    unittest.main()

def real_bridge(stack, listener, stop, timeout, staged):
    # This fixture supplies the already bound socket in the disposable netns.
    # After bind, the deployed Bridge owns accept, control, limits and forwarding.
    from tempfile import TemporaryDirectory
    d = stack.enter_context(TemporaryDirectory(prefix="qa-real-bridge-"))
    control_path = Path(d) / "control.sock"
    fd = listener.fileno()
    upstream = "192.0.2.3:4447" if staged else "192.0.2.2:4300"
    code = """
import os, signal, socket, sys
sys.path.insert(0, sys.argv[1])
from gptadmin_socket_bootstrap import Bridge
fd = int(sys.argv[2])
listener = socket.socket(fileno=fd)
socket.create_server = lambda *a, **k: listener
bridge = Bridge("127.0.0.1:1", sys.argv[3], sys.argv[4], 32768, 3, 32, 4096)
signal.signal(signal.SIGTERM, bridge.close)
bridge.run()
"""
    scripts = Path(__file__).resolve().parents[3] / "scripts"
    proc = subprocess.Popen([sys.executable, "-B", "-c", code, str(scripts),
                             str(fd), upstream, str(control_path)], pass_fds=(fd,))
    stack.callback(stop, proc)

    def call(command):
        with socket.socket(socket.AF_UNIX) as client:
            client.settimeout(1)
            client.connect(str(control_path))
            client.sendall(command.encode() + b"\n")
            with client.makefile("rb") as stream:
                return json.loads(stream.readline())

    stop_at = time.monotonic() + min(timeout, 4)
    while True:
        try:
            assert call("status")["mode"] == "forward"
            break
        except (OSError, ValueError):
            if time.monotonic() >= stop_at or proc.poll() is not None:
                raise
            time.sleep(0.01)

    last = None
    def control(action):
        nonlocal last
        if action == "pending":
            state = call("status")
            observed = tuple(state[k] for k in ("held", "active", "forwarding", "dialing"))
            if observed != last:
                print("BRIDGE COUNTS", "staged" if staged else "writer", observed, flush=True)
                last = observed
            return state["held"]
        want, request = ("hold", "hold") if action == "close" else ("forward", "release")
        assert call(request)["mode"] == want

    return control
