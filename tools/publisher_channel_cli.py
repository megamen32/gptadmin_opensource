"""Explicit opt-in wiring for an already provisioned local channel authority."""
import os
from pathlib import Path
import time

try:
    from .channel_git_repository import open_publisher_repository
    from .release_channel_head import Producer, REPOSITORY
except ImportError:
    from channel_git_repository import open_publisher_repository
    from release_channel_head import Producer, REPOSITORY


def add_channel_store_argument(parser):
    parser.add_argument('--channel-store', type=Path,
                        help='Use an existing reconciled, owner-controlled bare Git channel store; '
                             'default: no channel publication')


def publisher_channel_head(path, channel):
    if path is None:
        return None
    if not path.is_absolute():
        raise ValueError('channel store must be an absolute operator-controlled path')
    root = path.parent
    for directory in (root, path):
        if directory.is_symlink() or not directory.is_dir():
            raise ValueError('channel store must be an existing real directory')
        state = directory.stat()
        if state.st_uid != os.geteuid() or state.st_mode & 0o022:
            raise ValueError('channel store must not be writable by other users')
    repo = open_publisher_repository(root, {
        'repository': REPOSITORY, 'bare_directory': path.name, 'page_size': 20,
    })
    previous = repo.read(REPOSITORY, channel)
    if previous is None or previous['state'] != 'confirmed':
        raise ValueError('channel store needs reconciled published history and no pending write')
    # Deliberately bounded; stale state is unavailable to the read path. A
    # deployed authority must own freshness renewal independently of this CLI.
    return Producer(repo, now=lambda: int(time.time()), validity_seconds=900)
