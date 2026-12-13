"""Observe an unmodified old writer crash with a real outstanding native task."""
import json
import secrets
import shlex
import time
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen

from live_canary_native import metadata
from ordered_ingress import start_ingress
from ordered_ws_recovery import wait_event


def exercise(root, stack, recovery, processes, configs, nodes, candidate, previous,
             launch, stop, owner, reader_ready, reader_rejects, namespaces, retained, commit_bin=None):
    start_ingress(root, namespaces[1][0], nodes, stack, stop)
    serial = 5000
    ledger = root / 'writer-crash-ledger'
    attempted = []

    def call(url, method, params, bearer=None):
        nonlocal serial
        serial += 1
        data = json.dumps({'jsonrpc': '2.0', 'id': serial, 'method': method,
                           'params': {**params, '_meta': metadata()}}).encode()
        request = Request(url, data, {'Authorization': 'Bearer ' + (bearer or recovery.bearer),
                                     'Content-Type': 'application/json', 'Accept': 'application/json',
                                     'MCP-Protocol-Version': '2026-07-28', 'Mcp-Method': method,
                                     'Mcp-Name': params.get('name', params.get('taskId', ''))}, method='POST')
        try:
            with urlopen(request, timeout=8) as response:
                result = json.load(response)
            if result.get('error'):
                return 'rpc-error', result['error'].get('code')
            detail = result.get('result', {})
            if detail.get('isError') or (detail.get('structuredContent') or {}).get('status') == 'failed':
                error = (detail.get('structuredContent') or {}).get('error') or {}
                return 'denied', {'code': error.get('code'), 'message': str(error.get('message', ''))[:180]}
            return 'ok', detail
        except HTTPError as error:
            return 'http', error.code
        except (URLError, TimeoutError, OSError) as error:
            return 'transport', type(error).__name__

    def write(url, phase):
        marker = phase + '-' + secrets.token_hex(8)
        command = {'cmd': "printf '%s\\n' " + shlex.quote(marker) + ' >> ' + shlex.quote(str(ledger)) + '; printf %s ' + shlex.quote(marker), 'timeout': 10}
        code = 'return await mcp.call("shell:a", "shell_exec", ' + json.dumps(command) + ', {idempotency_key:' + json.dumps(marker) + '});'
        outcome, result = call(url, 'tools/call', {'name': 'exec', 'arguments': {'code': code}})
        if outcome == 'ok':
            from live_canary_native import exact_stdout
            assert exact_stdout(result) == marker, (phase, 'wrong receipt')
        elif commit_bin and outcome == 'denied':
            assert result['code'] == 'failed' and 'no active queue poller' in result['message'], phase
        attempted.append((marker, outcome))
        persisted = ledger.read_text().splitlines() if ledger.exists() else []
        assert persisted == [item for item, status in attempted if status == 'ok'], (phase, 'ledger mismatch')
        print('WRITE', phase, outcome, result if outcome != 'ok' else 'exact', flush=True)
        return outcome

    public = 'https://localhost:4443/mcp'
    fixed = 'https://localhost:4444/mcp'
    direct_reader = 'https://localhost:4445/mcp'
    staged = 'http://192.0.2.3:4447/mcp'
    assert write(public, 'before-public') == 'ok'
    assert write(fixed, 'before-fixed') == 'ok'
    if commit_bin:
        reader_baseline = write(direct_reader, 'before-reader')
        assert reader_baseline in ('ok', 'denied')
        assert write(staged, 'before-staged') == 'ok'
    local_nonce = 'writer-outstanding-' + secrets.token_hex(8)
    local_marker = root / 'a' / 'writer-outstanding.invocations'
    local_release = root / 'a' / 'writer-outstanding.release'
    local_finish = root / 'a' / 'writer-outstanding.finished'
    local_cmd = ("printf '%s\\n' " + shlex.quote(local_nonce) + ' >> ' + shlex.quote(str(local_marker)) +
                 '; while [ ! -f ' + shlex.quote(str(local_release)) + ' ]; do sleep 0.1; done; printf %s ' +
                 shlex.quote(local_nonce) + '; : > ' + shlex.quote(str(local_finish)))
    options = ', ' + json.dumps({'idempotency_key': local_nonce}) if commit_bin else ''
    local_code = 'return await mcp.tasks.start("shell:a", "shell_exec", ' + json.dumps({'cmd': local_cmd, 'timeout': 90}) + options + ');'
    local_outcome, local_reply = call(public, 'tools/call', {'name': 'exec', 'arguments': {'code': local_code}})
    assert local_outcome == 'ok'
    local_task = local_reply['structuredContent']['result']['taskId']
    wait_event('outstanding writer-side task executing', local_marker.exists, 30)
    if commit_bin:
        from ordered_commit_handoff import transition
        transition(root/'a', commit_bin, recovery, write, [public, fixed, direct_reader, staged],
                   local_task, local_nonce, local_marker, local_release, local_finish, reader_baseline)
        print('LEDGER', len(attempted), 'attempts,', len(ledger.read_text().splitlines()), 'effects', flush=True)
        assert reader_ready() and all(owner(i) == nodes[0]['node_id'] for i in (0, 1))
        recovery.receipt(retained, 'retained-after-rollback')
        return
    outstanding = recovery.start('writer-crash-outstanding', gated=True)
    _, nonce, marker, release, finished = outstanding
    wait_event('outstanding task executing', marker.exists, 30)
    original_pid = processes[0][1].pid

    # A real candidate using the same state and authority must not coexist.
    contender = launch([candidate], root / 'a', dict(configs[0], GPTADMIN_HUB_PORT='4399'), index=0)
    wait_event('candidate refused concurrent authority', lambda: contender.poll() is not None, 25)
    assert contender.returncode != 0 and processes[0][1].poll() is None
    assert write(public, 'after-refusal') == 'ok'
    print('PASS concurrent candidate refused; original writer still executes', flush=True)

    processes[0][1].kill()
    processes[0][1].wait(timeout=10)
    assert processes[0][1].pid == original_pid
    for label, url in [('public', public), ('fixed', fixed), ('reader', direct_reader), ('staged', staged)]:
        write(url, 'writer-down-' + label)
    state = json.loads((root / 'b' / 'auth-continuity' / 'state.json').read_text())
    assert state['read_only'] and not state['pending']
    assert all(owner(i) == nodes[0]['node_id'] for i in (0, 1))
    print('PASS original coordinator remains selected; reader state remains read-only', flush=True)
    release.touch()
    local_release.touch()

    processes[0] = (processes[0][0], launch([candidate], root / 'a', configs[0], index=0))
    wait_event('candidate image', lambda: processes[0][1].poll() is None and
               Path(f'/proc/{processes[0][1].pid}/exe').resolve() == candidate, 30)
    wait_event('candidate reattached member', recovery.connected, 75)
    assert reader_ready() and all(owner(i) == nodes[0]['node_id'] for i in (0, 1))
    candidate_outcome = write(public, 'candidate-public')
    print('CANDIDATE first public outcome:', candidate_outcome, flush=True)
    local_status, local_receipt = call(public, 'tasks/get', {'taskId': local_task})
    print('WRITER-OWNED original task:', local_status,
          local_receipt.get('status') if local_status == 'ok' else local_receipt,
          'effect count:', len(local_marker.read_text().splitlines()),
          'command finished:', local_finish.exists(), flush=True)
    assert local_marker.read_text().splitlines() == [local_nonce], 'writer-owned task replayed'
    wait_event('original command finished', finished.exists, 30)
    assert marker.read_text().splitlines() == [nonce]
    try:
        recovery.receipt(outstanding, 'crash-original')
        print('OUTSTANDING original receipt recovered', flush=True)
    except Exception as error:
        print('OUTSTANDING original receipt unavailable:', type(error).__name__, flush=True)
    recovery.receipt(retained, 'retained-after-writer-crash')

    stop(processes[0][1])
    processes[0] = (processes[0][0], launch([previous], root / 'a', configs[0], index=0))
    wait_event('rollback image', lambda: processes[0][1].poll() is None and
               Path(f'/proc/{processes[0][1].pid}/exe').resolve() == previous, 30)
    wait_event('rollback member reattached', recovery.connected, 75)
    rollback_outcome = write(public, 'rollback-public')
    print('ROLLBACK first public outcome:', rollback_outcome, flush=True)
    assert reader_ready() and reader_rejects()
    actual = ledger.read_text().splitlines()
    assert len(actual) == len(set(actual))
    assert set(actual).issubset({marker for marker, _ in attempted})
    for item, outcome in attempted:
        assert actual.count(item) == (1 if outcome == 'ok' else 0), (item, outcome, actual.count(item))
    print('PASS exact writer ledger:', len(actual), 'effects,', len(attempted), 'attempts, no replay', flush=True)
