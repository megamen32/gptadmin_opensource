"""Dev update channel: what a Node installs, and what the other channels still see."""
import contextlib
import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
import urllib.error
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from scripts import gptadmin_node_autoupdate as update

A, B, C, F = ('a' * 40, 'b' * 40, 'c' * 40, 'f' * 40)
DIGEST = '1' * 64


def release(tag, **changes):
    name = 'bezhands-full-linux-amd64.tar.gz'
    return {'tag_name': tag, 'name': 'Bez Hands ' + tag, 'draft': False, 'prerelease': '-dev.' in tag,
            'published_at': '2026-12-24T00:00:00Z',
            'assets': [{'name': name, 'size': 100, 'digest': 'sha256:' + DIGEST, 'browser_download_url':
                        f'https://github.com/{update.REPOSITORY}/releases/download/{tag}/{name}'}], **changes}


def dev(version, number, source, **changes):
    return release(f'v{version}-dev.{number}-{source[:12]}', **changes)


def full(version, **changes):
    return release(f'v{version}', **changes)


class Downloaded(Exception):
    pass


def feed(rows):
    entries = ''.join(f'<entry><id>tag:github.com,2008:Repository/1/{r["tag_name"]}</id><title>{r["name"]}</title></entry>'
                      for r in rows if not r['draft'])
    return f'<feed xmlns="http://www.w3.org/2005/Atom">{entries}</feed>'.encode()


def run_check(rows, version, source, *, channel='dev', receipt=None, matrix_source=None, atom=None, index=True):
    """Run the packaged updater entry point; return the release it chose or its receipt."""
    with tempfile.TemporaryDirectory() as temp, contextlib.ExitStack() as stack:
        root = Path(temp)
        config, manager, state = root / 'config.json', root / 'manager.py', root / 'state'
        config.write_text(json.dumps({'enabled': True, 'names': ['nodeA'], 'channel': channel}))
        config.chmod(0o600)
        manager.write_text(
            'from pathlib import Path\nDEFAULT_LAYOUT = None\n'
            f'def active_node_versions(*_): return {{"nodeA": {{"build_version": {version}, "git_commit": "{source}"}}}}\n'
            'def host_arch(): return "amd64"\n'
            'def current_target(*_): return None\n')
        manager.chmod(0o600)
        state.mkdir(mode=0o700)
        if receipt:
            (state / 'last-update.json').write_text(json.dumps(receipt))
        real_stat = Path.stat

        def root_stat(path, *args, **kwargs):
            stat = real_stat(path, *args, **kwargs)
            owned = path in (config, manager, state)
            return SimpleNamespace(st_uid=0, st_mode=stat.st_mode, st_size=stat.st_size) if owned else stat

        def get(url, maximum, deadline, destination=None):
            if destination is not None:
                raise Downloaded(url.split('/')[-2])
            if url == update.ATOM:
                if atom is None:
                    raise urllib.error.URLError('feed is down')
                return feed(atom)
            if not index and '&page=' in url:
                raise AssertionError('the rate-limited index was read')
            if '&page=' in url:
                page = int(url.rsplit('=', 1)[1]) - 1
                return json.dumps(rows[page * update.RELEASE_PAGE_SIZE:][:update.RELEASE_PAGE_SIZE]).encode()
            tag = url.split('/')[-2]
            short = tag.rsplit('-', 1)[1] if '-dev.' in tag else F[:12]
            commit = matrix_source or next(s for s in (A, B, C, F) if s.startswith(short))
            return json.dumps({'schema': 'gptadmin.release-matrix/v2', 'git_commit': commit,
                               'build_version': int(tag[1:].split('-')[0]),
                               'node_artifacts': [{'file': 'bezhands-full-linux-amd64.tar.gz',
                                                   'sha256': DIGEST}]}).encode()

        output = io.StringIO()
        for field, value in (('CONFIG', config), ('MANAGER', manager), ('STATE', state), ('get', get)):
            stack.enter_context(patch.object(update, field, value))
        stack.enter_context(patch.object(Path, 'stat', root_stat))
        stack.enter_context(patch.object(sys, 'argv', ['updater', '--check']))
        stack.enter_context(patch.object(os, 'geteuid', return_value=0))
        stack.enter_context(patch.object(os, 'umask'))
        stack.enter_context(patch.object(subprocess, 'check_output',
                                         return_value=b'gptadmin-node@nodeA.service loaded active running\n'))
        stack.enter_context(contextlib.redirect_stdout(output))
        try:
            update.main()
        except Downloaded as chosen:
            return str(chosen)
        return json.loads(output.getvalue())


class DevNodeTests(unittest.TestCase):
    def test_final_node_enters_the_next_dev_build(self):
        rows = [dev(1277, 2, B), dev(1277, 1, A), full(1276)]
        self.assertEqual(run_check(rows, 1276, F), rows[0]['tag_name'])

    def test_dev_node_moves_to_the_newer_dev_build_by_number_not_by_text(self):
        rows = [dev(1277, 9, A), dev(1277, 10, B)]
        self.assertEqual(run_check(rows, 1277, A), rows[1]['tag_name'])

    def test_dev_node_moves_to_the_final_release_of_its_number(self):
        self.assertEqual(run_check([full(1277), dev(1277, 4, A)], 1277, A), 'v1277')

    def test_dev_node_remembers_its_build_after_that_release_is_removed(self):
        receipt = {'tag': f'v1277-dev.4-{A[:12]}', 'source': A}
        rows = [dev(1277, 9, B)]
        self.assertEqual(run_check(rows, 1277, A, receipt=receipt), rows[0]['tag_name'])

    def test_current_dev_node_installs_nothing_and_keeps_its_tag(self):
        rows = [dev(1277, 4, A), full(1276)]
        result = run_check(rows, 1277, A)
        self.assertEqual((result['updated'], result['reason'], result['tag']),
                         (False, 'already_current', rows[0]['tag_name']))

    def test_final_or_local_build_is_never_replaced_by_a_dev_build_of_its_number(self):
        self.assertEqual(run_check([dev(1277, 5, A), full(1277)], 1277, F)['updated'], False)
        self.assertEqual(run_check([dev(1277, 5, A)], 1277, C)['updated'], False)

    def test_no_dev_build_yet_is_a_normal_state(self):
        self.assertEqual(run_check([full(1275)], 1276, F)['updated'], False)

    def test_node_stops_at_every_final_release_on_the_way(self):
        rows = [dev(1279, 1, C), full(1278), full(1277), full(1276)]
        self.assertEqual(run_check(rows, 1276, F), 'v1277')
        self.assertEqual(run_check(rows, 1277, F), 'v1278')
        self.assertEqual(run_check(rows, 1278, F), dev(1279, 1, C)['tag_name'])
        self.assertEqual(run_check([dev(1278, 1, C), full(1277), dev(1277, 2, B)], 1277, B), 'v1277')

    def test_node_that_was_off_for_long_reads_the_whole_history(self):
        rows = [dev(1290, 1, C), full(1289), full(1288), full(1278), full(1277), full(1276)]
        self.assertEqual(run_check(rows, 1276, F, atom=rows[:3]), 'v1277')

    def test_long_release_history_does_not_stop_the_channel(self):
        rows = [dev(1277, 1, A)] + [full(n) for n in range(1276, 1100, -1)]
        self.assertEqual(run_check(rows, 1276, F), rows[0]['tag_name'])

    def test_release_whose_matrix_names_another_source_is_refused(self):
        with self.assertRaisesRegex(ValueError, 'source'):
            run_check([dev(1277, 1, A)], 1276, F, matrix_source=C)

    def test_feed_alone_selects_the_build_without_the_rate_limited_index(self):
        rows = [dev(1277, 2, B), dev(1277, 1, A), full(1276)]
        self.assertEqual(run_check([], 1277, A, atom=rows, index=False), rows[0]['tag_name'])
        self.assertEqual(run_check([], 1277, B, atom=rows, index=False)['reason'], 'already_current')
        self.assertEqual(run_check([], 1276, F, atom=[dev(1277, 1, A, name='x'), full(1276)],
                                   index=False)['updated'], False)

    def test_drafts_and_foreign_names_are_ignored(self):
        rows = [dev(1277, 1, A, draft=True), dev(1277, 2, B, prerelease=False), dev(1277, 3, C, name='x'),
                full(1277, prerelease=True)]
        self.assertEqual(run_check(rows, 1276, F)['updated'], False)


class LeavingDevTests(unittest.TestCase):
    RECEIPT = {'tag': f'v1277-dev.4-{A[:12]}', 'source': A}

    def test_node_switched_to_fleet_waits_for_the_final_release(self):
        rows = [dev(1277, 5, B), full(1276)]
        self.assertEqual(run_check(rows, 1277, A, channel='fleet', receipt=self.RECEIPT)['updated'], False)

    def test_node_switched_to_fleet_takes_the_final_release_of_its_number(self):
        rows = [dev(1278, 1, B), full(1277), full(1276)]
        self.assertEqual(run_check(rows, 1277, A, channel='fleet', receipt=self.RECEIPT), 'v1277')


class OtherReadersTests(unittest.TestCase):
    def test_stable_and_fleet_rules_do_not_see_dev_builds(self):
        rows = [dev(1277, 1, A)]
        with self.assertRaisesRegex(RuntimeError, 'no accepted public full release'):
            update.select_full_release(rows, 'amd64')
        with self.assertRaisesRegex(RuntimeError, 'no accepted public Node release'):
            update.select_release(rows, 'amd64')
        self.assertEqual(update.one_published_release([full(1276), *rows], 1276, True), [full(1276)])


if __name__ == '__main__':
    unittest.main()
