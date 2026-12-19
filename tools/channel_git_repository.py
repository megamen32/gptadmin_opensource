"""Local publisher repository adapter. Nothing selects a live authority by default."""
import json
from pathlib import Path
import re
import subprocess

try:
    from .release_channel_head import REPOSITORY, _valid, observation
except ImportError:
    from release_channel_head import REPOSITORY, _valid, observation


def _head_record(row):
    return {key: value for key, value in row.items() if key != 'release'}


class ChannelGitRepository:
    def __init__(self, path, *, page_size):
        self.page_size = page_size
        self.path = path.resolve(strict=True)
        if self._git('rev-parse', '--is-bare-repository').stdout != 'true\n':
            raise ValueError('channel authority expects an existing local bare repository')

    @staticmethod
    def _ref(repository, channel):
        if repository != REPOSITORY or channel not in ('stable', 'fleet'):
            raise ValueError('invalid publisher channel')
        return 'refs/heads/channel-' + channel

    def _git(self, *args, data=None, check=True):
        return subprocess.run(
            ['git', '--git-dir=' + str(self.path), '-c', 'core.fsync=all',
             '-c', 'user.name=Release channel publisher', '-c', 'user.email=release-publisher@localhost',
             '-c', 'commit.gpgsign=false', *args], input=data, text=True,
            capture_output=True, check=check, timeout=5,
        )

    def _at(self, ref, repository, channel):
        result = self._git('rev-parse', '--verify', '--quiet', ref, check=False)
        if result.returncode == 1:
            return None, None, []
        result.check_returncode()
        commit = result.stdout.strip()
        head = json.loads(self._git('show', commit + ':head.json').stdout)
        history = json.loads(self._git('show', commit + ':snapshot.json').stdout)
        if not _valid(head, repository, channel) or not isinstance(history, list):
            raise ValueError('malformed channel snapshot')
        if any(not _valid(row, repository, channel) or row['state'] != 'confirmed' for row in history):
            raise ValueError('malformed snapshot release')
        for previous, following in zip(history, history[1:]):
            if previous['version'] <= following['version'] or previous['generation'] != following['generation'] + 1:
                raise ValueError('unordered or incomplete fixture history')
        if head['generation'] != len(history) + int(head['state'] == 'pending'):
            raise ValueError('incomplete fixture history')
        if head['state'] == 'confirmed' and _head_record(history[0]) != head:
            raise ValueError('head does not match the immutable snapshot')
        if head['state'] == 'pending' and history and head['version'] <= history[0]['version']:
            raise ValueError('pending head does not advance')
        return commit, head, history

    def read(self, repository, channel):
        return self._at(self._ref(repository, channel), repository, channel)[1]

    def read_verified_snapshot(self, repository, channel, now):
        try:
            commit, head, history = self._at(self._ref(repository, channel), repository, channel)
            current = observation(head, repository, channel, now)
            if current is None:
                return None
            return {'commit': commit, 'head': current, 'ordered': history}
        except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError):
            return None

    def probe_head(self, repository, channel, now):
        result = self._git('rev-parse', '--verify', '--quiet', self._ref(repository, channel),
                           check=False)
        if result.returncode == 1:
            return None
        result.check_returncode()
        commit = result.stdout.strip()
        row = json.loads(self._git('show', commit + ':head.json').stdout)
        head = observation(row, repository, channel, now)
        if head is None:
            return None
        return head | {'source': row['source'], 'snapshot': commit, 'order_verified': True}

    def read_ordered_page(self, repository, channel, snapshot, number):
        self._ref(repository, channel)
        # Request this frozen page, not today's branch tip or an entire history.
        row = json.loads(self._git('show', f'{snapshot}:ordered-{number}.json').stdout)
        return row | {'snapshot': snapshot}

    def compare_and_swap(self, repository, channel, expected, replacement):
        ref = self._ref(repository, channel)
        parent, current, previous = self._at(ref, repository, channel)
        if current != expected or not _valid(replacement, repository, channel):
            return False
        state = replacement['state']
        if state == 'pending':
            if ((current is not None and (current['state'] != 'confirmed'
                                          or current['version'] >= replacement['version']))
                    or replacement['generation'] != len(previous) + 1):
                return False
        else:
            if current is None or current['state'] != 'pending' or any(
                replacement.get(key) != current.get(key)
                for key in ('repository', 'channel', 'generation', 'version', 'tag', 'source')
            ):
                return False
            previous = [replacement, *previous]
        entries = []
        chunks = [previous[offset:offset + self.page_size]
                  for offset in range(0, len(previous), self.page_size)]
        pages = [(f'ordered-{i}.json', {'channel': channel, 'complete': True,
                                         'page': i, 'more': i < len(chunks), 'rows': entries})
                 for i, entries in enumerate(chunks, 1)]
        for name, row in [('head.json', _head_record(replacement)), ('snapshot.json', previous), *pages]:
            blob = self._git('hash-object', '-w', '--stdin',
                             data=json.dumps(row, sort_keys=True, separators=(',', ':'))).stdout.strip()
            entries.append(f'100644 blob {blob}\t{name}\n')
        tree = self._git('mktree', data=''.join(entries)).stdout.strip()
        args = ('-p', parent) if parent else ()
        commit = self._git('commit-tree', tree, *args, '-m', 'Publish release channel state').stdout.strip()
        # The candidate is a direct child of the exactly compared parent.
        # update-ref commits that edge if and only if the expected tip still holds.
        return self._git('update-ref', ref, commit, parent or '0' * len(commit), check=False).returncode == 0


def open_publisher_repository(state_root, config):
    """Open an explicitly prepared local bare repository, never a URL or symlink.

    Deployment is responsible for exclusive ownership of the trusted root.
    An absent, wrongly scoped or ambiguous config does not create anything.
    """
    if (not isinstance(config, dict)
            or set(config) != {'repository', 'bare_directory', 'page_size'}
            or config['repository'] != REPOSITORY
            or not isinstance(config['bare_directory'], str)
            or not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_.-]{0,62}\.git', config['bare_directory'])
            or type(config['page_size']) is not int or not 1 <= config['page_size'] <= 20):
        raise ValueError('invalid local release channel repository configuration')
    root = Path(state_root).resolve(strict=True)
    candidate = root / config['bare_directory']
    if (candidate.is_symlink() or not candidate.is_dir()
            or candidate.resolve(strict=True).parent != root):
        raise ValueError('release channel repository is not an existing local directory')
    return ChannelGitRepository(candidate, page_size=config['page_size'])


def channel_read_response(store, path, *, now):
    """Read-only protocol handler; the caller owns the TLS listener and HTTP methods."""
    route = re.fullmatch(
        r'/gptadmin/channel/v1/(stable|fleet)/(head\.json|([0-9a-f]{40})/ordered-([1-9][0-9]{0,5})\.json)', path)
    if route is None:
        return 404, {'error': 'channel_record_not_found'}
    channel, _, snapshot, number = route.groups()
    try:
        if snapshot is None:
            head = store.probe_head(REPOSITORY, channel, now)
            if head is None:
                return 503, {'error': 'channel_head_unavailable'}
            return 200, head | {'repository': REPOSITORY, 'state': 'confirmed'}
        # A Git object can exist while belonging to a different channel or an
        # unpublished losing CAS candidate. Only committed confirmed ancestry
        # of this exact channel is a read path, including during pending.
        scope = store._ref(REPOSITORY, channel)
        belongs = store._git('merge-base', '--is-ancestor', snapshot, scope, check=False)
        if belongs.returncode != 0:
            return 404, {'error': 'channel_snapshot_not_found'}
        committed = json.loads(store._git('show', snapshot + ':head.json').stdout)
        if not _valid(committed, REPOSITORY, channel) or committed['state'] != 'confirmed':
            return 404, {'error': 'channel_snapshot_not_found'}
        page = store.read_ordered_page(REPOSITORY, channel, snapshot, int(number))
        return 200, page | {'repository': REPOSITORY}
    except (OSError, ValueError, TypeError, KeyError, subprocess.SubprocessError):
        return 503, {'error': 'channel_record_unavailable'}
