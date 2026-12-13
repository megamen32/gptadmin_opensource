"""Canonical project and deployment guards for the manual Node recovery."""
from contextlib import contextmanager, ExitStack
import json
import os
from pathlib import Path
import pwd
import select
import socket
import subprocess
import time

LIVE = Path('/home/admin/.local/state/agent-herder/project-release-leases.json')
PROJECT = '/home/admin/gptadmin/.git'
TARGET = {'fleetDir': '/opt/gptadmin-node', 'unit': 'gptadmin-node@node-100.service'}


def require_target_mapping(mappings, project, target):
    if (not isinstance(target, dict) or set(target) != {'fleetDir','unit'}
            or not target['unit'] or not Path(target['fleetDir']).is_absolute()):
        raise ValueError('invalid target mapping')
    matches = [entry for entry in mappings if entry.get('project') == project
               and entry.get('deployment_target') == target]
    if (len(matches) != 1 or not matches[0].get('resource_ref')
            or type(matches[0].get('revision')) is not int or matches[0]['revision'] < 1):
        raise ValueError('canonical release target has no unique authoritative mapping')
    return matches[0]


def routes(config, project, target):
    rows = [m for m in config['mappings'] if m['project'] == project]
    exact = require_target_mapping(rows, project, target)
    defaults = [m for m in rows if m.get('default_for_project') is True]
    if (len(defaults) != 1 or defaults[0].get('deployment_target') is not None
            or defaults[0]['resource_ref'] == exact['resource_ref']):
        raise ValueError('missing or ambiguous project-wide mapping')
    return defaults[0], exact


def _authority(ledger, project, target):
    live = ledger == LIVE
    uid = pwd.getpwnam('admin').pw_uid if live else os.geteuid()
    def protected(path):
        info = path.lstat()
        if (path.resolve(strict=True) != path or not path.is_file() or info.st_uid != uid
                or info.st_mode & 0o022):
            raise ValueError('unprotected release authority')
        return info.st_ino, info.st_mtime_ns
    protected(ledger)
    state = json.loads(ledger.read_bytes())
    marker = state['canonical']
    config, binary = Path(marker['config']), Path(marker['bridge'])
    identity = protected(config), protected(binary)
    cfg = json.loads(config.read_bytes())
    settings = ledger.parent/('autopilot-live/harness-runtime-settings.json' if live else 'settings')
    protected(settings)
    flags = json.loads(settings.read_bytes())
    if (state['version'] != 2 or marker['version'] != 1 or not marker['seal_id']
            or cfg['ledger'] != str(ledger) or cfg['seal_id'] != marker['seal_id']
            or cfg['version'] != 2 or project not in state['projects']
            or any('lease' in row for row in state['projects'].values())
            or flags.get('version') != 1 or flags.get('releaseOccupancyEnabled') is not True):
        raise ValueError('invalid or disabled canonical authority')
    return marker, identity, routes(cfg, project, target)


def _exchange(proc, request):
    proc.stdin.write(json.dumps(request)+'\n')
    proc.stdin.flush()
    if not select.select([proc.stdout], [], [], 10)[0]:
        raise RuntimeError('guard timed out')
    line = proc.stdout.readline(1048577)
    if not line.endswith('\n'):
        raise RuntimeError('guard connection lost')
    reply = json.loads(line)
    result = reply.get('result')
    if (reply.get('ok') is not True or not isinstance(result, dict) or result.get('bypassed')
            or result.get('disabled') or result.get('lease') == 'unavailable_proceeding'):
        raise RuntimeError('canonical guard refused')
    return result


@contextmanager
def _channel(argv):
    proc = subprocess.Popen(argv,stdin=subprocess.PIPE,stdout=subprocess.PIPE,
                            stderr=subprocess.DEVNULL,text=True)
    try:
        yield proc
    finally:
        proc.stdin.close()
        proc.stdout.close()
        try:
            proc.wait(timeout=4)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()


def _validate(lease, project, owner, scope, fence, now):
    if (lease.get('project') != project or lease.get('owner') != owner
            or lease.get('deploymentTarget') != scope or type(fence) is not int or fence <= 0
            or lease.get('fence') != fence or lease['expiresAt'] < now + 90000):
        raise RuntimeError('invalid canonical scope or expiry')


@contextmanager
def _hold(argv, project, owner, row):
    scope = row['deployment_target']
    route = dict(project=project)
    if scope is not None:
        route['deploymentTarget'] = scope
    def call(action, **extra):
        with _channel(argv) as channel:
            return _exchange(channel,dict(route,action=action,**extra))
    state = call('status')
    if (state.get('lease') is not None or state.get('reconcileRequired') is not False
            or state.get('resourceRef') != row['resource_ref'] or state.get('revision') != row['revision']
            or state.get('deploymentTarget') != scope or state.get('occupancyState') != 'free'
            or state.get('canonicalBusy') is not False or state.get('deploymentInProgress') is not False):
        raise RuntimeError('canonical resource busy or changed')
    claim = call('acquire',owner=owner,ttlSeconds=1200)
    if claim.get('acquired') is not True:
        raise RuntimeError('canonical acquisition refused')
    proof = dict(owner=owner,token=claim['token'],fence=claim['lease']['fence'])
    def validate(lease):
        _validate(lease,project,owner,scope,proof['fence'],time.time()*1000)
        return proof['fence']
    validate(claim['lease'])
    with _channel(argv) as channel:
        result = _exchange(channel,dict(route,action='guard',**proof))
        if result.get('guarded') is not True or not result.get('guardId'):
            raise RuntimeError('execution lock not granted')
        validate(result['lease'])
        def check():
            return validate(_exchange(channel,{'action':'check'}))
        yield check
        check()
        terminal = _exchange(channel,{'action':'finished'})
        if terminal.get('finished') is not True or terminal.get('guardId') != result['guardId']:
            raise RuntimeError('guard completion unconfirmed')
    if call('release',**proof).get('released') is not True:
        raise RuntimeError('claim release unconfirmed')


class RecoveryWindow:
    def __init__(self, ledger, project, target, owner, authority, checks):
        self.ledger, self.project, self.target = ledger, project, target.copy()
        self.owner, self.authority, self.checks = owner, authority, checks

    def check(self, unit, root):
        if (self.target != dict(unit=unit,fleetDir=str(root)) or not self.checks
                or _authority(self.ledger,self.project,self.target) != self.authority):
            raise RuntimeError('changed recovery scope')
        outer, inner = [check() for check in self.checks]
        return dict(project=self.project, owner={k:v for k,v in self.owner.items() if k!='process'},
                    deployment_target=self.target, fence=inner, project_fence=outer,
                    resources=[row['resource_ref'] for row in self.authority[2]])


@contextmanager
def recovery_window(ledger, project, target, session):
    if ledger == LIVE and (project != PROJECT or target != TARGET):
        raise ValueError('unexpected production scope')
    authority = _authority(ledger,project,target)
    marker, _, mappings = authority
    argv = [marker['bridge'],'--config',marker['config']]
    if ledger == LIVE and os.geteuid() == 0:
        argv = ['/usr/sbin/runuser','-u','admin','--',*argv]
    owner = dict(hostId=socket.gethostname(),harness='opencode',nativeSessionId=session,
                 process=dict(pid=os.getpid(),bootId=Path('/proc/sys/kernel/random/boot_id').read_text().strip(),
                              startTicks=int(Path('/proc/self/stat').read_text().rsplit(')',1)[1].split()[19])))
    with ExitStack() as stack:
        try:
            checks = [stack.enter_context(_hold(argv,project,owner,row)) for row in mappings]
        except BaseException:
            # No effect has been admitted. Finish the unused project guard.
            stack.close()
            raise
        window = RecoveryWindow(ledger,project,target,owner,authority,checks)
        try:
            yield window
        finally:
            checks.clear()
