#!/usr/bin/env python3
"""Check the private release ledger .agents/tasks/release-<VERSION>.md."""
from __future__ import annotations

import argparse
import re
import sys
from datetime import datetime, timedelta, timezone
from pathlib import Path

ALLOWED = ('TODO', 'RUNNING', 'PR', 'VERIFIED', 'BROKEN', 'OWNER', 'WONTFIX')
KEY = re.compile(r'^[a-z0-9][a-z0-9-]*[a-z0-9]$')
TOKEN = re.compile(r'[a-z0-9][a-z0-9-]*')
CELL_SPLIT = re.compile(r'(?<!\\)\|')
SEPARATOR = re.compile(r'^[|:\s-]+$')
MARKERS = ('→ ', '— ', 'см. ', 'see ')
BACKTICKED = re.compile(r'`([^`]*)`')
TIMESTAMP = re.compile(r'(\d{2})-(\d{2}) (\d{2}):(\d{2}) UTC')
ONLY_DASHES = re.compile(r'^[-\s]*$')
VERSIONED = (re.compile(r'\b\d+\.\d+\.\d+(?:\.\d+)?'), re.compile(r'\bv\d+\b'),
             re.compile(r'\b[0-9a-fA-F]{7,40}\b'), re.compile(r'\b\d{9,11}\b'),
             re.compile(r'\bPR\s*\d+'), re.compile(r'(?:№|#)\d+'), re.compile(r'https?://\S+'))
BARE_NUMBER = re.compile(r'\b\d{4,5}\b')
AFTER_STAR = re.compile(r'[a-z0-9-]')


def split_cells(line: str) -> list[str]:
    inner = line.strip()
    if inner.endswith('|') and not inner.endswith('\\|'):
        inner = inner[:-1]
    return [cell.strip() for cell in CELL_SPLIT.split(inner)[1:]]


def glued(text: str, index: int) -> bool:
    """True when the character at index is a letter, digit, hyphen or slash."""
    return 0 <= index < len(text) and (text[index].isalpha() or text[index].isdigit() or text[index] in '-/')


def scan_tokens(text: str):
    """Yield (position, whole-word token), honoring a trailing -* wildcard."""
    for match in TOKEN.finditer(text):
        token, start, end = match.group(), match.start(), match.end()
        tail = text[end:end + 2]
        if tail.startswith('*') and not AFTER_STAR.match(tail[1:]):
            token, end = token + '*', end + 1
        if glued(text, start - 1) or glued(text, end):
            continue
        yield start, token


def whole_span_token(span: str) -> str | None:
    """The token only when the entire code span is exactly that token."""
    return next((token for position, token in scan_tokens(span)
                 if position == 0 and position + len(token) == len(span)), None)


def leading_token(cell: str) -> str | None:
    stripped = cell.lstrip()
    return next((token for position, token in scan_tokens(stripped) if position == 0), None)


def cell_references(cell: str, first_word_counts: bool) -> list[str]:
    refs = [token for quoted in BACKTICKED.findall(cell) if (token := whole_span_token(quoted))]
    for marker in MARKERS:
        start = 0
        while (at := cell.find(marker, start)) >= 0:
            rest = cell[at + len(marker):]
            token = next((t for position, t in scan_tokens(rest) if position == 0), None)
            if token:
                refs.append(token)
            start = at + len(marker)
    if first_word_counts and (token := leading_token(cell)):
        refs.append(token)
    return refs


def is_reference(token: str) -> bool:
    return '-' in token and any('a' <= char <= 'z' for char in token)


def reference_is_known(ref: str, keys: frozenset[str]) -> bool:
    if ref in keys:
        return True
    return ref.endswith('-*') and any(key.startswith(ref[:-2]) for key in keys)


def has_version(evidence: str) -> bool:
    if any(pattern.search(evidence) for pattern in VERSIONED):
        return True
    return any(not 1900 <= int(match.group()) <= 2099 for match in BARE_NUMBER.finditer(evidence))


def running_warning(key: str, evidence: str, now: datetime) -> str | None:
    stamps = []
    for match in TIMESTAMP.finditer(evidence):
        try:
            stamps.append(datetime(now.year, int(match[1]), int(match[2]),
                                   int(match[3]), int(match[4]), tzinfo=timezone.utc))
        except ValueError:
            pass
    if not stamps:
        return f'warning: {key}: RUNNING without an evidence timestamp (MM-DD HH:MM UTC)'
    last = max(stamps)
    if now - last > timedelta(hours=24):
        return (f'warning: {key}: RUNNING for more than a day without an evidence update '
                f'(last {last.strftime("%m-%d %H:%M")} UTC)')
    return None


def check_rows(rows: list[list[str]], allowed_statuses: tuple[str, ...], now: datetime):
    errors, warnings = [], []
    keys = frozenset(row[0] for row in rows if row)
    seen = set()
    for row in rows:
        if not row:
            continue
        key = row[0]
        if not key:
            errors.append(f'{key}: empty key')
        elif not KEY.match(key):
            errors.append(f'{key}: key must be lowercase letters, digits and hyphens')
        elif key in seen:
            errors.append(f'{key}: duplicate key')
        seen.add(key)
        status_word = row[1].split()[0] if row[1].split() else ''
        if status_word not in allowed_statuses:
            errors.append(f'{key}: status must start with one of ' + ' '.join(allowed_statuses))
        if ONLY_DASHES.match(row[2]):
            errors.append(f'{key}: evidence is empty')
        elif not has_version(row[2]):
            errors.append(f'{key}: evidence has no version, build, commit, run id, PR, issue or link')
        if status_word == 'RUNNING' and (warning := running_warning(key, row[2], now)):
            warnings.append(warning)
        for cell, first_word_counts in ((row[1], True), (row[2], False), (row[3], True)):
            for ref in cell_references(cell, first_word_counts):
                if is_reference(ref) and not reference_is_known(ref, keys):
                    errors.append(f'{key}: refers to missing key {ref}')
    return errors, warnings


def check_ledger(text: str, allowed_statuses: tuple[str, ...], now: datetime):
    pipe_lines = [line for line in text.splitlines() if line.lstrip().startswith('|')]
    rows = pipe_lines[1:]
    if rows and SEPARATOR.match(rows[0].strip() or ' '):
        rows = rows[1:]
    parsed, errors = [], []
    for line in rows:
        cells = split_cells(line)
        if len(cells) != 4:
            errors.append(f'{cells[0] if cells else ""}: row must have exactly 4 cells, found {len(cells)}')
        else:
            parsed.append(cells)
    row_errors, warnings = check_rows(parsed, allowed_statuses, now)
    return errors + row_errors, warnings


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--ledger', required=True, help='path to release-<VERSION>.md')
    parser.add_argument('--now', required=True, help='UTC now as YYYY-MM-DD HH:MM')
    parser.add_argument('--print-report', action='store_true', help='also print the report to stdout')
    args = parser.parse_args(argv)
    try:
        text = Path(args.ledger).read_text(encoding='utf-8')
    except OSError:
        print(f'cannot read release ledger: {args.ledger}', file=sys.stderr)
        return 2
    now = datetime.strptime(args.now, '%Y-%m-%d %H:%M').replace(tzinfo=timezone.utc)
    errors, warnings = check_ledger(text, ALLOWED, now)
    for line in errors + warnings:
        print(line, file=sys.stderr)
    if args.print_report:
        for line in errors + warnings:
            print(line)
    return 1 if errors else 0


if __name__ == '__main__':
    raise SystemExit(main())
