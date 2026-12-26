"""Exercise the installed Linux socket handoff with real clients and kernel budgets."""
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, contextmanager, suppress
from http.client import HTTPConnection
from unittest.mock import patch
from urllib.parse import urlsplit
import json
import os
from pathlib import Path
import secrets
import shlex
import subprocess
import sys
import tempfile
from threading import Event, Lock
import time
from types import SimpleNamespace
from urllib.request import Request, urlopen

from topology_fixture import Hub

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / 'scripts'))
import gptadmin_node_manage as node
from live_canary_native import exact_stdout


def rpc(hub, seq, tool, code):
    args = {'code': code}
    request = {'jsonrpc': '2.0', 'id': seq, 'method': 'tools/call', 'params': {'name': tool, 'arguments': args}}
    payload = hub.api('/mcp', request)
    detail = payload.get('result', {}).get('structuredContent') or {}
    if detail.get('executed') is False and (detail.get('error') or {}).get('code') == 'instructions_required':
        args['context'] = detail['context']
        payload = hub.api('/mcp', request)
    assert payload['id'] == seq and not payload['result'].get('isError'), str(payload)[:300]
    answer = payload['result']['structuredContent']
    assert 'result' in answer, str(answer)[:550]
    return answer['result']


class InstructionChanged(AssertionError):
    """An explicit pre-execution refusal, not a successful MCP operation."""


def replacement_context(result):
    detail = result.get('structuredContent')
    if not isinstance(detail, dict) or result.get('isError') is not True:
        return None
    error = detail.get('error')
    if (not isinstance(error, dict) or error.get('code') != 'instructions_required'
            or detail.get('status') != 'failed' or detail.get('executed') is not False
            or detail.get('calls') != 0 or error.get('calls_completed') != 0
            or detail.get('instructions_status') != 'delivered'):
        return None
    fields = [detail.get(key) for key in ('context', 'instructions', 'instruction_version')]
    if not all(isinstance(value, str) and value.strip() for value in fields):
        return None
    return fields[0]


def strict_rpc(hub, context, timeout=15):
    current = [context]
    lock = Lock()
    def call(seq, tool, code):
        with lock:
            sent = current[0]
        request = {'jsonrpc': '2.0', 'id': seq, 'method': 'tools/call',
                   'params': {'name': tool, 'arguments': {'code': code, 'context': sent}}}
        req = Request(hub.origin + '/mcp', data=json.dumps(request).encode(),
                      headers={'Authorization': 'Bearer ' + hub.owner, 'Content-Type': 'application/json'},
                      method='POST')
        with urlopen(req, timeout=timeout) as response:
            payload = json.load(response)
            assert response.status == 200
        assert payload.get('id') == seq and not payload.get('error'), payload
        result = payload['result']
        replacement = replacement_context(result)
        if replacement is not None:
            with lock:
                # A concurrent request may already have replaced this token.
                # A delayed refusal must not undo the newer caller context.
                if current[0] == sent:
                    current[0] = replacement
            raise InstructionChanged('explicit instruction-context refusal')
        assert not result.get('isError'), 'strict MCP operation refused'
        detail = result['structuredContent']
        assert 'result' in detail, detail
        return detail['result']
    return call


@contextmanager
def idle_polls(hub, pool):
    # Send both GETs synchronously after the canary, before fencing the listener.
    begin = node.writer_handoff
    polls = []

    def receive(conn):
        try:
            response = conn.getresponse()
            assert response.status == 200, response.status
            return json.loads(response.read())
        finally:
            conn.close()

    def handoff(*args, **kwargs):
        assert not polls, 'unexpected second handoff'
        for path, key in [('/queue/idle', 'SHELL_TOKEN'), ('/mcp-relay/poll/idle', 'MCP_RELAY_AGENT_TOKEN')]:
            conn = HTTPConnection(urlsplit(hub.origin).netloc, timeout=15)
            conn.request('GET', path + '?timeout=45', headers={'Authorization': 'Bearer ' + hub.env[key]})
            polls.append(pool.submit(receive, conn))
        for poll in polls:
            if poll.done():
                raise AssertionError(('expected an outstanding poll', poll.result()))
        print('writer handoff', time.monotonic(), flush=True)
        return begin(*args, **kwargs)

    with patch.object(node, 'writer_handoff', handoff):
        yield polls
        assert len(polls) == 2, 'writer handoff was skipped'


def completion_read_code(value):
    if not isinstance(value, dict) or value.get('status') != 'running':
        return None
    args = {**value['wait']['args'], 'timeout_ms': 8000}
    return f'return await mcp.tasks.wait({json.dumps(args)});'


def completed_receipt_result(receipt):
    assert isinstance(receipt, dict) and receipt.get('status') == 'completed', 'receipt not completed'
    return receipt['result']


def require_receipt_identity(receipt, handle):
    if isinstance(receipt, dict) and 'taskId' in receipt:
        assert receipt['taskId'] == handle['taskId'], 'receipt identity changed'
    return receipt


def read_write_receipt(call, seq, accepted):
    """Read the exact accepted handle only, retaining any refusal as evidence."""
    code = completion_read_code(accepted)
    if code is None:
        return accepted, False
    handle = accepted['wait']['args']
    try:
        receipt = require_receipt_identity(call(seq, 'exec', code), handle)
        return completed_receipt_result(receipt), False
    except InstructionChanged:
        # Only the read was unexecuted. Never replay the original shell call.
        # The refreshed context can recover proof of its accepted effect, but
        # any refusal still makes an uninterrupted-continuity gate fail.
        read_handle = {key: value for key, value in handle.items() if key != 'timeout_ms'}
        get_code = f'return await mcp.tasks.get({json.dumps(read_handle)});'
        try:
            receipt = require_receipt_identity(call(seq, 'exec', get_code), handle)
            if isinstance(receipt, dict) and receipt.get('status') == 'working':
                receipt = require_receipt_identity(call(seq, 'exec', code), handle)
            return completed_receipt_result(receipt), True
        except (AssertionError, OSError, ValueError, KeyError, TypeError) as error:
            raise AssertionError(f'receipt context refusal; exact receipt recovery failed ({type(error).__name__})') from None


def traffic(call, kind, root, started, done, target='shell:fixture', after_switch=None, after_complete=None):
    records = []
    while not done.is_set():
        marker = secrets.token_hex(12)
        record = {'start': time.monotonic()}
        if kind == 'write':
            path = root / marker
            # Append so a replay cannot hide the first write by overwriting it.
            command = {'cmd': f'content={marker}; printf %s "$content" >> {shlex.quote(str(path))}; cat {shlex.quote(str(path))}', 'timeout': 10, 'run_as_user': 'root'}
            code = f'return await mcp.call({json.dumps(target)},"shell_exec",{json.dumps(command)},{{idempotency_key:{json.dumps(marker)}}});'
            value = call(len(records), 'exec', code)
            value, receipt_refused = read_write_receipt(call, len(records), value)
            assert exact_stdout(value) == marker, value
            if receipt_refused:
                assert path.is_file() and path.read_text() == marker, 'receipt context refusal; recovered receipt does not prove one effect'
                raise AssertionError('receipt context refusal; exact accepted receipt recovered without replay, continuity failed')
            record.update(path=path, content=marker)
        else:
            try:
                assert call(len(records), 'ro', 'return ' + json.dumps(marker)) == marker
            except TimeoutError:
                print('ro timeout', record['start'], time.monotonic(), 'switch end', after_switch, flush=True)
                raise
        record['end'] = time.monotonic()
        records.append(record)
        started.set()
        if after_switch is not None and after_switch[0] is not None and record['start'] >= after_switch[0]:
            after_complete.set()
        done.wait(.025)
    return records


def check_traffic(records, switch_start, switch_end, latency):
    assert any(r['end'] <= switch_start for r in records), 'no completed request before switch'
    assert any(r['start'] < switch_end and r['end'] > switch_start for r in records), 'no request overlapped switch'
    assert any(r['start'] >= switch_end for r in records), 'no request after switch'
    assert max(r['end'] - r['start'] for r in records) < latency, 'request latency exceeded bound'


def instruction_context(hub):
    request = {'jsonrpc': '2.0', 'id': 1, 'method': 'tools/call',
               'params': {'name': 'search', 'arguments': {'query': 'status'}}}
    payload = hub.api('/mcp', request)
    result = payload['result']
    assert not result.get('isError'), result
    context = result['structuredContent'].get('context')
    assert context, result
    return context


# Commands run beside the Node's unit, so its restart does not stop them. They
# keep the Node's limits there.
COMMANDS = Path('/system.slice/system-gptadmin\\x2dcommands.slice')


def verify(hub, unit, legacy=False, separate=True):
    assert subprocess.check_output(['systemctl', 'show', unit, '-p', 'NRestarts', '--value'], text=True).strip() == '0'
    pid = subprocess.check_output(['systemctl', 'show', unit, '-p', 'MainPID', '--value'], text=True).strip()
    group = Path(f'/proc/{pid}/cgroup').read_text().strip().removeprefix('0::')
    root = Path('/sys/fs/cgroup') / group.lstrip('/')
    limit = (root / 'memory.max').read_text().strip()
    assert limit == str(1 << 30), (group, limit)
    assert (root / 'memory.swap.max').read_text().strip() == '0'
    quota = (root.parent / 'cpu.max').read_text().split()[0]
    if legacy:
        assert quota == '100000', quota
    else:
        assert quota == 'max', quota
        for leaf in (root, root.with_name('work')):
            assert (leaf / 'cpu.max').read_text().strip() == '100000 100000'
    cmd = json.dumps({'cmd': 'cat /proc/self/cgroup', 'run_as_user': 'root'})
    worker = exact_stdout(rpc(hub, 1, 'exec', f'return await mcp.call("shell:{hub.name}","shell_exec",{cmd})'))
    if separate:
        own = Path(worker.strip().removeprefix('0::'))
        assert own.parent == COMMANDS and own.name.startswith('gptadmin-detached-'), worker
        limits = Path('/sys/fs/cgroup') / str(COMMANDS).lstrip('/')
        assert (limits / 'cpu.max').read_text().strip() == '100000 100000'
        assert (limits / 'memory.max').read_text() == (root.parent / 'memory.max').read_text()
    else:
        assert worker.strip() == '0::' + str(Path(group).with_name('work')), worker
    print('verified:', pid, group, limit, 'bytes; parent CPU', quota, 'command in sibling cgroup', flush=True)
    return pid


def leave_background(hub, path):
    """A program a command leaves behind must outlive both it and the Node."""
    script = f'while sleep .2; do echo x >> {shlex.quote(str(path))}; done'
    command = json.dumps({'cmd': f'nohup sh -c {shlex.quote(script)} >/dev/null 2>&1 & echo $!', 'timeout': 20, 'run_as_user': 'root'})
    return int(exact_stdout(rpc(hub, 2, 'exec', f'return await mcp.call("shell:{hub.name}","shell_exec",{command})')))


def check_background(pid, path):
    size = path.stat().st_size if path.exists() else 0
    deadline = time.monotonic() + 10
    while not path.exists() or path.stat().st_size <= size:
        assert time.monotonic() < deadline, 'background program stopped'
        time.sleep(.2)
    group = Path(f'/proc/{pid}/cgroup').read_text().strip().removeprefix('0::')
    assert Path(group).parent == COMMANDS, group


def leave_command(hub, folder):
    """A command that ends only on request must neither hold the update nor notice it."""
    path = shlex.quote(str(folder))
    script = f'echo start | tee -a {path}/runs; while [ ! -e {path}/finish ]; do sleep .2; done; echo end | tee -a {path}/runs; exit 7'
    args = json.dumps({'cmd': script, 'timeout': 900, 'run_as_user': 'root'})
    return rpc(hub, 3, 'exec', f'return await mcp.tasks.start("shell:{hub.name}","shell_exec",{args})')['taskId']


def finish_command(hub, folder, task):
    (folder / 'finish').touch()
    answer = rpc(hub, 4, 'exec', f'return await mcp.tasks.wait({json.dumps(task)},{{timeout_ms:20000}})')
    result = answer['result']
    assert answer['status'] == 'completed' and result['stdout'].split() == ['start', 'end'] and result['returncode'] == 7, answer
    assert (folder / 'runs').read_text().split() == ['start', 'end'], 'command ran again'


def socket_preflight(root, service_root):
    socket = (root / 'ordered-mesh').resolve() / 'core.sock'
    if len(os.fsencode(socket)) >= 108:
        raise RuntimeError(f'canonical Unix socket path too long ({len(os.fsencode(socket))} bytes; maximum 107): {socket}; use a short real mount visible to systemd')
    if root.absolute() != root.resolve():
        raise RuntimeError(f'Unix socket parent contains a symlink: {root}; use a short real mount visible to systemd')
    try:
        if not os.path.samefile(root, service_root):
            raise OSError('different filesystem object')
    except OSError as error:
        raise RuntimeError(f'scratch directory is not visible in the service manager namespace: {root}; mount the same directory in both namespaces') from error


def wait_observer(status, timeout=30):
    deadline = time.monotonic() + timeout
    while not status.is_file():
        if time.monotonic() >= deadline:
            raise RuntimeError(f'mesh observer status did not become ready within {timeout}s: {status}; inspect the isolated service journal')
        time.sleep(.1)


def saturation(hub, pid, call, writes):
    base = Path('/sys/fs/cgroup') / Path(f'/proc/{pid}/cgroup').read_text().strip()[4:]
    work = Path('/sys/fs/cgroup') / str(COMMANDS).lstrip('/')
    def stats(path):
        return dict((k, int(v)) for k, v in map(str.split, (path / 'cpu.stat').read_text().splitlines()))
    def names(path):
        found = []
        for group in (path, *path.glob('*.service')):
            with suppress(FileNotFoundError):  # a command ended meanwhile
                found += [Path(f'/proc/{p}/comm').read_text().strip() for p in (group / 'cgroup.procs').read_text().split()]
        return found
    before = stats(base.parent)
    stamp = hub.path / 'ordered-mesh/owner-status.json'
    wait_observer(stamp)
    initial = stamp.stat().st_mtime_ns
    command = {'cmd': "sudo -n -u nobody sh -c 'for i in $(seq 1 12); do timeout 24 yes >/dev/null & done; wait; echo finished'", 'timeout': 40, 'run_as_user': 'root'}
    code = f'return await mcp.call("shell:{hub.name}","shell_exec",{json.dumps(command)})'
    done = Event()
    with ThreadPoolExecutor(max_workers=3) as pool:
        load = pool.submit(strict_rpc(hub, instruction_context(hub), 55), 800, 'exec', code)
        deadline = time.monotonic() + 12
        while names(work).count('yes') < 12:
            if load.done():
                raise AssertionError(load.result())
            assert time.monotonic() < deadline, names(work)
            time.sleep(.1)
        print('control', base, names(base), 'work', names(work), flush=True)
        clients = [pool.submit(traffic, call, kind, writes, Event(), done, 'shell:' + hub.name) for kind in ('read', 'write')]
        try:
            start = time.monotonic()
            samples = []
            while time.monotonic() - start < 18:
                tick = time.monotonic()
                with urlopen(hub.origin + '/healthz', timeout=5) as response:
                    health = json.load(response)
                samples.append(time.monotonic() - tick)
                assert health['ok'] and health['ordered']['status_fresh'] and health['ordered']['observer'] == 'meshd', health
                time.sleep(.3)
            assert names(work).count('yes') == 12
        finally:
            done.set()
            print('parent throttles', stats(base.parent)['nr_throttled'] - before['nr_throttled'], 'work', stats(work), 'health', len(samples), max(samples, default=0), flush=True)
        for client in clients:
            rows = client.result()
            print('traffic', len(rows), max(r['end'] - r['start'] for r in rows), flush=True)
            assert len(rows) >= 3
            for r in rows:
                if 'path' in r:
                    assert r['path'].read_text() == r['content']
        assert stats(base.parent)['nr_throttled'] == before['nr_throttled']
        assert stamp.stat().st_mtime_ns > initial
        assert stats(work)['nr_throttled'] >= 100 and max(samples) < 1
        assert exact_stdout(load.result()).strip() == 'finished'
        assert 'meshd' in names(base)


def run(package, previous=None):
    assert os.geteuid() == 0 and sys.platform == 'linux' and __debug__
    with tempfile.TemporaryDirectory(prefix='node-switch-') as tmp, ExitStack() as stack:
        root = Path(tmp)
        name = 'switch-' + secrets.token_hex(6)
        unit = f'gptadmin-node@{name}.service'
        service = Path('/run/systemd/system') / unit
        layout = node.Layout(root / 'opt', root / 'state', root / 'config', service)
        layout.versions_root().mkdir(parents=True)
        layout.state('primary').mkdir(parents=True)
        layout.config(name).mkdir(parents=True)
        blue = layout.versions_root() / 'blue'
        manifest = node.verify_and_extract(previous or package, 'amd64', blue)
        legacy_cpu = bool(previous) and manifest.get('node_cpu_leaves') is not True
        sha = manifest['git_commit']
        layout.current_link().symlink_to(blue)
        hub = Hub(stack, root, name, blue / 'bin/gptadmin-node')
        socket_preflight(hub.path, Path('/proc/1/root') / str(hub.path).lstrip('/'))
        hub.env['GPTADMIN_MESH_MODE'] = 'ordered'
        hub.env['MCP_RELAY_AGENT_TOKEN'] = secrets.token_hex(32)
        hub.env['GPTADMIN_HUB_PORT'] = hub.origin.rsplit(':', 1)[1]
        node.write_env_file(layout.env_file(name), hub.env)
        runner = node.Runner()
        sock = node.socket_unit_path(name)
        drop = sock.parent / (unit + '.d')
        background = command = None
        assert not any(p.exists() for p in (sock, service, drop))
        try:
            node.write_unit_template(layout)
            if legacy_cpu:
                service.write_text(service.read_text().replace('Delegate=cpu memory', 'Delegate=memory\nCPUQuota=100%'))
            node.install_node_socket_activation(runner, name, hub.env)
            node.systemctl(runner, 'start', unit)
            node.wait_healthy(hub.origin, sha)
            pid = verify(hub, unit, legacy_cpu, separate=not previous)
            call = strict_rpc(hub, instruction_context(hub))
            writes = root / 'writes'
            writes.mkdir()
            if not previous:
                saturation(hub, pid, call, writes)
                background = leave_background(hub, root / 'background')
                check_background(background, root / 'background')
                (root / 'command').mkdir()
                command = leave_command(hub, root / 'command')
            all_writes = []
            for direction in ('upgrade', 'rollback'):
                stage = root / direction
                if direction == 'upgrade':
                    manifest = node.verify_and_extract(package, 'amd64', stage)
                started, done = [Event(), Event()], Event()
                after_switch, after_complete = [None], [Event(), Event()]
                with ThreadPoolExecutor(max_workers=4) as pool, idle_polls(hub, pool) as polls:
                    clients = [pool.submit(traffic, call, kind, writes, ready, done, 'shell:' + hub.name, after_switch, complete)
                               for kind, ready, complete in zip(('read', 'write'), started, after_complete)]
                    try:
                        for ready, client in zip(started, clients):
                            if not ready.wait(15):
                                client.result(timeout=1)
                                raise AssertionError('no successful request before switching')
                        switch_start = time.monotonic()
                        if direction == 'upgrade':
                            result = node.update_socket_controller(layout, runner, name=name, staging=stage,
                                manifest=manifest, env=hub.env, token=hub.owner, expected_revision=sha)
                            assert result['ok'] and result['mode'] == 'socket'
                        else:
                            node.cmd_rollback(SimpleNamespace(name=name, to='blue'), layout, runner)
                            assert layout.current_link().resolve() == blue
                            receipt = json.loads(layout.release_receipt().read_text())
                            assert receipt['phase'] == 'committed' and receipt['target_dir'] == 'blue', receipt['target_dir']
                        switch_end = time.monotonic()
                        after_switch[0] = switch_end
                        successor = verify(hub, unit, legacy_cpu and direction == 'rollback', separate=not previous or direction == 'upgrade')
                        assert successor != pid
                        pid = successor
                        if background:
                            check_background(background, root / 'background')
                        for poll in polls:
                            assert not poll.result(timeout=2).get('job_id')
                        for complete, client in zip(after_complete, clients):
                            if not complete.wait(15):
                                client.result(timeout=1)
                                raise AssertionError('no successful request after switching')
                    finally:
                        done.set()
                    for kind, client in zip(('read', 'write'), clients):
                        records = client.result()
                        check_traffic(records, switch_start, switch_end, 15)
                        if kind == 'write':
                            all_writes.extend(records)
                        longest = max(r['end'] - r['start'] for r in records)
                        print(direction, kind, len(records), 'MCP responses; max latency', round(longest, 3), flush=True)
                for record in all_writes:
                    assert record['path'].read_text() == record['content'], record['path']
                if previous and direction == 'upgrade':
                    saturation(hub, pid, call, writes)
            if command:
                finish_command(hub, root / 'command', command)
            node.remove_node_socket_activation(runner, name, hub.env)
            assert not any(path.exists() for path in node.node_socket_files(name, hub.env))
        finally:
            if background:
                with suppress(ProcessLookupError):
                    os.kill(background, 9)
            node.systemctl(runner, 'stop', sock.name, unit, check=False)
            service.unlink(missing_ok=True)
            cpu = service.parent / (unit + '.d') / 'zzzzzz-node-cpu.conf'
            if cpu.exists():
                cpu.unlink()
                cpu.parent.rmdir()
            sock.unlink(missing_ok=True)
            if drop.exists():
                (drop / 'zzzzzz-node-socket.conf').unlink(missing_ok=True)
                drop.rmdir()
            node.systemctl(runner, 'daemon-reload')


if __name__ == '__main__':
    run(*(Path(arg).resolve() for arg in sys.argv[1:]))
