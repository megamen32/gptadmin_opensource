#!/usr/bin/env python3
"""Prepare the commit that moves public main to a finished release/<VERSION>.

Installed nodes accept a release only if its commit ends with one
`Source-Commit: <sha>` line, so an ordinary merge would stop their updates.
The tool creates the commit object and prints its id. It never moves a branch
and never pushes.
"""
from __future__ import annotations

import argparse
import re
import subprocess
import sys


def refusal(branch: str, main_version: str, branch_version: str, contains_main: bool) -> str | None:
    """Pure decision: why this branch cannot become the release, or None."""
    match = re.fullmatch(r'release/([1-9][0-9]*)', branch)
    if not match:
        return 'branch must be release/<VERSION>'
    if branch_version != match[1]:
        return f'VERSION is {branch_version}, expected {match[1]}'
    if not main_version.isdigit() or int(branch_version) <= int(main_version):
        return f'VERSION must be greater than {main_version} on main'
    if not contains_main:
        return f'merge main into {branch} first'
    return None


def message(version: str, source: str) -> str:
    return f'Release {version}\n\nSource-Commit: {source}\n'


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--repo', default='.')
    parser.add_argument('--main', default='origin/main')
    parser.add_argument('--branch', required=True, help='release/<VERSION>')
    parser.add_argument('--head', help='revision of the branch, default: the branch itself')
    args = parser.parse_args(argv)

    def git(*values: str, data: str | None = None) -> str:
        return subprocess.run(['git', '-C', args.repo, *values], input=data, text=True, check=True,
                              capture_output=True, timeout=60).stdout.strip()
    try:
        base = git('rev-parse', '--verify', args.main + '^{commit}')
        head = git('rev-parse', '--verify', (args.head or args.branch) + '^{commit}')
        contains = git('merge-base', base, head) == base
        version = git('show', head + ':VERSION')
        why = refusal(args.branch, git('show', base + ':VERSION'), version, contains)
        if why:
            print('release refused: ' + why, file=sys.stderr)
            return 1
        commit = git('commit-tree', head + '^{tree}', '-p', base, '-p', head, data=message(version, head))
    except subprocess.CalledProcessError as error:
        print('release refused: ' + (error.stderr or '').strip(), file=sys.stderr)
        return 1
    print(commit)
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
