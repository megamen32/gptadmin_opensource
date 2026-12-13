import json
import select
import socket
import subprocess
import sys
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory

sys.path.insert(0, str(Path(__file__).resolve().parents[1]/'scripts'))
import native_update_window as window
import gptadmin_node_manage as manager
from scripts.test_gptadmin_node_manage import make_package


class UpdateWindowTest(unittest.TestCase):
    def test_changed_fence_after_drain_preserves_writer_and_blocks_reentry(self):
        with TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            layout = manager.Layout(root/'opt', root/'state', root/'config', root/'units/node.service')
            layout.versions_root().mkdir(parents=True)
            revisions = ('a'*40, 'b'*40)
            releases = []
            for index, rev in enumerate(revisions):
                staging = layout.versions_root()/f'.staging-{index:024x}'
                with manager.lifecycle_lock(layout):
                    manager.verify_and_extract(make_package(root, commit=rev), 'amd64', staging, layout=layout)
                    releases.append(manager.release_slot(layout, staging, rev, False))
            manager.atomic_link(layout.current_link(), releases[0])
            helpers = root/'helpers'
            helpers.mkdir()
            manager.refresh_installed_helpers(releases[0], helpers)
            binary = root/'peer'
            subprocess.run(['go', 'build', '-o', binary, './cmd/gptadmin-update-peer'],
                           cwd=Path(__file__).resolve().parents[1]/'go-hub', check=True, timeout=120)
            plan = ('writer', 'reader', *revisions, 'stable', 's'*32)
            endpoint = str(root/'peer.sock')
            events = []
            with subprocess.Popen([binary, 'serve', endpoint, *plan], stdin=subprocess.PIPE,
                                  stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as peer:
                def expect(message):
                    self.assertTrue(select.select([peer.stdout], [], [], 3)[0], message)
                    self.assertEqual(json.loads(peer.stdout.readline()), message)

                def send(phase):
                    events.append(phase)
                    common = dict(Writer='writer', Roster='pair', Fresh=True, Idle=True)
                    target = dict(common, ID='writer', Role='writer', Revision=revisions[0], Writable=True)
                    reader = dict(common, ID='reader', Role='reader', Revision='stable')
                    step = 1 if phase == 'begin' else 2
                    body = dict(Session=plan[-1], Candidate=revisions[1], Step=step, Phase=phase, Target=target)
                    with socket.socket(socket.AF_UNIX) as conn:
                        conn.settimeout(4)
                        conn.connect(endpoint)
                        conn.sendall(json.dumps(dict(Peer='writer', Body=body)).encode())
                        conn.shutdown(socket.SHUT_WR)
                        expect(phase)
                        print(json.dumps(dict(Reader=reader, ProjectFence=1, TargetFence=step)),
                              file=peer.stdin, flush=True)
                        with conn.makefile('rb') as stream:
                            receipt = stream.readline()
                        if not receipt:
                            raise RuntimeError('missing admission receipt')
                        self.assertEqual(json.loads(receipt)['Phase'], phase)

                def migrate():
                    window.migrate(manager, layout, *releases, helpers, plan, send,
                                   lambda: events.append('drain'), lambda: self.fail('writer stopped'),
                                   self.fail, self.fail)

                try:
                    expect('ready')  # Supervisor stdin must stay open for subsequent checks.
                    with self.assertRaisesRegex(RuntimeError, 'missing admission receipt'):
                        migrate()
                    self.assertEqual(peer.wait(timeout=3), 1)
                    self.assertIn('native release admission refused', peer.stderr.read())
                    self.assertEqual(manager.current_target(layout), releases[0])
                    pending = layout.opt_root/'.native-update.pending'
                    self.assertEqual(json.loads(pending.read_bytes()), dict(previous=revisions[0], candidate=revisions[1]))
                    with self.assertRaises(FileExistsError):
                        migrate()
                    self.assertEqual(events, ['begin', 'drain', 'check'])
                finally:
                    if peer.poll() is None:
                        peer.kill()

    def test_interrupted_operation_never_reenters(self):
        with TemporaryDirectory() as tmp:
            path = Path(tmp)/'operation'
            with self.assertRaises(InterruptedError):
                with window.operation(path,'old','new'):
                    raise InterruptedError()
            with self.assertRaises(FileExistsError):
                with window.operation(path,'old','new'):
                    self.fail('interrupted operation replayed')

    def test_hold_stops_before_transport(self):
        with TemporaryDirectory() as tmp:
            holds = [Path(tmp)/name for name in ('manager', 'legacy')]
            for h in holds:
                h.symlink_to('absent')
                send = window.sender('missing', 'missing', ('a','b','old','new','stable','session'),
                                     lambda _: self.fail('probe after hold'), holds)
                with self.assertRaisesRegex(RuntimeError,'protected recovery hold'):
                    send('begin')
                self.assertTrue(h.is_symlink())
                h.unlink()

    def test_helper_drift_cannot_be_rolled_back_from_package(self):
        with TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root/'scripts').mkdir()
            (root/'installed').mkdir()
            for name in ('gptadmin_node_manage.py','gptadmin_node_probe.py','gptadmin_node_autoupdate.py','gptadmin_dns_sweb.py'):
                (root/'scripts'/name).write_text('known')
                (root/'installed'/name).write_text('known')
            (root/'installed/gptadmin_node_manage.py').write_text('different')
            with self.assertRaisesRegex(RuntimeError,'helper'):
                window.require_helpers(root,root/'installed')
