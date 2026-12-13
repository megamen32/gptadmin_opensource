#!/usr/bin/env python3
"""Read-only comparison of a guarded receipt with fetched Git refs."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import subprocess
import sys

OID = re.compile(r'^[0-9a-f]{40}$')


def decide(receipt, observed, consumer_hash):
    source, parent, public = (receipt.get(k) for k in ('private_source', 'public_parent', 'public_commit'))
    valid = all(isinstance(v, str) and OID.fullmatch(v) for v in (source, parent, public))
    site_gate = receipt.get('site_gate')
    current = (valid and receipt.get('pushed') is True and receipt.get('scanner_passed') is True
               and isinstance(site_gate, dict) and site_gate.get('source') == source
               and site_gate.get('passed') is True
               and observed.get('private_head') == source and observed.get('public_head') == public
               and observed.get('public_parent') == parent and observed.get('public_source') == source)
    consumer = ('verified_public_cli_bytes' if current and consumer_hash is not None
                and consumer_hash == observed.get('cli_sha256') else 'unverified')
    return {'private_source': source if valid else None, 'public_parent': parent if valid else None,
            'public_commit': public if valid else None, 'publication': 'current' if current else 'stale',
            'release': 'unverified', 'consumer': consumer,
            'consumer_scope': 'fixture CLI bytes only; not installation or deployed runtime' if consumer != 'unverified' else None}


def git(repo, *args):
    return subprocess.check_output(['git', '-C', str(repo), *args], stderr=subprocess.DEVNULL, timeout=15).decode().strip()


def observe(private, public, commit, public_ref):
    private_head = git(private, 'rev-parse', 'refs/remotes/origin/main')
    public_head = git(public, 'rev-parse', public_ref)
    parent = git(public, 'rev-parse', commit + '^')
    lines = git(public, 'show', '-s', '--format=%B', commit).splitlines()
    trailers = [line for line in lines if line.startswith('Source-Commit: ')]
    source = trailers[0][len('Source-Commit: '):] if len(trailers) == 1 and lines[-1] == trailers[0] else None
    cli = subprocess.check_output(['git', '-C', str(public), 'show', commit + ':cli.py'], stderr=subprocess.DEVNULL, timeout=15)
    return {'private_head': private_head, 'public_head': public_head, 'public_parent': parent,
            'public_source': source, 'cli_sha256': hashlib.sha256(cli).hexdigest()}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--receipt', type=Path, required=True)
    parser.add_argument('--private-repo', type=Path, required=True)
    parser.add_argument('--public-repo', type=Path, required=True)
    parser.add_argument('--public-ref', default='refs/remotes/public/main')
    parser.add_argument('--consumer-cli', type=Path, help='explicitly authorized local read-only CLI fixture')
    args = parser.parse_args()
    try:
        receipt = json.loads(args.receipt.read_text())
        commit = receipt.get('public_commit')
        if not isinstance(commit, str) or not OID.fullmatch(commit):
            raise ValueError('invalid public commit')
        if not re.fullmatch(r'refs/remotes/[A-Za-z0-9._/-]+', args.public_ref):
            raise ValueError('invalid public ref')
        observed = observe(args.private_repo, args.public_repo, commit, args.public_ref)
        if args.consumer_cli and args.consumer_cli.stat().st_size > 16 * 1024 * 1024:
            raise ValueError('consumer fixture exceeds limit')
        consumer_hash = hashlib.sha256(args.consumer_cli.read_bytes()).hexdigest() if args.consumer_cli else None
        report = decide(receipt, observed, consumer_hash)
    except (OSError, ValueError, TypeError, subprocess.SubprocessError):
        report = {'publication': 'unverified', 'release': 'unverified', 'consumer': 'unverified'}
    print(json.dumps(report, sort_keys=True))
    return 0 if report['publication'] == 'current' and (not args.consumer_cli or report['consumer'] != 'unverified') else 1


if __name__ == '__main__':
    sys.exit(main())
