"""site-upgrade: guarded reader-first, writer-last upgrade behind one local writer fence.

Local unit tests over a fake Hub on real local HTTP and a tmp Layout.
Host boundaries (root check, primary discovery, sockets, health readback) are patched.
"""
import json
import pathlib
import subprocess
import tempfile
import threading
import unittest
from contextlib import ExitStack, contextmanager, redirect_stdout
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from io import StringIO
from unittest.mock import patch

from node_update_fixture import release_fixture, staged_update_package
from scripts import gptadmin_node_manage as node

OLD, CAND = '1' * 40, '2' * 40


class _Hub:
    def __init__(self):
        self.lock = threading.Lock()
        self.calls = []
        self.drain = {'draining': False, 'ready_to_stop': False}
        self.nodes_status = 200
        self.nodes = []

    def note(self, method, path, action=None):
        with self.lock:
            self.calls.append((method, path, action))


class _Handler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def _reply(self, code, payload):
        body = json.dumps(payload).encode()
        self.send_response(code)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        hub = self.server.hub
        if self.path == '/admin/api/node/drain':
            hub.note('GET', 'drain')
            self._reply(200, hub.drain)
        elif self.path == '/admin/api/nodes':
            hub.note('GET', 'nodes')
            self._reply(hub.nodes_status, {'nodes': hub.nodes})
        else:
            self._reply(404, {})

    def do_POST(self):
        hub = self.server.hub
        if self.path != '/admin/api/node/drain':
            self._reply(404, {})
            return
        length = int(self.headers.get('Content-Length') or 0)
        try:
            action = json.loads(self.rfile.read(length) or b'{}').get('action')
        except ValueError:
            action = None
        hub.note('POST', 'drain', action)
        if action == 'begin':
            hub.drain = {'draining': True, 'ready_to_stop': True}
        elif action == 'cancel':
            hub.drain = {'draining': False, 'ready_to_stop': False}
        self._reply(200, hub.drain)


class _Runner:
    def __init__(self, layout, units):
        self.layout = layout
        self.running = {}
        self.calls = []
        self.units = units

    def run(self, argv, timeout=None):
        self.calls.append(list(argv))
        if argv[:2] == ['systemctl', 'restart']:
            self.running[argv[2]] = node.current_target(self.layout) / 'bin/gptadmin-node'
        stdout = self.units if argv[:2] == ['systemctl', 'list-units'] else ''
        return subprocess.CompletedProcess(argv, 0, stdout=stdout, stderr='')


class SiteUpgradeBase(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = pathlib.Path(self.tmp.name)

    def harness(self, readers=('b',), writer='a', reader_writer_id='srv-1'):
        layout = node.Layout(opt_root=self.root / 'opt', state_root=self.root / 'var',
                             config_root=self.root / 'etc')
        layout.versions_root().mkdir(parents=True)
        old = layout.versions_root() / 'old'
        release_fixture(old, OLD, 1270)
        node.switch_current(layout, old)
        hub = _Hub()
        hub.nodes = [{'name': 'shell:' + readers[0], 'outbound_ws': True, 'routing_ready': True}]
        server = ThreadingHTTPServer(('127.0.0.1', 0), _Handler)
        server.hub = hub
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.shutdown)
        origin = f'http://127.0.0.1:{server.server_address[1]}'
        names = sorted((*readers, *(() if writer is None else (writer,))))
        unit_lines = ''.join(f'gptadmin-node@{name}.service\n' for name in names)
        for name in names:
            env_dir = layout.config(name)
            env_dir.mkdir(parents=True)
            lines = [f'GPTADMIN_HUB_HOST=127.0.0.1', f'GPTADMIN_HUB_PORT={server.server_address[1]}',
                     f'CTL_TOKEN=tok-{name}']
            if name in readers:
                lines.append('GPTADMIN_NODE_SEED=http://127.0.0.1:9001')
            (env_dir / 'gptadmin.env').write_text('\n'.join(lines) + '\n')
        if writer is not None:
            identity_dir = layout.state(writer)
            identity_dir.mkdir(parents=True)
            (identity_dir / 'shellmcp_identity.json').write_text(
                json.dumps({'server_id': 'srv-1'}))
            self._continuity(layout, writer, 'srv-1', read_only=False)
        for name in readers:
            self._continuity(layout, name, reader_writer_id, read_only=True)
        runner = _Runner(layout, unit_lines)
        self.hub, self.layout, self.old, self.runner = hub, layout, old, runner
        return hub, layout, runner

    def _continuity(self, layout, name, writer_id, read_only):
        directory = layout.config(name) / 'auth-continuity'
        directory.mkdir(parents=True)
        (directory / 'state.json').write_text(json.dumps(
            {'writer_id': writer_id, 'read_only': read_only, 'pending': False, 'generation': 7}))

    def patched(self, extract_commit=CAND):
        stack = ExitStack()
        self.addCleanup(stack.close)

        def extract(package, arch, target):
            return release_fixture(target, extract_commit, 1271)

        stack.enter_context(staged_update_package(extract))
        absent = self.root / 'absent.socket'
        replacements = {
            'require_root': lambda: None,
            'primary_unified_node': lambda runner: False,
            'wait_managed_healthy': lambda *a, **k: {},
            'service_identity': lambda runner, unit: {'pid': 123, 'active': True,
                                                       'executable': str(runner.running[unit])},
            'check_disk_floor': lambda *a, **k: None,
            'verify_elf_binary': lambda *a, **k: None,
            # Two updates in one non-root process cannot pass the real
            # root-owned-helper guard; that guard is covered by the update suites.
            'refresh_installed_helpers': lambda *a, **k: None,
            'socket_unit_path': lambda name: absent,
            'RECOVERY_POLL_INTERVAL_SECS': 0.05,
        }
        for name, value in replacements.items():
            stack.enter_context(patch.object(node, name, value))
        real_update = node.cmd_update
        self.cas_seen = []

        def recording_update(args, layout, runner):
            current = node.current_target(layout)
            self.cas_seen.append((node.manifest_summary(current) or {}).get('git_commit'))
            return real_update(args, layout, runner)

        stack.enter_context(patch.object(node, 'cmd_update', side_effect=recording_update))
        return stack

    def argv(self, target=CAND, extra=()):
        return ['site-upgrade', '--package', 'pkg.tar.gz', '--target-revision', target, *extra]

    def run_cli(self, argv, layout, runner):
        args = node.build_parser().parse_args(argv)
        buffer = StringIO()
        with redirect_stdout(buffer):
            node.cmd_site_upgrade(args, layout, runner)
        return [json.loads(line) for line in buffer.getvalue().splitlines() if line.strip()]

    def restarts(self):
        return [call for call in self.runner.calls if call[:2] == ['systemctl', 'restart']]


class SiteUpgradeOrderTests(SiteUpgradeBase):
    def test_a_guarded_call_order_over_real_http(self):
        hub, layout, runner = self.harness()
        self.patched()
        lines = self.run_cli(self.argv(), layout, runner)
        self.assertEqual(hub.calls, [
            ('GET', 'drain', None), ('POST', 'drain', 'begin'), ('POST', 'drain', 'status'),
            ('POST', 'drain', 'begin'), ('POST', 'drain', 'status'), ('POST', 'drain', 'cancel'),
            ('GET', 'nodes', None), ('POST', 'drain', 'cancel'),
            ('POST', 'drain', 'begin'), ('POST', 'drain', 'status'), ('POST', 'drain', 'cancel'),
        ])
        self.assertEqual(self.restarts(), [
            ['systemctl', 'restart', 'gptadmin-node@b.service'],
            ['systemctl', 'restart', 'gptadmin-node@a.service'],
        ])
        steps = {line.get('step') for line in lines}
        self.assertLessEqual({'plan', 'writer-fenced', 'reader-recovered', 'writer-released'}, steps)
        self.assertEqual(lines[-1]['ok'], True)
        self.assertEqual(lines[-1]['command'], 'site-upgrade')
        self.assertEqual(lines[-1]['dry_run'], False)

    def test_b_reader_cas_old_writer_cas_candidate(self):
        hub, layout, runner = self.harness()
        self.patched()
        self.run_cli(self.argv(), layout, runner)
        self.assertEqual(self.cas_seen, [OLD, CAND])
        current = node.current_target(layout)
        self.assertEqual((node.manifest_summary(current) or {}).get('git_commit'), CAND)
        # Reader already activated the shared immutable candidate. Writer must
        # activate those exact bytes without another slot or losing old anchor.
        self.assertEqual(list(layout.versions_root().glob(CAND + '-*')), [current])
        self.assertEqual(layout.previous_link().resolve(), self.old)
        self.assertEqual(runner.running['gptadmin-node@b.service'],
                         runner.running['gptadmin-node@a.service'])

    def test_c_target_pin_mismatch_refused_before_mutation(self):
        hub, layout, runner = self.harness()
        self.patched()
        with self.assertRaisesRegex(node.PreflightError, '--target-revision'):
            self.run_cli(self.argv(target='f' * 40), layout, runner)
        self.assertEqual(hub.calls, [])
        self.assertEqual(self.cas_seen, [])
        self.assertEqual((node.manifest_summary(node.current_target(layout)) or {}).get('git_commit'), OLD)
        self.assertEqual([p.name for p in layout.versions_root().glob('.staging-*')], [])

    def test_d_readers_without_local_writer_refused_with_zero_calls(self):
        hub, layout, runner = self.harness(readers=('b1', 'b2'), writer=None)
        self.patched()
        with self.assertRaisesRegex(node.PreflightError, 'coordinated upgrade required'):
            self.run_cli(self.argv(), layout, runner)
        self.assertEqual(hub.calls, [])
        self.assertEqual(self.cas_seen, [])

    def test_e_writer_already_draining_refused_without_cancel(self):
        hub, layout, runner = self.harness()
        self.patched()
        hub.drain = {'draining': True, 'ready_to_stop': False}
        with self.assertRaisesRegex(node.PreflightError, 'already draining'):
            self.run_cli(self.argv(), layout, runner)
        self.assertEqual(hub.calls, [('GET', 'drain', None)])
        self.assertEqual(self.cas_seen, [])

    def test_f_recovery_timeout_rolls_back_reader_and_releases_fence(self):
        hub, layout, runner = self.harness(reader_writer_id='srv-0')
        self.patched()
        hub.nodes_status = 502
        with self.assertRaisesRegex(node.RuntimeFailure, 'did not reconnect'):
            self.run_cli(self.argv(extra=('--recovery-secs', '0.3')), layout, runner)
        self.assertEqual(hub.calls[0], ('GET', 'drain', None))
        self.assertIn(('GET', 'nodes', None), hub.calls)
        self.assertEqual(hub.calls[-1], ('POST', 'drain', 'cancel'))
        self.assertEqual(sum(1 for call in hub.calls if call == ('POST', 'drain', 'begin')), 2)
        self.assertEqual(self.restarts(), [
            ['systemctl', 'restart', 'gptadmin-node@b.service'],
            ['systemctl', 'restart', 'gptadmin-node@b.service'],
        ])
        self.assertEqual((node.manifest_summary(node.current_target(layout)) or {}).get('git_commit'), OLD)

    def test_g_dry_run_makes_no_http_calls(self):
        hub, layout, runner = self.harness()
        self.patched()
        self.assertEqual(node.build_parser().parse_args(self.argv()).writer_fence_secs, 75)
        lines = self.run_cli(self.argv(extra=('--dry-run',)), layout, runner)
        self.assertEqual(hub.calls, [])
        self.assertEqual(self.cas_seen, [])
        self.assertEqual(self.restarts(), [])
        self.assertEqual((node.manifest_summary(node.current_target(layout)) or {}).get('git_commit'), OLD)
        self.assertEqual([p.name for p in layout.versions_root().glob('.staging-*')], [])
        self.assertEqual(lines[-1]['ok'], True)
        self.assertEqual(lines[-1]['dry_run'], True)
        self.assertEqual(lines[-1]['order'], ['b', 'a'])
        self.assertEqual(lines[-1]['readers'], ['b'])
        self.assertEqual(lines[-1]['writers'], ['a'])


class SiteUpgradeRollbackScopeTests(SiteUpgradeBase):
    """The extra rollback undoes only a switch this command made, under the lifecycle lock."""

    def _recorders(self):
        stack = ExitStack()
        self.addCleanup(stack.close)
        seen = {'rollback': [], 'depth': 0}
        real_rollback, real_lock = node.rollback_locked, node.lifecycle_lock

        def rollback(args, layout, runner):
            seen['rollback'].append((args.name, args.to, getattr(args, 'expected_revision', None), seen['depth']))
            return real_rollback(args, layout, runner)

        @contextmanager
        def lock(layout):
            seen['depth'] += 1
            try:
                with real_lock(layout):
                    yield
            finally:
                seen['depth'] -= 1

        stack.enter_context(patch.object(node, 'rollback_locked', side_effect=rollback))
        stack.enter_context(patch.object(node, 'lifecycle_lock', side_effect=lock))
        return seen

    def _commit(self):
        return (node.manifest_summary(node.current_target(self.layout)) or {}).get('git_commit')

    def test_h1_update_failure_before_switch_is_not_rolled_back_again(self):
        hub, layout, runner = self.harness()
        self.patched()
        seen = self._recorders()
        with patch.object(node, 'prepare_update_drain', side_effect=node.RuntimeFailure('reader drain refused')):
            with self.assertRaisesRegex(node.RuntimeFailure, 'reader drain refused'):
                self.run_cli(self.argv(), layout, runner)
        self.assertEqual(seen['rollback'], [])
        self.assertEqual(self._commit(), OLD)
        self.assertEqual(hub.calls[-1], ('POST', 'drain', 'cancel'))

    def test_h2_update_failure_with_its_own_rollback_is_not_rolled_back_twice(self):
        hub, layout, runner = self.harness()
        self.patched()
        seen = self._recorders()
        real_systemctl = node.systemctl
        failed = []

        def failing_once(*call, **options):
            if len(call) > 2 and call[1] == 'restart' and call[2] == 'gptadmin-node@b.service' and not failed:
                failed.append(call[2])
                raise node.RuntimeFailure('restart failed once')
            return real_systemctl(*call, **options)

        with patch.object(node, 'systemctl', side_effect=failing_once):
            with self.assertRaisesRegex(node.RuntimeFailure, 'rolled back'):
                self.run_cli(self.argv(), layout, runner)
        self.assertEqual(seen['rollback'], [])
        self.assertEqual(self._commit(), OLD)
        self.assertEqual(hub.calls[-1], ('POST', 'drain', 'cancel'))

    def test_h3_recovery_failure_rolls_back_only_our_switch_under_the_lifecycle_lock(self):
        hub, layout, runner = self.harness(reader_writer_id='srv-0')
        self.patched()
        seen = self._recorders()
        hub.nodes_status = 502
        with self.assertRaisesRegex(node.RuntimeFailure, 'did not reconnect'):
            self.run_cli(self.argv(extra=('--recovery-secs', '0.3')), layout, runner)
        self.assertEqual(len(seen['rollback']), 1)
        name, target, cas, depth = seen['rollback'][0]
        self.assertEqual((name, target, cas), ('b', self.old.name, CAND))
        self.assertGreater(depth, 0)
        self.assertEqual(self._commit(), OLD)
        self.assertEqual(hub.calls[-1], ('POST', 'drain', 'cancel'))

    def test_h4_recovery_failure_after_a_foreign_switch_does_not_roll_back(self):
        hub, layout, runner = self.harness()
        self.patched()
        seen = self._recorders()
        other = layout.versions_root() / 'other'
        other.mkdir()
        (other / 'manifest.json').write_text(json.dumps({'git_commit': '3' * 40, 'build_version': 3}))
        real_wait = node.wait_reader_recovery

        def foreign_switch(*call, **options):
            node.switch_current(layout, other)
            return real_wait(*call, **options)

        hub.nodes_status = 502
        with patch.object(node, 'wait_reader_recovery', side_effect=foreign_switch):
            with self.assertRaisesRegex(node.RuntimeFailure, 'manual recovery required'):
                self.run_cli(self.argv(extra=('--recovery-secs', '0.3')), layout, runner)
        self.assertEqual(seen['rollback'], [])
        self.assertEqual(self._commit(), '3' * 40)
        self.assertEqual(hub.calls[-1], ('POST', 'drain', 'cancel'))


if __name__ == '__main__':
    unittest.main()


class GuardedCurrentActivationTests(unittest.TestCase):
    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        root=pathlib.Path(self.tmp.name)
        self.layout=node.Layout(opt_root=root/'opt', state_root=root/'state', config_root=root/'conf',
                                unit_path=root/'units/template.service')
        self.old=self.layout.versions_root()/(OLD+'-1')
        release_fixture(self.old, OLD, 1270)
        self.current=self.layout.versions_root()/(CAND+'-1')
        self.manifest=release_fixture(self.current, CAND, 1271)
        node.switch_current(self.layout,self.current)
        node.atomic_link(self.layout.previous_link(),self.old)

    def test_guarded_current_activation_requires_exact_manifest_and_cas(self):
        self.assertEqual(node.verified_site_current_slot(self.layout,self.manifest,CAND),self.current)
        with self.assertRaisesRegex(node.PreflightError,'target CAS'):
            node.verified_site_current_slot(self.layout,self.manifest,OLD)
        changed=dict(self.manifest, fixture_different_build=True)
        with self.assertRaisesRegex(node.PreflightError,'exact verified package'):
            node.verified_site_current_slot(self.layout,changed,CAND)
        (self.current/'bin/gptadmin-node').write_bytes(b'changed')
        with self.assertRaises(node.PreflightError):
            node.verified_site_current_slot(self.layout,self.manifest,CAND)
        self.assertEqual(node.current_target(self.layout),self.current)
        self.assertEqual(self.layout.previous_link().resolve(),self.old)

    def test_generic_failed_slot_reuse_does_not_allow_current_slot(self):
        with patch.object(node,'release_process_paths',return_value=[]):
            with self.assertRaisesRegex(node.PreflightError,'current, rollback-protected or in use'):
                node.reusable_release_slot(self.layout,'one',self.manifest)

    def test_incomplete_guarded_socket_activation_is_not_automatic_recovery(self):
        node.write_release_receipt(self.layout,{'phase':'starting','activation_only':True,
            'previous_dir':self.current.name,'previous_commit':CAND,
            'target_dir':self.current.name,'target_commit':CAND})
        with self.assertRaisesRegex(node.RuntimeFailure,'manual recovery'):
            node.reconcile_release(self.layout,object())
        self.assertEqual(self.layout.previous_link().resolve(),self.old)
        self.assertEqual(node.current_target(self.layout),self.current)

    def test_socket_activation_preserves_prior_anchor_on_success_and_failure(self):
        import itertools
        for name,failed in itertools.product(('primary','one'),(False,True)):
            with self.subTest(name=name,failed=failed):
                with ExitStack() as stack:
                    for key,value in [('socket_unit_ready_for',True),('socket_activation_enabled',True),
                                      ('reconcile_stale_artifacts',None),('reconcile_release',{}),
                                      ('canary_candidate',{}),('writer_handoff',{}),
                                      ('sync_cpu_budget',None),('systemctl',None),('restore_ordered_legacy',None),
                                      ('verify_inherited_socket_for',{'pid':42,'handoff':{'state':'idle'}}),
                                      ('verify_inherited_socket',{'pid':42,'handoff':{'state':'idle'}}),
                                      ('wait_ordered_observer',None)]:
                        stack.enter_context(patch.object(node,key,return_value=value))
                    health = [{'git_commit':CAND}] if not failed else [
                        node.UpdateDeadlineExceeded('fixture deadline'),{'git_commit':CAND}]
                    stack.enter_context(patch.object(node,'wait_healthy',side_effect=health))
                    stdout=StringIO()
                    with redirect_stdout(stdout):
                        arguments=dict(name=name,staging=self.current,manifest=self.manifest,
                            env={'GPTADMIN_HUB_PORT':'1'},token='fixture',expected_revision=CAND,
                            rollback=True,site_current_activation=True)
                        if failed:
                            with self.assertRaisesRegex(node.RuntimeFailure,'manual recovery'):
                                node.update_socket_controller(self.layout,node.Runner(),**arguments)
                        else:
                            receipt=node.update_socket_controller(self.layout,node.Runner(),**arguments)
                            self.assertTrue(receipt['ok'])
                    self.assertNotIn('verified_deadline_rollback',stdout.getvalue())
                receipt=json.loads(self.layout.release_receipt('primary').read_text())
                self.assertEqual(receipt['phase'],'manual-required' if failed else 'committed')
                self.assertIs(receipt['activation_only'],True)
                self.assertEqual(node.current_target(self.layout),self.current)
                self.assertEqual(self.layout.previous_link().resolve(),self.old)
