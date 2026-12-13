"""One-shot ordered update supervisor adapters. Run outside both Node processes."""
from contextlib import contextmanager
import hashlib
import json
import os
import subprocess

from recovery_canonical_scope import recovery_window


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def no_holds(paths):
    require(len(paths) == 2 and paths[0] != paths[1], 'both hold locations required')
    for path in paths:
        try:
            path.lstat()
        except FileNotFoundError:
            continue
        raise RuntimeError('protected recovery hold')


def observe_pair_member(manager, peer, origin, status, cache, roster_digest, ids, index, now, idle, offline=False):
    """The supervisor pins the verified signed roster before opening the window."""
    require(hashlib.sha256(cache.read_bytes()).hexdigest() == roster_digest, 'roster changed')
    writer = ids[0]
    require(idle is True, 'competing updater')
    subprocess.run([peer, 'observe', status.parent/'core.sock', *ids, ids[index]], check=True, timeout=4)
    row = dict(ID=ids[index], Writer=writer, Roster=roster_digest, Fresh=True, Idle=True, Held=False)
    if offline:
        require(index == 0, 'only target may drain')
        return row
    view = json.loads(status.read_bytes())
    require(0 <= now - status.stat().st_mtime <= 60 and set(view['alive_table']) == set(ids)
            and view['roles']['coordinator']['owner_node_id'] == writer, 'stale or incomplete membership')
    code, h = manager.http_json('GET', origin+'/healthz', timeout=2)
    require(code == 200 and h['ok'] is True and h['mesh_mode'] == 'ordered' and
            h['node_id'] == ids[index] and h['writer_id'] == writer and
            h['ordered']['coordinator'] == writer and h['ordered']['status_fresh'] is True and
            h['ordered']['roster_member'] is True, 'unhealthy voter')
    code, version = manager.http_json('GET', origin+'/version', timeout=2)
    require(code == 200, 'missing revision')
    row.update(Role=h['role'], Writable=h['ordered']['writable'], Revision=version['git_commit'])
    return row


def authority(peer, path, plan, gate, lock, mapping, observe, holds):
    """Reader-side process: keep serialization and both execution locks until terminal readback."""
    session = plan[-1]
    ledger, project, target = mapping
    with gate.native_serialization(lock) as acquired:
        require(acquired, 'native update busy')
        no_holds(holds)
        with recovery_window(ledger, project, target, session) as window:
            with subprocess.Popen([peer, 'serve', path, *plan], stdin=subprocess.PIPE,
                                  stdout=subprocess.PIPE, text=True) as proc:
                try:
                    require(json.loads(proc.stdout.readline()) == 'ready', 'authority unavailable')
                    while True:
                        phase = json.loads(proc.stdout.readline())
                        row = observe()
                        no_holds(holds)
                        proof = window.check(target['unit'], target['fleetDir'])
                        print(json.dumps(dict(Reader=row, ProjectFence=proof['project_fence'],
                                              TargetFence=proof['fence'])), file=proc.stdin, flush=True)
                        if phase in ('rollback', 'commit'):
                            require(proc.wait(timeout=5) == 0, 'unconfirmed terminal observation')
                            return phase
                finally:
                    if proc.poll() is None:
                        proc.kill()


def sender(peer, core, plan, observe, holds):
    _, reader, _, candidate, _, session = plan
    step, fences = 0, None

    def send(phase):
        nonlocal step, fences
        step += 1
        no_holds(holds)
        row = observe(phase)
        no_holds(holds)
        request = dict(Session=session, Candidate=candidate, Step=step, Phase=phase, Target=row)
        raw = subprocess.check_output([peer, 'send', core, reader], input=json.dumps(request),
                                      text=True, timeout=5)
        reply = json.loads(raw)
        current = reply['ProjectFence'], reply['TargetFence']
        require(fences is None or fences == current, 'guard fence changed')
        fences = current
        no_holds(holds)
        return current
    return send


def require_helpers(package, installed):
    for name in ('gptadmin_node_manage.py', 'gptadmin_node_probe.py', 'gptadmin_node_autoupdate.py', 'gptadmin_dns_sweb.py'):
        path = installed/name
        require(not path.is_symlink() and path.is_file() and path.read_bytes() == (package/'scripts'/name).read_bytes(),
                'helper mismatch: '+name)


@contextmanager
def operation(path, old, new):
    """An interrupted or ambiguous cutover stays blocked until reconciliation."""
    fd = os.open(path.parent, os.O_DIRECTORY | os.O_RDONLY)
    try:
        with path.open('x') as pending:
            json.dump(dict(previous=old, candidate=new), pending)
            pending.flush()
            os.fsync(pending.fileno())
        os.fsync(fd)
        yield
        path.unlink()
        os.fsync(fd)
    finally:
        os.close(fd)


def migrate(manager, layout, previous, candidate, helpers, plan, send, drain, stop, start, verify):
    """Inputs are protected, preverified release directories; never retry an uncertain stop."""
    old = manager.manifest_summary(previous)['git_commit']
    new = manager.manifest_summary(candidate)['git_commit']
    require((old, new) == plan[2:4] and old != new, 'release plan mismatch')
    for package in (previous, candidate):
        require(package.resolve(strict=True) == package and package.parent == layout.versions_root(),
                'unexpected package location')
        manager.validate_primary_current(package, manager.manifest_summary(package))
    with manager.lifecycle_lock(layout), operation(layout.opt_root/'.native-update.pending', old, new):
        require(manager.current_target(layout) == previous, 'unexpected active release')
        require_helpers(previous, helpers)
        send('begin')
        drain()
        send('check')
        stop()
        send('check')
        manager.switch_current(layout, candidate, expected_revision=old)
        try:
            manager.refresh_installed_helpers(candidate, helpers)
            require_helpers(candidate, helpers)
        except (OSError, RuntimeError):
            failed = True
        else:
            send('check')
            try:
                start(candidate)
                verify(candidate)
            except (OSError, RuntimeError):
                failed = True
            else:
                failed = False
        if failed:
            send('check')
            stop()
            send('check')
            manager.switch_current(layout, previous, expected_revision=new)
            manager.refresh_installed_helpers(previous, helpers)
            require_helpers(previous, helpers)
            send('check')
            start(previous)
            verify(previous)
            send('rollback')
            return 'rollback'
        send('commit')
        return 'commit'
