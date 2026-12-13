import json
import pathlib
import subprocess
import tempfile
import unittest

CLI = pathlib.Path(__file__).resolve().parents[1] / "scripts" / "retro_status.py"


class StatusCLI(unittest.TestCase):
    def test_bootstrap_preserves_existing_steps_and_history(self):
        with tempfile.TemporaryDirectory() as d:
            path = pathlib.Path(d) / 'plan.md'
            old = '- [ ] **Installer** — #289 in main; publish and verify.'
            path.write_text('# Plan\n\n## Steps\n\n' + old + '\n\n## Worklog\n\n- historical\n')
            result = subprocess.run(['python3', str(CLI), 'bootstrap', str(path)], text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            text = path.read_text()
            self.assertIn('**Installer** — #289 in main; publish and verify.', text)
            self.assertIn('Historical Steps snapshot (not active statuses)', text)
            self.assertEqual(text.count('| Installer |'), 1)
            self.assertIn('- historical', text)

    def test_bad_event_never_changes_plan(self):
        with tempfile.TemporaryDirectory() as d:
            path = pathlib.Path(d) / 'plan.md'
            original = '# Plan\n\n## Steps\n\n## Worklog\n'
            path.write_text(original)
            invalid = {'id': 'bad', 'task': 'x', 'owner': 'lead', 'state': 'waiting', 'stage': 'running', 'link': 'x', 'next': 'wait'}
            result = subprocess.run(['python3', str(CLI), 'apply', str(path)], input=json.dumps(invalid), text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(path.read_text(), original)

    def test_publication_ci_cancellation_is_transition_not_success(self):
        with tempfile.TemporaryDirectory() as d:
            path = pathlib.Path(d) / 'plan.md'
            path.write_text('# Plan\n\n## Steps\n\n## Worklog\n\n- historical\n')
            base = dict(id='old', task='#272', owner='release', state='waiting', stage='private main; public main; CI pending', link='https://example.test/272', next='wait', wake='CI completion')
            def invoke(event):
                result = subprocess.run(['python3', str(CLI), 'apply', str(path)], input=json.dumps(event), text=True, capture_output=True, check=True)
                return json.loads(result.stdout)
            invoke(base)
            changed = dict(base, id='new', stage='old CI cancelled; replacement queued; no deployment')
            self.assertTrue(invoke(changed)['changed'])
            self.assertEqual(invoke(changed), {'changed': False, 'digest_delta': '', 'action': 'none'})
            text = path.read_text()
            self.assertEqual(text.count('| #272 |'), 1)
            self.assertEqual(text.count('<!-- retro-event:new -->'), 1)
            self.assertIn('old CI cancelled; replacement queued; no deployment', text)

    def test_external_events_are_idempotent_and_scoped(self):
        with tempfile.TemporaryDirectory() as d:
            path = pathlib.Path(d) / "plan.md"
            path.write_text("# Plan\n\n## Steps\n\nOld evidence preserved.\n\n## Worklog\n\n- historical\n")
            def apply(event):
                result = subprocess.run(["python3", str(CLI), "apply", str(path)], input=json.dumps(event), text=True, capture_output=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                return json.loads(result.stdout)
            def event(key, task, stage, **kw):
                return dict(id=key, task=task, owner="Lead", state="waiting", stage=stage, link="https://example.test/" + task, next="wait for release", wake="release result", **kw)
            first = apply(event("a", "#289", "private main"))
            self.assertTrue(first["changed"])
            self.assertFalse(apply(event("a", "#289", "private main"))["changed"])
            apply(event("b", "#294", "private main; mirror not published"))
            apply(event("c", "dab3be9a", "candidate rejected", restriction={"kind":"candidate_rejected", "source":"https://example.test/rejection", "scope":"dab3be9a", "condition":"replace candidate"}))
            apply(event("d", "installer", "independent; ready"))
            apply(event("e", "Mac", "restart protected", restriction={"kind":"owner_directive", "source":"https://example.test/owner", "scope":"Mac restart", "condition":"owner approval"}))
            attempted_unhold = event("e2", "Mac", "new observation")
            result = subprocess.run(["python3", str(CLI), "apply", str(path)], input=json.dumps(attempted_unhold), text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            resolved = dict(attempted_unhold, resolution={"source": "https://example.test/approval", "scope": "Mac restart", "condition": "owner approval"})
            self.assertTrue(apply(resolved)["changed"])
            report = event("f", "#405", "checks running")
            self.assertTrue(apply(report)["changed"])
            self.assertFalse(apply(report)["changed"])
            self.assertFalse(apply(dict(report, id="f-again"))["changed"])
            collision = dict(report, stage="different")
            result = subprocess.run(["python3", str(CLI), "apply", str(path)], input=json.dumps(collision), text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            invalid = dict(report, id="bad", state="done")
            result = subprocess.run(["python3", str(CLI), "apply", str(path)], input=json.dumps(invalid), text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            handoff = dict(report, id="handoff", state="done", handoff={"to": "Release owner", "action": "verify publication"})
            self.assertTrue(apply(handoff)["changed"])
            text = path.read_text()
            self.assertEqual(text.count("| #405 |"), 1)
            self.assertEqual(text.count("<!-- retro-event:f -->"), 1)
            self.assertIn("Old evidence preserved.", text)
            self.assertIn("- historical", text)
            self.assertLess(text.index('- historical'), text.index('<!-- retro-event:a -->'))
            self.assertIn("Mac restart", text)
            self.assertIn("independent; ready", text)


if __name__ == "__main__":
    unittest.main()
