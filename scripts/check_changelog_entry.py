#!/usr/bin/env python3
"""Require a pull request into release/<VERSION> to add a CHANGELOG.md entry.

The decision is a pure function of the unified diff of CHANGELOG.md; git is
read only in the thin adapter below.
"""
import argparse
import re
import subprocess
import sys

_SHA = re.compile(r"[0-9a-f]{40}")


_HUNK = re.compile(r"^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@")
_UNRELEASED = re.compile(r"не выпущен|unreleased", re.IGNORECASE)


def added_lines(changelog_diff: str) -> list[tuple[int, str]]:
    """Return (new line number, text) of every line the diff adds."""
    added, number = [], 0
    for line in changelog_diff.splitlines():
        hunk = _HUNK.match(line)
        if hunk:
            number = int(hunk.group(1))
        elif line.startswith("+") and not line.startswith("+++"):
            added.append((number, line[1:]))
            number += 1
        elif line.startswith("\\"):
            pass  # "\ No newline at end of file" belongs to neither file version
        elif not line.startswith("-"):
            number += 1
    return added


def section_of(changelog: list[str], number: int) -> str:
    """Return the nearest `## ` heading at or above 1-based line `number`."""
    for line in reversed(changelog[:number]):
        if line.startswith("## "):
            return line
    return ""


def added_entries(changelog_diff: str, changelog: str) -> list[str]:
    """Added lines with content that sit in an unreleased section."""
    lines = changelog.splitlines()
    entries = []
    for number, raw in added_lines(changelog_diff):
        text = raw.strip()
        if not text or text.startswith("#") or set(text) <= set("-*_ "):
            continue
        if _UNRELEASED.search(section_of(lines, number)):
            entries.append(text)
    return entries


def verdict(changelog_diff: str, changelog: str) -> tuple[bool, str]:
    entries = added_entries(changelog_diff, changelog)
    if entries:
        return True, f"CHANGELOG.md: {len(entries)} new line(s) in the unreleased section"
    return False, ("CHANGELOG.md has no new entry in the unreleased section of this release. "
                   "Add one user-facing line there, or push with GPTADMIN_SKIP_CHANGELOG=1 "
                   "if the change has no user-visible effect.")


def _changelog_diff(base: str, head: str) -> str:
    for sha in (base, head):
        if not _SHA.fullmatch(sha):
            raise ValueError(f"expected a full commit SHA, got {sha!r}")
    return subprocess.check_output(
        ["git", "diff", "--no-color", "--no-ext-diff", "--unified=0", f"{base}...{head}", "--", "CHANGELOG.md"], text=True)


def _changelog_at(head: str) -> str:
    shown = subprocess.run(["git", "show", f"{head}:CHANGELOG.md"], capture_output=True, text=True)
    return shown.stdout if shown.returncode == 0 else ""


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", required=True)
    parser.add_argument("--head", required=True)
    options = parser.parse_args(argv)
    ok, message = verdict(_changelog_diff(options.base, options.head),
                          _changelog_at(options.head))
    print(message, file=sys.stdout if ok else sys.stderr)
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
