"""Rehearse release state and the read view without publishing or enabling an updater."""
from dataclasses import dataclass
import os
from pathlib import Path
import re
import subprocess
from tempfile import TemporaryDirectory
import time

from .channel_git_repository import ChannelGitRepository, channel_read_response
from .release_channel_head import REPOSITORY, Producer
from .wait_ci_release import Identity, eligible_full_ci_ref, validate_run


CONCURRENCY_GROUP = 'gptadmin-public-full-release'
LANES = {'automatic-node-full': ('stable', 'fleet'), 'manual-full': ('fleet',)}


@dataclass(frozen=True)
class ReleasePreview:
    identity: Identity
    version: int
    lane: str
    node_release: str


def prepare_release_preview(identity, *, version, lane, node_release, run, current_source, verify_artifacts):
    """Match the publication lane and existing exact-run gate, then check artifacts."""
    if (not isinstance(identity, Identity) or type(version) is not int or version <= 0
            or lane not in LANES or node_release not in ('published', 'withheld') or not isinstance(run, dict)):
        raise ValueError('invalid release preview coordinates')
    validate_run(run, identity)
    if run['status'] != 'completed':
        raise ValueError('exact Public Product CI attempt is not complete')
    if current_source != identity.source:
        raise ValueError('verified release source is no longer public main')
    event, branch = run['event'], run['head_branch']
    if (lane == 'automatic-node-full' and (event, branch) != ('push', 'main')
            or lane == 'manual-full' and not eligible_full_ci_ref(event, branch, version)):
        raise ValueError('CI attempt is not eligible for this publication lane')
    # Existing publisher preflight validates manifests, tested assets and the
    # sanitized Source-Commit. A checker that raises cannot create a preview.
    verify_artifacts(identity, version)
    return ReleasePreview(identity, version, lane, node_release)


def _file_git(*args):
    env = {key: value for key, value in os.environ.items() if not key.startswith('GIT_')}
    env.update(GIT_ALLOW_PROTOCOL='file', GIT_TERMINAL_PROMPT='0')
    return subprocess.run(['git', '-c', 'core.hooksPath=/dev/null', *args], env=env,
                          text=True, capture_output=True, check=True, timeout=5).stdout


def _remote_tip(remote_url, ref):
    rows = _file_git('-c', 'protocol.version=2', 'ls-remote', '--exit-code', '--refs',
                     remote_url, ref).splitlines()
    if len(rows) != 1:
        raise ValueError('cannot confirm one exact authoritative channel ref')
    sha, reported_ref = rows[0].split('\t', 1)
    if not re.fullmatch(r'[0-9a-f]{40}', sha) or reported_ref != ref:
        raise ValueError('authoritative channel ref identity differs')
    return sha


def dry_run_channel(scratch_root, remote_path, preview, *, channel):
    """Build pending in an ephemeral clone and test only a local file remote dry-run."""
    if (not isinstance(preview, ReleasePreview) or channel not in LANES[preview.lane]
            or (channel == 'stable' and preview.node_release != 'published')):
        raise ValueError('this publication lane cannot advance that channel')
    root = Path(scratch_root).resolve(strict=True)
    raw = Path(remote_path)
    if raw.is_symlink() or raw.resolve(strict=True).parent != root or not raw.is_dir():
        raise ValueError('a disposable bare remote directly under scratch root is required')
    remote = raw.resolve(strict=True)
    if _file_git('--git-dir=' + str(remote), 'rev-parse', '--is-bare-repository').strip() != 'true':
        raise ValueError('disposable remote must be bare')
    url = remote.as_uri()
    ref = 'refs/heads/channel-' + channel
    tip = _remote_tip(url, ref)
    with TemporaryDirectory(prefix='channel-preview-', dir=root) as work:
        clone = Path(work) / 'candidate.git'
        _file_git('clone', '--no-tags', '--bare', '--single-branch', '--branch',
                  'channel-' + channel, url, str(clone))
        local = ['--git-dir=' + str(clone)]
        if _file_git(*local, 'rev-parse', ref).strip() != tip:
            raise ValueError('authoritative channel ref changed during preview')
        previous = ChannelGitRepository(clone, page_size=20)
        writer = Producer(previous, now=lambda: int(time.time()), validity_seconds=1)
        identity, version = preview.identity, preview.version
        tag = f'v{version}' if channel == 'fleet' else f'node-v{version}-{identity.source[:12]}'
        writer.begin(REPOSITORY, channel, version, tag, identity.source)
        if _file_git(*local, 'rev-parse', ref + '^').strip() != tip:
            raise ValueError('candidate is not a direct child of the observed channel ref')
        _file_git(*local, 'push', '--dry-run', '--porcelain', 'origin', ref + ':' + ref)
        if _remote_tip(url, ref) != tip:
            raise ValueError('authoritative channel ref changed during preview')
    return {'state': 'dry_run', 'channel': channel, 'version': preview.version,
            'fast_forward': True, 'published': False}


def fresh_read_response(authority, path, *, now):
    """Read the actual publisher ref per request; never substitute a stale clone."""
    status, payload = channel_read_response(authority, path, now=now)
    # Negative answers and transient pending both must reach the updater as
    # observed, not linger in an HTTP intermediary after a channel change.
    return status, payload, {'Cache-Control': 'no-store'}
