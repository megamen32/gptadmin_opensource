import subprocess
import sys
import tempfile
import unittest
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from threading import Barrier

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'tools'))
from release_channel_head import Producer, REPOSITORY, pending_state
from local_channel_head_fixture import LocalHeadStore
sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'scripts'))
from gptadmin_node_autoupdate import select_ordered_channel_successor


class LocalTransport(unittest.TestCase):
    def test_pending_restart_race_and_confirm(self):
        with tempfile.TemporaryDirectory() as name:
            repo = Path(name) / 'channel.git'
            subprocess.run(['git', 'init', '--bare', '-q', str(repo)], check=True)
            a, b = LocalHeadStore(repo), LocalHeadStore(repo)
            barrier = Barrier(2)

            def begin(store, version):
                pending = pending_state(None, REPOSITORY, 'fleet', version, f'v{version}', 'a' * 40)
                barrier.wait(timeout=5)
                return pending if store.compare_and_swap(REPOSITORY, 'fleet', None, pending) else None

            with ThreadPoolExecutor(2) as pool:
                one, two = pool.submit(begin, a, 1250), pool.submit(begin, b, 1251)
                won = [row for row in (one.result(), two.result()) if row]
            self.assertEqual(len(won), 1)
            producer = Producer(LocalHeadStore(repo), now=lambda: 10, validity_seconds=10)
            self.assertIsNone(producer.observe(REPOSITORY, 'fleet'))
            self.assertIsNone(producer.observe(REPOSITORY, 'stable'))
            self.assertFalse(a.compare_and_swap(REPOSITORY, 'fleet', None, won[0]))
            with self.assertRaises(ValueError):
                producer.begin(REPOSITORY, 'fleet', 1252, 'v1252', 'b' * 40)
            asset = repo.parent / 'test.bin'
            asset.write_bytes(b'local fixture asset')
            receipt = {'tag_name': won[0]['tag'], 'draft': False, 'prerelease': False,
                       'published_at': '2026-12-19T11:00:00Z', 'assets': [{'name': asset.name}]}

            def matches(row, path):
                return row['name'] == path.name and path.read_bytes() == b'local fixture asset'

            with self.assertRaises(ValueError):
                producer.confirm(won[0], receipt, [asset], lambda *_: False)
            with self.assertRaises(ValueError):
                producer.confirm(won[0], receipt | {'tag_name': 'v999'}, [asset], matches)
            self.assertIsNone(producer.observe(REPOSITORY, 'fleet'))
            producer.confirm(won[0], receipt, [asset], matches)
            self.assertEqual(LocalHeadStore(repo).read(REPOSITORY, 'fleet')['state'], 'confirmed')
            self.assertEqual(producer.observe(REPOSITORY, 'fleet')['version'], won[0]['version'])
            late = Producer(LocalHeadStore(repo), now=lambda: 20, validity_seconds=10)
            self.assertIsNone(late.observe(REPOSITORY, 'fleet'))
            with self.assertRaises(ValueError):
                producer.confirm(won[0], receipt, [asset], matches)

            store = LocalHeadStore(repo)
            first = store.read_verified_snapshot(REPOSITORY, 'fleet', 10)
            self.assertEqual(len(first['ordered']), 1)
            for version in (1252, 1253):
                pending = producer.begin(REPOSITORY, 'fleet', version, f'v{version}', 'b' * 40)
                self.assertIsNone(store.read_verified_snapshot(REPOSITORY, 'fleet', 10))
                producer.confirm(pending, receipt | {'tag_name': f'v{version}'}, [asset], matches)
            last = LocalHeadStore(repo).read_verified_snapshot(REPOSITORY, 'fleet', 10)
            self.assertTrue(subprocess.run(['git', '--git-dir=' + str(repo), 'merge-base',
                                           '--is-ancestor', first['commit'], last['commit']]).returncode == 0)
            self.assertNotEqual(first['commit'], last['commit'])
            self.assertIsNone(store.read_verified_snapshot(REPOSITORY, 'stable', 10))
            self.assertIsNone(store.read_verified_snapshot(REPOSITORY, 'fleet', 20))
            page = {'channel': 'fleet', 'snapshot': last['commit'], 'complete': True,
                    'page': 1, 'more': False, 'rows': last['ordered']}
            select = lambda pages: select_ordered_channel_successor(
                'fleet', first['ordered'][0], head_version=1253, snapshot=last['commit'],
                order_verified=True, pages=pages)
            self.assertEqual(select([page])['version'], 1252)
            with self.assertRaises(ValueError):
                select([page | {'snapshot': first['commit']}])
            with self.assertRaises(ValueError):
                select([page | {'rows': list(reversed(page['rows']))}])

            # A corrupted head object in this disposable store must not become
            # authoritative. The ref still advances by a normal child commit.
            broken = store._git('hash-object', '-w', '--stdin', data='{').stdout.strip()
            snapshot = store._git('rev-parse', last['commit'] + ':snapshot.json').stdout.strip()
            tree = store._git('mktree', data=(
                f'100644 blob {broken}\thead.json\n'
                f'100644 blob {snapshot}\tsnapshot.json\n')).stdout.strip()
            corrupt = store._git('commit-tree', tree, '-p', last['commit'], '-m', 'Corrupt fixture').stdout.strip()
            store._git('update-ref', 'refs/heads/channel-fleet', corrupt, last['commit'])
            self.assertIsNone(store.read_verified_snapshot(REPOSITORY, 'fleet', 10))

if __name__ == '__main__':
    unittest.main()
