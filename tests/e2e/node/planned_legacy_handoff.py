"""Same-machine legacy writer lifecycle: no admission with uncertain owner."""
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
import fcntl
import json
from pathlib import Path
import sqlite3
import time
from threading import Event

from gptadmin_node_manage import DRAIN_ENDPOINT, http_json
from legacy_transition import reconcile
from live_canary_native import metadata, native_rpc, exact_stdout
from ordered_ingress import start_ingress
from ordered_node_replacement import streams, traffic, validate_authority
from ordered_ws_recovery import wait_event


def can_start(exited, code, lock_held, fully_drained, identities_agree):
    return exited is True and type(code) is int and code == 0 and lock_held is True and fully_drained is True and identities_agree is True


def drained(status, payload):
    counters = ('active_submissions', 'active_callbacks', 'unfinished_executions', 'outbox_pending')
    return (status == 200 and isinstance(payload, dict) and payload.get('draining') is True
            and payload.get('ready_to_stop') is True and isinstance(payload.get('counters'), dict)
            and all(type(payload['counters'].get(k)) is int and payload['counters'][k] == 0 for k in counters))


def exercise(root, stack, recovery, processes, configs, nodes, candidate, previous,
             launch, stop, owner, auth_state, source, namespaces, retained, mesh, gate, settings):
    directory = root/'a'
    start_ingress(root, namespaces[1][0], nodes, stack, stop)
    (directory/'executor-name').write_text('a')
    baseline = recovery.start('legacy-process-baseline', executor='a')
    recovery.receipt(baseline, 'legacy-process-baseline', 'a')
    task = recovery.start('legacy-process-flight', gated=True, executor='a')
    wait_event('original writer command running', task[2].exists, 30)
    routes = {'shared': recovery.shell_url, 'fixed': settings.origin+'/mcp',
              'staged': 'https://localhost:4448/mcp', 'reader': 'https://localhost:4445/mcp'}
    samples, stopped = [], Event()
    lock = stack.enter_context((directory/'auth-continuity/runtime.lock').open('rb'))
    tasks = [baseline, task]
    windows = []

    def authority():
        return validate_authority(nodes[0]['node_id'], (owner(0),owner(1)), auth_state(0), auth_state(1), source)

    def status():
        return http_json('POST', settings.origin+DRAIN_ENDPOINT, token=recovery.ctl,
                         body={'action':'status'}, timeout=settings.gate_timeout)

    def assert_locked():
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return
        raise AssertionError('no writer owns local runtime lock')

    with ThreadPoolExecutor(max_workers=8) as pool:
        clients = [pool.submit(traffic, route, routes[route], kind, recovery.bearer, baseline,
                               root/(route+'.ledger'), settings, stopped, samples)
                   for route, kind in streams(routes)]
        try:
            wait_event('baseline traffic each route', lambda: set((s.route,s.kind) for s in samples)==streams(routes), 30)
            assert authority()
            assert_locked()
            for idx, binary in enumerate((candidate,previous)):
                label = 'upgrade' if idx == 0 else 'rollback'
                old = processes[0][1]
                start = time.monotonic()
                gate('close')
                result, state = http_json('POST', settings.origin+DRAIN_ENDPOINT, token=recovery.ctl,
                                          body={'action':'begin'}, timeout=settings.gate_timeout)
                assert result == 200 and state.get('draining') is True
                if idx == 0:
                    task[3].touch()
                    def local_receipt():
                        value = native_rpc('http://192.0.2.2:4300/mcp', recovery.bearer, 'tasks/get',
                                           {'taskId':task[0], '_meta':metadata()}, 81001)
                        assert value['taskId'] == task[0]
                        if value['status'] == 'working':
                            return False
                        assert value['status'] == 'completed' and exact_stdout(value) == task[1]+' a'
                        return task[4].exists() and task[2].read_text().splitlines() == [task[1]]
                    wait_event('original local receipt before stop', local_receipt, settings.gate_timeout)
                last = []
                def full_drain():
                    last[:] = [status()]
                    return drained(*last[0])
                try:
                    wait_event('full explicit drain', full_drain, 70)
                except AssertionError:
                    print('DRAIN BLOCKER',label,last[0],flush=True)
                    with sqlite3.connect(f'file:{directory}/tasks_state.sqlite?mode=ro', uri=True) as db:
                        states = db.execute("select kind,json_extract(payload,'$.status'),count(*) from task_records group by 1,2").fetchall()
                    print('DURABLE TASK STATES',states,flush=True)
                    outbox = directory/'spool'/'outbox'
                    print('OUTBOX JSON',len(list(outbox.rglob('*.json'))) if outbox.exists() else 0,flush=True)
                    raise
                full = status()
                assert drained(*full)
                print('DRAIN WAIT',label,round((time.monotonic()-start)*1000),'ms',flush=True)
                # The public drain counter excludes aged/dead receipts. Inspect
                # actual spool evidence instead of treating its zero as empty.
                outbox = directory/'spool'/'outbox'
                assert not outbox.exists() or not list(outbox.rglob('*.json')), 'unresolved outbox receipt'
                dead_outbox = directory/'spool'/'outbox.dead'
                assert not dead_outbox.exists() or not list(dead_outbox.rglob('*.json')), 'dead outbox receipt'
                print('FULL DRAIN',label,full[1]['counters'],flush=True)
                assert authority()
                assert_locked()
                old.terminate()
                code = old.wait(timeout=20)
                exited = time.monotonic()
                assert code == 0 and old.poll() == 0
                fcntl.flock(lock, fcntl.LOCK_EX|fcntl.LOCK_NB)
                assert can_start(True,code,True,drained(*full),authority())
                # Demonstrate refusal, not only an abstract lock probe, while
                # the supervisor has exclusive custody between generations.
                contender = launch([previous],directory,dict(configs[0],GPTADMIN_HUB_PORT='4399'),index=0)
                wait_event('restart refused during custody', lambda: contender.poll() is not None, 15)
                assert contender.returncode != 0
                # The launch follows immediately after releasing the lock; the
                # successor itself must claim it before admitting traffic.
                fcntl.flock(lock, fcntl.LOCK_UN)
                launched = time.monotonic()
                new = launch([binary],directory,configs[0],index=0)
                processes[0] = (processes[0][0],new)
                wait_event('successor running', lambda: new.poll() is None and Path(f'/proc/{new.pid}/exe').resolve()==binary, 12)
                assert new.pid != old.pid
                def successor():
                    try:
                        code, value = http_json('GET',settings.origin+'/healthz',timeout=2)
                        return code == 200
                    except Exception:
                        return False
                wait_event('successor ready', successor, 20)
                assert_locked()
                assert authority()
                # A second unchanged writer using the same state must exit.
                contender_env = dict(configs[0],GPTADMIN_HUB_PORT='4399')
                contender = launch([previous],directory,contender_env,index=0)
                wait_event('old writer restart refused', lambda: contender.poll() is not None, 15)
                assert contender.returncode != 0 and new.poll() is None
                assert_locked()
                gate('open')
                windows.append((label,start,exited,launched,time.monotonic()))
                print('WINDOW',label,'ms',round((windows[-1][4]-start)*1000),
                      'without writer',round((launched-exited)*1000),flush=True)
                wait_event('reader reattached', recovery.connected, 75)
                for original in tasks:
                    try:
                        recovery.receipt(original,label,'a')
                    except Exception as error:
                        print('ORIGINAL RECEIPT NOT RECOVERED',label,type(error).__name__,str(error),flush=True)
                        for route, url in [('fixed',settings.origin+'/mcp'),('direct','http://192.0.2.2:4300/mcp')]:
                            try:
                                reply = native_rpc(url,recovery.bearer,'tasks/get',
                                                   {'taskId':original[0], '_meta':metadata()},81002)
                                print('RECEIPT ROUTE',route,'status',reply.get('status'),
                                      'same output',exact_stdout(reply)==original[1]+' a',flush=True)
                            except Exception as detail:
                                print('RECEIPT ROUTE',route,type(detail).__name__,str(detail),flush=True)
                        raise
                assert task[2].read_text().splitlines() == [task[1]] and task[4].exists()
                recovery.receipt(retained,label)
                assert authority()
                print('PASS',label,'original receipts, no overlapping owner, old restart refused',flush=True)
        finally:
            stopped.set()
            for client in clients:
                client.result()
            print('OUTCOMES',dict(Counter((s.route,s.kind,s.outcome) for s in samples)),flush=True)
            print('MAX latency ms',round(max(s.end-s.start for s in samples)*1000),flush=True)
            for route in routes:
                path = root/(route+'.ledger')
                actual = path.read_text().splitlines() if path.exists() else []
                rows = [s for s in samples if s.route == route]
                print('LEDGER',route,len(actual),'reconciled',reconcile(rows,actual),flush=True)
    for route in routes:
        path = root/(route+'.ledger')
        actual = path.read_text().splitlines() if path.exists() else []
        assert reconcile([s for s in samples if s.route == route],actual),route
        print('LEDGER',route,len(actual),flush=True)
    for label,start,exited,launched,opened in windows:
        print('WINDOW',label,'ms',round((opened-start)*1000),'without writer',round((launched-exited)*1000),flush=True)
        present = {(s.route,s.kind) for s in samples if s.start < exited and s.end >= opened and s.outcome == 'ok'}
        print('SUCCESSFUL ORIGINAL CALLS SPANNING',label,sorted(present),flush=True)
    # Baseline reader/ingress refusals remain visible, but all samples on the
    # shared and fixed writer routes must succeed for a continuity claim.
    assert all(s.outcome == 'ok' for s in samples if s.route in ('shared','fixed')), 'writer continuity failed'


if __name__ == '__main__':
    import unittest

    class Contract(unittest.TestCase):
        def test_fail_closed(self):
            self.assertTrue(can_start(True,0,True,True,True))
            for value in (None,False):
                for index in (0,2,3,4):
                    inputs = [True,0,True,True,True]
                    inputs[index] = value
                    self.assertFalse(can_start(*inputs))
            self.assertFalse(can_start(True,1,True,True,True))
            self.assertFalse(can_start(True,False,True,True,True))

        def test_full_drain_never_trusts_missing_or_nonzero_counters(self):
            counters = dict(active_submissions=0,active_callbacks=0,unfinished_executions=0,outbox_pending=0)
            payload = dict(draining=True,ready_to_stop=True,counters=counters)
            self.assertTrue(drained(200,payload))
            for key in counters:
                self.assertFalse(drained(200,dict(payload,counters={**counters,key:1})))
                self.assertFalse(drained(200,dict(payload,counters={k:v for k,v in counters.items() if k != key})))
            self.assertFalse(drained(404,None))

    unittest.main()
