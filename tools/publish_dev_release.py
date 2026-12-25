#!/usr/bin/env python3
"""Publish one CI-tested build of release/<N> as a prerelease of the dev channel.

The release v<N>-dev.<k>-<source12> carries only the four Full packages and the
matrix that binds them to the source. Other channels skip prereleases. Few dev
builds are kept: the public feed the other readers use lists only the newest entries.
"""
import argparse
import json
import os
from pathlib import Path
import sys

sys.path[:0] = [str(Path(__file__).resolve().parent), str(Path(__file__).resolve().parents[1])]
import publish_node_release as node
from merge_release_shards import MATRIX_SCHEMA, NODE_TARGETS, validate_node_packages
from scripts.gptadmin_node_autoupdate import FINAL_BUILD, dev_build, dev_channel_order

# A write to a renamed repository is not redirected: use the name of this run.
REPOSITORY = os.environ.get('GITHUB_REPOSITORY') or node.REPOSITORY
DEFAULT_KEEP = 3
# releases.atom lists ten entries and must keep room for final releases.
MAX_KEEP = 5
MATRIX = 'bezhands-release-matrix.json'


def next_dev_tag(rows, version, source):
    """Tag for a green build of release/<version>; None when nothing should be published."""
    orders = [order for order in map(dev_channel_order, rows) if order]
    builds = [dev_build(row['tag_name']) for row in rows if dev_channel_order(row) and dev_build(row['tag_name'])]
    if any(order[1] == FINAL_BUILD and order[0] >= version for order in orders):
        return None
    if any((build[0], build[2]) == (version, source[:12]) for build in builds):
        return None
    number = max((build[1] for build in builds if build[0] == version), default=0) + 1
    return f'v{version}-dev.{number}-{source[:12]}'


def stale_dev_releases(rows, keep):
    """Published dev builds of finished versions and all but the newest `keep`."""
    ordered = [(order, row) for row in rows if (order := dev_channel_order(row))]
    final = max((order[0] for order, _ in ordered if order[1] == FINAL_BUILD), default=0)
    builds = sorted((item for item in ordered if item[0][1] != FINAL_BUILD), key=lambda item: item[0])
    kept = {row['tag_name'] for order, row in builds[-keep:] if order[0] > final}
    return [row for row in rows if any(row is build for _, build in builds) and row['tag_name'] not in kept]


def api(path, *args):
    output = node.gh('api', f'repos/{REPOSITORY}/{path}', *args)
    return json.loads(output) if output.strip() else None


def follows_newest_build(rows, source):
    """A repeated old CI run must not become the newest dev build."""
    builds = [(order, row) for row in rows if (order := dev_channel_order(row)) and order[1] != FINAL_BUILD]
    if not builds:
        return True
    newest = dev_build(max(builds, key=lambda item: item[0])[1]['tag_name'])[2]
    return api(f'compare/{newest}...{source}')['status'] == 'ahead'


def publish(directory, source, version, keep=DEFAULT_KEEP):
    rows = api('releases?per_page=100')
    tag = next_dev_tag(rows, version, source)
    if tag is None or not follows_newest_build(rows, source):
        print(json.dumps({'published': False, 'source': source, 'reason': 'not newer than published releases'}))
        return None
    for platform, arch in NODE_TARGETS:
        package = directory / f'bezhands-full-{platform}-{arch}.tar.gz'
        if node.verify_package(package, arch, source, platform)['build_version'] != version:
            raise ValueError('Full package version differs from the release branch')
    entries = validate_node_packages(directory)
    (directory / MATRIX).write_text(json.dumps({'schema': MATRIX_SCHEMA, 'build_version': version,
                                                'git_commit': source, 'node_artifacts': entries}, indent=2) + '\n')
    assets = [directory / name for entry in entries for name in (entry['file'], entry['file'] + '.sha256')]
    for row in rows:
        if row.get('draft') and dev_build(row.get('tag_name')):
            api(f'releases/{row["id"]}', '--method', 'DELETE')
    release = api('releases', '--method', 'POST', '-f', 'tag_name=' + tag, '-f', 'target_commitish=' + source,
                  '-f', 'name=Bez Hands ' + tag, '-F', 'draft=true', '-F', 'prerelease=true',
                  '-f', 'make_latest=false', '-f', f'body=Dev build of release/{version} for testing. Source: {source}')
    for path in [*assets, directory / MATRIX]:
        uploaded = json.loads(node.gh('api', f'https://uploads.github.com/repos/{REPOSITORY}/releases/'
                                      f'{release["id"]}/assets' + node.asset_query(path.name), '--method', 'POST',
                                      '-H', 'Content-Type: application/octet-stream', '--input', str(path)))
        if not node.asset_matches(uploaded, path):
            raise ValueError('uploaded dev asset digest differs')
    final = api(f'releases/{release["id"]}', '--method', 'PATCH', '-F', 'draft=false',
                '-F', 'prerelease=true', '-f', 'make_latest=false')
    if dev_channel_order(final) is None or final['tag_name'] != tag:
        raise ValueError('dev release publication is not confirmed')
    removed = []
    for row in stale_dev_releases([final, *(row for row in rows if not row.get('draft'))], keep):
        api(f'releases/{row["id"]}', '--method', 'DELETE')
        api('git/refs/tags/' + row['tag_name'], '--method', 'DELETE')
        removed.append(row['tag_name'])
    print(json.dumps({'published': True, 'tag': tag, 'source': source, 'removed': removed}))
    return tag


def retained_builds(text):
    if not text.isdecimal() or not 1 <= int(text) <= MAX_KEEP:
        raise argparse.ArgumentTypeError(f'must be a whole number from 1 to {MAX_KEEP}')
    return int(text)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--directory', required=True, type=Path)
    parser.add_argument('--source', required=True)
    parser.add_argument('--version', required=True, type=int)
    parser.add_argument('--keep', type=retained_builds, default=DEFAULT_KEEP,
                        help=f'dev builds to keep, 1 to {MAX_KEEP} (default: %(default)s); older ones are deleted')
    args = parser.parse_args()
    publish(args.directory, args.source, args.version, args.keep)


if __name__ == '__main__':
    main()
