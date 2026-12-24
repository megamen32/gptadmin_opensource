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


class AdjacentFleetTests(unittest.TestCase):
    def test_bezhands_release_boundary(self):
        for system in ('linux', 'darwin'):
            def read(url, *args):
                version = int(url.split('/')[-2][1:])
                prefix, role = ('bezhands', 'full')
                self.assertTrue(url.endswith(f'/{prefix}-release-matrix.json'), url)
                return json.dumps({'schema':'gptadmin.release-matrix/v2', 'build_version':version,
                    'git_commit':('a' if version == 1276 else 'b') * 40,
                    'node_artifacts':[{'file':f'{prefix}-{role}-{system}-arm64.tar.gz','sha256':'c'*64}]}).encode()
            with patch.object(update, 'get', side_effect=read), patch.object(update, 'latest_public_full_release_from_atom', return_value=('v1277', 1277)):
                _, asset, source, _ = update.adjacent_fleet_release('arm64', time.monotonic()+5, 1276, 'a'*40, system)
                self.assertEqual(source, 'b'*40)
                self.assertTrue(asset['browser_download_url'].endswith(f'/v1277/bezhands-full-{system}-arm64.tar.gz'))

    def test_current_and_numeric_successor_need_no_history_but_gap_does(self):
        for head in (1260, 1261, 1262):
            feed = f'<feed xmlns="http://www.w3.org/2005/Atom"><entry><id>tag:github.com,2008:Repository/1/v{head}</id><title>Bez Hands v{head}</title><updated>2026-12-20T00:00:00Z</updated></entry></feed>'
            def read(url, *args):
                if url == update.ATOM:
                    return feed.encode()
                if url.endswith('/bezhands-release-matrix.json'):
                    return json.dumps({'schema':'gptadmin.release-matrix/v2', 'build_version':int(url.split('/')[-2][1:]),
                        'git_commit':'a'*40, 'node_artifacts':[{'file':'bezhands-full-linux-amd64.tar.gz','sha256':'b'*64}]}).encode()
                raise RuntimeError('history required')
            with self.subTest(head=head), patch.object(update, 'get', side_effect=read):
                def select():
                    return update.select_release_with_fallback('amd64', time.monotonic()+5, channel='fleet', installed_version=1260, installed_source='a'*40)
                if head == 1262:
                    with self.assertRaisesRegex(RuntimeError, 'history required'):
                        select()
                else:
                    release, asset, source, _ = select()
                    self.assertEqual((release['build_version'], asset['digest'], source), (head,'sha256:'+'b'*64,'a'*40))


def node_release(tag, **changes):
    name = 'bezhands-full-linux-amd64.tar.gz'
    value = {'tag_name': tag, 'published_at': '2026-10-12T00:00:00Z', 'draft': False,
             'prerelease': False,
             'assets': [{'name': name, 'size': 100, 'digest': 'sha256:' + '2' * 64,
                         'browser_download_url': 'https://github.com/' + update.REPOSITORY
                                                  + '/releases/download/' + tag + '/' + name}]}
    value.update(changes)
    return value


def full_release(version, title=None, **changes):
    tag = 'v' + str(version)
    name = 'bezhands-full-linux-amd64.tar.gz'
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
    entry = {'file': 'bezhands-full-linux-amd64.tar.gz', 'platform': 'linux',
             'arch': 'amd64', 'sha256': sha}
    if size is not None:
        entry['size'] = size
    return {'schema': 'gptadmin.release-matrix/v2', 'build_version': version,
            'git_commit': commit,
            'artifacts': [{'file': 'bezhands-ubuntu-x64-full.tar.gz', 'sha256': 'c' * 64,
                           'size': 78930709}],
            'node_artifacts': [entry]}


class FleetChannelTableTests(unittest.TestCase):
    def test_channel_table_ships_every_channel_with_repository_and_rule(self):
        self.assertEqual(set(update.CHANNELS), {'stable', 'fleet', 'dev'})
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
                         + '/releases/download/v1248/bezhands-full-linux-amd64.tar.gz')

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
        for field, value in [('name', 'bezhands-full-linux-arm64.tar.gz'),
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
            '/releases/download/v1248/bezhands-release-matrix.json'))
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
            '/releases/download/v1248/bezhands-full-linux-amd64.tar.gz'))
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




class InstalledNextReleaseTests(unittest.TestCase):
    def assert_check_chooses(self, rows, want_tag, *, rate_limited=False):
        """Run the same --check entry point as the packaged Linux updater."""
        import tempfile
        from contextlib import ExitStack
        from types import SimpleNamespace

        class PackageSelected(Exception):
            pass

        with tempfile.TemporaryDirectory() as temp, ExitStack() as stack:
            root = Path(temp)
            config, manager, state = root / 'config.json', root / 'manager.py', root / 'state'
            config.write_text(json.dumps({'enabled': True, 'names': ['nodeA'], 'channel': 'fleet'}))
            config.chmod(0o600)
            manager.write_text(
                "DEFAULT_LAYOUT = None\n"
                "def active_node_versions(layout, names):\n"
                "    return {'nodeA': {'build_version': 1249, 'git_commit': 'e' * 40}}\n"
                "def host_arch(): return 'amd64'\n"
                "def current_target(layout): return None\n"
            )
            manager.chmod(0o600)
            state.mkdir(mode=0o700)
            original_stat = Path.stat

            def root_stat(path, *args, **kwargs):
                stat = original_stat(path, *args, **kwargs)
                if path in (config, manager, state):
                    return SimpleNamespace(st_uid=0, st_mode=stat.st_mode, st_size=stat.st_size)
                return stat

            for field, value in (('CONFIG', config), ('MANAGER', manager), ('STATE', state)):
                stack.enter_context(patch.object(update, field, value))
            stack.enter_context(patch.object(Path, 'stat', root_stat))
            stack.enter_context(patch.object(sys, 'argv', [str(update.__file__), '--check']))
            stack.enter_context(patch.object(os, 'geteuid', return_value=0))
            stack.enter_context(patch.object(os, 'umask'))
            stack.enter_context(patch.object(subprocess, 'check_output', return_value=b'gptadmin-node@nodeA.service loaded active running\n'))
            identity = stack.enter_context(patch.object(update, 'full_release_identity', return_value=('f' * 40, '1' * 64, None)))

            def get(url, maximum, deadline, destination=None):
                if url == update.ATOM:
                    return b'<feed xmlns="http://www.w3.org/2005/Atom"><entry><id>tag:github.com,2008:Repository/1/v1251</id><title>Bez Hands v1251</title><updated>2026-12-20T00:00:00Z</updated></entry></feed>'
                if url.startswith(update.API + '&page='):
                    if rate_limited:
                        raise urllib.error.HTTPError(url, 403, 'rate limited', {'Retry-After': '60'},
                                                     BytesIO(b'API rate limit exceeded'))
                    return json.dumps(rows).encode()
                if destination is not None:
                    raise PackageSelected(url)
                self.fail(f'unexpected release request: {url}')

            stack.enter_context(patch.object(update, 'get', side_effect=get))
            if rate_limited:
                output = stack.enter_context(patch('builtins.print'))
                update.main()
                value = json.loads(output.call_args.args[0])
                self.assertEqual(value, {'complete': False, 'updated': False, 'deferred': True,
                                         'reason': 'release_index_rate_limited', 'retryable': True,
                                         'retry': 'next_timer', 'retry_after_seconds': 60})
                self.assertFalse((state / 'hold.json').exists())
                self.assertFalse((state / 'last-update.json').exists())
                identity.assert_not_called()
            elif want_tag is None:
                with self.assertRaisesRegex(ValueError, 'exact architecture asset'):
                    update.main()
                identity.assert_not_called()
            else:
                with self.assertRaisesRegex(PackageSelected, '/releases/download/' + want_tag + '/'):
                    update.main()
                self.assertEqual(identity.call_args.args[0], want_tag)

    def test_main_defers_installed_update_on_release_index_rate_limit(self):
        self.assert_check_chooses([], None, rate_limited=True)

    def test_check_selects_immediate_published_successor_even_when_latest_is_newer(self):
        self.assert_check_chooses([full_release(1251), full_release(1249), full_release(1250)], 'v1250')

    def test_check_does_not_skip_successor_with_missing_architecture(self):
        self.assert_check_chooses([full_release(1251), full_release(1250, assets=[]), full_release(1249)], None)

    def test_installed_channel_never_falls_back_to_latest_without_history(self):
        for channel in ('stable', 'fleet'):
            with self.subTest(channel=channel), patch.object(
                    update, 'get_release_index',
                    side_effect=urllib.error.HTTPError(update.API, 403, 'rate limited', {},
                                                       BytesIO(b'rate limit exceeded'))), \
                 patch.object(update, 'latest_public_tag') as latest_node, \
                 patch.object(update, 'latest_public_full_release_from_atom') as latest_fleet:
                with self.assertRaisesRegex(ValueError, 'latest-only fallback'):
                    update.select_release_with_fallback('amd64', time.monotonic() + 30,
                                                        channel=channel, installed_version=1249)
                latest_node.assert_not_called()
                latest_fleet.assert_not_called()

    def test_installed_successor_requires_complete_long_unordered_history(self):
        for channel in ('fleet', 'stable'):
            with self.subTest(channel=channel):
                row = full_release if channel == 'fleet' else lambda v: node_release(f"node-v{v}-{'2' * 12}")
                # Anchor and a later candidate are encountered early; the
                # actual lower successor is published on a much later page.
                rows = [row(1276), row(1273)] + [row(v) for v in range(1, 251)] + [row(1275)]
                deadline = time.monotonic() + 30
                pages = []

                def read(url, limit, received_deadline):
                    self.assertEqual(received_deadline, deadline)
                    self.assertEqual(limit, update.MAX_RELEASE_PAGE_BYTES)
                    page = int(url.rsplit('=', 1)[1])
                    pages.append(page)
                    size = update.RELEASE_PAGE_SIZE
                    return json.dumps(rows[(page - 1) * size:page * size]).encode()

                with patch.object(update, 'get', side_effect=read), \
                     patch.object(update, 'full_release_identity', return_value=('f' * 40, '1' * 64, None)), \
                     patch.object(update, 'resolve_tag', return_value='2' * 40):
                    release, _, _, _ = update.select_release_with_fallback(
                        'amd64', deadline, channel=channel, installed_version=1273)
                    self.assertEqual(release['tag_name'], row(1275)['tag_name'])
                    self.assertEqual(pages, list(range(1, 14)))
                    # Reject overlapping pages even when the selected release
                    # and its installed anchor were already observed.
                    rows.append(row(1273))
                    with self.assertRaisesRegex(ValueError, 'invalid or repeated tags'):
                        update.select_release_with_fallback(
                            'amd64', deadline, channel=channel, installed_version=1273)
                    rows.pop()
                    rows[-1] = None
                    with self.assertRaisesRegex(ValueError, 'invalid public Node release index page'):
                        update.select_release_with_fallback(
                            'amd64', deadline, channel=channel, installed_version=1273)

    def test_bounded_prefix_is_not_complete_history(self):
        full = json.dumps([full_release(1250 - i) for i in range(update.RELEASE_PAGE_SIZE)]).encode()
        with patch.object(update, 'get', return_value=full) as get:
            with self.assertRaisesRegex(ValueError, 'incomplete within its page budget'):
                update.get_release_index(time.monotonic() + 30, require_complete=True)
        self.assertEqual(get.call_count, update.MAX_COMPLETE_RELEASE_PAGES)

    def test_complete_history_never_returns_a_prefix_on_byte_budget_exhaustion(self):
        raw = json.dumps([full_release(1273 + i) for i in range(update.RELEASE_PAGE_SIZE)]).encode()
        with patch.object(update, 'MAX_COMPLETE_RELEASE_INDEX_BYTES', len(raw) - 1), \
             patch.object(update, 'get', return_value=raw) as get:
            with self.assertRaisesRegex(ValueError, 'exceeds byte budget'):
                update.get_release_index(time.monotonic() + 30, require_complete=True)
        self.assertEqual(get.call_count, 1)

    def test_stable_node_tag_rule_keeps_order_and_requires_published_anchor(self):
        rows = [node_release(f"node-v{v}-{'2' * 12}") for v in (1253, 1249, 1251)]
        with patch.object(update, 'get_release_index', return_value=json.dumps(rows).encode()), \
             patch.object(update, 'resolve_tag', return_value='2' * 40):
            release, _, _, _ = update.select_release_with_fallback('amd64', time.monotonic() + 30,
                                                                    installed_version=1249)
            self.assertTrue(release['tag_name'].startswith('node-v1251-'))
            with self.assertRaisesRegex(ValueError, 'absent from the complete published channel'):
                update.select_release_with_fallback('amd64', time.monotonic() + 30, installed_version=1250)


if __name__ == '__main__':
    unittest.main()
