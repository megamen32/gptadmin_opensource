"""Public Python browser provisioning contracts, independent of hosted runners."""
import os
from pathlib import Path
import tempfile
import subprocess
import sys
from types import SimpleNamespace
import unittest
from unittest.mock import patch
import yaml
from tools import ci_test_shards as shards

ROOT = Path(__file__).resolve().parents[1]
OVERLAY = ROOT / '.gitpublic/public/.github/workflows/public-ci.yml'
WORKFLOW = OVERLAY if OVERLAY.is_file() else ROOT / '.github/workflows/public-ci.yml'
FILES = {
    'tests/test_admin_passkey_browser.py',
    'tests/test_custom_gpt_browser_contract.py',
    'tests/test_userscript_autoplay_browser.py',
}

class BrowserSetupTests(unittest.TestCase):
    def test_only_opted_in_browser_shards_need_setup(self):
        for count in (1, 2, 6, 8):
            expected = {shards.shard_for(path, count) for path in FILES}
            for index in range(count):
                self.assertFalse(shards.browser_needed(index, count, '0'))
                self.assertFalse(shards.browser_needed(index, count, ''))
                self.assertEqual(shards.browser_needed(index, count, '1'), index in expected)
        self.assertEqual(set(shards.BROWSER_TEST_FILES), FILES)
        self.assertEqual({i for i in range(6) if shards.browser_needed(i, 6, '1')}, {0, 2, 5})

    def test_workflow_no_unconditional_install_and_explicit_browser_receipt(self):
        jobs = yaml.safe_load(WORKFLOW.read_text())['jobs']
        step = next(s for s in jobs['public-python']['steps'] if 'Public source contract and CLI tests' in s.get('name',''))
        run = step['run']
        self.assertIn('uv sync', run)
        self.assertIn('browser-needed --index "$SHARD" --count "$SHARD_COUNT"', run)
        self.assertIn('if [[ "$needs_browser" == true ]]; then', run)
        self.assertIn('playwright install --with-deps chromium\n', run)
        self.assertNotIn('chromium --only-shell', run)
        self.assertIn('GPTADMIN_CI_BROWSER_EXECUTABLE', run)
        self.assertIn('pw.chromium.launch(', run)
        self.assertIn('--browser-ci', run)
        self.assertIn('GPTADMIN_BROWSER_TESTS', step['env'])
        # Real package browser tests are still mandatory and independent.
        node = jobs.get('node-runtime-acceptance', jobs['node-artifact'])['steps']
        oauth = next(i for i,s in enumerate(node) if 'oauth_onboarding_run.py' in s.get('run',''))
        self.assertIn('install --with-deps chromium --only-shell', node[oauth-1]['run'])
        self.assertEqual(node[oauth-1]['if'], node[oauth]['if'])
        self.assertTrue(any('ordered_mesh.py' in s.get('run','') and '--client-access' in s['run'] for s in node))

    def test_full_check_runs_every_browser_test_and_forbids_skips(self):
        jobs = yaml.safe_load(WORKFLOW.read_text())['jobs']
        job = jobs['browser-acceptance']
        self.assertIn('browser-acceptance', jobs['ci-gate']['needs'])
        self.assertNotIn('continue-on-error', job)
        self.assertLessEqual(job['timeout-minutes'], 15)
        step = job['steps'][-1]
        # The switch is fixed here: a repository variable cannot turn it off.
        self.assertEqual(step['env'], {'GPTADMIN_BROWSER_TESTS': '1'})
        self.assertIn('BROWSER_TEST_FILES', step['run'])
        self.assertIn('--browser-ci', step['run'])
        self.assertIn("assert not skipped", step['run'])

    def test_runtime_contract_rejects_missing_or_unscheduled_browser(self):
        runner = shards.PytestShard(0, 6, browser_ci=True)
        item = SimpleNamespace(nodeid='tests/test_admin_passkey_browser.py::test_case',
                               get_closest_marker=lambda name: True if name=='requires_browser' else None)
        with tempfile.TemporaryDirectory() as root:
            binary = Path(root)/'browser'
            binary.write_text('#!/bin/sh\nexit 0\n')
            binary.chmod(0o700)
            for value, executable, accepted in [('0', str(binary), False), ('1', '', False),
                                                ('1', str(binary)+'.missing', False), ('1', str(binary), True)]:
                with self.subTest(value=value, executable=executable), patch.dict(os.environ,
                          GPTADMIN_BROWSER_TESTS=value,GPTADMIN_CI_BROWSER_EXECUTABLE=executable):
                    if accepted:
                        runner.pytest_runtest_call(item)
                    else:
                        with self.assertRaises(RuntimeError): runner.pytest_runtest_call(item)

    def test_marked_inventory_requires_exact_browser_file_ownership(self):
        runner = shards.PytestShard(0,1,browser_ci=True)
        hook = SimpleNamespace(pytest_deselected=lambda items: None)
        for file in FILES:
            item = SimpleNamespace(nodeid=file+'::test_case',get_closest_marker=lambda name: True)
            runner.pytest_collection_modifyitems(SimpleNamespace(hook=hook),[item])
        for file,marked in [('tests/test_admin_passkey_browser.py',False),('tests/test_future_browser.py',True)]:
            item = SimpleNamespace(nodeid=file+'::test_case',get_closest_marker=lambda name: marked)
            with self.assertRaises(RuntimeError):
                runner.pytest_collection_modifyitems(SimpleNamespace(hook=hook),[item])


def test_real_pytest_admission_preserves_skip_and_fails_before_test_body():
    # A real pytest subprocess verifies hook ordering. Synthetic browser
    # fixture intentionally does not launch a browser: shell provisioning has
    # an independent real Chromium smoke before setting the executable path.
    with tempfile.TemporaryDirectory() as root:
        directory = Path(root)
        (directory/'tests').mkdir()
        (directory/'pytest.ini').write_text('[pytest]\nmarkers = requires_browser: browser test\n')
        (directory/'tests/test_admin_passkey_browser.py').write_text(
            'import os, pytest\nfrom pathlib import Path\n'
            '@pytest.mark.requires_browser\n'
            '@pytest.mark.skipif(os.environ.get("GPTADMIN_BROWSER_TESTS") != "1", reason="opt-in")\n'
            'def test_probe(): Path("body-ran").touch()\n')
        binary = directory/'browser'
        binary.write_text('#!/bin/sh\nexit 0\n')
        binary.chmod(0o700)
        for opt_in, executable, code, body in [('0', '', 0, False),
                ('1', '', 1, False), ('1', str(binary), 0, True)]:
            proc = subprocess.run([sys.executable, str(ROOT/'tools/ci_test_shards.py'), 'pytest',
                '--browser-ci', '--index', '0', '--count', '1', '--', 'tests/', '-q'],
                cwd=directory, env=dict(os.environ, GPTADMIN_BROWSER_TESTS=opt_in,
                                        GPTADMIN_CI_BROWSER_EXECUTABLE=executable,
                                        PYTHONDONTWRITEBYTECODE='1'), capture_output=True, text=True, timeout=30)
            assert proc.returncode == code, proc.stdout + proc.stderr
            assert (directory/'body-ran').exists() == body, proc.stdout
            if opt_in == '0': assert '1 skipped' in proc.stdout
            elif not executable: assert 'lacks verified local browser setup' in proc.stdout

if __name__ == '__main__': unittest.main()
