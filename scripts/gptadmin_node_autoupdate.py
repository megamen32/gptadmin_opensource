#!/usr/bin/env python3
"""Update explicitly configured managed Node instances from the verified public channel.

From release 1248 on, a host whose manager classifies a local writer plus readers
applies a verified package through one guarded site-upgrade run (readers first
behind the writer drain fence, the writer last) instead of per-instance updates.
An installed 1247 copy of this script does not have that protection: it keeps
updating instances one by one and must not be trusted on such a site.
"""
import argparse
import fcntl
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import shutil
import ssl
import stat
import subprocess
import tempfile
import time
import urllib.parse
import urllib.error
import urllib.request
import xml.etree.ElementTree as ET
from datetime import datetime

REPOSITORY = 'megamen32/gptadmin_opensource'
RELEASE_PAGE_SIZE = 20
MAX_RELEASE_PAGES = 5
MAX_RELEASE_PAGE_BYTES = 2 * 1024**2
MAX_RELEASE_INDEX_BYTES = MAX_RELEASE_PAGES * MAX_RELEASE_PAGE_BYTES
# Installed-node advancement requires the complete unordered history, not the
# legacy newest-release prefix. Bound requests and aggregate bytes separately:
# at most 640 rows scanned, with a short terminal page required for completion.
MAX_COMPLETE_RELEASE_PAGES = 32
MAX_COMPLETE_RELEASE_INDEX_BYTES = 32 * 1024**2
API = 'https://api.github.com/repos/' + REPOSITORY + '/releases?per_page=' + str(RELEASE_PAGE_SIZE)
ATOM = 'https://github.com/' + REPOSITORY + '/releases.atom'
GIT_REPOSITORY = 'https://github.com/' + REPOSITORY + '.git'
MANAGER = Path('/usr/local/lib/gptadmin/gptadmin_node_manage.py')
CONFIG = Path('/etc/gptadmin-node/autoupdate.json')
STATE = Path('/var/lib/gptadmin-node/autoupdate')
HELPER_INSTALL_DIR = Path('/usr/local/lib/gptadmin')
MAX_MANAGED_NODES = 8
RELEASE_SELECTION_BUDGET_SECS = 90
NODE_UPDATE_BUDGET_SECS = 275
UPDATE_FINALIZATION_MARGIN_SECS = 30
MAX_PUBLIC_NODE_RELEASES = 256
SITE_DRY_RUN_TIMEOUT_SECS = 120
# Safe deferred operations back off across timer/process restarts. A cap on
# delay permits periodic retries indefinitely; protected recovery holds never
# enter this state machine. A new accepted source starts a fresh sequence.
RETRY_INITIAL_SECONDS = 600
RETRY_MAX_SECONDS = 21600
SAFE_RETRY_REASONS = frozenset({
    'site_upgrade_plan_refused', 'busy_drain_cancelled_retry_on_next_timer',
    'verified_deadline_rollback', 'verified_deadline_no_replacement',
    'failed_update_restored', 'update_deadline_restored',
})
# A build that failed three times on a node that works without it is skipped:
# it gets one more attempt a day, and any newer build is tried at once.
FAILED_BUILD_ATTEMPTS = 3
FAILED_BUILD_RETRY_SECONDS = 86400
# One update-channel table shipped with the build. It lives inside this
# already-shipped script on purpose: the previously installed manager rejects
# any new package file when verifying a package (manifest package closure), so
# a separate JSON here would break the automatic update chain instead of
# serving it. A channel is a name, a repository and a rule for choosing a
# release: 'stable' is the historical Node-tag behaviour; 'fleet' is the
# published stable full release, chosen by the same rule as the website
# resolver and bound to its source through the release matrix the installer
# already verifies. 'dev' adds the prereleases of the next version,
# v<N>-dev.<k>-<source12>, to the releases 'fleet' reads.
RELEASE_RULE_NODE_TAG = 'newest-node-tag'
RELEASE_RULE_STABLE_FULL_RELEASE = 'newest-stable-full-release'
RELEASE_RULE_DEV_BUILD = 'newest-dev-or-full-release'
CHANNELS = {
    'stable': {'repository': REPOSITORY, 'rule': RELEASE_RULE_NODE_TAG},
    'fleet': {'repository': REPOSITORY, 'rule': RELEASE_RULE_STABLE_FULL_RELEASE},
    'dev': {'repository': REPOSITORY, 'rule': RELEASE_RULE_DEV_BUILD},
}


def select_update_mode(manager, name, runner=None):
    """Only a live inherited primary socket gets the queued writer path."""
    if name != 'primary':
        return 'legacy-drain'
    runner = runner or manager.Runner()
    env = manager.read_installed_env(manager.DEFAULT_LAYOUT, name)
    token = manager.read_admin_token(manager.DEFAULT_LAYOUT, name, env)
    origin = manager.origin_from_env(env)
    return ('socket-primary' if manager.socket_activation_enabled(runner, origin, token)
            else 'legacy-drain')


def record(path, value):
    """Durable intent/disposition before mutation; no power-loss rearming."""
    temp=path.with_name(path.name+'.new-'+str(os.getpid()))
    fd=os.open(temp,os.O_WRONLY|os.O_CREAT|os.O_EXCL|os.O_NOFOLLOW,0o600)
    try:
        with os.fdopen(fd,'w') as stream:
            json.dump(value,stream);stream.write('\n');stream.flush();os.fsync(stream.fileno())
        os.replace(temp,path)
        directory=os.open(path.parent,os.O_RDONLY|os.O_DIRECTORY)
        try:os.fsync(directory)
        finally:os.close(directory)
    finally:
        temp.unlink(missing_ok=True)


def write_hold(receipt):
    """Stop updates over an unproven node; every later timer run proves it again."""
    record(STATE/'hold.json', {**receipt, 'schema': 2})


def installed_helpers():
    """The updater scripts as they are now, to undo what a failed build replaced."""
    return {path: path.read_bytes() for name in ('manage', 'probe', 'autoupdate')
            if (path := HELPER_INSTALL_DIR/('gptadmin_node_'+name+'.py')).is_file()}


def save_helpers(source):
    """Keep them on disk: a killed updater must be able to undo the build too."""
    record(STATE/'helpers-before-update.json', {'source': source, 'files': {
        path.name: data.decode() for path, data in installed_helpers().items()}})


def restore_helpers(source):
    saved = STATE/'helpers-before-update.json'
    if not saved.is_file():
        return
    saved = json.loads(saved.read_text())
    for path, data in installed_helpers().items() if saved['source'] == source else ():
        before = saved['files'].get(path.name)
        if before is not None and data.decode() != before:
            temp = path.with_name(path.name+'.new-'+str(os.getpid()))
            try:
                temp.write_text(before)
                temp.chmod(0o644)
                os.replace(temp, path)
            finally:
                temp.unlink(missing_ok=True)


def settle_failed_update(manager, names, source, tag=None, reason='failed_update_restored'):
    """Continue after a failed update as soon as the node proves what it runs.
    The old release: this build waits for its retry. The new release: it is
    installed after all. Returns the receipt, or None while nothing is proven."""
    try:
        commit = manager.settle_release(manager.DEFAULT_LAYOUT, manager.Runner(), names)
        if not all(live_matches(manager, name, commit) for name in names):
            return None
    except (OSError, ValueError, RuntimeError, KeyError, AttributeError, urllib.error.URLError,
            http.client.HTTPException):
        return None
    if commit == source:
        receipt = {'updated': True, 'complete': True, 'tag': tag, 'source': source, 'instances': names,
                   'verified_instances': names, 'recovered': True}
        try:
            refresh_installed_helpers(manager.current_target(manager.DEFAULT_LAYOUT))
        except (OSError, ValueError, RuntimeError):
            return None
        record(STATE/'last-update.json', receipt)
        clear_retry_state()
    else:
        restore_helpers(source)
        receipt = persist_safe_deferral({'complete': False, 'updated': False, 'deferred': True, 'source': source,
                                         'reason': reason, 'restored_commit': commit}, source)
    if (STATE/'hold.json').exists():
        clear_hold()
    print(json.dumps(receipt, sort_keys=True))
    return receipt


def settle_hold(manager, names):
    """Apply settle_failed_update to the hold of an earlier run of this updater."""
    try:
        hold = json.loads((STATE/'hold.json').read_text())
    except (OSError, ValueError):
        return None
    if (not isinstance(hold, dict) or hold.get('schema') != 2
            or not re.fullmatch(r'[0-9a-f]{40}', str(hold.get('source')))):
        return None
    return settle_failed_update(manager, names, hold['source'], hold.get('tag'))


def clear_hold():
    (STATE/'hold.json').unlink()
    directory=os.open(STATE,os.O_RDONLY|os.O_DIRECTORY)
    try:os.fsync(directory)
    finally:os.close(directory)


def valid_retry_state(value):
    """Pure: only the bounded, versioned safe-deferral schema is accepted."""
    return (isinstance(value, dict)
            and set(value) == {'schema', 'source', 'reason', 'attempt', 'last_attempt_at', 'next_retry_at'}
            and type(value['schema']) is int and value['schema'] == 1
            and isinstance(value['source'], str) and re.fullmatch(r'[0-9a-f]{40}', value['source']) is not None
            and isinstance(value['reason'], str) and value['reason'] in SAFE_RETRY_REASONS
            and type(value['attempt']) is int and 1 <= value['attempt'] <= 2**31-1
            and type(value['last_attempt_at']) is int and value['last_attempt_at'] >= 0
            and type(value['next_retry_at']) is int
            and RETRY_INITIAL_SECONDS <= value['next_retry_at'] - value['last_attempt_at']
            <= max(RETRY_MAX_SECONDS, FAILED_BUILD_RETRY_SECONDS))


def retry_state_after_deferral(previous, source, reason, now):
    """Pure: progress is source-bound, time is an explicit input, delay is capped."""
    attempt = min(previous['attempt'] + 1, 2**31-1) if previous and previous['source'] == source else 1
    delay = min(RETRY_MAX_SECONDS, RETRY_INITIAL_SECONDS * 2**min(attempt-1, 6))
    if reason == 'failed_update_restored' and attempt >= FAILED_BUILD_ATTEMPTS:
        delay = FAILED_BUILD_RETRY_SECONDS
    result = {'schema': 1, 'source': source, 'reason': reason, 'attempt': attempt,
              'last_attempt_at': now, 'next_retry_at': now + delay}
    if not valid_retry_state(result):
        raise ValueError('invalid native retry disposition')
    return result


def retry_is_due(previous, source, now):
    return not previous or previous['source'] != source or now >= previous['next_retry_at']


def read_retry_state():
    path = STATE / 'retry.json'
    if not os.path.lexists(path):
        return None
    st = path.lstat()
    if not stat.S_ISREG(st.st_mode) or st.st_uid != os.geteuid() or st.st_mode & 0o077 or st.st_size > 65536:
        raise RuntimeError('native retry state is not protected')
    try:
        value = json.loads(path.read_text())
    except (OSError, ValueError):
        raise RuntimeError('native retry state is unreadable') from None
    if not valid_retry_state(value):
        raise RuntimeError('native retry state is invalid')
    return value


def retry_status(receipt, retry):
    return {**receipt, 'attempt': retry['attempt'], 'last_attempt_at': retry['last_attempt_at'],
            'next_retry_at': retry['next_retry_at'], 'retryable': True, 'retry': 'next_timer'}


def persist_safe_deferral(receipt, source):
    retry = retry_state_after_deferral(read_retry_state(), source, receipt['reason'], int(time.time()))
    # Retry authority is committed before an in-progress hold can be cleared.
    record(STATE / 'retry.json', retry)
    result = retry_status(receipt, retry)
    record(STATE / 'last-deferred.json', result)
    return result


def clear_retry_state():
    if read_retry_state() is None:
        return
    (STATE / 'retry.json').unlink()
    directory = os.open(STATE, os.O_RDONLY | os.O_DIRECTORY)
    try: os.fsync(directory)
    finally: os.close(directory)


def public_url(url):
    parsed = urllib.parse.urlsplit(url)
    if (parsed.scheme != 'https' or parsed.username or parsed.password or parsed.fragment
            or parsed.port not in (None, 443) or parsed.hostname not in
            ('api.github.com', 'github.com', 'release-assets.githubusercontent.com', 'objects.githubusercontent.com')):
        raise ValueError('unapproved public release URL')


class PublicRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, request, response, code, message, headers, url):
        public_url(url)
        return super().redirect_request(request, response, code, message, headers, url)


class PublicResponseTooLarge(ValueError):
    """The public HTTP response exceeded its explicit byte budget."""


def get(url, maximum, deadline, destination=None):
    public_url(url)
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise RuntimeError('Node automatic update deadline')
    opener = urllib.request.build_opener(PublicRedirect())
    request = urllib.request.Request(url, headers={'User-Agent': 'gptadmin-node-updater/1',
                                                  'Accept': 'application/vnd.github+json' if urllib.parse.urlsplit(url).hostname == 'api.github.com' else 'application/octet-stream'})
    with opener.open(request, timeout=min(20, remaining)) as response:
        if response.status != 200:
            raise RuntimeError('public Node artifact is unavailable')
        h = hashlib.sha256(); size = 0; parts = []
        output = destination.open('xb') if destination is not None else None
        try:
            while True:
                if time.monotonic() >= deadline:
                    raise RuntimeError('Node automatic update deadline')
                block = response.read(65536)
                if not block:
                    break
                size += len(block)
                if size > maximum:
                    raise PublicResponseTooLarge('public Node response exceeds byte budget')
                h.update(block)
                if output is None: parts.append(block)
                else: output.write(block)
        finally:
            if output is not None: output.close()
    return (b''.join(parts) if destination is None else h.hexdigest())


# The repository was renamed on 2026-12-24. GitHub redirects the old name, but its
# release index names every asset with the new one.
REPOSITORY_NAMES = (REPOSITORY, 'megamen32/bezhands')


def published_asset(asset, tag, name):
    """This repository's own release asset under one stable URL."""
    path = '/releases/download/' + tag + '/' + name
    if (asset.get('browser_download_url') not in ['https://github.com/' + repository + path
                                                  for repository in REPOSITORY_NAMES]
            or type(asset.get('size')) is not int or not 0 < asset['size'] <= 128 * 1024**2
            or not re.fullmatch(r'sha256:[0-9a-f]{64}', asset.get('digest', ''))):
        raise ValueError('Node asset URL/digest/size is not authoritative')
    return {**asset, 'browser_download_url': 'https://github.com/' + REPOSITORY + path}


def select_release(releases, arch):
    if arch not in ('amd64', 'arm64') or not isinstance(releases, list) or len(releases) > MAX_PUBLIC_NODE_RELEASES:
        raise ValueError('invalid public Node release index')
    candidates = []
    for entry in releases:
        if entry.get('draft') or entry.get('prerelease'):
            continue
        match = re.fullmatch(r'node-v([1-9][0-9]*)-([0-9a-f]{12})', entry.get('tag_name', ''))
        if match:
            candidates.append((int(match[1]), entry.get('published_at', ''), entry, match[2]))
    if not candidates:
        raise RuntimeError('no accepted public Node release exists')
    _, _, release, short = max(candidates, key=lambda row: row[:2])
    name = 'bezhands-full-linux-' + arch + '.tar.gz'
    matching = [a for a in release.get('assets', []) if a.get('name') == name]
    if len(matching) != 1:
        raise ValueError('accepted Node release lacks exact architecture asset')
    return release, published_asset(matching[0], release['tag_name'], name), short


def full_package_name(platform, arch):
    return f'bezhands-full-{platform}-{arch}.tar.gz'


def full_package_asset(release, arch):
    name = full_package_name('linux', arch)
    matching = [a for a in release.get('assets', []) if a.get('name') == name]
    if len(matching) != 1:
        raise ValueError('accepted Node release lacks exact architecture asset')
    return published_asset(matching[0], release['tag_name'], name)


def select_full_release(releases, arch):
    """'fleet' rule: the newest published stable full release — tag v<N> titled
    'Bez Hands v<N>', neither draft nor prerelease, exactly
    the rule the website download resolver applies — carrying this
    architecture's Node package under the same asset checks as 'stable'."""
    if (arch not in ('amd64', 'arm64') or not isinstance(releases, list)
            or len(releases) > MAX_PUBLIC_NODE_RELEASES):
        raise ValueError('invalid public Node release index')
    candidates = []
    for entry in releases:
        if entry.get('draft') or entry.get('prerelease'):
            continue
        match = re.fullmatch(r'v([1-9][0-9]*)', entry.get('tag_name', ''))
        if match and entry.get('name') == 'Bez Hands v' + match[1]:
            candidates.append((int(match[1]), entry.get('published_at', ''), entry, match[1]))
    if not candidates:
        raise RuntimeError('no accepted public full release exists')
    _, _, release, version = max(candidates, key=lambda row: row[:2])
    return release, full_package_asset(release, arch), int(version)


FINAL_BUILD = float('inf')
DEV_TAG = re.compile(r'v([1-9][0-9]*)-dev\.([1-9][0-9]*)-([0-9a-f]{12})')


def dev_build(tag):
    """(version, number, source12) named by a dev build tag, otherwise None."""
    match = DEV_TAG.fullmatch(tag) if isinstance(tag, str) else None
    return (int(match[1]), int(match[2]), match[3]) if match else None


def dev_channel_order(row):
    """Order of a published release; None for a release outside the dev channel.
    A dev build has the build number of its final release, so the order is the
    pair (version, dev number) and the final release follows its dev builds."""
    tag = row.get('tag_name')
    if not isinstance(tag, str) or row.get('draft') is not False or row.get('name') != 'Bez Hands ' + tag:
        return None
    build = dev_build(tag)
    if build:
        return build[:2] if row.get('prerelease') is True else None
    match = re.fullmatch(r'v([1-9][0-9]*)', tag)
    return (int(match[1]), FINAL_BUILD) if match and row.get('prerelease') is False else None


def installed_dev_tag(tags, version, source):
    """The known dev build tag of the installed source, otherwise None."""
    return next((tag for tag in tags if (build := dev_build(tag))
                 and (build[0], build[2]) == (version, source[:12])), None)


def select_dev_update(rows, version, installed_tag):
    """The next build towards the newest release, or None. A version is compatible
    only with the one before it, so a node stops at every final release on its
    way. An installed source that is no known dev build counts as final: a
    published or local build is never replaced by a dev build of its number."""
    build = dev_build(installed_tag)
    installed = build[:2] if build else (version, FINAL_BUILD)
    newer = [(order, row) for row in rows if (order := dev_channel_order(row)) and order > installed]
    if not newer:
        return None
    target = max(newer, key=lambda item: item[0])
    steps = [item for item in newer if item[0][1] == FINAL_BUILD and item[0][0] < target[0][0]]
    return min(steps or [target], key=lambda item: item[0])[1]


def reaches_installed(rows, version):
    """The list goes back to the installed version, so no release is missing between."""
    return any(order[1] == FINAL_BUILD and order[0] <= version for row in rows if (order := dev_channel_order(row)))


def validate_config(config):
    if not isinstance(config, dict) or config.get('enabled') is not True:
        raise ValueError('Node automatic update is not explicitly enabled')
    names = config.get('names')
    if (not isinstance(names, list) or not 1 <= len(names) <= MAX_MANAGED_NODES or len(set(names)) != len(names)
            or any(not isinstance(n, str) or not re.fullmatch(r'[a-zA-Z0-9_-]{1,128}', n) for n in names)):
        raise ValueError('explicit bounded managed Node names required')
    minimum = config.get('minimum_build_version', 0)
    sources = config.get('minimum_sources', [])
    if type(minimum) is not int or minimum < 0:
        raise ValueError('invalid minimum Node build version')
    if (not isinstance(sources, list) or len(sources) > 8
            or any(not isinstance(source, str) or not re.fullmatch(r'[0-9a-f]{40}', source)
                   for source in sources)
            or len(set(sources)) != len(sources)):
        raise ValueError('invalid minimum Node source baseline')
    channel = config.get('channel', 'stable')
    if (not isinstance(channel, str) or channel not in CHANNELS
            or CHANNELS[channel].get('repository') != REPOSITORY):
        raise ValueError('unknown Node update channel')
    return names


def public_release_disposition(version, baseline_version, baseline_sources, candidate_sha):
    """Pure: why nothing is installed although the public release was read.
    'ahead' — every active Node runs a newer build than the public release.
    'local_build' — the Nodes run the same build version from another source:
    a locally installed repair of the version that was published later.
    The updater never downgrades and never replaces a source with an equal
    build; these states are normal after a local repair and must not fail the
    timer unit (2026-12-12: every run ended in a traceback)."""
    if type(version) is not int or type(baseline_version) is not int:
        return None
    if version < baseline_version:
        return 'ahead'
    if version == baseline_version and set(baseline_sources) != {candidate_sha}:
        return 'local_build'
    return None


def ahead_receipt(version, baseline_version, names, disposition='ahead'):
    """Pure: the terminal receipt of a run that installed nothing."""
    reason = 'node_ahead_of_public_release' if disposition == 'ahead' else 'node_on_local_build_of_release_version'
    return {'updated':False,'complete':True,'reason':reason,
            'public_build':version,'active_build':baseline_version,'instances':names}


def validate_release_freshness(candidate_version, candidate_sha, minimum_version,
                               minimum_sources, deadline=None):
    if (type(candidate_version) is not int or candidate_version < minimum_version
            or not re.fullmatch(r'[0-9a-f]{40}', str(candidate_sha))):
        raise ValueError('public Node release is older than an active Node')
    # Sanitized mirror snapshot mode deliberately rewrites public Git history,
    # so graph ancestry to an installed source is not a valid freshness test.
    # Build versions are monotonic; an equal build is accepted only when every
    # enrolled process already runs this exact source.
    sources = set(minimum_sources)
    if candidate_version == minimum_version and sources != {candidate_sha}:
        raise ValueError('same build version has a different source')


def freshness_baseline(config, live_versions):
    """Keep source pins scoped to their minimum version after nodes advance."""
    configured_version = config.get('minimum_build_version', 0)
    live_version = max((item['build_version'] for item in live_versions.values()), default=0)
    baseline_version = max(configured_version, live_version)
    sources = set(config.get('minimum_sources', [])) if configured_version == baseline_version else set()
    sources.update(item['git_commit'] for item in live_versions.values()
                   if item['build_version'] == baseline_version)
    return baseline_version, sorted(sources)


def resolve_tag(tag, deadline):
    obj = json.loads(get('https://api.github.com/repos/'+REPOSITORY+'/git/ref/tags/'+tag,65536,deadline))['object']
    for _ in range(4):
        sha = obj.get('sha')
        if not isinstance(sha,str) or not re.fullmatch('[0-9a-f]{40}',sha):
            raise ValueError('invalid accepted Node tag')
        if obj.get('type') == 'commit':
            match = re.fullmatch(r'node-v[1-9][0-9]*-([0-9a-f]{12})', tag)
            if not match:
                raise ValueError('invalid accepted Node tag')
            return source_from_public_mirror(sha, match[1], deadline)
        if obj.get('type') != 'tag':raise ValueError('Node tag does not refer to a commit')
        obj=json.loads(get('https://api.github.com/repos/'+REPOSITORY+'/git/tags/'+sha,65536,deadline))['object']
    raise ValueError('unbounded Node tag chain')


def _validate_public_mirror_message(message, mirror_commit, prefix):
    try:
        message_lines = message.decode('utf-8', 'strict').splitlines()
    except UnicodeDecodeError:
        raise ValueError('public Node commit message is not valid UTF-8') from None
    nonempty = [line.strip() for line in message_lines if line.strip()]
    source_lines = [line for line in nonempty if line.startswith('Source-Commit:')]
    source_match = (re.fullmatch(r'Source-Commit: ([0-9a-f]{40})', source_lines[0])
                    if len(source_lines) == 1 else None)
    commit_header = (re.fullmatch(r'From ([0-9a-f]{40}) .+', message_lines[0])
                     if message_lines else None)
    if not mirror_commit.startswith(prefix):
        raise ValueError('public Node mirror commit does not match the release tag prefix')
    if (not commit_header or commit_header[1] != mirror_commit or not source_match
            or nonempty[-1] != source_lines[0]):
        raise ValueError('public Node mirror Source-Commit trailer does not bind the release tag')
    return mirror_commit


def _source_from_public_mirror_git(mirror_commit, prefix, deadline):
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise RuntimeError('Node automatic update deadline')
    with tempfile.TemporaryDirectory(prefix='gptadmin-node-source-') as directory:
        root = Path(directory)
        env = dict(os.environ, GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=os.devnull,
                   GIT_TERMINAL_PROMPT='0', GIT_ALLOW_PROTOCOL='https')
        init = subprocess.run(['git', 'init', '--quiet', str(root)],
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env,
                              timeout=min(20, remaining), check=False)
        if init.returncode:
            raise ValueError('public Node mirror git checkout could not initialize')
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise RuntimeError('Node automatic update deadline')
        fetched = subprocess.run(
            ['git', '-C', str(root), '-c', 'protocol.version=2', 'fetch',
             '--depth=1', GIT_REPOSITORY, mirror_commit],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env,
            timeout=min(20, remaining), check=False)
        if fetched.returncode or len(fetched.stderr) > 8192:
            raise ValueError('public Node mirror git commit could not be fetched')
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise RuntimeError('Node automatic update deadline')
        commit = subprocess.run(
            ['git', '-C', str(root), 'cat-file', 'commit', mirror_commit],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env,
            timeout=min(20, remaining), check=False)
        if commit.returncode or len(commit.stdout) > 128 * 1024:
            raise ValueError('public Node mirror git commit is invalid')
        _, separator, message = commit.stdout.partition(b'\n\n')
        if not separator:
            raise ValueError('public Node mirror git commit has no message boundary')
        message = b'From ' + mirror_commit.encode('ascii') + b' ' + message
        return _validate_public_mirror_message(message, mirror_commit, prefix)


def source_from_public_mirror(mirror_commit, prefix, deadline):
    patch_url = 'https://github.com/' + REPOSITORY + '/commit/' + mirror_commit + '.patch'
    try:
        patch = get(patch_url, 256 * 1024, deadline)
    except PublicResponseTooLarge:
        return _source_from_public_mirror_git(mirror_commit, prefix, deadline)
    except urllib.error.HTTPError as error:
        if error.code != 403:
            raise
        return _source_from_public_mirror_git(mirror_commit, prefix, deadline)
    header, separator, _ = patch.partition(b'\n---\n')
    if not separator:
        raise ValueError('public Node commit patch has no bounded message boundary')
    return _validate_public_mirror_message(header, mirror_commit, prefix)


def _latest_public_tag_ref_metadata(deadline):
    """Resolve the newest immutable Node tag without downloading its source."""
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise RuntimeError('Node automatic update deadline')
    env = dict(os.environ, GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=os.devnull,
               GIT_TERMINAL_PROMPT='0', GIT_ALLOW_PROTOCOL='https')
    try:
        refs = subprocess.run(
            ['git', '-c', 'credential.helper=', '-c', 'protocol.version=2',
             'ls-remote', GIT_REPOSITORY,
             'refs/tags/node-v*', 'refs/tags/node-v*^{}'],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env,
            timeout=min(20, remaining), check=False)
    except (subprocess.TimeoutExpired, OSError):
        raise RuntimeError('public Node release tag lookup failed') from None
    if refs.returncode or len(refs.stdout) > 65536:
        raise RuntimeError('public Node release tag lookup failed')
    try:
        lines = refs.stdout.decode('ascii', 'strict').splitlines()
    except UnicodeDecodeError:
        raise ValueError('public Node release tag response is invalid') from None
    by_tag = {}
    for line in lines:
        match = re.fullmatch(
            r'([0-9a-f]{40})\t(refs/tags/(node-v([1-9][0-9]*)-([0-9a-f]{12}))'
            r'(\^\{\})?)', line)
        if not match:
            raise ValueError('public Node release tag refs are invalid')
        sha, ref, tag, version, prefix, peeled = match.groups()
        entry = by_tag.setdefault(tag, {'version': int(version), 'prefix': prefix})
        kind = 'peeled' if peeled else 'base'
        if kind in entry:
            raise ValueError('public Node release tag refs are ambiguous')
        entry[kind] = sha
    if not by_tag or len(by_tag) > 256:
        raise ValueError('public Node release tag refs are missing or unbounded')
    candidates = []
    for tag, entry in by_tag.items():
        if 'base' not in entry:
            raise ValueError('public Node release tag refs are missing base')
        mirror = entry.get('peeled', entry['base'])
        candidates.append((entry['version'], tag, entry['prefix'], mirror))
    version, tag, prefix, mirror = max(candidates, key=lambda row: (row[0], row[1]))
    return tag, prefix, mirror, version


def latest_public_tag_from_refs(deadline):
    """Fallback to immutable Node tag refs when GitHub's Atom feed omits Node entries."""
    tag, prefix, mirror, version = _latest_public_tag_ref_metadata(deadline)
    return tag, source_from_public_mirror(mirror, prefix, deadline), version


def latest_public_tag(deadline):
    """Resolve the newest published Node release without the rate-limited REST API."""
    feed = get(ATOM, 2 * 1024**2, deadline)
    if b'<!DOCTYPE' in feed.upper() or b'<!ENTITY' in feed.upper():
        raise ValueError('public Node release feed contains a forbidden declaration')
    try:
        root = ET.fromstring(feed)
    except ET.ParseError as error:
        raise ValueError('invalid public Node release feed') from error
    if root.tag != '{http://www.w3.org/2005/Atom}feed':
        raise ValueError('invalid public Node release feed')
    entries = []
    for entry in root.findall('{http://www.w3.org/2005/Atom}entry'):
        identity = entry.findtext('{http://www.w3.org/2005/Atom}id', '')
        updated = entry.findtext('{http://www.w3.org/2005/Atom}updated', '')
        match = re.fullmatch(r'tag:github\.com,[0-9]+:Repository/[0-9]+/(node-v([1-9][0-9]*)-([0-9a-f]{12}))', identity)
        if not match:
            continue
        try:
            published = datetime.fromisoformat(updated.replace('Z', '+00:00')).timestamp()
        except (ValueError, OverflowError):
            raise ValueError('public Node release timestamp is invalid') from None
        entries.append((int(match[2]), published, match[1], match[3]))
    if not entries:
        return latest_public_tag_from_refs(deadline)
    if len(entries) > MAX_PUBLIC_NODE_RELEASES:
        raise ValueError('public Node release feed contains no bounded Node releases')
    version, _, tag, prefix = max(entries, key=lambda row: (row[0], row[1]))
    # A cached Atom feed can still contain Node entries after a newer tag is
    # published. Prefer newer immutable refs, with the same provenance checks.
    ref_tag, ref_prefix, ref_mirror, ref_version = _latest_public_tag_ref_metadata(deadline)
    if ref_version > version:
        return ref_tag, source_from_public_mirror(ref_mirror, ref_prefix, deadline), ref_version
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise RuntimeError('Node automatic update deadline')
    env = dict(os.environ, GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=os.devnull,
               GIT_TERMINAL_PROMPT='0', GIT_ALLOW_PROTOCOL='https')
    try:
        refs = subprocess.run(['git', '-c', 'credential.helper=', '-c', 'protocol.version=2',
                               'ls-remote', GIT_REPOSITORY, 'refs/tags/' + tag,
                               'refs/tags/' + tag + '^{}'],
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env,
                              timeout=min(20, remaining), check=False)
    except (subprocess.TimeoutExpired, OSError):
        raise RuntimeError('public Node release tag lookup failed') from None
    if refs.returncode or len(refs.stdout) > 65536:
        raise RuntimeError('public Node release tag lookup failed')
    try:
        lines = refs.stdout.decode('ascii', 'strict').splitlines()
    except UnicodeDecodeError:
        raise ValueError('public Node release tag response is invalid') from None
    refs_by_name = {}
    for line in lines:
        ref = re.fullmatch(r'([0-9a-f]{40})\t(refs/tags/' + re.escape(tag) + r'(?:\^\{\})?)', line)
        if not ref or ref[2] in refs_by_name:
            raise ValueError('public Node release tag refs are invalid or ambiguous')
        refs_by_name[ref[2]] = ref[1]
    base_ref = 'refs/tags/' + tag
    peeled_ref = base_ref + '^{}'
    if base_ref not in refs_by_name or len(refs_by_name) not in (1, 2):
        raise ValueError('public Node release tag refs are missing or ambiguous')
    mirror_commit = refs_by_name.get(peeled_ref, refs_by_name[base_ref])
    return tag, source_from_public_mirror(mirror_commit, prefix, deadline), version


def checksum_from_asset(raw, filename):
    if not isinstance(raw, bytes) or len(raw) > 256:
        raise ValueError('invalid public Node checksum asset')
    try:
        text = raw.decode('ascii').strip()
    except UnicodeDecodeError:
        raise ValueError('invalid public Node checksum asset') from None
    match = re.fullmatch(r'([0-9a-f]{64})  ' + re.escape(filename), text)
    if not match:
        raise ValueError('public Node checksum asset does not match the package name')
    return match[1]


def full_release_identity(tag, version, arch, deadline, *, platform='linux'):
    """Bind a full release to its source and Node package digest through the
    release matrix that ships in the release and that install.sh and the CLI
    already verify (schema gptadmin.release-matrix/v2). Node packages live in
    its node_artifacts list and carry no size field."""
    build = dev_build(tag)
    if (not (build or re.fullmatch(r'v[1-9][0-9]*', tag)) or type(version) is not int or version < 1):
        raise ValueError('invalid accepted full release')
    url = f'https://github.com/{REPOSITORY}/releases/download/{tag}/bezhands-release-matrix.json'
    matrix = json.loads(get(url, 4 * 1024**2, deadline))
    artifacts = matrix.get('node_artifacts') if isinstance(matrix, dict) else None
    if (not isinstance(matrix, dict) or matrix.get('schema') != 'gptadmin.release-matrix/v2'
            or matrix.get('build_version') != version
            or not re.fullmatch(r'[0-9a-f]{40}', str(matrix.get('git_commit', '')))
            or not isinstance(artifacts, list) or not 0 < len(artifacts) <= 16):
        raise ValueError('full release matrix does not bind its release')
    if build and not matrix['git_commit'].startswith(build[2]):
        raise ValueError('dev build tag names another source than its matrix')
    package = full_package_name(platform, arch)
    matching = [a for a in artifacts if isinstance(a, dict) and a.get('file') == package]
    size = matching[0].get('size') if len(matching) == 1 else None
    if (len(matching) != 1 or not re.fullmatch(r'[0-9a-f]{64}', str(matching[0].get('sha256', '')))
            or size is not None and (type(size) is not int or not 0 < size <= 128 * 1024**2)):
        raise ValueError('full release matrix lacks the exact Node package')
    return matrix['git_commit'], matching[0]['sha256'], size


def latest_public_full_release_from_atom(deadline):
    """Rate-limit fallback: the newest accepted full release in the same feed
    the website resolver and install.sh read, without api.github.com."""
    feed = get(ATOM, 2 * 1024**2, deadline)
    if b'<!DOCTYPE' in feed.upper() or b'<!ENTITY' in feed.upper():
        raise ValueError('public Node release feed contains a forbidden declaration')
    try:
        root = ET.fromstring(feed)
    except ET.ParseError as error:
        raise ValueError('invalid public Node release feed') from error
    if root.tag != '{http://www.w3.org/2005/Atom}feed':
        raise ValueError('invalid public Node release feed')
    entries = []
    for entry in root.findall('{http://www.w3.org/2005/Atom}entry'):
        identity = entry.findtext('{http://www.w3.org/2005/Atom}id', '')
        updated = entry.findtext('{http://www.w3.org/2005/Atom}updated', '')
        match = re.fullmatch(r'tag:github\.com,[0-9]+:Repository/[0-9]+/v([1-9][0-9]*)', identity)
        if not match:
            continue
        title = entry.findtext('{http://www.w3.org/2005/Atom}title', '')
        if title != 'Bez Hands v' + match[1]:
            continue
        try:
            published = datetime.fromisoformat(updated.replace('Z', '+00:00')).timestamp()
        except (ValueError, OverflowError):
            raise ValueError('public Node release timestamp is invalid') from None
        entries.append((int(match[1]), published, 'v' + match[1]))
    if not entries or len(entries) > MAX_PUBLIC_NODE_RELEASES:
        raise RuntimeError('no accepted public full release exists')
    version, _, tag = max(entries, key=lambda row: (row[0], row[1]))
    return tag, version


def safely_deferred_for_busy_node(result):
    """A drain timeout is retryable only when the manager verified cancellation."""
    detail = (result.stdout + result.stderr).decode('utf-8', 'replace')
    return (result.returncode != 0 and ('drain did not reach ready_to_stop' in detail
            or 'drain status timed out; cancellation confirmed; retryable' in detail)
            and 'cancel is unverified' not in detail and 'ROLLBACK ALSO FAILED' not in detail)


def refresh_installed_helpers(verified_root):
    """Keep the host's updater/control scripts on the same verified public package."""
    destination = HELPER_INSTALL_DIR
    for name in ('gptadmin_node_manage.py', 'gptadmin_node_probe.py', 'gptadmin_node_autoupdate.py'):
        source = Path(verified_root) / 'scripts' / name
        if source.is_symlink() or not source.is_file() or source.stat().st_size > 2 * 1024**2:
            raise RuntimeError('verified Node package lacks a bounded updater helper')
        target = destination / name
        if target.is_symlink() or (target.exists() and (target.stat().st_uid != 0 or target.stat().st_mode & 0o022)):
            raise RuntimeError('installed Node updater helper is not protected')
        data = source.read_text(encoding='utf-8')
        temp = target.with_name(target.name + '.new-' + str(os.getpid()))
        fd = os.open(temp, os.O_WRONLY|os.O_CREAT|os.O_EXCL|os.O_NOFOLLOW, 0o644)
        try:
            with os.fdopen(fd,'w',encoding='utf-8') as stream:
                stream.write(data)
                stream.flush()
                # Keep verified helper code readable despite this service's umask 0077.
                os.fchmod(stream.fileno(), 0o644)
                os.fsync(stream.fileno())
            os.replace(temp,target)
            directory=os.open(destination,os.O_RDONLY|os.O_DIRECTORY)
            try:os.fsync(directory)
            finally:os.close(directory)
        finally:
            temp.unlink(missing_ok=True)


def get_release_index(deadline, *, require_complete=False):
    # Keep the legacy 100-release selection window for fresh/latest selection.
    # Installed-node selection requires complete unordered history; a lower
    # successor or overlapping tag can appear on a later page. All pages share
    # the original deadline and incomplete history still fails closed.
    page_budget = MAX_COMPLETE_RELEASE_PAGES if require_complete else MAX_RELEASE_PAGES
    byte_budget = MAX_COMPLETE_RELEASE_INDEX_BYTES if require_complete else MAX_RELEASE_INDEX_BYTES
    releases = []
    total_bytes = 0
    for page in range(1, page_budget + 1):
        url = API + '&page=' + str(page)
        try:
            raw = get(url, MAX_RELEASE_PAGE_BYTES, deadline)
        except http.client.IncompleteRead:
            # Retry only this page, once, within the same overall deadline.
            raw = get(url, MAX_RELEASE_PAGE_BYTES, deadline)
        total_bytes += len(raw)
        if total_bytes > byte_budget:
            raise ValueError('public Node release index exceeds byte budget')
        entries = json.loads(raw)
        if (not isinstance(entries, list) or len(entries) > RELEASE_PAGE_SIZE
                or any(not isinstance(entry, dict) for entry in entries)):
            raise ValueError('invalid public Node release index page')
        releases.extend(entries)
        if len(entries) < RELEASE_PAGE_SIZE:
            break
    else:
        if require_complete:
            raise ValueError('published Node release index is incomplete within its page budget')
    if require_complete:
        validate_complete_release_rows(releases)
    return json.dumps(releases, ensure_ascii=False, separators=(',', ':')).encode('utf-8')


def validate_complete_release_rows(releases):
    """Reject malformed or overlapping pages before selecting an installed step."""
    tags = [entry.get('tag_name') for entry in releases]
    if any(not isinstance(tag, str) or not tag for tag in tags) or len(set(tags)) != len(tags):
        raise ValueError('published Node release index contains invalid or repeated tags')


def release_from_immutable_tag(tag, source, version, arch, deadline):
    if (not isinstance(tag, str)
            or not re.fullmatch(r'node-v[1-9][0-9]*-[0-9a-f]{12}', tag)
            or type(version) is not int or version < 1
            or not re.fullmatch(r'[0-9a-f]{40}', str(source))):
        raise ValueError('invalid immutable Node release fallback')
    name = 'bezhands-full-linux-' + arch + '.tar.gz'
    url = 'https://github.com/' + REPOSITORY + '/releases/download/' + tag + '/' + name
    checksum_url = url + '.sha256'
    checksum = checksum_from_asset(get(checksum_url, 256, deadline), name)
    return ({'tag_name': tag, 'build_version': version},
            {'name': name, 'browser_download_url': url,
             'digest': 'sha256:' + checksum, 'size': None}, source, True)


def one_published_release(releases, installed_version, fleet):
    """Choose one published step before checking any architecture assets."""
    if type(installed_version) is not int or installed_version < 1:
        raise ValueError('installed Node release identity is unavailable')
    candidates = {}
    pattern = r'v([1-9][0-9]*)' if fleet else r'node-v([1-9][0-9]*)-[0-9a-f]{12}'
    for row in releases:
        if row.get('draft') or row.get('prerelease'):
            continue
        match = re.fullmatch(pattern, row['tag_name'])
        if not match:
            continue
        if fleet and row.get('name') != 'Bez Hands v' + match[1]:
            continue
        if row.get('draft') is not False or row.get('prerelease') is not False or not row.get('published_at'):
            raise ValueError('installed Node channel has an unverifiable release publication')
        candidates.setdefault(int(match[1]), []).append(row)
    if not candidates:
        raise ValueError('installed Node channel has no published release')
    newer = [version for version in candidates if version > installed_version]
    if newer and installed_version not in candidates:
        raise ValueError('installed Node release is absent from the complete published channel index')
    selected = min(newer) if newer else max(candidates)
    if len(candidates[selected]) != 1 or len(candidates.get(installed_version, [])) > 1:
        raise ValueError('installed Node channel has an ambiguous published release version')
    return candidates[selected]


def channel_update_availability(channel, installed_version, now, observation):
    """Compare only an externally verified, fresh head of this exact channel."""
    if (channel not in CHANNELS or not isinstance(observation, dict)
            or observation.get('authoritative') is not True
            or observation.get('channel') != channel
            or type(observation.get('fresh_until')) is not int
            or observation['fresh_until'] <= now
            or type(observation.get('version')) is not int
            or observation['version'] < installed_version):
        return 'unknown'
    return 'current' if observation['version'] == installed_version else 'newer'


def plan_channel_update(channel, installed_version, now, check_head, select_successor):
    """Prototype adapter; check_head must validate provenance before returning evidence.

    select_successor must use the authoritative complete history of this channel.
    A head identifies availability only; it is never an install target.
    No production provider is wired until publication can prove this head.
    """
    try:
        observation = check_head()
    except OSError:
        return 'unknown', None
    availability = channel_update_availability(channel, installed_version, now, observation)
    if availability != 'newer':
        return availability, None
    return 'update', select_successor()


def _ordered_channel_identity(channel, row):
    if (not isinstance(row, dict) or type(row.get('version')) is not int
            or row['version'] <= 0 or not isinstance(row.get('source'), str)
            or not re.fullmatch(r'[0-9a-f]{40}', row['source'])):
        raise ValueError('malformed ordered channel release identity')
    version, source = row['version'], row['source']
    tag = f'v{version}' if channel == 'fleet' else f'node-v{version}-{source[:12]}'
    return version, source, tag


def select_ordered_channel_successor(channel, installed, *, head_version, snapshot,
                                     order_verified, pages):
    """Stop only at a complete page including the exact verified installed source.

    A caller must first validate a canonical provider's guarantee that this
    snapshot enumerates this channel without omissions in strictly descending
    version order. Neither GitHub /releases nor Atom provides that guarantee.
    """
    if (channel not in CHANNELS or order_verified is not True
            or not isinstance(snapshot, str) or not snapshot
            or type(head_version) is not int):
        raise ValueError('unverified ordered channel history')
    installed_version, installed_source, _ = _ordered_channel_identity(channel, installed)
    if head_version <= installed_version:
        raise ValueError('ordered channel history requires a newer verified head')
    previous_version = candidate = None
    for page_number, page in enumerate(pages, 1):
        if (not isinstance(page, dict) or page.get('channel') != channel
                or page.get('snapshot') != snapshot or page.get('complete') is not True
                or type(page.get('page')) is not int or page['page'] != page_number
                or type(page.get('more')) is not bool
                or not isinstance(page.get('rows'), list) or not page['rows']):
            raise ValueError('invalid ordered channel page boundary')
        anchor = False
        for row in page['rows']:
            version, source, tag = _ordered_channel_identity(channel, row)
            if (row.get('tag') != tag
                    or (version != head_version if previous_version is None else version >= previous_version)):
                raise ValueError('ordered channel release identity or order disagrees')
            previous_version = version
            if version > installed_version:
                candidate = row
            elif version == installed_version:
                if source != installed_source:
                    raise ValueError('ordered channel installed source disagrees')
                anchor = True
        if anchor:
            return candidate
        if previous_version < installed_version or page['more'] is False:
            break
    raise ValueError('ordered channel history lacks the verified installed anchor')


class ReleaseIndexDeferred(ValueError):
    """The updater must wait for complete public successor evidence."""

    def __init__(self, retry_after):
        super().__init__('cannot confirm the next published Node release from a latest-only fallback')
        self.retry_after = retry_after


def release_index_deferred_receipt(retry_after):
    result = {'complete': False, 'updated': False, 'deferred': True,
              'reason': 'release_index_rate_limited', 'retryable': True, 'retry': 'next_timer'}
    if isinstance(retry_after, str) and re.fullmatch(r'[0-9]{1,5}', retry_after):
        result['retry_after_seconds'] = int(retry_after)
    return result


def _rate_limited(error):
    if error.code not in (403, 429):
        return False
    if error.code == 429:
        return True
    try:
        body = error.read(4096).lower()
    except Exception:
        return False
    return b'rate limit exceeded' in body


def _shadow_package_identity(release, asset, source):
    return (release['tag_name'], source, asset['name'], asset['digest'],
            asset['size'], asset['browser_download_url'])


def shadow_update_selection(*, channel, installed, arch, now, probe, read_page, reference):
    """Read-only comparison against the complete index, never an update plan.

    The provider authenticates the head, its source, and the complete ordered
    snapshot. Every probe/page call is one observation request (or cache read).
    Reference is the existing complete selector, which may make multiple HTTP
    calls internally; the receipt counts its invocations, not those requests.
    """
    calls = {'probe': 0, 'ordered_pages': 0, 'reference_selector': 0}

    def receipt(status, reason):
        return {'mode': 'shadow', 'status': status, 'reason': reason,
                'calls': calls, 'installed': False}

    def defer(reason):
        return receipt('deferred', reason)

    def deferred_error(error, reason):
        if isinstance(error, ReleaseIndexDeferred):
            return defer('release_index_rate_limited')
        if isinstance(error, urllib.error.HTTPError):
            try:
                if _rate_limited(error):
                    return defer('release_index_rate_limited')
            finally:
                error.close()
        return defer(reason)

    invalid = (OSError, RuntimeError, ValueError, KeyError, TypeError, AttributeError,
               http.client.HTTPException, RecursionError)
    try:
        version, source, _ = _ordered_channel_identity(channel, installed)
        if channel not in CHANNELS:
            return defer('head_unverified')
        calls['probe'] += 1
        head = probe(channel)
        availability = channel_update_availability(channel, version, now, head)
    except invalid as error:
        return deferred_error(error, 'head_unverified')
    if availability == 'unknown' or not isinstance(head.get('source'), str) or not re.fullmatch(
            r'[0-9a-f]{40}', head['source']):
        return defer('head_unverified')
    if availability == 'current':
        return receipt('current', 'verified_head') if head['source'] == source else defer('head_unverified')

    def pages():
        for number in range(1, MAX_RELEASE_PAGES + 1):
            calls['ordered_pages'] += 1
            page = read_page(channel, head['snapshot'], number)
            if (number == 1 and isinstance(page, dict) and isinstance(page.get('rows'), list)
                    and page['rows'] and isinstance(page['rows'][0], dict)
                    and page['rows'][0].get('source') != head['source']):
                raise ValueError('ordered channel head source disagrees with snapshot')
            yield page
            if page['more'] is False:
                return

    try:
        row = select_ordered_channel_successor(
            channel, installed, head_version=head['version'], snapshot=head['snapshot'],
            order_verified=head.get('order_verified'), pages=pages())
        select = select_full_release if channel == 'fleet' else select_release
        release, asset, _ = select([row['release']], arch)
        if release['tag_name'] != row['tag']:
            raise ValueError('ordered channel asset tag differs from successor')
        proposed = _shadow_package_identity(release, asset, row['source'])
    except invalid as error:
        return deferred_error(error, 'successor_unavailable')

    calls['reference_selector'] += 1
    try:
        old_release, old_asset, old_source, used_fallback = reference()
        baseline = _shadow_package_identity(old_release, old_asset, old_source)
    except invalid as error:
        return deferred_error(error, 'reference_unavailable')
    if used_fallback is not False or baseline != proposed:
        return defer('selector_mismatch')
    return receipt('match', 'same_successor')


class _NoChannelRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def _unique_channel_object(pairs):
    row = dict(pairs)
    if len(row) != len(pairs):
        raise ValueError('duplicate key in channel response')
    return row


def _channel_origin(origin, allow_loopback):
    if not isinstance(origin, str) or any(ord(char) < 33 for char in origin):
        raise ValueError('invalid channel authority origin')
    parts = urllib.parse.urlsplit(origin)
    local_test = (allow_loopback is True and parts.scheme == 'http'
                  and parts.hostname == '127.0.0.1' and parts.port is not None)
    if (not parts.hostname or parts.path not in ('', '/') or parts.query or parts.fragment
            or parts.username is not None or parts.password is not None
            or (parts.scheme != 'https' and not local_test)):
        raise ValueError('invalid channel authority origin')
    return origin.rstrip('/')


def _channel_http_get(opener, url, byte_limit, deadline):
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise TimeoutError('channel request budget expired')
    request = urllib.request.Request(url, headers={'Accept': 'application/json',
                                                   'Cache-Control': 'no-cache'})
    with opener.open(request, timeout=min(remaining, 2)) as result:
        if result.status != 200 or result.headers.get_content_type() != 'application/json':
            raise ValueError('channel response requires a single JSON record')
        if (result.headers.get('Transfer-Encoding') is not None
                or result.headers.get('Content-Encoding', 'identity').lower() != 'identity'):
            raise ValueError('unsupported channel response framing')
        headers = result.headers.get_all('Content-Length', [])
        if len(headers) != 1 or not re.fullmatch(r'[0-9]{1,6}', headers[0]):
            raise ValueError('channel response length is not bounded')
        length = int(headers[0])
        if not 0 < length <= byte_limit:
            raise ValueError('channel response exceeds byte budget')
        chunks = bytearray()
        while len(chunks) < length:
            if time.monotonic() >= deadline:
                raise TimeoutError('channel response budget expired')
            chunk = result.read1(min(4096, length - len(chunks)))
            if not chunk:
                raise ValueError('incomplete channel response')
            chunks.extend(chunk)
        if time.monotonic() >= deadline:
            raise TimeoutError('channel response budget expired')
    value = json.loads(chunks, object_pairs_hook=_unique_channel_object)
    if not isinstance(value, dict):
        raise ValueError('channel response must be an object')
    return value


def run_http_update_shadow(*, origin, channel, installed, arch, now, deadline, reference,
                           allow_loopback=False, tls_context=None):
    """Use one explicitly trusted publisher origin, never a generic release feed.

    No CLI or timer selects this adapter. In application, the exact approved
    HTTPS origin must come from the deployment authority, not user input,
    release metadata or a fallback. Only tests can opt into loopback HTTP.
    """
    base = _channel_origin(origin, allow_loopback)
    handlers = [urllib.request.ProxyHandler({}), _NoChannelRedirect()]
    if tls_context is not None:
        if (not isinstance(tls_context, ssl.SSLContext)
                or tls_context.verify_mode != ssl.CERT_REQUIRED or not tls_context.check_hostname):
            raise ValueError('channel TLS must verify certificate and hostname')
        handlers.append(urllib.request.HTTPSHandler(context=tls_context))
    opener = urllib.request.build_opener(*handlers)
    prefix = base + '/gptadmin/channel/v1/'

    def read(request_channel, suffix, byte_limit):
        if request_channel not in CHANNELS:
            raise ValueError('unknown channel pointer scope')
        result = _channel_http_get(opener, prefix + request_channel + '/' + suffix, byte_limit, deadline)
        if result.get('repository') != REPOSITORY or result.get('channel') != request_channel:
            raise ValueError('channel pointer is bound to a different publication scope')
        return result

    def probe(request_channel):
        result = read(request_channel, 'head.json', 4096)
        snapshot = result.get('snapshot')
        if (result.get('state') != 'confirmed' or not isinstance(snapshot, str)
                or not re.fullmatch(r'[0-9a-f]{40}', snapshot)):
            return None
        # The approved publisher serves this protocol, and binds head and
        # immutable ordered pages to this generation over the pinned origin.
        return result | {'authoritative': True, 'order_verified': True}

    def page(request_channel, snapshot, number):
        if (not isinstance(snapshot, str) or not re.fullmatch(r'[0-9a-f]{40}', snapshot)
                or type(number) is not int or not 1 <= number <= MAX_RELEASE_PAGES):
            raise ValueError('invalid ordered channel page locator')
        return read(request_channel, f'{snapshot}/ordered-{number}.json', 64 * 1024)

    return shadow_update_selection(channel=channel, installed=installed, arch=arch, now=now,
                                   probe=probe, read_page=page, reference=reference)


def adjacent_fleet_release(arch, deadline, installed_version, installed_source, platform):
    tag, version = latest_public_full_release_from_atom(deadline)
    # No integer build can be skipped on this edge. Gaps still require history.
    if type(installed_version) is not int or version not in (installed_version, installed_version + 1):
        return None
    anchor = full_release_identity(f'v{installed_version}', installed_version, arch, deadline, platform=platform)
    if anchor[0] != installed_source:
        raise ValueError('installed fleet build differs from published source')
    source, sha, size = anchor if version == installed_version else full_release_identity(
        tag, version, arch, deadline, platform=platform)
    name = full_package_name(platform, arch)
    asset = {'name': name, 'digest': 'sha256:' + sha, 'size': size,
             'browser_download_url': f'https://github.com/{REPOSITORY}/releases/download/{tag}/{name}'}
    return {'tag_name':tag, 'build_version':version, 'assets':[asset]}, asset, source, False


def select_release_with_fallback(arch, deadline, minimum_version=None, channel=None, *, installed_version=None, installed_source=None):
    if isinstance(channel, str):
        if channel not in CHANNELS:
            raise ValueError('unknown Node update channel')
        channel = CHANNELS[channel]
    rule = (channel or CHANNELS['stable']).get('rule')
    fleet = rule == RELEASE_RULE_STABLE_FULL_RELEASE
    if fleet and installed_source is not None:
        adjacent = adjacent_fleet_release(arch, deadline, installed_version, installed_source, 'linux')
        if adjacent:
            return adjacent
    try:
        releases = json.loads(get_release_index(deadline, require_complete=True)
                              if installed_version is not None else get_release_index(deadline))
        if installed_version is not None:
            releases = one_published_release(releases, installed_version, fleet)
        if fleet:
            release, asset, version = select_full_release(releases, arch)
            source, sha, size = full_release_identity(release['tag_name'], version, arch, deadline)
            if asset['digest'] != 'sha256:' + sha or size is not None and asset['size'] != size:
                raise ValueError('release index and release matrix disagree')
            return ({'tag_name': release['tag_name'], 'build_version': version},
                    asset, source, False)
        if rule != RELEASE_RULE_NODE_TAG:
            raise ValueError('unknown update channel release rule')
        release, asset, short = select_release(releases, arch)
        tag_match = re.fullmatch(r'node-v([1-9][0-9]*)-([0-9a-f]{12})',
                                 release['tag_name'])
        version = int(tag_match[1])
        # REST release indexes and Atom are eventually consistent. If their
        # newest candidate is older than a live node, consult immutable refs
        # before refusing the update. The refs path is bounded and verifies the
        # public mirror provenance just like the normal path.
        if installed_version is None and minimum_version is not None and version < minimum_version:
            tag, source, version = latest_public_tag_from_refs(deadline)
            if version < minimum_version:
                raise ValueError('public Node release is older than an active Node')
            return release_from_immutable_tag(tag, source, version, arch, deadline)
        source = resolve_tag(release['tag_name'], deadline)
        if not source.startswith(short):
            raise ValueError('accepted Node tag differs from manifest source prefix')
        return release, asset, source, False
    except urllib.error.HTTPError as error:
        try:
            body = error.read(4096).lower()
        except Exception:
            body = b''
        if error.code != 403 or b'rate limit exceeded' not in body:
            raise
        if installed_version is not None:
            raise ReleaseIndexDeferred(error.headers.get('Retry-After') if error.headers else None) from error
    if fleet:
        tag, version = latest_public_full_release_from_atom(deadline)
        source, sha, size = full_release_identity(tag, version, arch, deadline)
        name = full_package_name('linux', arch)
        return ({'tag_name': tag, 'build_version': version},
                {'name': name, 'size': size, 'digest': 'sha256:' + sha,
                 'browser_download_url': 'https://github.com/' + REPOSITORY
                                         + '/releases/download/' + tag + '/' + name},
                source, True)
    tag, source, version = latest_public_tag(deadline)
    return release_from_immutable_tag(tag, source, version, arch, deadline)


def last_update_tag():
    """The release tag of the previous receipt; an unreadable receipt names none."""
    try:
        receipt = json.loads((STATE/'last-update.json').read_text())
    except (OSError, ValueError):
        return None
    return receipt.get('tag') if isinstance(receipt, dict) else None


def releases_from_atom(deadline):
    """The newest published releases from the feed, which has no hourly limit.
    The REST index allows 60 requests an hour per address: two nodes behind one
    router that read five pages every ten minutes spend them all."""
    feed = get(ATOM, 2 * 1024**2, deadline)
    if b'<!DOCTYPE' in feed.upper() or b'<!ENTITY' in feed.upper():
        raise ValueError('public release feed contains a forbidden declaration')
    try:
        root = ET.fromstring(feed)
    except ET.ParseError as error:
        raise ValueError('invalid public release feed') from error
    space = '{http://www.w3.org/2005/Atom}'
    if root.tag != space + 'feed':
        raise ValueError('invalid public release feed')
    rows = []
    for entry in root.findall(space + 'entry'):
        match = re.fullmatch(r'tag:github\.com,[0-9]+:Repository/[0-9]+/(\S+)', entry.findtext(space + 'id', ''))
        if match:
            rows.append({'tag_name': match[1], 'name': entry.findtext(space + 'title', ''), 'draft': False,
                         'prerelease': dev_build(match[1]) is not None})
    if not rows:
        raise ValueError('public release feed names no release')
    return rows


def dev_channel_release(arch, deadline, channel, version, source, remembered_tag):
    """(installed dev tag, selected release or None). 'fleet' reaches this only
    to leave dev, and then waits for a final release."""
    # The newest releases are enough: dev builds are pruned after publication,
    # and the node remembers the tag of a build that was pruned meanwhile.
    try:
        rows = releases_from_atom(deadline)
    except (OSError, ValueError, http.client.HTTPException):
        try:
            rows = json.loads(get_release_index(deadline))
        except urllib.error.HTTPError as error:
            if _rate_limited(error):
                raise ReleaseIndexDeferred(error.headers.get('Retry-After') if error.headers else None) from error
            raise
    tag = installed_dev_tag([row.get('tag_name') for row in rows] + [remembered_tag], version, source)
    release = select_dev_update([row for row in rows if channel == 'dev' or not dev_build(row.get('tag_name'))],
                                version, tag)
    if release is None:
        return tag, None
    selected = dev_channel_order(release)[0]
    if selected > version + 1 and not reaches_installed(rows, version):
        # A node that was off for long: the feed no longer shows its next step.
        try:
            rows = json.loads(get_release_index(deadline, require_complete=True))
        except urllib.error.HTTPError as error:
            if _rate_limited(error):
                raise ReleaseIndexDeferred(error.headers.get('Retry-After') if error.headers else None) from error
            raise
        release = select_dev_update([row for row in rows if channel == 'dev' or not dev_build(row.get('tag_name'))],
                                    version, tag)
        if release is None:
            raise ValueError('public release feed and index disagree')
        selected = dev_channel_order(release)[0]
    commit, sha, size = full_release_identity(release['tag_name'], selected, arch, deadline)
    if 'assets' in release:
        asset = full_package_asset(release, arch)
        if asset['digest'] != 'sha256:' + sha or size is not None and asset['size'] != size:
            raise ValueError('release index and release matrix disagree')
    else:
        name = full_package_name('linux', arch)
        asset = {'name': name, 'digest': 'sha256:' + sha, 'size': size, 'browser_download_url':
                 f"https://github.com/{REPOSITORY}/releases/download/{release['tag_name']}/{name}"}
    return tag, ({'tag_name': release['tag_name'], 'build_version': selected}, asset, commit, False)


def live_matches(manager, name, source):
    env=manager.read_installed_env(manager.DEFAULT_LAYOUT,name)
    origin=manager.origin_from_env(env)
    status,health=manager.http_json('GET',origin+'/healthz')
    follower_ready = (
        status == 503 and isinstance(health, dict)
        and health.get('role') == 'follower'
        and health.get('replica_ready') is True
        and health.get('baseline_ready') is True
        and isinstance(health.get('leader_id'), str)
        and health['leader_id'] != health.get('node_id')
    )
    if not (200 <= status < 300 or follower_ready):
        return False
    status,version=manager.http_json('GET',origin+'/version')
    return status==200 and isinstance(version,dict) and version.get('git_commit')==source


def confirm_live_matches(manager, name, source, deadline):
    """Allow bounded readiness convergence after a successful native manager run.

    A failed or mismatched read never proves the deployment. The existing
    manager has already verified the new process; keep the hold until a fresh
    matching version/readiness snapshot is observed within the original budget.
    """
    until = min(deadline, time.monotonic() + 10)
    while True:
        try:
            if live_matches(manager, name, source):
                return True
        except (TimeoutError, ConnectionError, urllib.error.URLError):
            pass
        remaining = until - time.monotonic()
        if remaining <= 0:
            return False
        time.sleep(min(0.5, remaining))


def verified_deadline_rollback_receipt(raw, name, target, restored):
    """Accept only the native manager's exact, typed successful rollback proof."""
    if not isinstance(raw, bytes) or len(raw)>65536:
        return None
    try:
        receipt = json.loads(raw)
    except (ValueError, UnicodeError):
        return None
    fields = {'ok', 'command', 'name', 'reason', 'target_commit', 'restored_commit',
              'version_dir', 'rollback_verified'}
    if not isinstance(receipt, dict) or set(receipt) not in (fields, fields | {'mode'}):
        return None
    if 'mode' in receipt and receipt['mode'] != ('socket-primary' if name == 'primary' else 'socket'):
        return None
    if (receipt['ok'] is not False or receipt['command'] != 'update'
            or receipt['name'] != name or receipt['reason'] != 'verified_deadline_rollback'
            or receipt['target_commit'] != target or receipt['restored_commit'] != restored
            or receipt['rollback_verified'] is not True
            or not isinstance(receipt['version_dir'], str)
            or not re.fullmatch(r'[a-zA-Z0-9][a-zA-Z0-9_.-]{0,160}', receipt['version_dir'])):
        return None
    return receipt


def verified_no_replacement_receipt(raw, name, sha, restored):
    if not isinstance(raw, bytes) or len(raw) > 65536:
        return None
    try:
        receipt = json.loads(raw)
    except (ValueError, UnicodeError):
        return None
    if (not isinstance(receipt, dict) or set(receipt) != {'ok','command','name','reason',
            'restored_commit','version_dir','package_sha256','no_replacement_verified'}
            or receipt['ok'] is not False or receipt['command'] != 'update'
            or receipt['name'] != name or receipt['reason'] != 'verified_deadline_no_replacement'
            or receipt['restored_commit'] != restored or receipt['package_sha256'] != sha
            or not re.fullmatch(r'[0-9a-f]{64}', sha)
            or receipt['no_replacement_verified'] is not True
            or not isinstance(receipt['version_dir'], str)
            or not re.fullmatch(r'[a-zA-Z0-9][a-zA-Z0-9_.-]{0,160}', receipt['version_dir'])):
        return None
    return receipt


def verify_deadline_recovery(manager, name, source, receipt):
    if receipt.get('reason') == 'verified_deadline_no_replacement' or 'mode' in receipt:
        try:
            phase = 'committed' if receipt['reason'] == 'verified_deadline_no_replacement' else 'rolled-back'
            if not manager.deadline_release_receipt_matches(manager.DEFAULT_LAYOUT,name,
                    receipt['version_dir'],source,phase,receipt.get('target_commit')):
                return False
        except (AttributeError, OSError, ValueError, RuntimeError):
            return False
    return verify_completed_manager_runtime(manager,name,source,receipt)


def completed_manager_receipt(raw, name, source):
    """Keep only the bounded terminal proof emitted after the native manager succeeds."""
    if not isinstance(raw, bytes) or len(raw)>2*1024**2:
        return None
    try:
        result=json.loads(raw)
    except (ValueError,UnicodeError):
        return None
    if not isinstance(result,dict) or result.get('ok') is not True or result.get('git_commit')!=source:
        return None
    mode=result.get('mode')
    if mode=='socket-primary':
        if name!='primary' or result.get('name','primary')!='primary':
            return None
    elif mode=='socket':
        if name=='primary' or result.get('name')!=name:
            return None
    elif mode is not None or result.get('command')!='update' or result.get('name')!=name:
        return None
    slot=result.get('version_dir')
    if not isinstance(slot,str) or not re.fullmatch(r'[a-zA-Z0-9][a-zA-Z0-9_.-]{0,160}',slot):
        return None
    return {k:result[k] for k in ('ok','mode','command','name','git_commit','version_dir') if k in result}


def verify_completed_manager_runtime(manager, name, source, receipt):
    """Prove current native slot, executable, version and drain disposition; no writes."""
    try:
        current=manager.current_target(manager.DEFAULT_LAYOUT)
        if current is None or current.name!=receipt['version_dir']:
            return False
        manifest=manager.manifest_summary(current)
        if not manifest or manifest.get('git_commit')!=source:
            return False
        runner=manager.Runner()
        unit=manager.DEFAULT_LAYOUT.unit_instance(name)
        identity=manager.service_identity(runner,unit)
        if not identity.get('active') or identity.get('executable')!=os.path.realpath(current/'bin/gptadmin-node'):
            return False
        if not live_matches(manager,name,source):
            return False
        env=manager.read_installed_env(manager.DEFAULT_LAYOUT,name)
        origin=manager.origin_from_env(env)
        token=manager.read_admin_token(manager.DEFAULT_LAYOUT,name,env)
        if receipt.get('mode')=='socket-primary':
            if not manager.socket_activation_enabled(runner,origin,token):
                return False
            if receipt.get('reason') != 'verified_deadline_rollback':
                return True
            runtime=manager.verify_inherited_socket(runner,origin,token,
                expected_commit=source,expected_dir=current)
            if runtime['handoff'].get('state')!='idle':
                return False
        if receipt.get('mode')=='socket':
            runtime=manager.verify_inherited_socket_for(runner,name,env,origin,token,source,current)
            if runtime['handoff'].get('state')!='idle':
                return False
        status,drain=manager.http_json('POST',origin+manager.DRAIN_ENDPOINT,token=token,body={'action':'status'})
        return status==200 and isinstance(drain,dict) and drain.get('draining') is False
    except (OSError,ValueError,RuntimeError,KeyError,urllib.error.URLError):
        return False


def reconcile_completed_hold(manager, names):
    """Recover only our durable successful-manager/readback-pending state.
    Unknown, failed, foreign and legacy holds are never cleared by inference.
    Called under the native updater lock; does not restart or replay a command.
    """
    path=STATE/'hold.json'
    if not path.exists():
        return True
    try:
        st=path.lstat()
        if path.is_symlink() or st.st_uid!=os.geteuid() or st.st_mode & 0o077 or st.st_size>65536:
            return False
        hold=json.loads(path.read_text())
        if not isinstance(hold,dict) or hold.get('reason') not in ('manager_completed_readback_pending','manager_in_progress'):
            return False
        name,source=hold.get('instance'),hold.get('source')
        verified=hold.get('verified_instances',[])
        if (name not in names or not isinstance(source,str) or not re.fullmatch(r'[0-9a-f]{40}',source)
                or not isinstance(verified,list) or any(n not in names for n in verified)):
            return False
        if hold['reason']=='manager_in_progress':
            # Legacy updater wrote stdout before its own live readback, but
            # failed to persist the terminal phase. Require the protected
            # exact success receipt newer than the hold; never replay a log.
            log=STATE/(name+'-last-private.log')
            logstat=log.lstat()
            if (log.is_symlink() or logstat.st_uid!=os.geteuid() or logstat.st_mode & 0o077
                    or logstat.st_mtime_ns<st.st_mtime_ns or logstat.st_size>2*1024**2):
                return False
            # Native manager stdout is one JSON object; legacy combined
            # stderr may contain diagnostics. Only a single exact terminal
            # success line, with no trailing failure, is eligible.
            raw=log.read_bytes().strip()
            receipt=completed_manager_receipt(raw,name,source)
        else:
            receipt=completed_manager_receipt(json.dumps(hold.get('manager_receipt')).encode(),name,source)
        if receipt is None or not verify_completed_manager_runtime(manager,name,source,receipt):
            return False
        # Re-check every previously completed instance before retaining its evidence.
        if any(not live_matches(manager,n,source) for n in verified):
            return False
        recovered={**hold,'reason':'verified_manager_readback_recovered',
                   'verified_instances':list(dict.fromkeys(verified+[name])),
                   'recovered':True}
        record(STATE/'recovered-update.json',recovered)
        record(STATE/'partial-update.json',recovered)
        clear_hold()
        print(json.dumps({'event':'native_update_reconciled','instance':name,'source':source}))
        return True
    except (OSError,ValueError,RuntimeError,urllib.error.URLError):
        return False


def reconcile_native_timer(manager,names):
    """Repair only an explicitly enrolled, already enabled native timer.
    Never unmask or enable a disabled unit, overwrite drop-ins, or start an update.
    """
    if (STATE/'hold.json').exists() and not (settle_hold(manager,names) or reconcile_completed_hold(manager,names)):
        return {'ok':False,'code':'native_recovery_hold','retryable':False}
    runner=manager.Runner()
    if set(manager.active_node_names(runner))!=set(names):
        return {'ok':False,'code':'native_enrollment_mismatch','retryable':False}
    manager.active_node_versions(manager.DEFAULT_LAYOUT,names)
    enabled=runner.run(['systemctl','is-enabled',manager.AUTOUPDATE_TIMER],timeout=5)
    if enabled.returncode or enabled.stdout.strip()!='enabled':
        return {'ok':False,'code':'native_timer_not_enabled','retryable':False}
    active=runner.run(['systemctl','is-active',manager.AUTOUPDATE_TIMER],timeout=5)
    if active.returncode==0 and active.stdout.strip()=='active':
        return {'ok':True,'code':'native_timer_healthy','changed':False}
    if active.stdout.strip() not in ('inactive','failed'):
        return {'ok':False,'code':'native_timer_state_unknown','retryable':True}
    # PID 1 owns scheduling; this does not execute the updater in the Node.
    # An operator's disabled/masked state always wins over reconciliation.
    manager.systemctl(runner,'start','--no-block',manager.AUTOUPDATE_TIMER,timeout=5)
    check=runner.run(['systemctl','is-active',manager.AUTOUPDATE_TIMER],timeout=5)
    return {'ok':check.returncode==0 and check.stdout.strip()=='active',
            'code':'native_timer_started' if check.returncode==0 and check.stdout.strip()=='active' else 'native_timer_start_pending',
            'changed':True}


def plan_readers(stdout):
    """Pure: reader names from the first site-upgrade plan line; [] when the plan
    has none; None when no valid plan line exists (refusal or garbage)."""
    if not isinstance(stdout,bytes) or len(stdout)>2*1024**2:
        return None
    for line in stdout.decode('utf-8','replace').splitlines():
        line=line.strip()
        if not line.startswith('{'):continue
        try:value=json.loads(line)
        except ValueError:continue
        if not isinstance(value,dict) or value.get('step')!='plan':continue
        readers=value.get('readers')
        return readers if (isinstance(readers,list) and readers
                           and all(isinstance(n,str) and n for n in readers)) else []
    return None


def site_upgrade_decision(stdout,returncode):
    """Pure: how a verified package is applied, from the manager's dry-run plan.
    ('guarded',readers): one fenced site-upgrade; ('unmanaged',None): the existing
    per-instance loop; ('refused',None): no valid plan, retryable hold."""
    readers=plan_readers(stdout)
    if returncode!=0 or readers is None:
        return ('refused',None)
    return ('guarded',readers) if readers else ('unmanaged',None)


def site_upgrade_plan_deferred_receipt(source):
    """Describe a read-only preflight refusal, not an uncertain update."""
    return {'complete': False, 'updated': False, 'deferred': True,
            'source': source, 'reason': 'site_upgrade_plan_refused',
            'retryable': True, 'retry': 'next_timer'}


def site_upgrade_receipt(raw,source):
    """Pure: bounded terminal proof of one guarded site-upgrade manager run."""
    if not isinstance(raw,bytes) or len(raw)>2*1024**2:
        return None
    lines=[line for line in raw.decode('utf-8','replace').splitlines() if line.strip()]
    if not lines:return None
    try:result=json.loads(lines[-1])
    except ValueError:return None
    if (not isinstance(result,dict) or result.get('ok') is not True
            or result.get('command')!='site-upgrade' or result.get('target_revision')!=source
            or not isinstance(result.get('readers'),list) or not result['readers']):
        return None
    return {k:result[k] for k in ('ok','command','target_revision','readers','writers') if k in result}


def main(*, shadow=None, admitted_voter=None, operation_deadline_secs=180):
    if shadow is not None:
        # In-process only until authority and adapters are deployed. Return
        # before config, updater state, manager, downloads, or installation.
        print(json.dumps(shadow_update_selection(**shadow), sort_keys=True))
        return
    parser = argparse.ArgumentParser(description=__doc__)
    mode=parser.add_mutually_exclusive_group()
    mode.add_argument('--check', action='store_true', help='verify the public package without restarting a service')
    mode.add_argument('--reconcile-only', action='store_true', help='verify native recovery state and restore an enabled inactive timer without downloading or updating')
    args = parser.parse_args()
    if os.geteuid() != 0:
        raise ValueError('root is required for the existing native Node manager')
    os.umask(0o077)
    if (CONFIG.is_symlink() or CONFIG.stat().st_uid != 0 or CONFIG.stat().st_mode & 0o022
            or CONFIG.stat().st_size > 65536):
        raise ValueError('Node automatic update config is not root-owned/protected')
    config = json.loads(CONFIG.read_text())
    names = validate_config(config)
    if MANAGER.is_symlink() or MANAGER.stat().st_uid != 0 or MANAGER.stat().st_mode & 0o022:
        raise ValueError('existing Node manager is not protected')
    STATE.mkdir(mode=0o700, parents=True, exist_ok=True)
    if STATE.is_symlink() or STATE.stat().st_uid != 0 or STATE.stat().st_mode & 0o077:
        raise ValueError('Node updater state is not protected')
    fd = os.open(STATE/'update.lock', os.O_RDWR|os.O_CREAT|os.O_NOFOLLOW, 0o600)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX|fcntl.LOCK_NB)
        import importlib.util
        spec = importlib.util.spec_from_file_location('node_manager', MANAGER)
        manager = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(manager)
        if args.reconcile_only:
            result=reconcile_native_timer(manager,names)
            print(json.dumps(result,sort_keys=True))
            return
        # A package check is read-only. Reconcile completed readback evidence
        # in the native update path, without replaying any unknown operation.
        if (STATE/'hold.json').exists():
            if args.check:
                raise RuntimeError('native recovery hold: package check cannot authorize a new timer')
            try:
                prior=json.loads((STATE/'hold.json').read_text())
            except (OSError,ValueError):
                prior=None
            if isinstance(prior,dict) and prior.get('reason')=='site_upgrade_plan_refused':
                # The refused dry-run observed nothing and changed nothing; the next timer run retries it.
                clear_hold()
            elif not (settle_hold(manager,names) or reconcile_completed_hold(manager,names)):
                if 'primary' in names:
                    env = manager.read_installed_env(manager.DEFAULT_LAYOUT, 'primary')
                    token = manager.read_admin_token(manager.DEFAULT_LAYOUT, 'primary', env)
                    manager.reconcile_stale_artifacts(manager.DEFAULT_LAYOUT, manager.Runner(), env, token,
                                                      max_age_seconds=0)
                if (STATE/'hold.json').exists():
                    raise RuntimeError('previous manager failure requires verified recovery before automatic retry')
        # Shared code/current is changed only when all active instances have
        # been explicitly enrolled. No hidden update of another owner's node.
        units = subprocess.check_output(['systemctl','list-units','gptadmin-node@*.service',
                                          '--state=active','--plain','--no-legend'], timeout=5).decode()
        active = {line.split()[0][len('gptadmin-node@'):-len('.service')]
                  for line in units.splitlines() if line.strip()}
        if 'primary' in names:
            primary_active = subprocess.run(['systemctl','is-active','gptadmin-hub.service'],
                                            stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=5)
            if primary_active.returncode == 0 and manager.primary_unified_node(manager.Runner()):
                active.add('primary')
        if active != set(names):
            raise ValueError('active managed Node ownership differs from explicit update enrollment')
        live_versions = manager.active_node_versions(manager.DEFAULT_LAYOUT, names)
        if shutil.disk_usage(STATE).free < 512*1024**2:
            raise ValueError('Node updater disk reserve unavailable')
        deadline = time.monotonic() + RELEASE_SELECTION_BUDGET_SECS + \
            NODE_UPDATE_BUDGET_SECS * len(names) + UPDATE_FINALIZATION_MARGIN_SECS
        arch = manager.host_arch()
        baseline_version, baseline_sources = freshness_baseline(config, live_versions)
        installed = {(entry['build_version'], entry['git_commit']) for entry in live_versions.values()}
        if set(live_versions) != set(names) or len(installed) != 1:
            raise ValueError('managed Node instances do not share one verified installed release')
        installed_version, installed_source = installed.pop()
        if admitted_voter is not None and (len(names) != 1 or admitted_voter != (names[0], installed_source)):
            raise ValueError('cluster admission does not match enrolled voter and revision')
        channel = config.get('channel', 'stable')
        remembered_tag = installed_dev_tag([last_update_tag()], installed_version, installed_source)
        dev_lane = channel == 'dev' or channel == 'fleet' and remembered_tag is not None
        try:
            if dev_lane:
                tag, selected = dev_channel_release(arch, deadline, channel, installed_version,
                                                    installed_source, remembered_tag)
                if selected is None:
                    receipt={'updated':False,'complete':True,'reason':'already_current',
                             'tag':tag,'source':installed_source,'instances':names}
                    record(STATE/'last-update.json',receipt)
                    print(json.dumps(receipt));return
            else:
                selected = select_release_with_fallback(
                    arch, deadline, minimum_version=baseline_version,
                    channel=channel, installed_version=installed_version,
                    installed_source=installed_source)
            release, asset, source, used_fallback = selected
        except ReleaseIndexDeferred as error:
            # Leave any prior install receipt/hold alone. The regular timer,
            # not this run, can try again with a fresh complete release index.
            print(json.dumps(release_index_deferred_receipt(error.retry_after), sort_keys=True))
            return
        version = release.get('build_version')
        if version is None:
            version = int(release['tag_name'].split('-')[1][1:])
        disposition=public_release_disposition(version, baseline_version, baseline_sources, source)
        # The dev lane has already ordered two builds of one version.
        if disposition and not (dev_lane and disposition == 'local_build'):
            receipt=ahead_receipt(version, baseline_version, names, disposition)
            record(STATE/'last-update.json',receipt)
            print(json.dumps(receipt));return
        current = manager.current_target(manager.DEFAULT_LAYOUT)
        previous = manager.manifest_summary(current) if current else None
        if (previous and previous.get('git_commit') == source
                and previous.get('build_version') == version
                and all(live_matches(manager,n,source) for n in names)):
            receipt={'updated':False,'complete':True,'reason':'already_current',
                     'tag':release['tag_name'],'source':source,'instances':names}
            record(STATE/'last-update.json',receipt)
            if not args.check:
                clear_retry_state()
            print(json.dumps(receipt));return
        if not args.check:
            prior_retry = read_retry_state()
            if not retry_is_due(prior_retry, source, int(time.time())):
                print(json.dumps(retry_status({'complete': False, 'updated': False, 'deferred': True,
                                               'source': source, 'reason': prior_retry['reason'],
                                               'waiting_for_retry': True}, prior_retry), sort_keys=True))
                return
        with tempfile.TemporaryDirectory(prefix='package-',dir=STATE) as temp:
            root = Path(temp);package = root / asset['name']
            sha = get(asset['browser_download_url'],128*1024**2,deadline,package)
            if (sha != asset['digest'].removeprefix('sha256:')
                    or (asset.get('size') is not None and package.stat().st_size != asset['size'])):
                raise ValueError('public Node artifact digest/size differs')
            helpers = {'scripts/gptadmin_node_' + name + '.py' for name in ('manage','probe','autoupdate')}
            manifest = manager.verify_and_extract(package,arch,root/'verify',only=helpers)
            if (manifest.get('source_dirty') is not False or not re.fullmatch('[0-9a-f]{40}',manifest.get('git_commit',''))
                    or manifest['git_commit'] != source
                    or manifest.get('build_version') != version):
                raise ValueError('public Node manifest does not bind accepted tag')
            if args.check:
                print(json.dumps({'verified':True,'updated':False,'tag':release['tag_name'],
                                  'source':manifest['git_commit'],'used_rate_limit_fallback':used_fallback}));return
            # Use one verified controller for the whole transaction, including the
            # first instance. Refreshing /usr/local during an update only affects
            # the next exec and otherwise mixes two lifecycle implementations.
            controller = root/'verify/scripts/gptadmin_node_manage.py' if version >= 1271 else MANAGER
            # From 1248 a site with a local writer and readers changes in the
            # guarded site-upgrade order: readers behind the writer drain fence
            # first, the writer last. The read-only dry-run plan decides.
            if admitted_voter is not None:
                # A distributed pair is serialized by the live quorum authority, not a local site.
                kind,readers='unmanaged',None
            else:
                try:
                    probe=subprocess.run(['python3',str(controller),'site-upgrade','--dry-run',
                                          '--package',str(package),'--target-revision',source],
                                         stdout=subprocess.PIPE,stderr=subprocess.PIPE,
                                         timeout=SITE_DRY_RUN_TIMEOUT_SECS)
                except subprocess.TimeoutExpired:
                    probe=None
                kind,readers=site_upgrade_decision(probe.stdout if probe else b'',
                                                   probe.returncode if probe else 1)
            if kind=='refused':
                # The read-only plan never started an update. A recovery hold
                # would block the native admission gate before the next timer
                # could retry this preflight.
                receipt = site_upgrade_plan_deferred_receipt(source)
                receipt = persist_safe_deferral(receipt, source)
                print(json.dumps(receipt, sort_keys=True))
                return
            save_helpers(source)
            if kind=='guarded':
                try:
                    result=subprocess.run(['python3',str(controller),'site-upgrade',
                                           '--package',str(package),'--target-revision',source,
                                           '--wait-secs','130','--operation-deadline-secs','180'],
                                          stdout=subprocess.PIPE,stderr=subprocess.PIPE,
                                          timeout=max(60,deadline-time.monotonic()))
                except subprocess.TimeoutExpired:
                    receipt={'complete':False,'source':source,'verified_instances':[],
                             'reason':'manager_cleanup_unverified','instance':'+'.join(readers)}
                    record(STATE/'partial-update.json',receipt)
                    write_hold({**receipt,'tag':release['tag_name']})
                    if settle_failed_update(manager,names,source,release['tag_name']):
                        return
                    raise RuntimeError('manager cleanup unverified; no further automatic update') from None
                (STATE/'site-upgrade-last-private.log').write_bytes(result.stdout+result.stderr)
                if result.returncode:
                    write_hold({'complete':False,'source':source,'tag':release['tag_name'],'verified_instances':[],
                        'reason':'manager_update_failed_review_required','instance':','.join(readers)})
                    if settle_failed_update(manager,names,source,release['tag_name']):
                        return
                    raise RuntimeError('native Node site-upgrade failed; manager rollback/disposition retained')
                terminal=site_upgrade_receipt(result.stdout,source)
                if terminal is None:
                    write_hold({'complete':False,'source':source,'tag':release['tag_name'],'verified_instances':[],
                        'reason':'manager_update_failed_review_required','instance':','.join(readers)})
                    raise RuntimeError('site-upgrade terminal receipt invalid; review required')
                receipt={'updated':True,'complete':True,'mode':'site-upgrade','source':source,
                         'tag':release['tag_name'],'instances':names,'verified_instances':names,
                         'sha256':sha,'manager_receipt':terminal}
                try:
                    refresh_installed_helpers(root/'verify')
                except Exception:
                    write_hold({'complete':False,'source':source,'tag':release['tag_name'],
                        'verified_instances':names,
                        'reason':'verified_runtime_but_helper_refresh_failed'})
                    raise RuntimeError('Node runtime is verified but updater helper refresh failed; automatic retry held') from None
                record(STATE/'last-update.json',receipt)
                clear_retry_state()
                print(json.dumps(receipt));return
            # Reuse the supported drain/update/verify/rollback lifecycle. No
            # role, profile, token, service limit or consumer config is changed.
            results=[]
            for name in names:
                if live_matches(manager,name,source):
                    results.append(name);continue
                remaining=deadline-time.monotonic()
                if remaining < NODE_UPDATE_BUDGET_SECS:
                    receipt={'updated':bool(results),'complete':False,'source':source,
                             'verified_instances':results,'reason':'rollback_reserve_unavailable'}
                    record(STATE/'partial-update.json',receipt)
                    print(json.dumps(receipt));return
                # An accepted queue poll may remain open for up to 120s. Wait
                # longer than that before deciding that drain is busy. The
                # manager raises a catchable deadline and retains 80s to
                # roll back. Parent timeout includes an additional 15s margin;
                # never SIGKILL it at the ordinary operation deadline.
                write_hold({'complete':False,'source':source,'tag':release['tag_name'],
                    'verified_instances':results,'reason':'manager_in_progress','instance':name})
                try:
                    update_argv=['python3',str(controller),'update','--name',name,'--package',str(package),
                                 '--expected-revision',live_versions[name]['git_commit'],
                                 '--wait-secs','130','--require-drain','--operation-deadline-secs',str(operation_deadline_secs)]
                    result=subprocess.run(update_argv,
                                          stdout=subprocess.PIPE,stderr=subprocess.PIPE,
                                          timeout=NODE_UPDATE_BUDGET_SECS)
                except subprocess.TimeoutExpired:
                    receipt={'complete':False,'source':source,'verified_instances':results,
                             'reason':'manager_cleanup_unverified','instance':name}
                    record(STATE/'partial-update.json',receipt)
                    write_hold({**receipt,'tag':release['tag_name']})
                    if settle_failed_update(manager,names,source,release['tag_name']):
                        return
                    raise RuntimeError('manager cleanup unverified; no further automatic update') from None
                (STATE/(name+'-last-private.log')).write_bytes(result.stdout+result.stderr)
                if result.returncode:
                    if safely_deferred_for_busy_node(result):
                        receipt={'updated':bool(results),'complete':False,'source':source,
                                 'verified_instances':results,'instance':name,
                                 'reason':'busy_drain_cancelled_retry_on_next_timer'}
                        receipt = persist_safe_deferral(receipt, source)
                        restore_helpers(source)
                        record(STATE/'partial-update.json',receipt)
                        clear_hold()
                        print(json.dumps(receipt));return
                    restored = live_versions[name]['git_commit']
                    rollback = verified_deadline_rollback_receipt(result.stdout,name,source,restored) if result.returncode==4 else None
                    if rollback is None and result.returncode == 4:
                        rollback = verified_no_replacement_receipt(result.stdout,name,sha,restored)
                    if rollback is not None and verify_deadline_recovery(manager,name,restored,rollback):
                        receipt={'updated':bool(results),'complete':False,'source':source,
                                 'verified_instances':results,'instance':name,
                                 'reason':rollback['reason'],'rollback_receipt':rollback}
                        receipt = persist_safe_deferral(receipt, source)
                        restore_helpers(source)
                        record(STATE/'partial-update.json',receipt)
                        clear_hold()
                        print(json.dumps(receipt));return
                    write_hold({'complete':False,'source':source,'tag':release['tag_name'],
                        'verified_instances':results,'reason':'manager_update_failed_review_required','instance':name})
                    # A busy node or a slow disk says nothing against the build.
                    late=b'native Full update deadline' in result.stderr
                    if settle_failed_update(manager,names,source,release['tag_name'],
                                            'update_deadline_restored' if late else 'failed_update_restored'):
                        return
                    raise RuntimeError('native Node update failed; manager rollback/disposition retained')
                terminal=completed_manager_receipt(result.stdout,name,source)
                if terminal is None:
                    raise RuntimeError('manager terminal receipt invalid; hold retained')
                write_hold({'complete':False,'source':source,'tag':release['tag_name'],
                    'verified_instances':results,'reason':'manager_completed_readback_pending',
                    'instance':name,'manager_receipt':terminal})
                if not confirm_live_matches(manager,name,source,deadline):
                    raise RuntimeError('manager completed; live readback pending; next native run will reconcile')
                results.append(name)
                # Preserve successful slices even if a later peer refuses.
                record(STATE/'partial-update.json',{'source':source,'verified_instances':results,'complete':False})
                clear_hold()
            if not all(confirm_live_matches(manager,n,source,deadline) for n in names):
                write_hold({'complete':False,'source':source,'tag':release['tag_name'],
                    'verified_instances':results,'reason':'manager_cleanup_unverified'})
                raise RuntimeError('one managed instance did not load accepted Node source; hold retained')
            receipt={'updated':True,'tag':release['tag_name'],'source':manifest['git_commit'],'instances':results,'sha256':sha}
            try:
                refresh_installed_helpers(root/'verify')
            except Exception:
                write_hold({'complete':False,'source':source,'tag':release['tag_name'],
                    'verified_instances':results,'reason':'verified_runtime_but_helper_refresh_failed'})
                raise RuntimeError('Node runtime is verified but updater helper refresh failed; automatic retry held') from None
            record(STATE/'last-update.json',receipt)
            clear_retry_state()
            print(json.dumps(receipt))
    finally:
        os.close(fd)


if __name__ == '__main__':
    main()
