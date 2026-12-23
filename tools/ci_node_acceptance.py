#!/usr/bin/env python3
"""Bind every Linux Node runtime shard to one exact immutable CI archive."""
from __future__ import annotations

import argparse
import json
from pathlib import Path
import re

try:
    from .publish_node_release import digest, verify_package
except ImportError:
    from publish_node_release import digest, verify_package

SUITES = ('general', 'ordered', 'restart-upgrade')
SCHEMA = 'gptadmin.node-acceptance/v1'


def expected_receipt(source: str, run_id: int, attempt: int, version: int,
                     suite: str, archive_sha256: str) -> dict:
    if (re.fullmatch(r'[0-9a-f]{40}', source) is None
            or re.fullmatch(r'[0-9a-f]{64}', archive_sha256) is None
            or type(run_id) is not int or run_id <= 0
            or type(attempt) is not int or attempt <= 0
            or type(version) is not int or version <= 0 or suite not in SUITES):
        raise ValueError('invalid Node acceptance identity')
    return {'schema': SCHEMA, 'source': source, 'run_id': run_id, 'attempt': attempt,
            'version': version, 'suite': suite, 'archive_sha256': archive_sha256}


def archive_digest(path: Path, source: str, version: int) -> str:
    if path.name != 'bezhands-full-linux-amd64.tar.gz':
        raise ValueError('wrong Node acceptance archive name')
    manifest = verify_package(path, 'amd64', source, 'linux')
    if manifest['build_version'] != version:
        raise ValueError('Node acceptance version differs from exact source')
    return digest(path)


def read_receipt(path: Path) -> dict:
    if path.is_symlink() or not path.is_file() or path.stat().st_size > 4096:
        raise ValueError('invalid bounded Node acceptance receipt')
    def unique_fields(pairs):
        value = {}
        for key, item in pairs:
            if key in value:
                raise ValueError('duplicate Node acceptance receipt field')
            value[key] = item
        return value
    value = json.loads(path.read_text(), object_pairs_hook=unique_fields)
    if not isinstance(value, dict):
        raise ValueError('invalid Node acceptance receipt')
    return value


def require_receipts(directory: Path, source: str, run_id: int, attempt: int,
                     version: int, archive_sha256: str) -> None:
    artifact_names = {suite: f'node-acceptance-{suite}-{source}-{attempt}' for suite in SUITES}
    if directory.is_symlink() or {p.name for p in directory.iterdir()} != set(artifact_names.values()):
        raise ValueError('missing or unexpected Node acceptance artifact')
    for suite, artifact_name in artifact_names.items():
        artifact = directory / artifact_name
        if artifact.is_symlink() or not artifact.is_dir() or {p.name for p in artifact.iterdir()} != {f'{suite}.json'}:
            raise ValueError('unexpected Node acceptance artifact contents')
        if read_receipt(artifact / f'{suite}.json') != expected_receipt(
                source, run_id, attempt, version, suite, archive_sha256):
            raise ValueError(f'Node acceptance receipt differs from exact archive: {suite}')


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action', choices=('record', 'unchanged', 'all'))
    parser.add_argument('--archive', type=Path, required=True)
    parser.add_argument('--source', required=True)
    parser.add_argument('--run-id', type=int, required=True)
    parser.add_argument('--attempt', type=int, required=True)
    parser.add_argument('--version', type=int, required=True)
    parser.add_argument('--suite', choices=SUITES)
    parser.add_argument('--receipts', type=Path, required=True)
    args = parser.parse_args()
    if args.action == 'all':
        if args.suite is not None:
            raise ValueError('aggregate acceptance must cover every suite')
        checksum = archive_digest(args.archive, args.source, args.version)
        require_receipts(args.receipts, args.source, args.run_id, args.attempt, args.version, checksum)
        print('All Linux Node acceptance suites exercised archive SHA256 ' + checksum)
        return
    if args.suite is None:
        raise ValueError('individual acceptance requires one exact suite')
    path = args.receipts / f'{args.suite}.json'
    # Before each suite validate the package's complete archive closure,
    # executable architecture, manifest, version, and SHA256 sidecar.
    if args.action == 'record':
        checksum = archive_digest(args.archive, args.source, args.version)
        args.receipts.mkdir(parents=True, exist_ok=True)
        with path.open('x') as out:
            json.dump(expected_receipt(args.source, args.run_id, args.attempt, args.version,
                                      args.suite, checksum), out, sort_keys=True)
            out.write('\n')
    else:
        # No successful receipt if a fixture modified the archive or sidecar.
        checksum = archive_digest(args.archive, args.source, args.version)
        if read_receipt(path) != expected_receipt(args.source, args.run_id, args.attempt,
                                                 args.version, args.suite, checksum):
            raise ValueError('Node package changed during runtime acceptance')
    print(f'{args.suite}: Node package SHA256 {checksum}')


if __name__ == '__main__':
    main()
