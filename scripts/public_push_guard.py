#!/usr/bin/env python3
"""Refuse a push that would publish a key, an internal address or private notes.

A public push cannot be taken back, so every outgoing commit is checked, not
only the final files. Owner-specific names live in a local rules file outside
the repository. A finding names the commit, file and rule number, never the text.
"""
from __future__ import annotations

import argparse
import fnmatch
import os
from pathlib import Path
import re
import shlex
import subprocess
import sys

MARKER = '# bezhands public push guard'
ZERO = re.compile(r'0+')
SECRETS = tuple(re.compile(p) for p in (
    r'-----BEGIN [A-Z ]*PRIVATE KEY-----',
    r'\bgh[pousr]_[A-Za-z0-9]{36,}\b', r'\bgithub_pat_[A-Za-z0-9_]{50,}\b',
    r'\bsk-[A-Za-z0-9_-]{32,}\b', r'\bAKIA[0-9A-Z]{16}\b', r'\bxox[abprs]-[A-Za-z0-9-]{20,}\b',
))
PRIVATE_PATHS = ('.env', '*/.env', '*.pem', '*.p12', 'private/*', '.gitpublic/*', '.agents/tasks/*', '.planning/*')


def parse_rules(text: str):
    """Lines are literals, `regex:<pattern>` or `ignore:<path glob>`."""
    patterns, ignored = [], []
    for line in (raw.strip() for raw in text.splitlines()):
        if line.startswith('ignore:'):
            ignored.append(line[7:])
        elif line and not line.startswith('#'):
            patterns.append(re.compile(line[6:] if line.startswith('regex:') else re.escape(line)))
    return patterns, ignored


def findings(patch: str, patterns, ignored):
    """Pure: (commit, path, rule) for each added line or path that must stay private."""
    commit = path = before = ''
    result = set()
    for line in patch.splitlines():
        if line.startswith('commit '):
            commit, path = line[7:19], ''
        elif line.startswith('+++ ') and before.startswith('--- '):
            path = line[6:].strip('"') if line[4:] != '/dev/null' else ''
            if path and any(fnmatch.fnmatch(path, glob) for glob in PRIVATE_PATHS):
                result.add((commit, path, 'private path'))
        elif line.startswith('+') and path and not any(fnmatch.fnmatch(path, glob) for glob in ignored):
            if any(p.search(line) for p in SECRETS):
                result.add((commit, path, 'secret'))
            result.update((commit, path, f'local rule {n}') for n, p in enumerate(patterns, 1) if p.search(line))
        before = line
    return sorted(result)


def git(repo, *args) -> str:
    return subprocess.run(['git', '-C', str(repo), *args], check=True, capture_output=True, timeout=120,
                          ).stdout.decode('utf-8', 'replace')


def install(repo: Path, rules: Path) -> None:
    hook = Path(git(repo, 'rev-parse', '--path-format=absolute', '--git-path', 'hooks').strip()) / 'pre-push'
    if hook.exists() and MARKER not in hook.read_text(errors='replace'):
        raise RuntimeError(f'existing pre-push hook is preserved: {hook}')
    copy = hook.with_name('bezhands-public-push-guard.py')
    hook.parent.mkdir(parents=True, exist_ok=True)
    copy.write_bytes(Path(__file__).read_bytes())
    command = ' '.join(shlex.quote(str(v)) for v in (sys.executable, copy, 'run', '--rules', rules.resolve()))
    hook.write_text(f'#!/bin/sh\n{MARKER}\nexec {command} "$@"\n')
    hook.chmod(0o755)


def run(rules: Path, remote: str, updates: list[str]) -> int:
    if not rules.is_file():
        raise RuntimeError(f'local rules are missing: {rules}')
    patterns, ignored = parse_rules(rules.read_text())
    found = []
    for update in updates:
        _, local, _, _ = update.split()
        if ZERO.fullmatch(local):
            continue
        # -m: a merge can add its own text, so its result is checked as well.
        found += findings(git(os.getcwd(), '-c', 'core.quotePath=false', 'log', '-p', '-m', '--no-color', '--dst-prefix=b/', '--no-ext-diff', '--no-renames',
                              '--format=commit %H', local, '--not', '--remotes=' + remote), patterns, ignored)
    for commit, path, rule in found[:40]:
        print(f'{commit} {path}: {rule}', file=sys.stderr)
    if found:
        print('public push refused: remove this from every outgoing commit', file=sys.stderr)
    return int(bool(found))


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest='command', required=True)
    setup = sub.add_parser('install')
    setup.add_argument('--repo', type=Path, default=Path.cwd())
    setup.add_argument('--rules', type=Path, required=True)
    check = sub.add_parser('run')
    check.add_argument('--rules', type=Path, required=True)
    check.add_argument('remote')
    check.add_argument('url')
    args = parser.parse_args(argv)
    try:
        if args.command == 'install':
            install(args.repo, args.rules)
            return 0
        return run(args.rules, args.remote, sys.stdin.read().splitlines())
    except (OSError, RuntimeError, ValueError, re.error, subprocess.SubprocessError) as error:
        print(f'public push refused: {error}', file=sys.stderr)
        return 1


if __name__ == '__main__':
    raise SystemExit(main())
