#!/usr/bin/env python3
"""Update a private Markdown worklog from an explicit event; no background work."""
import fcntl
import hashlib
import json
import os
import re
import sys
import tempfile
from pathlib import Path

START = '<!-- retro-status:start -->'
END = '<!-- retro-status:end -->'
HEADER = '| Task | Owner | State | Last proven stage | Evidence | Next step / wake |\n|---|---|---|---|---|---|\n'


def field(value):
    if not isinstance(value, str) or not value.strip() or '\n' in value or '\r' in value:
        raise ValueError('required single-line field missing')
    return value.strip()


def cell(value):
    return value.replace('\\', '\\\\').replace('|', '&#124;').replace('<', '&lt;')


def validate(raw):
    event = {k: field(raw.get(k)) for k in ('id', 'task', 'owner', 'state', 'stage', 'link', 'next')}
    if not re.fullmatch(r'[A-Za-z0-9._-]{1,80}', event['id']):
        raise ValueError('invalid event id')
    if event['state'] not in ('waiting', 'done', 'active', 'unverified'):
        raise ValueError('invalid state')
    if event['state'] == 'waiting':
        event['wake'] = field(raw.get('wake'))
    if event['state'] == 'done' and not (raw.get('proof') or raw.get('handoff')):
        raise ValueError('done requires proof or named handoff')
    if event['state'] == 'waiting' and (not raw.get('wake') or raw.get('wake') == 'unknown'):
        raise ValueError('waiting requires a known wake event')
    if raw.get('proof'):
        event['proof'] = field(raw['proof'])
    if raw.get('handoff'):
        handoff = raw['handoff']
        if not isinstance(handoff, dict) or set(handoff) != {'to', 'action'}:
            raise ValueError('handoff requires named recipient and action')
        event['handoff'] = {key: field(handoff[key]) for key in ('to', 'action')}
    restriction = raw.get('restriction')
    if restriction:
        if not isinstance(restriction, dict) or restriction.get('kind') not in ('owner_directive', 'candidate_rejected', 'technical'):
            raise ValueError('invalid restriction')
        event['restriction'] = {k: field(restriction.get(k)) for k in ('kind', 'source', 'scope', 'condition')}
    if raw.get('resolution'):
        resolution = raw['resolution']
        if not isinstance(resolution, dict) or set(resolution) != {'source', 'scope', 'condition'}:
            raise ValueError('resolution requires direct source, scope and condition')
        event['resolution'] = {k: field(resolution[k]) for k in ('source', 'scope', 'condition')}
    if set(raw) - {'id', 'task', 'owner', 'state', 'stage', 'link', 'next', 'wake', 'proof', 'handoff', 'restriction', 'resolution'}:
        raise ValueError('unknown event field')
    return event


def apply(text, event):
    payload = json.dumps(event, sort_keys=True, ensure_ascii=False, separators=(',', ':'))
    digest = hashlib.sha256(payload.encode()).hexdigest()
    marker = '<!-- retro-event:' + event['id'] + ' -->'
    existing = re.search(re.escape(marker) + r' sha256:([a-f0-9]{64})', text)
    if existing:
        if existing.group(1) != digest:
            raise ValueError('event id already used for different content')
        return text, {'changed': False, 'digest_delta': '', 'action': 'none'}
    if text.count('## Steps\n') != 1 or len(re.findall(r'^## Worklog[^\n]*\n', text, re.M)) != 1:
        raise ValueError('expected one Steps and Worklog section')
    if (START in text) != (END in text) or text.count(START) > 1 or text.count(END) > 1:
        raise ValueError('invalid status markers')
    if START not in text:
        text = text.replace('## Steps\n', '## Steps\n\n' + START + '\n' + HEADER + END + '\n', 1)
    a = text.index(START) + len(START) + 1
    b = text.index(END, a)
    table = text[a:b]
    if not table.startswith(HEADER):
        raise ValueError('invalid status table')
    key = hashlib.sha256(event['task'].encode()).hexdigest()
    row_marker = '<!-- retro-task:' + key + ' -->'
    previous_rows = table[len(HEADER):].splitlines()
    rows = [line for line in previous_rows if row_marker not in line]
    old_row = next((line for line in previous_rows if row_marker in line), '')
    old_restriction = re.search(r'<!-- retro-restriction:([A-Za-z0-9_=-]+) -->', old_row)
    if old_restriction:
        import base64
        prior = json.loads(base64.urlsafe_b64decode(old_restriction.group(1)).decode())
        resolution = event.get('resolution', {})
        resolved = bool(resolution.get('source')) and resolution.get('scope') == prior['scope'] and resolution.get('condition') == prior['condition']
        if event.get('restriction') != prior and not resolved:
            raise ValueError('existing scoped restriction must be retained; resolve separately with its direct authority')
    elif event.get('resolution'):
        raise ValueError('no scoped restriction to resolve')
    details = event['next']
    if event.get('wake'):
        details += '; wake: ' + event['wake']
    if event.get('proof'):
        details += '; proof: ' + event['proof']
    if event.get('handoff'):
        details += '; handoff: ' + event['handoff']['to'] + ' — ' + event['handoff']['action']
    if event.get('restriction'):
        r = event['restriction']
        details += '; ' + r['kind'] + ': ' + r['scope'] + '; condition: ' + r['condition'] + '; source: ' + r['source']
    if event.get('resolution'):
        r = event['resolution']
        details += '; resolved: ' + r['scope'] + '; condition: ' + r['condition'] + '; source: ' + r['source']
    row = '| ' + ' | '.join(cell(event[k]) for k in ('task', 'owner', 'state', 'stage', 'link')) + ' | ' + cell(details) + ' | ' + row_marker
    if event.get('restriction'):
        import base64
        encoded = base64.urlsafe_b64encode(json.dumps(event['restriction'], sort_keys=True).encode()).decode()
        row += ' <!-- retro-restriction:' + encoded + ' -->'
    if row in previous_rows:
        return text, {'changed': False, 'digest_delta': '', 'action': 'none'}
    rows.append(row)
    text = text[:a] + HEADER + '\n'.join(rows) + '\n' + text[b:]
    delta = event['task'] + ': ' + event['stage'] + '; ' + details
    # Event IDs prevent a duplicate delivery from causing a second news item.
    line = '- ' + marker + ' sha256:' + digest + ' ' + cell(delta) + '\n'
    match = re.search(r'^## Worklog[^\n]*\n.*?(?=^## |\Z)', text, re.M | re.S)
    end = match.end()
    text = text[:end].rstrip('\n') + '\n' + line + '\n' + text[end:]
    return text, {'changed': True, 'digest_delta': delta, 'action': 'none'}


def bootstrap(text):
    if START in text or END in text:
        raise ValueError('status table already exists')
    match = re.search(r'^## Steps\n(?P<body>.*?)(?=^## )', text, re.M | re.S)
    if not match:
        raise ValueError('Steps section not found')
    body = match.group('body')
    lines = body.splitlines()
    rows = []
    for line in lines:
        item = re.match(r'^- \[([ x])\] \*\*(.*?)\*\*\s*—\s*(.*)$', line)
        if not item:
            if line.strip():
                raise ValueError('unexpected Steps content; refusing conversion')
            continue
        done, task, evidence = item.groups()
        owner = 'Terra' if evidence.startswith('Terra;') else 'Astra' if evidence.startswith('Astra;') else 'not recorded'
        state = 'done' if done == 'x' else 'unverified'
        key = hashlib.sha256(task.encode()).hexdigest()
        row = '| ' + ' | '.join(cell(v) for v in (task, owner, state, evidence, 'see stage', 'confirm current state')) + ' | <!-- retro-task:' + key + ' -->'
        rows.append(row)
    if not rows:
        raise ValueError('no legacy Steps found')
    archived = '\n'.join('> ' + line if line else '>' for line in lines)
    replacement = '\n' + START + '\n' + HEADER + '\n'.join(rows) + '\n' + END + '\n\n<details><summary>Historical Steps snapshot (not active statuses)</summary>\n\n' + archived + '\n\n</details>\n\n'
    return text[:match.start('body')] + replacement + text[match.end('body'):], {'changed': True, 'digest_delta': '', 'action': 'none'}


def main():
    if len(sys.argv) != 3 or sys.argv[1] not in ('apply', 'bootstrap'):
        raise ValueError('usage: retro_status.py apply|bootstrap PRIVATE_PLAN [< event.json]')
    path = Path(sys.argv[2])
    event = validate(json.load(sys.stdin)) if sys.argv[1] == 'apply' else None
    # A stable sibling lock also serializes writers after atomic replacement.
    lockpath = path.with_name('.' + path.name + '.retro.lock')
    with lockpath.open('a', encoding='utf-8') as lock, path.open('r+', encoding='utf-8') as src:
        fcntl.flock(lock, fcntl.LOCK_EX)
        if os.fstat(src.fileno()).st_ino != path.stat().st_ino:
            raise ValueError('plan replaced while acquiring lock; retry')
        before = src.read()
        original = os.fstat(src.fileno())
        after, result = apply(before, event) if event else bootstrap(before)
        if result['changed']:
            fd, name = tempfile.mkstemp(prefix='.retro-status-', dir=path.parent)
            try:
                os.fchmod(fd, original.st_mode & 0o777)
                with os.fdopen(fd, 'w', encoding='utf-8') as out:
                    out.write(after)
                    out.flush()
                    os.fsync(out.fileno())
                current = path.stat()
                if (current.st_dev, current.st_ino, current.st_mtime_ns, current.st_size) != (original.st_dev, original.st_ino, original.st_mtime_ns, original.st_size):
                    raise ValueError('plan changed concurrently; retry with fresh content')
                os.replace(name, path)
            finally:
                if os.path.exists(name):
                    os.unlink(name)
    print(json.dumps(result, ensure_ascii=False))


if __name__ == '__main__':
    try:
        main()
    except (ValueError, OSError, json.JSONDecodeError) as e:
        print(str(e), file=sys.stderr)
        sys.exit(1)
