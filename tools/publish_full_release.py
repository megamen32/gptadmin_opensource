#!/usr/bin/env python3
"""Publish one verified full release from the tested sanitized public commit."""
from __future__ import annotations

import os
import argparse
import json
import re
import subprocess
from concurrent.futures import ThreadPoolExecutor, as_completed
from pathlib import Path

try:
    from . import publish_node_release as node
    from . import verify_macos_release as macos
    from . import verify_desktop_installers as desktop
    from .wait_ci_release import WORKFLOW_PATH, eligible_full_ci_ref
    from .publisher_channel_cli import add_channel_store_argument, publisher_channel_head
    from .publish_node_release import CHANNEL_REPOSITORY
    from .ci_node_acceptance import SUITES as CI_NODE_RUNTIME_SUITES
except ImportError:
    import publish_node_release as node
    import verify_macos_release as macos
    import verify_desktop_installers as desktop
    from wait_ci_release import WORKFLOW_PATH, eligible_full_ci_ref
    from publisher_channel_cli import add_channel_store_argument, publisher_channel_head
    from publish_node_release import CHANNEL_REPOSITORY
    from ci_node_acceptance import SUITES as CI_NODE_RUNTIME_SUITES


# A write to a renamed repository is not redirected: use the name of this run.
REPOSITORY = os.environ.get('GITHUB_REPOSITORY') or 'megamen32/bezhands'
NODE_TARGETS = tuple((platform, arch) for platform in ('linux', 'darwin')
                     for arch in ('amd64', 'arm64'))
CI_RELEASE_PAIRS = tuple(f'{platform}_{arch}'
                         for platform in ('linux', 'darwin', 'windows', 'android')
                         for arch in ('amd64', 'arm64'))
CI_RELEASE_LIFECYCLE = 'Check the exact release Ubuntu package through its lifecycle'
CI_NODE_RUNTIME_JOB_NAMES = tuple(f'Linux Node runtime acceptance ({suite})' for suite in CI_NODE_RUNTIME_SUITES)
CI_NODE_RUNTIME_STEPS = ('Verify the exact Node package before runtime acceptance',
                         'Verify the accepted Node package is unchanged',
                         'Retain exact runtime acceptance receipt')
CI_NODE_ATTESTATION_STEP = 'Verify all Linux Node gates exercised the exact immutable archive'


def checked_assets(directory: Path, source: str, version: int) -> list[Path]:
    matrix_path = directory / 'bezhands-release-matrix.json'
    checksums_path = directory / 'bezhands-checksums.txt'
    matrix = json.loads(matrix_path.read_text())
    if (matrix.get('schema') != 'gptadmin.release-matrix/v2'
            or matrix.get('git_commit') != source or matrix.get('build_version') != version):
        raise ValueError('release matrix is not bound to the approved public source and VERSION')
    expected = {
        f'bezhands-{platform}-{arch}-{edition}.{extension}'
        for platform, extension in (('windows', 'zip'), ('macos', 'tar.gz'),
                                    ('ubuntu', 'tar.gz'), ('android', 'tar.gz'))
        for arch in ('x64', 'arm64') for edition in ('full', 'client')
    }
    entries = matrix.get('artifacts')
    if not isinstance(entries, list) or len(entries) != len(expected):
        raise ValueError('release matrix does not contain exactly 16 bundles')
    if {entry.get('file') for entry in entries} != expected:
        raise ValueError('release bundle names do not match the full matrix')
    checksums = {}
    for line in checksums_path.read_text().splitlines():
        parts = line.split()
        if len(parts) != 2:
            raise ValueError('invalid checksum entry')
        name = parts[1].lstrip('*')
        if name.startswith('build/'):
            name = name[6:]
        if name not in expected or name in checksums:
            raise ValueError('unexpected or duplicated checksum entry')
        checksums[name] = parts[0]
    if set(checksums) != expected:
        raise ValueError('checksum list does not cover the release matrix')
    assets = []
    for entry in entries:
        name = entry['file']
        match = re.fullmatch(r'bezhands-(windows|macos|ubuntu|android)-(x64|arm64)-(full|client)\.(zip|tar\.gz)', name)
        if not match or (entry.get('platform'), entry.get('arch'), entry.get('edition')) != match.group(1, 2, 3):
            raise ValueError('release matrix target disagrees with filename')
        path = directory / name
        if path.is_symlink() or not path.is_file():
            raise ValueError('missing or unsafe release bundle')
        checksum = node.digest(path)
        if (entry.get('sha256') != checksum or entry.get('size') != path.stat().st_size
                or checksums[name] != checksum):
            raise ValueError('release archive digest or size mismatch')
        assets.append(path)
    macos.verify(directory, 1074)
    return sorted(assets) + [checksums_path, matrix_path]


def checked_node_assets(directory: Path, node_dir: Path) -> list[Path]:
    """Bind the four CI-tested Node packages into the full release through the matrix."""
    matrix = json.loads((directory / 'bezhands-release-matrix.json').read_text())
    entries = matrix.get('node_artifacts')
    if (not isinstance(entries, list) or len(entries) != 4
            or not all(isinstance(entry, dict) for entry in entries)
            or {entry.get('file') for entry in entries}
            != {f'bezhands-full-{platform}-{arch}.tar.gz'
                for platform in ('linux', 'darwin') for arch in ('amd64', 'arm64')}):
        raise ValueError('release matrix does not carry exactly the four Node packages')
    by_file = {entry['file']: entry for entry in entries}
    assets = []
    for platform, arch in NODE_TARGETS:
        name = f'bezhands-full-{platform}-{arch}.tar.gz'
        path = node_dir / name
        entry = by_file[name]
        if (entry.get('platform'), entry.get('arch')) != (platform, arch):
            raise ValueError('Node matrix target disagrees with filename')
        if path.is_symlink() or not path.is_file():
            raise ValueError('missing or unsafe Node package')
        checksum = node.digest(path)
        if entry.get('sha256') != checksum or node.sidecar_digest(path) != checksum:
            raise ValueError('Node package digest disagrees with the release matrix')
        assets.extend((path, path.with_name(path.name + '.sha256')))
    return assets


def verify_ci_and_node(repository: str, source: str, private_source: str,
                       version: int, ci_run: int, node_dir: Path,
                       *, node_release: str = 'published') -> dict:
    if node_release not in ('published', 'withheld'):
        raise ValueError('invalid Node release policy')
    if repository != REPOSITORY or not re.fullmatch(r'[0-9a-f]{40}', source):
        raise ValueError('invalid public source or repository')
    if not re.fullmatch(r'[0-9a-f]{40}', private_source):
        raise ValueError('invalid approved private Source-Commit')
    tag = f'node-v{version}-{source[:12]}'
    paths = {
        'commit': f'git/commits/{source}',
        'current': 'git/ref/heads/main',
        'run': f'actions/runs/{ci_run}',
        'jobs': f'actions/runs/{ci_run}/jobs?per_page=100',
    }
    if node_release == 'published':
        paths['release'] = f'releases/tags/{tag}'
    reads = {name: (lambda path=path: json.loads(node.gh('api', f'repos/{repository}/{path}')))
             for name, path in paths.items()}
    if node_release == 'published':
        reads['tag_commit'] = lambda: node.tag_commit(repository, tag)
    observed = node.parallel_reads(reads)
    response = observed['commit']
    node.verify_public_commit_response(source, source, response)
    lines = [line.strip() for line in response['message'].splitlines() if line.strip()]
    if not lines or lines[-1] != 'Source-Commit: ' + private_source:
        raise ValueError('sanitized snapshot does not bind the approved private Source-Commit')
    current = observed['current']
    if current.get('object', {}).get('sha') != source:
        raise ValueError('tested public source is no longer main')
    run = observed['run']
    if (run.get('name') != 'Public Product CI' or run.get('head_sha') != source
            or run.get('path') != WORKFLOW_PATH
            or not eligible_full_ci_ref(run.get('event'), run.get('head_branch'), version)
            or run.get('status') != 'completed' or run.get('conclusion') != 'success'):
        raise ValueError('full public product CI did not pass for the exact source')
    jobs = observed['jobs']['jobs']
    for name in ('Public product CI gate', 'Verify both macOS ShellMCP release packages'):
        if not any(job.get('name') == name and job.get('conclusion') == 'success' for job in jobs):
            raise ValueError('public CI did not pass required job: ' + name)
    targets = NODE_TARGETS
    packages = [(node_dir / f'bezhands-full-{platform}-{arch}.tar.gz', platform, arch)
                for platform, arch in targets]
    if node_release == 'published':
        if observed['tag_commit'] != source:
            raise ValueError('Node release tag does not bind the tested public source')
        release = observed['release']
        if release.get('draft') or release.get('prerelease') or release.get('tag_name') != tag:
            raise ValueError('matching Node release is not published')
        assets = [p for path, _, _ in packages
                  for p in (path, path.with_name(path.name + '.sha256'))]
        remote = {asset['name']: asset for asset in release.get('assets', [])}
        if (len(remote) != len(release.get('assets', []))
                or set(remote) != {p.name for p in assets}
                or not all(node.asset_matches(remote[p.name], p) for p in assets)):
            raise ValueError('downloaded Node release assets do not match published digests')
    for path, platform, arch in packages:
        if node.verify_package(path, arch, source, platform)['build_version'] != version:
            raise ValueError('Node package version differs from full release')
    return {'run': run, 'jobs': jobs}


def verify_ci_release_artifacts(repository: str, source: str, ci_run: int, attempt: int,
                                *, version: int | None = None, _state: dict | None = None) -> None:
    """Require the exact CI attempt that built and exercised these release artifacts."""
    if (repository != REPOSITORY or not re.fullmatch(r'[0-9a-f]{40}', source)
            or type(attempt) is not int or attempt < 1):
        raise ValueError('invalid CI release artifact identity')
    if _state is None:
        _state = node.parallel_reads({
            'run': lambda: json.loads(node.gh('api', f'repos/{repository}/actions/runs/{ci_run}')),
            'jobs': lambda: json.loads(node.gh('api', f'repos/{repository}/actions/runs/{ci_run}/attempts/{attempt}/jobs?per_page=100'))['jobs'],
        })
    run = _state['run']
    if (run.get('name') != 'Public Product CI' or run.get('head_sha') != source
            or run.get('path') != WORKFLOW_PATH
            or not eligible_full_ci_ref(run.get('event'), run.get('head_branch'), version)
            or run.get('status') != 'completed' or run.get('conclusion') != 'success'
            or run.get('run_attempt') != attempt):
        raise ValueError('release artifacts do not belong to the successful exact CI attempt')
    jobs = _state['jobs']

    def exact_success(job):
        return (job.get('status') == 'completed' and job.get('conclusion') == 'success'
                and job.get('run_id') == ci_run and job.get('head_sha') == source
                and type(job.get('run_attempt')) is int and job['run_attempt'] == attempt)

    verified = {}
    for pair in CI_RELEASE_PAIRS:
        name = f'Release bundles ({pair})'
        matches = [job for job in jobs if job.get('name') == name]
        if len(matches) != 1 or not exact_success(matches[0]):
            raise ValueError('CI did not pass exact release job: ' + name)
        verified[pair] = matches[0]
    lifecycle = [step for step in verified['linux_amd64'].get('steps', [])
                 if step.get('name') == CI_RELEASE_LIFECYCLE]
    if (len(lifecycle) != 1 or lifecycle[0].get('status') != 'completed'
            or lifecycle[0].get('conclusion') != 'success'):
        raise ValueError('CI did not exercise the exact release Ubuntu lifecycle')

    def exact_step(job, name):
        matches = [step for step in job.get('steps', []) if step.get('name') == name]
        return (len(matches) == 1 and matches[0].get('status') == 'completed'
                and matches[0].get('conclusion') == 'success')

    for name in CI_NODE_RUNTIME_JOB_NAMES:
        matches = [job for job in jobs if job.get('name') == name]
        if (len(matches) != 1 or not exact_success(matches[0])
                or not all(exact_step(matches[0], step) for step in CI_NODE_RUNTIME_STEPS)):
            raise ValueError('CI did not pass exact Node runtime acceptance: ' + name)
    gates = [job for job in jobs if job.get('name') == 'Public product CI gate']
    if len(gates) != 1 or not exact_success(gates[0]) or not exact_step(gates[0], CI_NODE_ATTESTATION_STEP):
        raise ValueError('CI did not bind every Node runtime acceptance receipt to the exact archive')

    if version is not None and version >= desktop.MIN_DESKTOP_VERSION:
        for name in desktop.DESKTOP_JOB_NAMES:
            matches = [job for job in jobs if job.get('name') == name]
            if len(matches) != 1 or not exact_success(matches[0]):
                raise ValueError('CI did not pass exact desktop installer job: ' + name)


def latest_release_tag(repository: str) -> str | None:
    """Read the current stable latest release; API errors remain UNKNOWN/fatal."""
    try:
        response = json.loads(node.gh(
            'api', 'graphql', '-f',
            'query=query($owner:String!, $name:String!){repository(owner:$owner,name:$name){latestRelease{tagName}}}',
            '-F', 'owner=' + repository.split('/', 1)[0],
            '-F', 'name=' + repository.split('/', 1)[1],
        ))
    except Exception as exc:
        raise ValueError('latest release readback is UNKNOWN; do not publish or retry blindly') from exc
    try:
        repo = response['data']['repository']
        release = repo['latestRelease']
    except (KeyError, TypeError) as exc:
        raise ValueError('latest release readback is UNKNOWN; do not publish or retry blindly') from exc
    if release is None:
        return None
    tag = release.get('tagName')
    if not isinstance(tag, str) or not tag:
        raise ValueError('latest release readback is UNKNOWN; do not publish or retry blindly')
    return tag


def exact_changelog_section(changelog: str, version: int) -> str:
    lines = changelog.splitlines()
    dotted = '.'.join(str(version))
    marker = re.compile(r'^## \[(?:' + re.escape(dotted) + '|' + str(version) + r')\](?:\s|$)')
    heads = [i for i, line in enumerate(lines) if marker.match(line)]
    if len(heads) != 1:
        raise ValueError('release requires exactly one changelog section for VERSION')
    start = heads[0] + 1
    end = next((i for i in range(start, len(lines)) if lines[i].startswith('## ')), len(lines))
    section = '\n'.join(lines[start:end]).strip()
    if not section or len(section.encode('utf-8')) > 48 * 1024:
        raise ValueError('release changelog must be nonempty and bounded')
    reserved = ('Public source:', 'Source-Commit:', 'Public CI run:', 'Node packages ship inside')
    if any(line.startswith(reserved) for line in section.splitlines()):
        raise ValueError('changelog contains reserved release provenance')
    return section


def format_release_body(changelog: str | None, source: str, private_source: str, version: int,
                        ci_run: int, node_release: str, desktop_note: str) -> str:
    section = exact_changelog_section(changelog, version) if changelog is not None else ''
    node_note = 'Bez Hands Full includes Server and Client. Standalone Client packages are also available.'
    if node_release != 'withheld':
        node_note += f' Separate Full release: {version}-{source[:12]}.'
    provenance = ('Public source: ' + source + '\nSource-Commit: ' + private_source
                  + '\nPublic CI run: ' + str(ci_run) + '\n' + node_note
                  + '\nRuntime macOS archives are not Apple Developer ID signed or notarized.'
                  + desktop_note)
    return (section + '\n\n---\n\n' if section else '') + provenance


def read_checked_changelog(source: str) -> str:
    if not re.fullmatch(r'[0-9a-f]{40}', source):
        raise ValueError('invalid source commit for release changelog')
    return subprocess.check_output(
        ['git', '-C', str(Path(__file__).resolve().parents[1]), '--no-replace-objects',
         'show', source + ':CHANGELOG.md'], stderr=subprocess.PIPE, timeout=15,
    ).decode('utf-8')


def publish(directory: Path, source: str, private_source: str, version: int,
            ci_run: int, node_dir: Path, *, ci_artifact_attempt: int | None = None,
            desktop_directory: Path | None = None, node_release: str = 'published',
            channel_head=None) -> None:
    if node_release not in ('published', 'withheld'):
        raise ValueError('invalid Node release policy')
    if version < 1074:
        raise ValueError('full release build must be at least 1074')
    repository = REPOSITORY
    native_required = version >= desktop.MIN_DESKTOP_VERSION
    if native_required and desktop_directory is None:
        raise ValueError('desktop installer directory is required for every release since v1181')
    if native_required and (type(ci_artifact_attempt) is not int or ci_artifact_attempt < 1):
        raise ValueError('desktop publication requires the exact CI artifact attempt')
    if not native_required and desktop_directory is not None:
        raise ValueError('legacy releases retain their exact asset set without desktop installers')
    assets = checked_assets(directory, source, version)
    desktop_note = ''
    if native_required:
        manifest, native_assets = desktop.verify_desktop_installers(
            desktop_directory, source, version, attempt=ci_artifact_attempt)
        manifest_path = directory / 'bezhands-desktop-installers.json'
        desktop.write_manifest(manifest_path, manifest)
        assets = [*assets, *native_assets, manifest_path]
        mac_ready = manifest['installers']['macos']['status'] == 'ready'
        desktop_note = ('\nDesktop installers: Windows and notarized macOS available.' if mac_ready else
                        '\nDesktop installers: Windows and macOS (Intel and Apple Silicon). The DMG is ad hoc signed, without Developer ID or Apple notarization. Verify SHA-256 before opening. For a trusted copy blocked as unidentified, use System Settings → Privacy & Security → Open Anyway.')
    assets.extend(checked_node_assets(directory, node_dir))
    ci_state = verify_ci_and_node(repository, source, private_source, version, ci_run, node_dir,
                                  node_release=node_release)
    if ci_artifact_attempt is not None:
        verify_ci_release_artifacts(repository, source, ci_run, ci_artifact_attempt, version=version, _state=ci_state)
    changelog = read_checked_changelog(source) if version >= 1251 else None
    body = format_release_body(changelog, source, private_source, version, ci_run, node_release, desktop_note)
    tag = f'v{version}'
    # These reads all precede the first mutation. Keep complete pagination,
    # but use the maximum page size as release history grows.
    before = node.parallel_reads({
        'latest': lambda: latest_release_tag(repository),
        'tag': lambda: node.tag_commit(repository, tag, allow_missing=True),
        'releases': lambda: node.gh('api', f'repos/{repository}/releases?per_page=100',
                                    '--paginate', '--jq', '.[].tag_name').decode().splitlines(),
    })
    latest_before = before['latest']
    if before['tag'] is not None:
        raise ValueError('full release tag already exists; reconcile it without replay')
    if tag in before['releases']:
        raise ValueError('full release or draft already exists; reconcile it without replay')
    pending_head = channel_head.begin(CHANNEL_REPOSITORY, 'fleet', version, tag, source) if channel_head else None
    # Exact refs are created once. A failed/unknown mutation is never replayed.
    node.gh('api', f'repos/{repository}/git/refs', '--method', 'POST',
            '-f', 'ref=refs/tags/' + tag, '-f', 'sha=' + source)
    node.verify_tag(repository, tag, source)
    release = json.loads(node.gh('api', f'repos/{repository}/releases', '--method', 'POST',
        '-f', 'tag_name=' + tag, '-f', 'target_commitish=' + source, '-F', 'draft=true',
        '-f', 'make_latest=false', '-f', 'name=Bez Hands ' + tag,
        '-f', 'body=' + body))
    if (type(release.get('id')) is not int or release.get('tag_name') != tag or not release.get('draft')
            or release.get('name') != 'Bez Hands ' + tag
            or (changelog is not None and release.get('body') != body)):
        raise ValueError('unexpected draft release response')

    def upload_asset(path: Path) -> dict:
        asset = json.loads(node.gh('api', f'https://uploads.github.com/repos/{repository}/releases/{release["id"]}/assets' + node.asset_query(path.name),
            '--method', 'POST', '-H', 'Content-Type: application/octet-stream', '--input', str(path)))
        if not node.asset_matches(asset, path):
            raise ValueError('GitHub uploaded asset digest mismatch')
        return asset

    uploaded = {}
    executor = ThreadPoolExecutor(max_workers=4)
    try:
        ordered = sorted(assets, key=lambda path: path.stat().st_size, reverse=True)
        futures = {executor.submit(upload_asset, path): path for path in ordered}
        for future in as_completed(futures):
            uploaded[futures[future].name] = future.result()
    finally:
        # Each upload is attempted once. On failure cancel queued work, settle
        # in-flight calls, and leave the release as a draft for reconciliation.
        executor.shutdown(wait=True, cancel_futures=True)
    # Recheck CI, Node and public main immediately before publishing the draft.
    # Each phase fetches fresh state. Only the CI reads within one phase are
    # shared with the artifact gate; nothing is reused across the uploads.
    ci_state = verify_ci_and_node(repository, source, private_source, version, ci_run, node_dir,
                                  node_release=node_release)
    if ci_artifact_attempt is not None:
        verify_ci_release_artifacts(repository, source, ci_run, ci_artifact_attempt, version=version, _state=ci_state)
    node.verify_tag(repository, tag, source)
    final = json.loads(node.gh('api', f'repos/{repository}/releases/{release["id"]}',
                               '--method', 'PATCH', '-F', 'draft=false', '-f', 'make_latest=false'))
    remote = {asset['name']: asset for asset in final.get('assets', [])}
    if (final.get('id') != release['id'] or final.get('tag_name') != tag or final.get('draft') is not False
            or final.get('name') != 'Bez Hands ' + tag
            or (changelog is not None and final.get('body') != body)
            or set(remote) != set(uploaded) or not all(node.asset_matches(remote[p.name], p) for p in assets)):
        raise ValueError('published release identity or asset closure was not confirmed; do not retry blindly')
    latest_after = latest_release_tag(repository)
    if latest_after != latest_before:
        raise ValueError('GitHub latest changed despite make_latest=false; publication is complete but latest requires reconciliation')
    if channel_head:
        node.verify_tag(repository, tag, source)
        channel_head.confirm(pending_head, final, assets, node.asset_matches)
    print(json.dumps({'published': True, 'tag': tag, 'public_source': source,
                      'private_source': private_source, 'node_release': node_release,
                      'latest_requested': False,
                      'latest_before': latest_before, 'latest_after': latest_after,
                      'assets': [p.name for p in assets]}))


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--directory', required=True, type=Path)
    parser.add_argument('--node-directory', required=True, type=Path)
    parser.add_argument('--desktop-directory', type=Path,
                        help='Exact Windows and macOS CI artifact directories; required since v1181')
    parser.add_argument('--source', required=True)
    parser.add_argument('--private-source', required=True)
    parser.add_argument('--version', required=True, type=int)
    parser.add_argument('--ci-run', required=True, type=int)
    parser.add_argument('--ci-artifact-attempt', type=int,
                        help='Require release jobs and lifecycle from this exact CI attempt')
    parser.add_argument('--node-release', required=True, choices=('published', 'withheld'),
                        help='published: verify and require the node-v release; '
                             'withheld: carry the Node packages in the full release only')
    add_channel_store_argument(parser)
    args = parser.parse_args()
    publish(args.directory, args.source, args.private_source, args.version,
            args.ci_run, args.node_directory, ci_artifact_attempt=args.ci_artifact_attempt,
            desktop_directory=args.desktop_directory, node_release=args.node_release,
            channel_head=publisher_channel_head(args.channel_store, 'fleet'))


if __name__ == '__main__':
    main()
