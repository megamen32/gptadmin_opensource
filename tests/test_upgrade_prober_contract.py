"""Run the upgrade probe as a consumer and reject false-green verdicts."""
import os
from pathlib import Path
import subprocess
import sys

import pytest


@pytest.mark.parametrize('mode', ['reader-write-error', 'writer-write-probe', 'writer-write-error', 'independent-read'])
def test_upgrade_probe_reports_write_behavior(mode):
    root = Path(__file__).resolve().parents[1]
    program = r'''
import sys, time, threading
from ordered_ws_recovery import UpgradeProber

class Recovery:
    shell_url = 'fixture'
    def __init__(self): self.writes = 0; self.reads = 0; self.release = threading.Event(); self.entered = threading.Event()
    def request(self, *_): self.reads += 1; return {'taskId': 'task'}
    def upgrade_read(self, _): self.reads += 1; return {'taskId': 'task'}
    def start(self, phase, gated=False, executor='b', nonce=None):
        self.writes += 1
        if sys.argv[1] == 'independent-read':
            self.entered.set()
            if not self.release.wait(5): raise TimeoutError('test did not release write')
        if sys.argv[1] in ('reader-write-error', 'writer-write-error'): raise OSError('write failed')
        return 'task', nonce, None, None, None
    def receipt(self, task, phase, executor='b', read_task=None):
        return read_task('task')
    def shell(self, _):
        self.writes += 1
        if sys.argv[1] == 'independent-read':
            self.entered.set()
            if not self.release.wait(5): raise TimeoutError('test did not release write')
        if sys.argv[1] in ('reader-write-error', 'writer-write-error'): raise OSError('write failed')

r = Recovery()
p = UpgradeProber(r, 'task', writer_down=sys.argv[1] in ('writer-write-probe', 'writer-write-error'))
if sys.argv[1] == 'independent-read':
    assert r.entered.wait(2), 'write did not start'
    before = r.reads
    deadline = time.monotonic() + 2
    while r.reads <= before and time.monotonic() < deadline: time.sleep(.001)
    assert r.reads > before, 'reads stopped while write blocked'
else:
    time.sleep(.05)
r.release.set()
try:
    p.judge('fixture')
except AssertionError as error:
    if (sys.argv[1] in ('reader-write-error', 'writer-write-error') and
        'writes failed during upgrade' in str(error) and p.write_failures > 0 and
        p.read_failures == 0 and r.writes): sys.exit(0)
    raise
if sys.argv[1] == 'writer-write-probe' and r.writes: sys.exit(0)
if sys.argv[1] == 'independent-read' and r.writes: sys.exit(0)
sys.exit(1)
'''
    env = dict(os.environ, PYTHONPATH=str(root / 'tests/e2e/node'))
    result = subprocess.run([sys.executable, '-c', program, mode], env=env,
                            capture_output=True, text=True, timeout=10)
    assert result.returncode == 0, result.stdout + result.stderr
