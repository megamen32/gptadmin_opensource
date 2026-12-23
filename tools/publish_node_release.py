#!/usr/bin/env python3
"""Publish accepted public Node artifacts without changing the legacy latest release."""
import argparse
from concurrent.futures import ThreadPoolExecutor, as_completed
import hashlib
import json
from pathlib import Path
import re
import subprocess
import struct
import tarfile
import time

REPOSITORY = 'megamen32/gptadmin_opensource'
EXECUTABLES = ('bin/gptadmin-node', 'bin/gptadmin-mcp-bridge')
COMMON_FILES = {*EXECUTABLES, 'cli.py', 'public/secret-input/index.html',
                'scripts/gptadmin_node_manage.py', 'scripts/gptadmin_node_probe.py',
                'scripts/gptadmin_node_autoupdate.py'}
LINUX_FILES = COMMON_FILES | {'bin/shellmcp', 'systemd/gptadmin-proxy-route-relay02.service',
                              'scripts/gptadmin_dns_sweb.py'}
ORDERED_FILES = {'bin/meshd', 'bin/mesh-node', 'bin/mesh-roster'}
DARWIN_FILES = COMMON_FILES | {'scripts/gptadmin_node_macos_manage.py',
                              'scripts/gptadmin_node_macos_autoupdate.py'}
FILES = LINUX_FILES
UI_INDEX = 'public/admin/index.html'
UI_ASSET_RE = re.compile(r'public/admin/assets/[A-Za-z0-9][A-Za-z0-9._-]*\.(?:js|css)\Z')
MAX_MEMBERS = 64
MAX_PACKAGE = 128 * 1024**2
MAX_PAYLOAD = 256 * 1024**2
DEADLINE = None


def digest(path):
    h = hashlib.sha256()
    with Path(path).open('rb') as stream:
        for block in iter(lambda: stream.read(1024**2), b''):
            h.update(block)
    return h.hexdigest()


def sidecar_digest(package):
    """Read '<hex>  <file>' (or bare hex) sidecar; the caller compares it to digest()."""
    package = Path(package)
    text = package.with_name(package.name + '.sha256').read_text(encoding='utf-8').strip()
    match = re.fullmatch(r'([0-9a-f]{64})(?:\s+\*?' + re.escape(package.name) + r')?', text)
    if not match:
        raise ValueError(f'{package.name}.sha256 is not a readable checksum sidecar')
    return match.group(1)


def is_package_file(name, platform):
    files = LINUX_FILES if platform == 'linux' else DARWIN_FILES
    return (name in files or (platform == 'linux' and name in ORDERED_FILES)
            or (platform == 'linux' and (name == UI_INDEX or bool(UI_ASSET_RE.fullmatch(name)))))


def verify_package(path, arch, source, platform='linux'):
    path = Path(path)
    if path.is_symlink() or not path.is_file() or path.stat().st_size > MAX_PACKAGE:
        raise ValueError('invalid bounded Node package')
    # Stream each payload once. Random reads through gzip repeatedly inflate
    # earlier members and make the same integrity checks unnecessarily slow.
    with tarfile.open(path, 'r|gz') as archive:
        members = {}
        payloads = {}
        headers = {}
        manifest = None
        index_bytes = None
        size = 0
        for member in archive:
            size += member.size
            if (not member.isfile() or member.name in members
                    or (member.name != 'manifest.json' and not is_package_file(member.name, platform))
                    or size > MAX_PAYLOAD or len(members) >= MAX_MEMBERS):
                raise ValueError('invalid Node archive closure')
            members[member.name] = member
            with archive.extractfile(member) as stream:
                if member.name == 'manifest.json':
                    if member.size > 65536:
                        raise ValueError('incomplete Node archive closure')
                    manifest = json.load(stream)
                else:
                    h = hashlib.sha256()
                    index = [] if member.name == UI_INDEX else None
                    first = True
                    for block in iter(lambda: stream.read(1024**2), b''):
                        h.update(block)
                        if first and member.name in ORDERED_FILES:
                            headers[member.name] = block[:20]
                        elif first and member.name in EXECUTABLES:
                            headers[member.name] = block[:8]
                        first = False
                        if index is not None:
                            index.append(block)
                    payloads[member.name] = {'sha256': h.hexdigest(), 'size': member.size}
                    if index is not None:
                        index_bytes = b''.join(index)
        listed_members = set(members) - {'manifest.json'}
        required = LINUX_FILES if platform == 'linux' else DARWIN_FILES
        ordered_members = listed_members & ORDERED_FILES if platform == 'linux' else set()
        if platform == 'linux' and arch == 'amd64':
            pin = Path(__file__).with_name('mesh_core_commit.txt').read_text().strip()
            if ordered_members != ORDERED_FILES or not manifest or manifest.get('mesh_core_commit') != pin:
                raise ValueError('Linux amd64 requires the complete pinned mesh-core bundle')
            for name in ordered_members:
                header = headers.get(name, b'')
                if (not members[name].mode & 0o111 or not header.startswith(b'\x7fELF\x02\x01')
                        or header[18:20] != b'\x3e\x00'):
                    raise ValueError(f'{name} is not an amd64 ELF executable')
        elif ordered_members:
            raise ValueError('mesh-core bundle requires Linux amd64')
        ui_members = listed_members - required - ordered_members
        if (not required <= listed_members or (platform == 'linux' and (UI_INDEX not in ui_members
                or len(ui_members) < 2
                or any(not UI_ASSET_RE.fullmatch(name) for name in ui_members - {UI_INDEX})))
                or members.get('manifest.json') is None
                or members['manifest.json'].size > 65536):
            raise ValueError('incomplete Node archive closure')
        if (manifest.get('schema') != 'gptadmin.node-package/v1'
                or manifest.get('platform') != platform or manifest.get('arch') != arch
                or manifest.get('git_commit') != source or manifest.get('source_dirty') is not False
                or set(manifest.get('files', {})) != listed_members
                or type(manifest.get('build_version')) is not int or manifest['build_version'] < 1):
            raise ValueError('Node manifest does not bind accepted source')
        if platform == 'linux':
            for name in ui_members - {UI_INDEX}:
                if name.rsplit('/', 1)[-1].encode() not in index_bytes:
                    raise ValueError('Node UI archive contains an unreferenced asset')
        for name in listed_members:
            if manifest['files'][name] != payloads[name]:
                raise ValueError('Node payload differs from manifest')
        for name in EXECUTABLES:
            member = members[name]
            if not member.mode & 0o111:
                raise ValueError(f'Node package file is not executable: {name}')
            header = headers.get(name, b'')
            if platform == 'linux':
                if not header.startswith(b'\x7fELF'):
                    raise ValueError(f'{name} is not an ELF executable')
            else:
                endian = {b'\xcf\xfa\xed\xfe': '<I', b'\xfe\xed\xfa\xcf': '>I'}.get(header[:4])
                if len(header) != 8 or endian is None:
                    raise ValueError(f'{name} is not a Mach-O executable')
                expected_cpu = {'arm64': 0x0100000C, 'amd64': 0x01000007}[arch]
                if struct.unpack(endian, header[4:])[0] != expected_cpu:
                    raise ValueError(f'{name} Mach-O architecture mismatch')
    checksum = path.with_name(path.name + '.sha256')
    if checksum.is_symlink() or checksum.stat().st_size > 256:
        raise ValueError('invalid Node checksum file')
    if checksum.read_text().strip() != digest(path) + '  ' + path.name:
        raise ValueError('Node archive checksum mismatch')
    return manifest


def asset_query(name):
    # Existing updaters verify exact filenames; GitHub displays the label.
    label = name.replace('gptadmin-node-', 'bezhands-full-').replace('gptadmin-', 'bezhands-')
    if name == 'desktop-installers.json':
        label = 'bezhands-' + name
    return '?name=' + name + '&label=' + label


def gh(*args):
    remaining = 150 if DEADLINE is None else DEADLINE - time.monotonic()
    if remaining <= 0:
        raise RuntimeError('bounded Node publication deadline')
    result = subprocess.run(['gh', *args], stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                            timeout=min(90, remaining), check=False)
    if result.returncode:
        raise RuntimeError('GitHub Node publication failed')
    return result.stdout


def parallel_reads(readers):
    """Finish bounded independent reads before the caller may mutate anything."""
    results = {}
    executor = ThreadPoolExecutor(max_workers=4)
    try:
        futures = {executor.submit(read): name for name, read in readers.items()}
        for future in as_completed(futures):
            results[futures[future]] = future.result()
    finally:
        # A failed read remains fatal. Settle active reads and cancel queued
        # work; no caller can move on to mutations after a partial preflight.
        executor.shutdown(wait=True, cancel_futures=True)
    return results


def asset_matches(asset, path):
    return (asset.get('name') == path.name and asset.get('size') == path.stat().st_size
            and asset.get('digest') == 'sha256:' + digest(path))


def tag_commit(repository, tag, allow_missing=False):
    refs = json.loads(gh('api', 'repos/' + repository + '/git/matching-refs/tags/' + tag))
    exact = [r for r in refs if r.get('ref') == 'refs/tags/' + tag]
    if not exact and allow_missing:
        return None
    if len(exact) != 1:
        raise ValueError('Node release tag is missing or ambiguous')
    obj = exact[0]['object']
    for _ in range(4):
        sha = obj.get('sha')
        if not isinstance(sha, str) or not re.fullmatch('[0-9a-f]{40}', sha):
            raise ValueError('invalid Node tag object')
        if obj.get('type') == 'commit':
            return sha
        if obj.get('type') != 'tag':
            raise ValueError('Node release tag does not resolve to a commit')
        obj = json.loads(gh('api', 'repos/' + repository + '/git/tags/' + sha))['object']
    raise ValueError('unbounded annotated Node tag chain')


def verify_tag(repository, tag, commit, allow_missing=False):
    actual = tag_commit(repository, tag, allow_missing=allow_missing)
    if actual is None:
        return False
    if actual != commit:
        raise ValueError('Node release tag differs from accepted public mirror; never rewrite')
    return True


def public_mirror_commit(repository, source, commit=None):
    """Resolve the exact public commit tested in CI and validate its source trailer."""
    if commit is None:
        ref = json.loads(gh('api', 'repos/' + repository + '/git/ref/heads/main'))
        if ref.get('ref') != 'refs/heads/main':
            raise ValueError('public source mirror main ref is missing or ambiguous')
        obj = ref.get('object') or {}
        commit = obj.get('sha')
        if obj.get('type') != 'commit':
            raise ValueError('public source mirror main is not a commit')
    if not isinstance(commit, str) or not re.fullmatch('[0-9a-f]{40}', commit):
        raise ValueError('invalid public source mirror commit')
    if commit != source:
        raise ValueError('public mirror commit differs from the exact tested source')
    response = json.loads(gh('api', 'repos/' + repository + '/git/commits/' + commit))
    return verify_public_commit_response(source, commit, response)


def verify_public_commit_response(source, commit, response):
    """Validate one fetched commit without fetching that immutable object again."""
    if not isinstance(commit, str) or not re.fullmatch('[0-9a-f]{40}', commit):
        raise ValueError('invalid public source mirror commit')
    if commit != source:
        raise ValueError('public mirror commit differs from the exact tested source')
    if response.get('sha') != commit or not isinstance(response.get('message'), str):
        raise ValueError('public source mirror commit response identity differs')
    lines = [line.strip() for line in response['message'].splitlines() if line.strip()]
    trailers = [line for line in lines if line.startswith('Source-Commit:')]
    source_trailer = trailers[0].partition(':')[2].strip() if len(trailers) == 1 else ''
    if (not lines or not trailers or lines[-1] != trailers[0]
            or not re.fullmatch('[0-9a-f]{40}', source_trailer)):
        raise ValueError('public mirror has no unique, well-formed source trailer')
    return commit


def publish(directory, source, repository, *, channel_head=None):
    global DEADLINE
    DEADLINE = time.monotonic() + 150
    if repository != REPOSITORY or not re.fullmatch('[0-9a-f]{40}', source):
        raise ValueError('only the approved public source/repository may publish')
    directory = Path(directory).resolve()
    targets = [(platform, arch) for platform in ('linux', 'darwin') for arch in ('amd64', 'arm64')]
    packages = [directory / f'gptadmin-node-{platform}-{arch}.tar.gz' for platform, arch in targets]
    manifests = [verify_package(path, arch, source, platform) for path, (platform, arch) in zip(packages, targets)]
    if len({m['build_version'] for m in manifests}) != 1:
        raise ValueError('Node platform/architecture versions disagree')
    version = manifests[0]['build_version']
    tag = 'node-v' + str(version) + '-' + source[:12]
    assets = [p for path in packages for p in (path, path.with_name(path.name + '.sha256'))]
    pending_head = channel_head.begin(repository, 'stable', version, tag, source) if channel_head else None
    mirror_commit = tag_commit(repository, tag, allow_missing=True)
    if mirror_commit is None:
        mirror_commit = public_mirror_commit(repository, source)
        # Draft releases do not create their tag until publication. Create
        # the immutable lightweight ref on the verified sanitized mirror commit.
        gh('api', 'repos/' + repository + '/git/refs', '--method', 'POST',
           '-f', 'ref=refs/tags/' + tag, '-f', 'sha=' + mirror_commit)
        verify_tag(repository, tag, mirror_commit)
    else:
        public_mirror_commit(repository, source, mirror_commit)
    # Listing distinguishes an absent release from API/auth failure. Never
    # interpret failed authentication as permission to create another release.
    releases = json.loads(gh('api', 'repos/' + repository + '/releases?per_page=100'))
    release = next((r for r in releases if r.get('tag_name') == tag), None)
    if release is None:
        # Use the mutation's authoritative response. The releases list may
        # still be cached before this newly created draft (real CI failure).
        release = json.loads(gh('api', 'repos/' + repository + '/releases',
            '--method', 'POST', '-f', 'tag_name=' + tag, '-f', 'target_commitish=' + mirror_commit,
            '-F', 'draft=true', '-f', 'make_latest=false',
            '-f', 'name=Bez Hands Full ' + str(version),
            '-f', 'body=Manifest-verified Linux and macOS amd64/arm64 Full binaries. Source: ' + source
            + '. Public mirror commit: ' + mirror_commit
            + '. Separate Full channel; the full-platform latest release is preserved.'))
    if (type(release.get('id')) is not int or release.get('tag_name') != tag):
        raise ValueError('Node release response identity differs')
    verify_tag(repository, tag, mirror_commit)
    present = {a['name']: a for a in release.get('assets', [])}
    if set(present) - {p.name for p in assets}:
        raise ValueError('unexpected asset in immutable Node release')
    missing = []
    # Reconcile all existing assets before starting any new upload.
    for path in assets:
        if path.name in present:
            if not asset_matches(present[path.name], path):
                raise ValueError('existing Node release asset differs; never overwrite')
        else:
            missing.append(path)
    if missing and not release.get('draft'):
        raise ValueError('published Node release is incomplete; never mutate it')

    def upload_asset(path):
        uploaded = json.loads(gh('api', 'https://uploads.github.com/repos/' + repository
            + '/releases/' + str(release['id']) + '/assets' + asset_query(path.name),
            '--method', 'POST', '-H', 'Content-Type: application/octet-stream', '--input', str(path)))
        if not asset_matches(uploaded, path):
            raise ValueError('uploaded Node asset digest differs')
        return uploaded

    if missing:
        executor = ThreadPoolExecutor(max_workers=4)
        try:
            # Start the largest bounded uploads first so they do not trail
            # behind small checksum files in the final worker wave.
            ordered = sorted(missing, key=lambda path: path.stat().st_size, reverse=True)
            futures = {executor.submit(upload_asset, path): path for path in ordered}
            for future in as_completed(futures):
                present[futures[future].name] = future.result()
        finally:
            # Attempt each upload once. On failure cancel queued work, settle
            # in-flight calls, and leave the draft available for reconciliation.
            executor.shutdown(wait=True, cancel_futures=True)
    if set(present) != {p.name for p in assets} or not all(asset_matches(present[p.name], p) for p in assets):
        raise ValueError('uploaded Node release digests differ')
    verify_tag(repository, tag, mirror_commit)
    final = release
    if release.get('draft'):
        final = json.loads(gh('api', 'repos/' + repository + '/releases/' + str(release['id']),
            '--method', 'PATCH', '-F', 'draft=false', '-f', 'make_latest=false'))
        if final.get('id') != release['id'] or final.get('tag_name') != tag or final.get('draft') is not False:
            raise ValueError('Node publication response not confirmed')
        final_assets = {a['name']: a for a in final.get('assets', [])}
        if set(final_assets) != set(present) or not all(asset_matches(final_assets[p.name], p) for p in assets):
            raise ValueError('published Node asset closure not confirmed; never rewrite')
    if channel_head:
        verify_tag(repository, tag, mirror_commit)
        channel_head.confirm(pending_head, final, assets, asset_matches)
    print(json.dumps({'published': True, 'tag': tag, 'source': source, 'public_mirror_commit': mirror_commit,
                      'assets': [p.name for p in assets],
                      'legacy_latest_preserved': True}))


def main():
    if __package__:
        from .publisher_channel_cli import add_channel_store_argument, publisher_channel_head
    else:
        from publisher_channel_cli import add_channel_store_argument, publisher_channel_head

    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--directory', required=True, type=Path)
    parser.add_argument('--source', required=True)
    parser.add_argument('--repository', required=True)
    add_channel_store_argument(parser)
    args = parser.parse_args()
    publish(args.directory, args.source, args.repository,
            channel_head=publisher_channel_head(args.channel_store, 'stable'))


if __name__ == '__main__':
    main()
