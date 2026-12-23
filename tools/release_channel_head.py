"""Opt-in channel-head publication contract; no production store is configured."""
from datetime import datetime
import re


REPOSITORY = 'megamen32/gptadmin_opensource'


def _identity_valid(repository, channel, version, tag, source):
    if (repository != REPOSITORY or channel not in ('stable', 'fleet')
            or type(version) is not int or version <= 0
            or not isinstance(source, str) or not re.fullmatch('[0-9a-f]{40}', source)):
        return False
    expected = f'v{version}' if channel == 'fleet' else f'node-v{version}-{source[:12]}'
    return tag == expected


def _valid(row, repository, channel):
    return (isinstance(row, dict) and row.get('repository') == repository
            and row.get('channel') == channel
            and _identity_valid(repository, channel, row.get('version'), row.get('tag'), row.get('source'))
            and type(row.get('generation')) is int and row['generation'] >= 1
            and (row.get('state') == 'pending'
                 or (row.get('state') == 'confirmed'
                     and type(row.get('confirmed_at')) is int
                     and type(row.get('fresh_until')) is int
                     and 0 <= row['confirmed_at'] < row['fresh_until'])))


def pending_state(previous, repository, channel, version, tag, source):
    if not _identity_valid(repository, channel, version, tag, source):
        raise ValueError('invalid channel publication identity')
    if previous is not None and (not _valid(previous, repository, channel)
                                 or previous['state'] != 'confirmed'
                                 or version <= previous['version']):
        raise ValueError('channel publication already pending, malformed, or nonmonotonic')
    return {'state': 'pending', 'repository': repository, 'channel': channel,
            'generation': 1 if previous is None else previous['generation'] + 1,
            'version': version, 'tag': tag, 'source': source}


def confirmed_state(pending, receipt, now, fresh_until):
    if (not _valid(pending, pending['repository'], pending['channel'])
            or pending['state'] != 'pending' or not isinstance(receipt, dict)
            or receipt.get('tag_name') != pending['tag'] or receipt.get('draft') is not False
            or receipt.get('prerelease') is not False
            or type(now) is not int or type(fresh_until) is not int or not 0 <= now < fresh_until):
        raise ValueError('channel publication not confirmed')
    try:
        datetime.strptime(receipt['published_at'], '%Y-%m-%dT%H:%M:%SZ')
    except (KeyError, ValueError, TypeError) as error:
        raise ValueError('channel publication time not confirmed') from error
    return pending | {'state': 'confirmed', 'confirmed_at': now, 'fresh_until': fresh_until}


def node_selection_receipt(pending, receipt, verified_assets):
    """Project already-checked native asset metadata into an ordered row.

    Selection metadata is separate from the small head. This is not a new
    authority check: confirm has already verified the full publication closure.
    """
    assets = []
    for asset in verified_assets:
        name, digest, size = asset['name'], asset.get('digest'), asset.get('size')
        if (re.fullmatch(r'bezhands-full-linux-(amd64|arm64)\.tar\.gz', name)
                and isinstance(digest, str) and re.fullmatch(r'sha256:[0-9a-f]{64}', digest)
                and type(size) is int and 0 < size <= 128 * 1024**2):
            assets.append({'name': name, 'digest': digest, 'size': size,
                           'browser_download_url': 'https://github.com/' + pending['repository']
                           + '/releases/download/' + pending['tag'] + '/' + name})
    return {'tag_name': pending['tag'], 'name': 'Bez Hands ' + pending['tag'],
            'draft': False, 'prerelease': False, 'published_at': receipt['published_at'],
            'assets': sorted(assets, key=lambda a: a['name'])}


def observation(row, repository, channel, now):
    if (not _valid(row, repository, channel) or row['state'] != 'confirmed'
            or not row['confirmed_at'] <= now < row['fresh_until']):
        return None
    return {'channel': channel, 'version': row['version'], 'fresh_until': row['fresh_until'],
            'authoritative': True}


class Producer:
    """Store adapter must be authority-owned, durable, and use linearizable CAS.

    Before activating, the deployment must reconcile existing history and fence
    every writer. A failed operation stays pending until inspected; no timeout
    restores the old head. Call confirm only after checking the actual tag.
    """

    def __init__(self, store, *, now, validity_seconds):
        if type(validity_seconds) is not int or validity_seconds <= 0:
            raise ValueError('invalid head validity')
        self.store, self.now, self.validity_seconds = store, now, validity_seconds

    def begin(self, repository, channel, version, tag, source):
        prior = self.store.read(repository, channel)
        pending = pending_state(prior, repository, channel, version, tag, source)
        if not self.store.compare_and_swap(repository, channel, prior, pending):
            raise ValueError('channel head changed before publication')
        return pending

    def confirm(self, pending, receipt, assets, asset_matches):
        names = {path.name for path in assets}
        remote = receipt.get('assets') if isinstance(receipt, dict) else None
        if (not names or len(names) != len(assets) or not isinstance(remote, list)
                or len(remote) != len(assets)
                or not all(isinstance(asset, dict) and isinstance(asset.get('name'), str) for asset in remote)):
            raise ValueError('channel publication asset closure not confirmed')
        by_name = {asset['name']: asset for asset in remote}
        if set(by_name) != names or not all(asset_matches(by_name[path.name], path) for path in assets):
            raise ValueError('channel publication asset closure not confirmed')
        now = self.now()
        confirmed = confirmed_state(pending, receipt, now, now + self.validity_seconds)
        confirmed['release'] = node_selection_receipt(pending, receipt, remote)
        if not self.store.compare_and_swap(pending['repository'], pending['channel'], pending, confirmed):
            raise ValueError('channel head changed before confirmation')

    def observe(self, repository, channel):
        return observation(self.store.read(repository, channel), repository, channel, self.now())
