"""GitHub-shaped ref handoff via normal Git protocol, using only disposable file remotes."""
from concurrent.futures import ThreadPoolExecutor
import hashlib
import subprocess
from threading import Barrier

import pytest

from tools.channel_git_repository import ChannelGitRepository
from tools.publish_node_release import asset_matches
from tools.release_channel_head import Producer, REPOSITORY

REF = 'refs/heads/channel-fleet'


def git(repo, *args, check=True):
    return subprocess.run(['git', '--git-dir=' + str(repo), *args], check=check,
                          timeout=5, capture_output=True, text=True)


def checked_fixture(pending, asset):
    asset.write_bytes(f"fixture package for {pending['tag']}".encode())
    metadata = {'name': asset.name, 'size': asset.stat().st_size,
                'digest': 'sha256:' + hashlib.sha256(asset.read_bytes()).hexdigest()}
    receipt = {'tag_name': pending['tag'], 'draft': False, 'prerelease': False,
               'published_at': '2026-01-01T00:00:00Z', 'assets': [metadata]}
    return receipt


def test_two_fetched_publishers_race_with_ordinary_fast_forward_ref_push(tmp_path):
    remote, bootstrap = tmp_path / 'remote.git', tmp_path / 'bootstrap.git'
    for repo in (remote, bootstrap):
        git(repo, 'init', '--bare', str(repo))
    git(remote, 'config', 'receive.denyNonFastForwards', 'true')
    git(remote, 'config', 'receive.denyDeletes', 'true')
    git(bootstrap, 'remote', 'add', 'origin', remote.as_uri())

    def producer(repo):
        return Producer(ChannelGitRepository(repo, page_size=2), now=lambda: 100, validity_seconds=10)

    def push(repo, revision=REF):
        # No force, no plus refspec, no overwriting the remote after rejection.
        return git(repo, 'push', '--porcelain', 'origin', revision + ':' + REF, check=False)

    initial = producer(bootstrap)
    initial_pending = initial.begin(REPOSITORY, 'fleet', 1251, 'v1251', '1' * 40)
    pub = tmp_path / 'bezhands-full-linux-amd64.tar.gz'
    initial.confirm(initial_pending, checked_fixture(initial_pending, pub), [pub], asset_matches)
    assert push(bootstrap).returncode == 0
    base = git(remote, 'rev-parse', REF).stdout.strip()

    jobs = [tmp_path / 'job-a.git', tmp_path / 'job-b.git']
    for repo in jobs:
        subprocess.run(['git', 'clone', '--bare', remote.as_uri(), str(repo)],
                       check=True, timeout=5, capture_output=True)
        git(repo, 'fetch', 'origin', REF)
        assert git(repo, 'rev-parse', 'FETCH_HEAD').stdout.strip() == base
        assert git(repo, 'rev-parse', REF).stdout.strip() == base

    gate = Barrier(2, timeout=5)

    def attempt(repo, version):
        writer = producer(repo)
        pending = writer.begin(REPOSITORY, 'fleet', version, f'v{version}', str(version % 10) * 40)
        candidate = git(repo, 'rev-parse', REF).stdout.strip()
        assert git(repo, 'rev-parse', candidate + '^').stdout.strip() == base
        gate.wait()
        return repo, writer, pending, candidate, push(repo)

    with ThreadPoolExecutor(max_workers=2) as pool:
        futures = [pool.submit(attempt, repo, version) for repo, version in zip(jobs, (1252, 1253))]
        attempts = [task.result() for task in futures]
    winners = [job for job in attempts if job[-1].returncode == 0]
    assert len(winners) == 1
    winner = winners[0]
    loser = next(job for job in attempts if job is not winner)
    assert '[rejected]' in loser[-1].stdout or '[remote rejected]' in loser[-1].stdout
    assert git(remote, 'rev-parse', REF).stdout.strip() == winner[3]
    assert producer(remote).observe(REPOSITORY, 'fleet') is None  # do not advertise old 1251
    assert git(remote, 'cat-file', '-e', loser[3], check=False).returncode != 0 or (
        git(remote, 'merge-base', '--is-ancestor', loser[3], REF, check=False).returncode != 0)

    checked = checked_fixture(winner[2], pub)
    with pytest.raises(ValueError, match='publication not confirmed'):
        winner[1].confirm(winner[2], checked | {'draft': True}, [pub], asset_matches)
    assert producer(remote).observe(REPOSITORY, 'fleet') is None

    winner[1].confirm(winner[2], checked, [pub], asset_matches)
    assert push(winner[0]).returncode == 0
    confirmed = git(remote, 'rev-parse', REF).stdout.strip()
    assert git(remote, 'rev-parse', confirmed + '^').stdout.strip() == winner[3]
    assert producer(remote).observe(REPOSITORY, 'fleet')['version'] == winner[2]['version']

    assert push(loser[0]).returncode != 0
    assert push(winner[0], winner[3]).returncode != 0  # pending replay cannot overwrite confirmed
    assert push(winner[0], confirmed).returncode == 0  # exact confirmed replay is a no-op
    assert git(remote, 'rev-parse', REF).stdout.strip() == confirmed
    advertised = git(loser[0], '-c', 'protocol.version=2', 'ls-remote', '--exit-code',
                     '--refs', 'origin', REF)
    assert advertised.stdout.splitlines() == [confirmed + '\t' + REF]
    assert git(remote, 'rev-parse', '--verify', 'refs/heads/channel-stable', check=False).returncode != 0
