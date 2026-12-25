#!/usr/bin/env python3
"""Select the previous published Node build, independent of updater channels."""
import argparse
import json
import re
import sys


def archive_name(version):
    return ("gptadmin-node" if version <= 1275 else "bezhands-full") + "-linux-amd64.tar.gz"
TAG = re.compile(r"(?:v([1-9][0-9]*)|node-v([1-9][0-9]*)-[0-9a-f]{7,40})")


def previous_release(releases, candidate):
    """Return the official tag and asset digest of the newest build below the
    candidate; never fall back past one that has no usable package."""
    choices, newest = [], 0
    for row in releases:
        tag = row["tag_name"]
        match = TAG.fullmatch(tag)
        if not match or row.get("draft") or row.get("prerelease") or not row.get("published_at"):
            continue
        version = int(match[1] or match[2])
        if version >= candidate:
            continue
        newest = max(newest, version)
        for asset in row.get("assets", ()):
            if asset["name"] == archive_name(version):
                choices.append(((version, bool(match[1])), tag, asset.get("digest")))
    choices = [choice for choice in choices if choice[0][0] == newest]
    if not choices:
        raise ValueError(f"no previous published Node package for build {candidate}")
    best_rank = max(choice[0] for choice in choices)
    best = {(tag, digest) for rank, tag, digest in choices if rank == best_rank}
    if len(best) != 1:
        raise ValueError("ambiguous previous published Node package")
    tag, digest = best.pop()
    if not isinstance(digest, str) or not re.fullmatch(r"sha256:[0-9a-f]{64}", digest):
        raise ValueError(f"previous Node package {tag} has no verified SHA-256 digest")
    return tag, digest.removeprefix("sha256:")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("candidate", type=int)
    args = parser.parse_args()
    pages = json.load(sys.stdin)
    releases = [row for page in pages for row in page]
    tag, digest = previous_release(releases, args.candidate)
    match = TAG.fullmatch(tag)
    print(tag, digest, archive_name(int(match[1] or match[2])))


if __name__ == "__main__":
    main()
