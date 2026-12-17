"""Fleet update channel: selection rule, node setting and the skip-the-wait command."""
import json
import os
import subprocess
import sys
import time
import unittest
import urllib.error
from io import BytesIO
from pathlib import Path
from unittest.mock import patch

from scripts import gptadmin_node_autoupdate as update

ROOT = Path(__file__).resolve().parents[1]
MANAGE = ROOT / 'scripts' / 'gptadmin_node_manage.py'


def node_release(tag, **changes):
    name = 'gptadmin-node-linux-amd64.tar.gz'
    value = {'tag_name': tag, 'published_at': '2026-10-12T00:00:00Z', 'draft': False,
             'prerelease': False,
             'assets': [{'name': name, 'size': 100, 'digest': 'sha256:' + '2' * 64,
                         'browser_download_url': 'https://github.com/' + update.REPOSITORY
                                                  + '/releases/download/' + tag + '/' + name}]}
    value.update(changes)
    return value


def full_release(version, title=None, **changes):
    tag = 'v' + str(version)
    name = 'gptadmin-node-linux-amd64.tar.gz'
    value = {'tag_name': tag, 'name': title or ('Bez Hands ' + tag),
             'published_at': '2026-12-15T00:00:00Z', 'draft': False, 'prerelease': False,
             'assets': [{'name': name, 'size': 100, 'digest': 'sha256:' + '1' * 64,
                         'browser_download_url': 'https://github.com/' + update.REPOSITORY
                                                  + '/releases/download/' + tag + '/' + name}]}
    value.update(changes)
    return value


def matrix(version, commit='f' * 40, sha='a' * 64, size=None):
    """The real release-matrix shape: node packages live under node_artifacts
    and carry no size field."""
    entry = {'file': 'gptadmin-node-linux-amd64.tar.gz', 'platform': 'linux',
             'arch': 'amd64', 'sha256': sha}
    if size is not None:
        entry['size'] = size
    return {'schema': 'gptadmin.release-matrix/v2', 'build_version': version,
            'git_commit': commit,
            'artifacts': [{'file': 'gptadmin-ubuntu-x64-full.tar.gz', 'sha256': 'c' * 64,
                           'size': 78930709}],
            'node_artifacts': [entry]}


class FleetChannelTableTests(unittest.TestCase):
    def test_channel_table_ships_stable_and_fleet_with_repository_and_rule(self):
        self.assertEqual(set(update.CHANNELS), {'stable', 'fleet'})
        for channel in update.CHANNELS.values():
            self.assertEqual(channel['repository'], update.REPOSITORY)
            self.assertTrue(channel.get('rule'))
        self.assertNotEqual(update.CHANNELS['stable']['rule'],
                            update.CHANNELS['fleet']['rule'])

    def test_node_setting_names_the_channel_and_defaults_to_stable(self):
        self.assertEqual(update.validate_config({'enabled': True, 'names': ['a'],
                                                 'channel': 'fleet'}), ['a'])
        self.assertEqual(update.validate_config({'enabled': True, 'names': ['a'],
                                                 'channel': 'stable'}), ['a'])
        self.assertEqual(update.validate_config({'enabled': True, 'names': ['a']}), ['a'])
        for value in ['beta', '', 123, None, ['fleet']]:
            with self.subTest(channel=value):
                with self.assertRaises(ValueError):
                    update.validate_config({'enabled': True, 'names': ['a'],
                                            'channel': value})


class FleetSelectionRuleTests(unittest.TestCase):
    def test_fleet_channel_picks_the_published_stable_full_release_over_node_tags(self):
        rows = [node_release('node-v1248-' + '2' * 12),
                full_release(1248),
                full_release(1247, 'GPTAdmin v1247')]
        release, asset, version = update.select_full_release(rows, 'amd64')
        self.assertEqual(release['tag_name'], 'v1248')
        self.assertEqual(version, 1248)
        self.assertEqual(asset['browser_download_url'],
                         'https://github.com/' + update.REPOSITORY
                         + '/releases/download/v1248/gptadmin-node-linux-amd64.tar.gz')

    def test_fleet_channel_ignores_drafts_prereleases_and_unrelated_titles(self):
        rows = [full_release(1249, draft=True),
                full_release(1250, 'Something else v1250', prerelease=True),
                full_release(1251, 'Bez Hands dev'),
                dict(full_release(1252), name='Bare v1252'),
                full_release(1248),
                node_release('node-v1247-' + '3' * 12)]
        release, _, version = update.select_full_release(rows, 'amd64')
        self.assertEqual((release['tag_name'], version), ('v1248', 1248))

    def test_fleet_channel_enforces_the_same_asset_checks_as_stable(self):
        good = full_release(1248)
        for field, value in [('name', 'gptadmin-node-linux-arm64.tar.gz'),
                             ('size', 129 * 1024 ** 2),
                             ('browser_download_url', 'https://github.com/other/repo/x'),
                             ('digest', 'sha256:no')]:
            with self.subTest(field=field):
                row = full_release(1248)
                row['assets'][0][field] = value
                with self.assertRaises(ValueError):
                    update.select_full_release([row], 'amd64')
        with self.assertRaises(ValueError):
            update.select_full_release([good], 'riscv')
        with self.assertRaises(ValueError):
            update.select_full_release([good] * (update.MAX_PUBLIC_NODE_RELEASES + 1), 'amd64')
        with self.assertRaises(RuntimeError):
            update.select_full_release([node_release('node-v1248-' + '2' * 12)], 'amd64')

    def test_full_release_identity_binds_tag_to_matrix_source_and_package_digest(self):
        with patch.object(update, 'get', return_value=json.dumps(matrix(1248)).encode()) as get:
            commit, sha, size = update.full_release_identity('v1248', 1248, 'amd64',
                                                             time.monotonic() + 30)
        self.assertEqual((commit, sha, size), ('f' * 40, 'a' * 64, None))
        self.assertTrue(get.call_args.args[0].endswith(
            '/releases/download/v1248/gptadmin-release-matrix.json'))
        for broken in [matrix(1247), dict(matrix(1248), schema='other/v1'),
                       dict(matrix(1248), git_commit='short'),
                       dict(matrix(1248), node_artifacts=[]),
                       dict(matrix(1248), node_artifacts=[dict(matrix(1248)['node_artifacts'][0],
                                                               sha256='no')]),
                       dict(matrix(1248), node_artifacts=[dict(matrix(1248)['node_artifacts'][0],
                                                               size=-1)])]:
            with self.subTest(matrix=broken.get('build_version') or broken.get('schema')):
                with patch.object(update, 'get', return_value=json.dumps(broken).encode()):
                    with self.assertRaises(ValueError):
                        update.full_release_identity('v1248', 1248, 'amd64',
                                                     time.monotonic() + 30)


class FleetFallbackWiringTests(unittest.TestCase):
    def test_fleet_rest_selection_returns_matrix_bound_release_and_asset(self):
        rows = json.dumps([full_release(1248)]).encode()
        with patch.object(update, 'get_release_index', return_value=rows), \
             patch.object(update, 'full_release_identity',
                          return_value=('f' * 40, '1' * 64, None)):
            release, asset, source, used = update.select_release_with_fallback(
                'amd64', time.monotonic() + 30, channel='fleet')
        self.assertFalse(used)
        self.assertEqual((release['tag_name'], release['build_version']),
                         ('v1248', 1248))
        self.assertEqual(source, 'f' * 40)
        self.assertEqual(asset['digest'], 'sha256:' + '1' * 64)
        # The release index keeps the authoritative asset size; the matrix
        # node_artifacts carry no size.
        self.assertEqual(asset['size'], 100)

    def test_channel_selection_rejects_an_unknown_channel_name(self):
        with self.assertRaisesRegex(ValueError, 'unknown Node update channel'):
            update.select_release_with_fallback('amd64', time.monotonic() + 30,
                                                channel='beta')

    def test_fleet_rest_selection_refuses_when_index_and_matrix_disagree(self):
        rows = json.dumps([full_release(1248)]).encode()
        with patch.object(update, 'get_release_index', return_value=rows), \
             patch.object(update, 'full_release_identity',
                          return_value=('f' * 40, 'b' * 64, None)):
            with self.assertRaisesRegex(ValueError, 'disagree'):
                update.select_release_with_fallback(
                    'amd64', time.monotonic() + 30, channel=update.CHANNELS['fleet'])

    def test_rate_limited_fleet_selection_falls_back_to_the_public_feed(self):
        api_error = urllib.error.HTTPError(update.API, 403, 'rate limit exceeded', {},
                                           BytesIO(b'API rate limit exceeded'))
        ns = 'http://www.w3.org/2005/Atom'
        feed = (f'<feed xmlns="{ns}">'
                f'<entry><id>tag:github.com,2008:Repository/1/v1248</id>'
                f'<title>Bez Hands v1248</title>'
                f'<updated>2026-12-15T00:00:00Z</updated></entry>'
                f'<entry><id>tag:github.com,2008:Repository/1/node-v1248-{"2" * 12}</id>'
                f'<updated>2026-12-15T00:00:00Z</updated></entry></feed>').encode()
        with patch.object(update, 'get', side_effect=[api_error, feed]) as get, \
             patch.object(update, 'full_release_identity',
                          return_value=('f' * 40, 'a' * 64, None)):
            release, asset, source, used = update.select_release_with_fallback(
                'amd64', time.monotonic() + 30, channel='fleet')
        self.assertTrue(used)
        self.assertEqual((release['tag_name'], release['build_version']),
                         ('v1248', 1248))
        self.assertEqual(source, 'f' * 40)
        self.assertEqual(asset['digest'], 'sha256:' + 'a' * 64)
        self.assertIsNone(asset['size'])
        self.assertTrue(asset['browser_download_url'].endswith(
            '/releases/download/v1248/gptadmin-node-linux-amd64.tar.gz'))
        self.assertFalse(any('api.github.com' in call.args[0]
                             for call in get.call_args_list[1:]))

    def test_rate_limited_fleet_selection_without_an_accepted_full_release_fails_closed(self):
        api_error = urllib.error.HTTPError(update.API, 403, 'rate limit exceeded', {},
                                           BytesIO(b'API rate limit exceeded'))
        ns = 'http://www.w3.org/2005/Atom'
        feed = (f'<feed xmlns="{ns}">'
                f'<entry><id>tag:github.com,2008:Repository/1/node-v1248-{"2" * 12}</id>'
                f'<updated>2026-12-15T00:00:00Z</updated></entry></feed>').encode()
        with patch.object(update, 'get', side_effect=[api_error, feed]):
            with self.assertRaises(RuntimeError):
                update.select_release_with_fallback(
                    'amd64', time.monotonic() + 30, channel=update.CHANNELS['fleet'])


class SkipTheWaitCommandTests(unittest.TestCase):
    def test_update_without_package_runs_the_timer_updater_not_a_usage_error(self):
        result = subprocess.run([sys.executable, str(MANAGE), 'update'],
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                timeout=60, cwd=str(ROOT), env=dict(os.environ))
        self.assertNotEqual(result.returncode, 2)
        self.assertNotIn(b'--package', result.stderr)
        if os.geteuid() != 0:
            # The failure must come from the fleet updater the timer runs,
            # not from the manager's own argument parser.
            self.assertIn(b'root is required for the existing native Node manager',
                          result.stderr)

    def test_update_with_package_keeps_the_exact_package_contract(self):
        result = subprocess.run([sys.executable, str(MANAGE),
                                 'update', '--package', '/nonexistent.tar.gz'],
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                timeout=60, cwd=str(ROOT), env=dict(os.environ))
        self.assertEqual(result.returncode, 3)
        self.assertIn(b'root is required for /opt/gptadmin-node', result.stderr)

    def test_update_without_package_refuses_an_explicit_single_instance(self):
        from scripts import gptadmin_node_manage as manage
        with self.assertRaisesRegex(manage.UsageError, 'enrolled'):
            manage.run_channel_update(type('A', (), {'name': 'primary'})())


if __name__ == '__main__':
    unittest.main()
