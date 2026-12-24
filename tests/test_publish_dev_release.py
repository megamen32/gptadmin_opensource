"""Publication of one dev build against a fake GitHub release store."""
import hashlib
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import yaml

from scripts import gptadmin_node_autoupdate as update
from tools import publish_dev_release as publisher

ROOT = Path(__file__).resolve().parents[1]
A, B, C = 'a' * 40, 'b' * 40, 'c' * 40


def row(tag, **changes):
    return {'id': abs(hash(tag)) % 10**9, 'tag_name': tag, 'name': 'Bez Hands ' + tag, 'draft': False,
            'prerelease': '-dev.' in tag, 'published_at': '2026-12-24T00:00:00Z', 'assets': [], **changes}


def dev(version, number, source, **changes):
    return row(f'v{version}-dev.{number}-{source[:12]}', **changes)


class RuleTests(unittest.TestCase):
    def test_number_grows_within_a_version_and_restarts_for_the_next(self):
        rows = [dev(1277, 9, A), dev(1277, 10, B), row('v1276')]
        self.assertEqual(publisher.next_dev_tag(rows, 1277, C), 'v1277-dev.11-' + C[:12])
        self.assertEqual(publisher.next_dev_tag(rows, 1278, C), 'v1278-dev.1-' + C[:12])

    def test_published_source_or_finished_version_needs_no_new_build(self):
        self.assertIsNone(publisher.next_dev_tag([dev(1277, 2, A)], 1277, A))
        self.assertIsNone(publisher.next_dev_tag([row('v1277')], 1277, A))
        self.assertIsNone(publisher.next_dev_tag([row('v1278')], 1277, A))

    def test_only_the_newest_builds_of_an_unfinished_version_stay(self):
        rows = [dev(1277, n, A) for n in (1, 2, 3, 10)] + [dev(1276, 7, B), row('v1276'), row('v1275')]
        self.assertEqual([r['tag_name'] for r in publisher.stale_dev_releases(rows, keep=3)],
                         [dev(1277, 1, A)['tag_name'], dev(1276, 7, B)['tag_name']])


class FakeGitHub:
    def __init__(self, rows, compare='ahead'):
        self.rows, self.compare, self.calls = rows, compare, []

    def __call__(self, *args):
        path = args[1].split('?')[0].replace(f'repos/{publisher.node.REPOSITORY}/', '')
        method = args[args.index('--method') + 1] if '--method' in args else 'GET'
        fields = dict(value.split('=', 1) for flag, value in zip(args, args[1:]) if flag in ('-f', '-F'))
        fields.update({k: v == 'true' for k, v in fields.items() if v in ('true', 'false') and k != 'make_latest'})
        self.calls.append((method, path))
        if path.startswith('compare/'):
            return json.dumps({'status': self.compare}).encode()
        if path.startswith('https://uploads'):
            data = Path(args[args.index('--input') + 1]).read_bytes()
            asset = {'name': args[1].split('name=')[1], 'size': len(data),
                     'digest': 'sha256:' + hashlib.sha256(data).hexdigest()}
            self.release(path.split('/')[-2])['assets'].append(asset)
            return json.dumps(asset).encode()
        if method == 'GET':
            return json.dumps(self.rows).encode()
        if method == 'POST':
            self.rows.insert(0, {'id': 77, 'assets': [], **fields})
            return json.dumps(self.rows[0]).encode()
        if method == 'PATCH':
            self.release(path.split('/')[-1]).update(fields)
            return json.dumps(self.release(path.split('/')[-1])).encode()
        if path.startswith('releases/'):
            self.rows.remove(self.release(path.split('/')[-1]))
        return b''

    def release(self, identity):
        return next(r for r in self.rows if str(r['id']) == identity)


class PublishTests(unittest.TestCase):
    def publish(self, github):
        with tempfile.TemporaryDirectory() as temp:
            for platform in ('linux', 'darwin'):
                for arch in ('amd64', 'arm64'):
                    path = Path(temp) / f'bezhands-full-{platform}-{arch}.tar.gz'
                    path.write_bytes((platform + arch).encode())
                    Path(str(path) + '.sha256').write_text(publisher.node.digest(path) + '  ' + path.name + '\n')
            with patch.object(publisher.node, 'gh', github), \
                    patch.object(publisher.node, 'verify_package', return_value={'build_version': 1277}):
                return publisher.publish(Path(temp), C, 1277)

    def test_published_build_is_selected_by_a_dev_node_and_old_ones_are_removed(self):
        github = FakeGitHub([dev(1277, n, A if n < 4 else B) for n in (4, 3, 2)] + [row('v1276')])
        tag = self.publish(github)
        self.assertEqual(tag, 'v1277-dev.5-' + C[:12])
        chosen = update.select_dev_update(github.rows, 1277, dev(1277, 4, B)['tag_name'])
        self.assertEqual(chosen['tag_name'], tag)
        self.assertEqual({a['name'] for a in chosen['assets']} >= {
            'bezhands-release-matrix.json', 'bezhands-full-linux-amd64.tar.gz'}, True)
        self.assertEqual([r['tag_name'].split('-')[1] for r in github.rows if r['prerelease']],
                         ['dev.5', 'dev.4', 'dev.3'])
        self.assertIn(('DELETE', 'git/refs/tags/' + dev(1277, 2, A)['tag_name']), github.calls)

    def test_source_behind_the_newest_build_is_not_published(self):
        github = FakeGitHub([dev(1277, 4, B)], compare='behind')
        self.assertIsNone(self.publish(github))
        self.assertEqual({method for method, _ in github.calls}, {'GET'})

    def test_draft_of_an_interrupted_run_is_replaced(self):
        github = FakeGitHub([dev(1277, 4, C, draft=True)])
        self.assertEqual(self.publish(github), 'v1277-dev.1-' + C[:12])
        self.assertEqual(len(github.rows), 1)


class WorkflowTests(unittest.TestCase):
    def test_only_a_manual_green_run_of_a_release_branch_may_publish(self):
        jobs = yaml.safe_load((ROOT / '.github/workflows/public-ci.yml').read_text())['jobs']
        self.assertEqual([name for name, job in jobs.items() if 'write' in str(job.get('permissions'))],
                         ['dev-release'])
        job = jobs['dev-release']
        self.assertEqual((job['needs'], job['permissions']), ('ci-gate', {'contents': 'write'}))
        for condition in ("needs.ci-gate.result == 'success'", "github.event_name == 'workflow_dispatch'",
                          "startsWith(github.ref, 'refs/heads/release/')"):
            self.assertIn(condition, job['if'])
        self.assertNotIn('||', job['if'])


if __name__ == '__main__':
    unittest.main()
