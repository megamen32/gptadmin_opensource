"""Disposable, independently rooted authority for the installed Herder bridge."""
import hashlib
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys


def provision(root, unit, bridge, *, project_only=False):
    def write(path, data):
        path.write_text(json.dumps(data))
        path.chmod(0o600)

    home = root/'authority'
    home.mkdir()
    binary = home/'herder_resource_bridge'
    shutil.copyfile(bridge, binary)
    assert hashlib.sha256(binary.read_bytes()).hexdigest() == '5479089a042461fe0465614ead5e24aa2139faa3d5823a09538e856ece72bbff'
    binary.chmod(0o500)
    os.environ.update(HOME=str(home), HERDER_LEASE_DIR=str(home/'leases'),
                      AGENT_HERDER_RUNTIME_SETTINGS_PATH=str(home/'settings'))
    write(home/'settings', dict(version=1, releaseOccupancyEnabled=True))
    store = home/'store'
    store.mkdir()
    write(store/'storage.json', dict(schema='v1', storage_id='fixture-storage'))
    (home/'executions').mkdir()
    host = socket.gethostname()
    write(home/'process', dict(version=1, node_ref=host, worker=str(binary),
          execution_root=str(home/'executions'), administrators=['alice'],
          resources=dict(storage_id='fixture-storage', authority_node=host,
                         root=str(store), schema='v1', route=dict(type='local'))))
    project = str(home/'repo/.git')
    Path(project).mkdir(parents=True)
    target = dict(fleetDir=str(root/'opt'), unit=unit)
    mappings = []
    for ref, scope in [('qa-project', None), ('qa-node', target)]:
        directory = store/'resources'/ref
        directory.mkdir(parents=True)
        scope_type = dict(type='global')
        descriptor = dict(resource_ref=ref, scope=scope_type, kind=dict(type='deployment'),
                          external_ref=ref, authority_ref='fixture-storage', attachment=None, revision=1)
        write(directory/'resource.json', dict(schema='v1', storage_id='fixture-storage',
              resource_ref=ref, scope=scope_type, descriptor=descriptor))
        mappings.append(dict(project=project, resource_ref=ref, revision=1, previous_fence=81,
                             deployment_target=scope, default_for_project=scope is None))
    ledger = home/'ledger'
    config = home/'config'
    if project_only:
        write(home/'successor',dict(version=2,process_config=str(home/'process'),ledger=str(ledger),
              seal_id='qa-recovery',principal_ref='alice',mappings=mappings))
        mappings = mappings[:1]
        mappings[0].pop('default_for_project')
    write(config, dict(version=2, process_config=str(home/'process'), ledger=str(ledger),
                       seal_id='qa-recovery', principal_ref='alice', mappings=mappings))
    write(ledger, dict(version=2, projects={project:dict(fence=81)},
          canonical=dict(version=1, config=str(config), bridge=str(binary), seal_id='qa-recovery')))
    return ledger, project, target


def probe(ledger, **request):
    seal = json.loads(ledger.read_bytes())['canonical']
    proc = subprocess.run([seal['bridge'], '--config', seal['config']], text=True,
                          input=json.dumps(request)+'\n', capture_output=True, timeout=8)
    if not proc.stdout:
        raise RuntimeError('fixture bridge failed: '+proc.stderr[:160])
    response = json.loads(proc.stdout)
    if not response['ok']:
        raise RuntimeError(response['error'])
    return response['result']


def boundaries(root, unit, bridge):
    from recovery_canonical_scope import recovery_window
    for scenario in ('project-only', 'separate', 'loss'):
        base = root/scenario
        (base/'opt').mkdir(parents=True)
        ledger, project, target = provision(base,unit,bridge,project_only=scenario=='project-only')
        owner = dict(hostId=socket.gethostname(),harness='opencode',nativeSessionId='contender',
                     process=dict(pid=os.getpid(),bootId=Path('/proc/sys/kernel/random/boot_id').read_text().strip(),
                                  startTicks=int(Path('/proc/self/stat').read_text().rsplit(')',1)[1].split()[19])))
        if scenario=='project-only':
            try:
                probe(ledger,action='status',project=project,deploymentTarget=target)
            except RuntimeError as exc:
                assert str(exc)=='proof_mismatch'
                print('PASS official project-only route refuses explicit target:',exc,flush=True)
            else:
                raise AssertionError('official bridge accepted missing target')
            rotate_fixture(ledger,project,target)
            continue
        if scenario=='separate':
            def claim(**scope):
                result = probe(ledger,action='acquire',project=project,owner=owner,ttlSeconds=300,**scope)
                assert result['acquired']
                return dict(scope, project=project,owner=owner,token=result['token'],fence=result['lease']['fence'])
            exact = claim(deploymentTarget=target)
            outer = claim()
            print('PASS exact claim alone allows a project-wide competitor',flush=True)
            assert probe(ledger,action='release',**outer)['released']
            try:
                with recovery_window(ledger,project,target,'test'):
                    raise AssertionError('admitted busy scope')
            except RuntimeError as exc:
                assert 'busy' in str(exc)
            assert probe(ledger,action='status',project=project)['lease'] is None
            assert probe(ledger,action='release',**exact)['released']
            print('PASS target contention releases unused outer guard',flush=True)
            continue
        try:
            with recovery_window(ledger,project,target,'loss') as window:
                window.check(unit,base/'opt')
                children = Path('/proc/thread-self/children').read_text().split()
                binary = ledger.parent/'herder_resource_bridge'
                pids = [int(pid) for pid in children if Path(f'/proc/{pid}/exe').resolve() == binary]
                assert len(pids)==2
                os.kill(pids[-1],9)
                window.check(unit,base/'opt')
                raise AssertionError('lost guard admitted')
        except (OSError,RuntimeError):
            assert probe(ledger,action='status',project=project,deploymentTarget=target)['reconcileRequired']
        print('PASS lost bridge stops admission, no false terminal receipt',flush=True)


def rotate_fixture(ledger, project, target):
    tool = Path('/home/admin/agents-projects/agent-herder/deploy/fleet/rotate_canonical_bridge.py')
    def rotate(archive, successor):
        marker = json.loads(ledger.read_bytes())['canonical']
        result = subprocess.run([sys.executable,'-EsB',str(tool),'--ledger',str(ledger),
            '--config',marker['config'],'--bridge',marker['bridge'],'--archive',str(ledger.parent/archive),
            '--expected-ledger-sha256',hashlib.sha256(ledger.read_bytes()).hexdigest(),
            '--project',project,'--successor-config',str(ledger.parent/successor)],
            text=True,capture_output=True,timeout=20)
        assert result.returncode == 0, (result.stderr[-300:],result.stdout[:180])
    rotate('prior','successor')
    assert probe(ledger,action='status',project=project)['resourceRef']=='qa-project'
    assert probe(ledger,action='status',project=project,deploymentTarget=target)['resourceRef']=='qa-node'
    rotate('undo','prior/config.json')
    assert probe(ledger,action='status',project=project)['resourceRef']=='qa-project'
    try:
        probe(ledger,action='status',project=project,deploymentTarget=target)
    except RuntimeError as exc:
        assert str(exc)=='proof_mismatch'
    else:
        raise AssertionError('target remained after rollback')
    print('PASS official mapping rotation and reverse rotation',flush=True)
