"""Structural contracts for exact-artifact acceptance sharding, not runtime evidence."""
import json
import math
import os
import re
from pathlib import Path
import unittest
import tempfile
import subprocess
import sys
import yaml
from tools import ci_node_acceptance as acceptance
from tools import publish_full_release as publisher

ROOT = Path(__file__).resolve().parents[1]
OVERLAY = ROOT / '.gitpublic/public/.github/workflows/public-ci.yml'
WORKFLOW = OVERLAY if OVERLAY.is_file() else ROOT / '.github/workflows/public-ci.yml'
SUITES = ('general', 'ordered', 'restart-upgrade')
GATES = {
    'Gate Linux Node on uninterrupted MCP handoff and isolated 1 GiB Hub budget': 'general',
    'Gate publication on OAuth and direct MCP on the packaged Node': 'general',
    'Gate publication on authority-store outage and same-credential recovery': 'general',
    'Gate publication on ordered member outage, WebSocket recovery and restart': 'ordered',
    'Verify packaged CLI and SDK across two outbound-only NATs': 'general',
    'Verify ordered task transport isolation': 'ordered',
    'Gate publication on ordered writer restart recovery': 'restart-upgrade',
    'Gate publication on rolling upgrade from the previous published Node': 'restart-upgrade',
    'Gate publication on browser OAuth, delegated issuance and atomic access recovery': 'general',
    'Validate named and guided CLI against the exact Node package': 'general',
    'Exercise peer receipts and delegated executor access with the packaged binaries': 'general',
}

class NodeAcceptanceSplit(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.jobs = yaml.safe_load(WORKFLOW.read_text())['jobs']

    def test_build_only_unlocks_native_wave_and_gates_remain_mandatory(self):
        self.assertIn('node-runtime-acceptance', self.jobs)
        shard = self.jobs['node-runtime-acceptance']
        self.assertEqual(shard['needs'], ['node-artifact'])
        self.assertEqual(shard['strategy']['matrix']['suite'], list(SUITES))
        self.assertEqual(shard['strategy']['max-parallel'], 3)
        self.assertEqual(self.jobs['desktop-installers']['needs'], ['node-artifact', 'release-platform'])
        self.assertIn('node-runtime-acceptance', self.jobs['ci-gate']['needs'])
        self.assertEqual(set(self.jobs['ci-gate']['needs']), set(self.jobs)-{'ci-gate','dev-release'})
        self.assertFalse(any(step.get('name') in GATES for step in self.jobs['node-artifact']['steps']))
        for name, suite in GATES.items():
            gates=[step for step in shard['steps'] if step.get('name') == name]
            self.assertEqual(len(gates),1,name)
            self.assertEqual(gates[0]['if'], f"matrix.suite == '{suite}'")
            self.assertFalse(gates[0].get('continue-on-error'))

    def test_initial_runner_wave_and_fast_tier_unchanged(self):
        initial = {name: job for name,job in self.jobs.items() if not job.get('needs')}
        self.assertEqual(set(initial), {'go-unit-tests','node-artifact','failover-e2e',
            'candidate-client-contract','macos-release-packages','public-python','release-platform-critical'})
        def expanded(job):
            matrix=job.get('strategy',{}).get('matrix',{})
            count=len(matrix['include']) if 'include' in matrix else math.prod(len(v) for v in matrix.values())
            limit=job.get('strategy',{}).get('max-parallel',count)
            if isinstance(limit,str): limit=int(re.search(r'\|\| (\d+) \}\}',limit).group(1))
            return min(count,limit)
        self.assertEqual(sum(expanded(job) for job in initial.values()),19)
        self.assertEqual(self.jobs['node-runtime-acceptance']['if'],self.jobs['node-artifact']['if'])
        self.assertEqual(self.jobs['desktop-installers']['if'],self.jobs['node-artifact']['if'])
        script=self.jobs['ci-gate']['steps'][0]['run']
        results={name:{'result':'success'} for name in self.jobs['ci-gate']['needs']}
        def admitted(payload):
            return subprocess.run(['bash','-c',script],env=dict(os.environ,FULL_TIER='true',RESULTS=json.dumps(payload)),capture_output=True,timeout=5).returncode==0
        self.assertTrue(admitted(results))
        del results['node-runtime-acceptance']
        self.assertFalse(admitted(results))

    def test_each_runner_provisions_its_own_offline_sdk_browser_and_network_dependencies(self):
        # Runner filesystems and post-job caches are not shared. A restored
        # cache can be absent, even when the exact artifact producer succeeded.
        steps = self.jobs['node-runtime-acceptance']['steps']
        def active(step, suite):
            expr = step.get('if')
            if expr is None: return True
            match = re.fullmatch(r"matrix.suite (==|!=) '([^']+)'", expr)
            self.assertIsNotNone(match, expr)
            return (suite == match[2]) == (match[1] == '==')
        def before(lane, consumer):
            return lane[:next(i for i, step in enumerate(lane) if step.get('name') == consumer)]
        for suite in SUITES:
            lane = [step for step in steps if active(step, suite)]
            gate_names = [step['name'] for step in lane if step['name'] in GATES]
            for consumer in gate_names:
                prefix = before(lane, consumer)
                script = next(step['run'] for step in lane if step['name'] == consumer)
                if consumer in ('Gate publication on ordered member outage, WebSocket recovery and restart',
                                'Verify packaged CLI and SDK across two outbound-only NATs'):
                    self.assertTrue(any(step.get('uses', '').startswith('actions/setup-go@') and
                                        step['with']['go-version'] == '1.27.2' for step in prefix))
                    setup = next(step for step in prefix
                                 if step.get('name') == 'Prime and verify offline Go SDK dependencies')
                    self.assertEqual(setup['working-directory'], 'go-shellmcp')
                    self.assertIn('for consumer in "$consumers/online" "$consumers/offline"', setup['run'])
                    self.assertIn('cp go.sum "$consumer/go.sum"', setup['run'])
                    self.assertIn('cd "$consumers/online" && GOWORK=off go list -deps -mod=mod .', setup['run'])
                    self.assertIn('cd "$consumers/offline" && GOWORK=off GOPROXY=off go list -deps -mod=mod .', setup['run'])
                    self.assertIn('git diff --exit-code -- go.mod go.sum', setup['run'])
                    self.assertIn('GOWORK=off GOPROXY=off go list -deps', setup['run'])
                    self.assertIn('./examples/paired-stdio/main.go', setup['run'])
                    self.assertIn('replace github.com/megamen32/gptadmin/go-shellmcp => %s', setup['run'])
                    self.assertIn('go list -deps -mod=mod .', setup['run'])
                    self.assertTrue(any('GOMODCACHE=$RUNNER_TEMP/gptadmin-go-mod' in
                                        step.get('run','') for step in prefix))
                    if '--nat' in script:
                        self.assertIn('GOMODCACHE="$GOMODCACHE"', script)
                if consumer in ('Gate publication on ordered member outage, WebSocket recovery and restart',
                                'Verify ordered task transport isolation',
                                'Gate publication on ordered writer restart recovery',
                                'Gate publication on rolling upgrade from the previous published Node',
                                'Verify packaged CLI and SDK across two outbound-only NATs'):
                    self.assertTrue(any('nginx-light iproute2 iptables socat' in
                                        step.get('run','') for step in prefix))
                if 'gptadmin-ordered-browser' in script:
                    producer = next(step['run'] for step in prefix if 'gptadmin-ordered-browser' in step.get('run',''))
                    for part in ('python3 -m venv "$venv"', "playwright==1.61.0",
                                 'PLAYWRIGHT_BROWSERS_PATH="$venv/browser"', 'install --with-deps chromium --only-shell'):
                        self.assertIn(part, producer)
                if 'gptadmin-oauth-venv' in script:
                    producer = next(step for step in prefix if 'gptadmin-oauth-venv' in step.get('run', ''))
                    self.assertTrue(active(producer, suite))
                    for part in ('python3 -m venv "$venv"', "playwright==1.61.0",
                                 'install --with-deps chromium --only-shell'):
                        self.assertIn(part, producer['run'])
                if 'rustup run 1.96.1 cargo install' in script:
                    self.assertTrue(any('rustup toolchain install 1.96.1 --profile minimal' in
                                        step.get('run','') for step in prefix))

    def test_acceptance_verifies_exact_attempt_archive_before_and_after(self):
        steps=self.jobs['node-runtime-acceptance']['steps']
        download=next(step for step in steps if step.get('uses','').startswith('actions/download-artifact@'))
        self.assertEqual(download['with']['pattern'], 'gptadmin-node-linux-amd64-${{ github.sha }}-*')
        self.assertIn('tools/ci_newest_artifacts.py gptadmin-node-linux-amd64 ', steps[steps.index(download)+1]['run'])
        receipt=next(step for step in steps if step.get('name')=='Verify the exact Node package before runtime acceptance')
        final=next(step for step in steps if step.get('name')=='Verify the accepted Node package is unchanged')
        self.assertLess(steps.index(download),steps.index(receipt))
        self.assertLess(steps.index(receipt),min(steps.index(s) for s in steps if s.get('name') in GATES))
        self.assertGreater(steps.index(final),max(steps.index(s) for s in steps if s.get('name') in GATES))
        upload=next(step for step in steps if step.get('uses','').startswith('actions/upload-artifact@'))
        self.assertGreater(steps.index(upload),steps.index(final))
        self.assertIn('${{ matrix.suite }}-${{ github.sha }}-${{ github.run_attempt }}',upload['with']['name'])
        gate=self.jobs['ci-gate']['steps']
        self.assertTrue(any(step.get('name')=='Verify all Linux Node gates exercised the exact immutable archive' for step in gate))

class NodeAcceptanceReceiptTests(unittest.TestCase):
    source = 'a' * 40
    checksum = 'b' * 64
    run_id = 123
    attempt = 2
    version = 1273

    def stage(self, directory):
        for suite in SUITES:
            artifact = directory / f'node-acceptance-{suite}-{self.source}-{self.attempt}'
            artifact.mkdir()
            (artifact / f'{suite}.json').write_text(json.dumps(acceptance.expected_receipt(
                self.source, self.run_id, self.attempt, self.version, suite, self.checksum)))

    def test_receipts_fail_closed_on_wrong_digest_attempt_missing_or_extra(self):
        for fault in (None, 'digest', 'attempt', 'missing', 'extra', 'duplicate-field'):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as root:
                directory=Path(root); self.stage(directory)
                path=directory / f'node-acceptance-general-{self.source}-{self.attempt}' / 'general.json'
                if fault == 'missing': path.unlink()
                elif fault == 'extra': (path.parent / 'extra').touch()
                elif fault == 'duplicate-field': path.write_text(path.read_text().replace('{','{"suite":"other",',1))
                elif fault:
                    value=json.loads(path.read_text())
                    value['archive_sha256' if fault=='digest' else 'attempt']='c'*64 if fault=='digest' else 1
                    path.write_text(json.dumps(value))
                action=lambda: acceptance.require_receipts(directory,self.source,self.run_id,self.attempt,self.version,self.checksum)
                if fault is None: action()
                else:
                    with self.assertRaises((ValueError, FileNotFoundError)): action()

    def test_rerun_of_failed_jobs_takes_each_artifact_from_its_newest_attempt(self):
        with tempfile.TemporaryDirectory() as root:
            directory=Path(root); self.stage(directory)
            def check(attempt): acceptance.require_receipts(directory,self.source,self.run_id,attempt,self.version,self.checksum)
            check(5)                       # attempts 3 to 5 re-ran other jobs only
            with self.assertRaises(ValueError): check(1)
            rerun=directory/f'node-acceptance-general-{self.source}-4'; rerun.mkdir()
            def receipt(attempt,checksum):
                (rerun/'general.json').write_text(json.dumps(acceptance.expected_receipt(
                    self.source,self.run_id,attempt,self.version,'general',checksum)))
            receipt(4,self.checksum); check(5)
            for wrong in ((2,self.checksum),(4,'c'*64)):
                receipt(*wrong)
                with self.assertRaises(ValueError): check(5)

    def test_packages_are_taken_from_their_newest_attempts(self):
        with tempfile.TemporaryDirectory() as root:
            made=Path(root)/'made'
            for name,attempt in (('one',1),('one',3),('two',2)):
                folder=made/f'{name}-{self.source}-{attempt}'; folder.mkdir(parents=True)
                (folder/f'{name}.tar.gz').write_text(str(attempt))
            def take(output,attempt,*names):
                return subprocess.run([sys.executable,str(ROOT/'tools/ci_newest_artifacts.py'),*names,'--directory',str(made),
                    '--source',self.source,'--attempt',str(attempt),'--output',str(Path(root)/output)],capture_output=True,timeout=10).returncode
            self.assertNotEqual(take('future',2,'one','two'),0)
            self.assertNotEqual(take('missing',3,'one','two','three'),0)
            self.assertNotEqual(take('unknown',3,'one'),0)
            self.assertEqual(take('ok',3,'one','two'),0)
            self.assertEqual([(Path(root)/'ok'/f'{n}.tar.gz').read_text() for n in ('one','two')],['3','2'])

    def test_real_archive_receipts_bind_verified_bytes_and_detect_replacement(self):
        from test_node_release_publisher import package
        with tempfile.TemporaryDirectory() as root:
            directory=Path(root)
            archive=package(directory, git_commit=self.source, build_version=self.version)
            original=acceptance.archive_digest(archive,self.source,self.version)
            receipts=directory/'receipts'; receipts.mkdir()
            def run(action,suite=None):
                args=[sys.executable,str(ROOT/'tools/ci_node_acceptance.py'),action,'--archive',str(archive),
                      '--source',self.source,'--run-id',str(self.run_id),'--attempt',str(self.attempt),
                      '--version',str(self.version),'--receipts',str(receipts if suite is None else receipts/f'node-acceptance-{suite}-{self.source}-{self.attempt}')]
                if suite: args += ['--suite',suite]
                return subprocess.run(args,capture_output=True,timeout=10).returncode
            for suite in SUITES:
                self.assertEqual(run('record',suite),0)
                self.assertEqual(run('unchanged',suite),0)
            self.assertEqual(run('all'),0)
            # The replacement is structurally valid with a fresh sidecar and
            # the same source/version, but differs from the accepted bytes.
            package(directory,git_commit=self.source,build_version=self.version,fixture_revision='different')
            self.assertNotEqual(acceptance.archive_digest(archive,self.source,self.version),original)
            self.assertNotEqual(run('unchanged','general'),0)
            self.assertNotEqual(run('all'),0)

    def test_publisher_requires_exact_suite_and_aggregate_step(self):
        run={'name':'Public Product CI','path':publisher.WORKFLOW_PATH,'head_sha':self.source,
             'event':'push','head_branch':'main','status':'completed','conclusion':'success','run_attempt':self.attempt}
        def job(name,steps):
            return {'name':name,'run_id':self.run_id,'head_sha':self.source,'run_attempt':self.attempt,
                    'status':'completed','conclusion':'success','steps':[{'name':step,'status':'completed','conclusion':'success'} for step in steps]}
        for fault in (None,'missing','previous-attempt','skipped-check','missing-attestation','failed-attestation'):
            with self.subTest(fault=fault):
                jobs=[job(f'Release bundles ({pair})',[publisher.CI_RELEASE_LIFECYCLE] if pair=='linux_amd64' else []) for pair in publisher.CI_RELEASE_PAIRS]
                jobs.extend(job(name,publisher.CI_NODE_RUNTIME_STEPS) for name in publisher.CI_NODE_RUNTIME_JOB_NAMES)
                jobs.append(job('Public product CI gate',[publisher.CI_NODE_ATTESTATION_STEP]))
                if fault=='missing': jobs.pop(-2)
                elif fault=='previous-attempt': jobs[-2]['run_attempt']-=1
                elif fault=='skipped-check': jobs[-2]['steps'][0]['conclusion']='skipped'
                elif fault=='missing-attestation': jobs[-1]['steps'].clear()
                elif fault=='failed-attestation': jobs[-1]['steps'][0]['conclusion']='failure'
                action=lambda: publisher.verify_ci_release_artifacts(publisher.REPOSITORY,self.source,self.run_id,self.attempt,_state={'run':run,'jobs':jobs})
                if fault is None: action()
                else:
                    with self.assertRaises(ValueError): action()

if __name__ == '__main__': unittest.main()
