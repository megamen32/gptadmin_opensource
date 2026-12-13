"""Switch only the ordered image committer, keeping the enrolled Node alive."""
from concurrent.futures import ThreadPoolExecutor
import json
import os
import signal
import subprocess
from pathlib import Path
from threading import Event

from ordered_ws_recovery import wait_event


def transition(directory, binaries, recovery, write, routes, task, nonce, marker, release, finish, reader_baseline):
    image = directory / 'ordered-control.json'
    paused = directory / 'ordered-control.json.paused'
    log = directory / 'dev.log'
    stop = Event()

    def reservation():
        records = json.loads(image.read_bytes())['records'].values()
        rows = [r for r in records if r['namespace'] == 'idempotency' and
                r.get('value', {}).get('job_id') == task]
        assert len(rows) == 1, ('original reservation count', len(rows))
        return rows[0]

    original = reservation()

    def reads():
        count = 0
        while not stop.is_set():
            value = recovery.request(routes[0], 'tasks/get', {'taskId': task})
            assert value['taskId'] == task and value['status'] in ('working', 'completed')
            count += 1
            stop.wait(0.1)
        return count

    def receipt():
        value = recovery.request(routes[0], 'tasks/get', {'taskId': task})
        assert value['taskId'] == task
        if value['status'] == 'working':
            return False
        assert value['status'] == 'completed' and recovery.exact_stdout(value) == nonce
        return True

    with ThreadPoolExecutor(max_workers=2) as pool:
        reader = pool.submit(reads)
        try:
            for epoch in (1, 2):
                before = image.read_bytes()
                (directory / 'ordered-control.json.pause').touch()
                pending = pool.submit(write, routes[0], f'pending-{epoch}')
                wait_event('worker at commit', lambda: paused.exists() and paused.stat().st_size, 6)
                pid = int(paused.read_text())
                paused.unlink()
                status = f'/proc/{pid}/status'
                wait_event('worker stopped', lambda: 'State:\tT' in Path(status).read_text(), 2)
                try:
                    subprocess.run([binaries/'writer-controller', 'advance', image, str(epoch)], check=True)
                    assert image.read_bytes() == before
                    (directory / 'ordered-control.json.lose-ack').touch()
                finally:
                    os.kill(pid, signal.SIGCONT)
                assert pending.result(timeout=12) == 'ok'
                assert log.read_text().count('ordered commit: stale generation') == epoch
                assert log.read_text().count('recovered committed image after SIGKILL') == epoch
                assert not (directory / 'ordered-control.json.lose-ack').exists()
                assert image.read_bytes() != before
                for i, url in enumerate(routes):
                    expected = reader_baseline if i == 2 else 'ok'
                    assert write(url, f'epoch-{epoch+1}-route-{i}') == expected
                release.touch()
                wait_event('original writer task completed', receipt)
                terminal = reservation()
                assert terminal['key'] == original['key'] and terminal['value']['expires'] > 0
                assert terminal['value']['witness'] == original['value']['witness']
                assert finish.exists() and marker.read_text().splitlines() == [nonce]
                print('PASS stale refusal, lost ACK reconciliation and original task at epoch', epoch+1, flush=True)
        finally:
            stop.set()
        count = reader.result()
        assert count >= 2
        print('PASS authenticated original task reads:', count, flush=True)
        if reader_baseline == 'denied':
            print('NEGATIVE direct reader cannot dispatch writer commands before, during or after transfer', flush=True)
