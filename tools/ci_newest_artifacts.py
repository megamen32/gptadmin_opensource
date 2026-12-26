#!/usr/bin/env python3
"""Take each artifact of one CI run from the newest attempt that made it.

"Re-run failed jobs" keeps the artifacts of the jobs that passed before, under
the number of their own attempt. Run and commit are fixed by the download, and
acceptance receipts bind the archive by SHA256. Stable publication does not use
this: it still demands one exact attempt.
"""
from __future__ import annotations

import argparse
from pathlib import Path
import re
import shutil


def newest(directory: Path, names, source: str, attempt: int) -> dict[str, tuple[int, Path]]:
    if re.fullmatch(r'[0-9a-f]{40}', source) is None or type(attempt) is not int or attempt < 1:
        raise ValueError('invalid CI artifact identity')
    if directory.is_symlink() or not directory.is_dir():
        raise ValueError('CI artifact directory is missing or unsafe')
    found: dict[str, tuple[int, Path]] = {}
    for child in directory.iterdir():
        match = re.fullmatch(r'(.+)-' + source + r'-([1-9][0-9]*)', child.name)
        if (match is None or match[1] not in names or int(match[2]) > attempt
                or child.is_symlink() or not child.is_dir()):
            raise ValueError('unexpected CI artifact: ' + child.name)
        found[match[1]] = max(found.get(match[1], (0, child)), (int(match[2]), child))
    if set(found) != set(names):
        raise ValueError('missing CI artifact: ' + ', '.join(sorted(set(names) - set(found))))
    return found


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('names', nargs='+')
    parser.add_argument('--directory', type=Path, required=True)
    parser.add_argument('--source', required=True)
    parser.add_argument('--attempt', type=int, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    chosen = newest(args.directory, args.names, args.source, args.attempt)
    args.output.mkdir(parents=True, exist_ok=True)
    for name, (made_in, folder) in sorted(chosen.items()):
        for path in sorted(folder.iterdir()):
            target = args.output / path.name
            if path.is_symlink() or not path.is_file() or target.exists():
                raise ValueError('unexpected CI artifact contents: ' + path.name)
            shutil.move(path, target)
        print(f'{name}: attempt {made_in}')


if __name__ == '__main__':
    main()
