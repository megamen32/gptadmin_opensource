"""Staged reader replacement under authenticated native MCP traffic."""
import json
import secrets
import shlex
import threading
import time
from pathlib import Path

from ordered_ws_recovery import wait_event


def exercise(root, recovery, processes, configs, nodes, candidate, previous,
             launch, stop, owner, reader_ready, reader_rejects, retained):
    from live_canary_native import native_rpc, metadata, exact_stdout

    done = threading.Event()
    started = threading.Event()
    records, failures = [], []
    writer_pid = processes[0][1].pid
    origin = recovery.origin + '/mcp'
    ledger = root / 'writer-traffic'

    def traffic():
        serial = 10000
        while not done.is_set():
            marker = secrets.token_hex(12)
            command = {'cmd': "printf '%s\\n' " + shlex.quote(marker) + ' >> ' + shlex.quote(str(ledger)) + '; printf %s ' + shlex.quote(marker), 'timeout': 10}
            calls = [('ro', 'return ' + json.dumps(marker)),
                     ('exec', 'return await mcp.call("shell:a", "shell_exec", ' + json.dumps(command) + ', {idempotency_key:' + json.dumps(marker) + '});')]
            try:
                for tool, code in calls:
                    serial += 1
                    before = time.monotonic()
                    reply = native_rpc(origin, recovery.bearer, 'tools/call',
                                       {'name': tool, 'arguments': {'code': code}, '_meta': metadata()}, serial)
                    detail = reply.get('structuredContent') or {}
                    assert not reply.get('isError') and detail.get('status') == 'completed', (tool, detail.get('error'))
                    result = detail['result']
                    assert (result == marker if tool == 'ro' else exact_stdout(result) == marker), tool
                    records.append((tool, before, time.monotonic(), marker))
                started.set()
            except Exception as error:
                failures.append(repr(error))
                started.set()
                return

    thread = threading.Thread(target=traffic, daemon=True)
    thread.start()
    try:
        assert started.wait(30) and not failures, failures
        for image, label in ((candidate, 'upgrade'), (previous, 'rollback')):
            start = time.monotonic()
            if label == 'rollback':
                processes[1][1].kill()
                processes[1][1].wait(timeout=10)
            else:
                stop(processes[1][1])
            processes[1] = (processes[1][0], launch([image], root / 'b', configs[1]))
            wait_event(label + ' exact reader image', lambda: processes[1][1].poll() is None and
                       Path(f'/proc/{processes[1][1].pid}/exe').resolve() == image, 30)
            wait_event(label + ' reader ready', lambda: processes[1][1].poll() is None and reader_ready(), 75)
            wait_event(label + ' writer reconnect', recovery.connected, 75)
            wait_event(label + ' reader refuses writer admission', reader_rejects, 30)
            end = time.monotonic()
            assert processes[0][1].pid == writer_pid and processes[0][1].poll() is None
            assert all(owner(j) == nodes[0]['node_id'] for j in (0, 1))
            states = [json.loads((root / n / 'auth-continuity' / 'state.json').read_text()) for n in ('a', 'b')]
            assert not states[0]['read_only'] and states[1]['read_only'] and not states[1]['pending']
            wait_event(label + ' post-switch traffic', lambda: all(any(r[0] == k and r[1] >= end for r in records) for k in ('ro', 'exec')) or failures, 30)
            assert not failures, failures
            for kind in ('ro', 'exec'):
                assert any(r[0] == kind and r[1] < end and r[2] > start for r in records), (label, kind, 'no overlap')
            print('PASS reader', label, 'native reads/writes overlapped replacement; same writer', flush=True)
        recovery.receipt(retained, 'retained-after-rollback')
        recovery.receipt(recovery.start('post-rollback'), 'post-rollback')
    finally:
        done.set()
        thread.join(timeout=30)
    assert not thread.is_alive() and not failures, failures
    writes = [r[3] for r in records if r[0] == 'exec']
    assert ledger.read_text().splitlines() == writes, 'writer ledger differs from acknowledged writes'
    print('PASS exact acknowledged writer ledger:', len(writes), 'writes', flush=True)
