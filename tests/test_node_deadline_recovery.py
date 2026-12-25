"""Exact deadline dispositions at the native manager boundary."""
import hashlib
import json
from contextlib import ExitStack
from types import SimpleNamespace
from unittest.mock import patch

import pytest

from scripts import gptadmin_node_manage as m
from scripts import gptadmin_node_autoupdate as u

OLD = '1' * 40
NEW = '2' * 40


@pytest.mark.parametrize('stage', ['extract','refresh'])
@pytest.mark.parametrize('case', ['verified', 'changed-helpers', 'wrong-receipt', 'wrong-process'])
def test_preflight_timeout_no_replacement(tmp_path, capsys, case, stage):
    layout = m.Layout(opt_root=tmp_path/'opt', config_root=tmp_path/'conf', state_root=tmp_path/'state')
    old = layout.versions_root()/'old'
    old.mkdir(parents=True)
    (old/'manifest.json').write_text(json.dumps(dict(git_commit=OLD, build_version=1273)))
    m.switch_current(layout, old)
    m.write_release_receipt(layout, dict(phase='committed', target_commit=NEW if case=='wrong-receipt' else OLD, target_dir=old.name))
    package = tmp_path/'target.tar.gz'
    package.write_bytes(b'exact verified package fixture')
    healthy = dict(pid=42, active=True, executable=str(old/'bin/gptadmin-node'))
    changed = dict(healthy, pid=43) if case=='wrong-process' else healthy
    budget = SimpleNamespace(cleanup=lambda: None)
    args = SimpleNamespace(name='primary', package=str(package), wait_secs=20, require_drain=True)
    with ExitStack() as stack:
        for key, value in [('require_root', None), ('resolve_instance_name','primary'),
                           ('read_installed_env',{}), ('read_admin_token','fixture'),
                           ('origin_from_env','http://unit.invalid'), ('host_arch','amd64'),
                           ('check_disk_floor',None), ('wait_managed_healthy',{'git_commit':OLD}),
                           ('http_json',(200,{'draining':False}))]:
            stack.enter_context(patch.object(m,key,return_value=value))
        stack.enter_context(patch.object(m,'service_identity',side_effect=[healthy,changed,changed]))
        stack.enter_context(patch.object(m,'deadline_helper_snapshot',side_effect=[('before',), ('changed',) if case=='changed-helpers' else ('before',), ('before',)],create=True))
        if stage == 'extract':
            stack.enter_context(patch.object(m,'verify_and_extract',side_effect=m.UpdateDeadlineExceeded('fixture deadline')))
        else:
            stack.enter_context(patch.object(m,'verify_and_extract',return_value={'git_commit':NEW,'build_version':1275,'files':{}}))
            stack.enter_context(patch.object(m,'verify_elf_binary'))
            stack.enter_context(patch.object(m,'preflight_ordered_upgrade'))
            stack.enter_context(patch.object(m,'refresh_installed_helpers',side_effect=m.UpdateDeadlineExceeded('fixture deadline')))
        with pytest.raises(m.UpdateDeadlineExceeded):
            m.update_with_budget(args,layout,m.Runner(),budget)
    printed = capsys.readouterr().out
    if case == 'verified':
        receipt = json.loads(printed)
        assert receipt['reason']=='verified_deadline_no_replacement'
        assert receipt['package_sha256']==hashlib.sha256(package.read_bytes()).hexdigest()
        assert u.verified_no_replacement_receipt(printed.encode(),'primary',receipt['package_sha256'],OLD)==receipt
        assert u.verified_no_replacement_receipt(printed.encode(),'primary','a'*64,OLD) is None
        assert u.verified_no_replacement_receipt(printed.encode(),'primary',receipt['package_sha256'],NEW) is None
    else:
        assert printed == ''
    assert m.current_target(layout)==old


@pytest.mark.parametrize('name', ['one','primary'])
@pytest.mark.parametrize('failed', [False,True])
def test_socket_deadline_rolls_back_with_verified_receipt(tmp_path,capsys,failed,name):
    layout=m.Layout(opt_root=tmp_path/'opt',state_root=tmp_path/'state',config_root=tmp_path/'conf')
    old=layout.versions_root()/'old';old.mkdir(parents=True)
    new=layout.versions_root()/'new';new.mkdir()
    (old/'manifest.json').write_text(json.dumps(dict(git_commit=OLD,build_version=1273)))
    (new/'manifest.json').write_text(json.dumps(dict(git_commit=NEW,build_version=1275)))
    m.switch_current(layout,old)
    budget=SimpleNamespace(cleanup=lambda: None)
    with ExitStack() as stack:
        for key,value in [('socket_unit_ready_for',True),('socket_activation_enabled',True),('reconcile_stale_artifacts',None),
                          ('reconcile_release',{}),('release_slot',new),('canary_candidate',{}),
                          ('writer_handoff',{}),('sync_cpu_budget',None),('systemctl',None),
                          ('restore_ordered_legacy',None),('verify_inherited_socket_for',{'pid':42,'handoff':{'state':'idle'}}),
                          ('verify_inherited_socket',{'pid':42,'handoff':{'state':'idle'}}),
                          ('wait_ordered_observer',None),('http_json',(200,{'draining':False}))]:
            stack.enter_context(patch.object(m,key,return_value=value))
        stack.enter_context(patch.object(m,'wait_healthy',side_effect=[m.UpdateDeadlineExceeded('deadline'), m.RuntimeFailure('rollback failed') if failed else {'git_commit':OLD}]))
        with pytest.raises(m.RuntimeFailure):
            m.update_socket_controller(layout,m.Runner(),name=name,staging=new,manifest={'git_commit':NEW},
                                       env={'GPTADMIN_HUB_PORT':'1'},token='fixture',budget=budget)
    printed=capsys.readouterr().out
    if failed:
        assert printed==''
    else:
        receipt=u.verified_deadline_rollback_receipt(printed.encode(),name,NEW,OLD)
        assert receipt and receipt['mode']==('socket-primary' if name=='primary' else 'socket')
        assert m.current_target(layout)==old


def test_independent_updater_rejects_unverified_journal_and_runtime():
    receipt = dict(reason='verified_deadline_no_replacement',version_dir='old')
    manager=SimpleNamespace(DEFAULT_LAYOUT=object())
    with patch.object(u,'verify_completed_manager_runtime',return_value=True) as runtime:
        manager.deadline_release_receipt_matches=lambda *a: False
        assert not u.verify_deadline_recovery(manager,'primary',OLD,receipt)
        runtime.assert_not_called()
        manager.deadline_release_receipt_matches=lambda *a: True
        assert u.verify_deadline_recovery(manager,'primary',OLD,receipt)
        runtime.assert_called_once_with(manager,'primary',OLD,receipt)
    with patch.object(u,'verify_completed_manager_runtime',return_value=False):
        assert not u.verify_deadline_recovery(manager,'primary',OLD,receipt)


@pytest.mark.parametrize('sig_name', ['SIGALRM','SIGTERM','SIGINT'])
@pytest.mark.parametrize('boundary', ['service_identity','deadline_helper_snapshot'])
def test_preflight_snapshot_never_consumes_operation_signal(tmp_path, capsys, sig_name, boundary):
    import signal

    layout = m.Layout(opt_root=tmp_path/'opt', config_root=tmp_path/'conf', state_root=tmp_path/'state')
    old = layout.versions_root()/'old'
    old.mkdir(parents=True)
    (old/'manifest.json').write_text(json.dumps(dict(git_commit=OLD, build_version=1273)))
    m.switch_current(layout, old)
    m.write_release_receipt(layout, dict(phase='committed',target_commit=OLD,target_dir=old.name))
    args = SimpleNamespace(name='primary',package='unit-only',wait_secs=20,require_drain=True)
    def interrupt(*_):
        signal.raise_signal(getattr(signal,sig_name))
        pytest.fail('operation signal did not raise')
    with ExitStack() as stack:
        for key,value in [('require_root',None),('resolve_instance_name','primary'),
                          ('read_installed_env',{}),('read_admin_token','fixture'),
                          ('origin_from_env','http://unit.invalid'),('host_arch','amd64'),
                          ('check_disk_floor',None)]:
            stack.enter_context(patch.object(m,key,return_value=value))
        healthy=dict(pid=42,active=True,executable=str(old/'bin/gptadmin-node'))
        stack.enter_context(patch.object(m,'service_identity',return_value=healthy))
        stack.enter_context(patch.object(m,'deadline_helper_snapshot',return_value=('stable',)))
        stack.enter_context(patch.object(m,boundary,side_effect=interrupt))
        extract=stack.enter_context(patch.object(m,'verify_and_extract',
                         side_effect=AssertionError('alarm consumed and replacement preflight continued')))
        with m.UpdateBudget(30) as budget:
            with pytest.raises(m.RuntimeFailure,match='deadline|interrupted'):
                m.update_with_budget(args,layout,m.Runner(),budget)
        extract.assert_not_called()
    assert capsys.readouterr().out == ''
    assert m.current_target(layout)==old


def test_ordinary_snapshot_probe_failure_is_not_recovery_proof(tmp_path):
    layout=m.Layout(opt_root=tmp_path/'opt', state_root=tmp_path/'state')
    old=layout.versions_root()/'old';old.mkdir(parents=True)
    m.write_release_receipt(layout,dict(phase='committed',target_commit=OLD,target_dir=old.name))
    with patch.object(m,'service_identity',side_effect=m.RuntimeFailure('unavailable probe')):
        assert m.deadline_preflight_snapshot(layout,m.Runner(),'primary',old,{'git_commit':OLD}) is None


def tiny_verified_deadline_package(path, commit=NEW):
    import io
    import tarfile
    files=m.FIXED_PACKAGE_FILES | m.ORDERED_PACKAGE_FILES | {
        m.PROXY_ROUTE_PACKAGE_FILE,m.ADMIN_UI_INDEX,'public/admin/assets/fixture.js'}
    payload={}
    for name in files:
        if name.startswith('bin/'):
            payload[name]=b'\x7fELFfixture'
        elif name==m.ADMIN_UI_INDEX:
            payload[name]=b'<script src="/admin/assets/fixture.js"></script>'
        elif name==m.PROXY_ROUTE_PACKAGE_FILE:
            payload[name]=('[Unit]\n[Service]\n'+m.PROXY_ROUTE_PACKAGE_VARIANTS[name]+'\n').encode()
        else:
            payload[name]=b'fixture'
    manifest=dict(schema=m.PACKAGE_SCHEMA,platform='linux',arch='amd64',git_commit=commit,
                  build_version=1275,source_dirty=False,mesh_core_commit='7'*40,
                  files={k:dict(size=len(v),sha256=hashlib.sha256(v).hexdigest()) for k,v in payload.items()})
    payload['manifest.json']=json.dumps(manifest).encode()
    with tarfile.open(path,'w:gz') as archive:
        for name,data in payload.items():
            info=tarfile.TarInfo(name);info.size=len(data)
            archive.addfile(info,io.BytesIO(data))
    return manifest


@pytest.mark.parametrize('case', ['owned','unknown','cleanup-failed','replaced'])
def test_interrupted_extraction_never_leaves_own_partial_or_erases_unknown(tmp_path,capsys,case):
    import signal
    layout=m.Layout(opt_root=tmp_path/'opt',config_root=tmp_path/'conf',state_root=tmp_path/'state')
    old=layout.versions_root()/(OLD+'-1')
    old.mkdir(parents=True,mode=0o755)
    (old/'manifest.json').write_text(json.dumps(dict(git_commit=OLD,build_version=1273)))
    m.switch_current(layout,old)
    for v in ('3','4','5'):
        (layout.versions_root()/(v*40+'-1')).mkdir(mode=0o755)
    layout.versions_root().chmod(0o755)
    m.write_release_receipt(layout,dict(phase='committed',target_commit=OLD,target_dir=old.name))
    package=tmp_path/'candidate.tar.gz'
    manifest=tiny_verified_deadline_package(package)
    args=SimpleNamespace(name='primary',package=str(package),wait_secs=20,require_drain=True)
    healthy=dict(pid=42,active=True,executable=str(old/'bin/gptadmin-node'))
    stage=layout.versions_root()/('.staging-'+'a'*24)
    def interrupted_copy(source,target,*_):
        target.write(b'incomplete')
        if case == 'replaced':
            stage.rename(stage.with_name('other-owned-stage'))
            stage.mkdir(mode=0o755)
            (stage/'foreign').write_text('do not erase')
        signal.raise_signal(signal.SIGALRM)
    def unrelated_stage(*_,**kwargs):
        stage.mkdir(mode=0o755)
        (stage/'foreign').write_text('do not erase')
        signal.raise_signal(signal.SIGALRM)
    with ExitStack() as stack:
        for key,value in [('require_root',None),('resolve_instance_name','primary'),
                          ('read_installed_env',{}),('read_admin_token','fixture'),
                          ('origin_from_env','http://unit.invalid'),('host_arch','amd64'),
                          ('check_disk_floor',None),('wait_managed_healthy',{'git_commit':OLD}),
                          ('http_json',(200,{'draining':False})),('service_identity',healthy),
                          ('deadline_helper_snapshot',('stable',))]:
            stack.enter_context(patch.object(m,key,return_value=value))
        stack.enter_context(patch.object(m.secrets,'token_hex',return_value='a'*24))
        if case == 'unknown':
            stack.enter_context(patch.object(m,'verify_and_extract',side_effect=unrelated_stage))
        else:
            stack.enter_context(patch.object(m.shutil,'copyfileobj',side_effect=interrupted_copy))
        if case == 'cleanup-failed':
            stack.enter_context(patch.object(m.shutil,'rmtree',side_effect=OSError('fixture cleanup refusal')))
        with m.UpdateBudget(30) as budget:
            with pytest.raises(m.UpdateDeadlineExceeded):
                m.update_with_budget(args,layout,m.Runner(),budget)
    printed=capsys.readouterr().out
    if case in ('unknown','replaced'):
        assert (stage/'foreign').read_text()=='do not erase'
        assert printed==''
    elif case == 'cleanup-failed':
        assert stage.exists()
        assert printed==''
    else:
        assert not stage.exists(), 'receipt left incomplete fifth release slot'
        assert json.loads(printed)['reason']=='verified_deadline_no_replacement'
        assert len(list(layout.versions_root().iterdir()))==4
        # The subsequent real extraction takes the normal free fifth slot.
        retry_stage=layout.versions_root()/('.staging-'+'b'*24)
        assert m.verify_and_extract(package,'amd64',retry_stage,layout=layout)==manifest
        assert (retry_stage/'manifest.json').is_file()
    assert m.current_target(layout)==old


@pytest.mark.parametrize('explicit_previous',[True,False])
def test_repeated_verified_rollback_reuses_exact_candidate_without_slot_growth(tmp_path,capsys,explicit_previous):
    layout=m.Layout(opt_root=tmp_path/'opt',config_root=tmp_path/'conf',state_root=tmp_path/'state',
                    unit_path=tmp_path/'units/node@.service')
    for v in ('1','3','4','5'):
        package=tmp_path/(v+'.tar.gz')
        tiny_verified_deadline_package(package,v*40)
        m.verify_and_extract(package,'amd64',layout.versions_root()/(v*40+'-1'))
    old=layout.versions_root()/(OLD+'-1')
    m.switch_current(layout,old)
    if explicit_previous:
        m.atomic_link(layout.previous_link(),layout.versions_root()/('3'*40+'-1'))
    m.write_env_file(layout.env_file('one'),{})
    package=tmp_path/'candidate.tar.gz'
    manifest=tiny_verified_deadline_package(package)
    args=SimpleNamespace(name='one',package=str(package),wait_secs=20,require_drain=True)
    candidate=layout.versions_root()/(NEW+'-1')
    paths=None
    for attempt in range(3):
        budget=SimpleNamespace(cleanup=lambda: None)
        with ExitStack() as stack:
            for key,value in [('require_root',None),('resolve_instance_name','one'),
                              ('read_installed_env',{}),('read_admin_token','fixture'),
                              ('origin_from_env','http://unit.invalid'),('host_arch','amd64'),
                              ('check_disk_floor',None),('preflight_ordered_upgrade',None),
                              ('verify_ui_payload',None),('refresh_installed_helpers',None),
                              ('prepare_update_drain',True),('sync_cpu_budget',None),
                              ('wait_managed_healthy',{'git_commit':OLD}),
                              ('wait_ordered_observer',None),('drain_cancel',True),
                              ('service_identity',{'pid':42}),('release_process_paths',[])]:
                stack.enter_context(patch.object(m,key,return_value=value))
            stack.enter_context(patch.object(m,'socket_unit_path',return_value=tmp_path/'absent.socket'))
            stack.enter_context(patch.object(m,'systemctl',side_effect=[m.UpdateDeadlineExceeded('deadline'),None]))
            with pytest.raises(m.RuntimeFailure,match='rolled back'):
                m.update_with_budget(args,layout,m.Runner(),budget)
        receipt=json.loads(capsys.readouterr().out)
        assert receipt['reason']=='verified_deadline_rollback'
        assert m.current_target(layout)==old
        assert m.checked_release(candidate)==manifest
        if paths is None:
            paths={p.name:p.stat().st_ino for p in layout.versions_root().iterdir()}
        assert {p.name:p.stat().st_ino for p in layout.versions_root().iterdir()}==paths
        assert len(paths)==5


@pytest.mark.parametrize('case',['previous','in-use','unreadable-process','implicit-anchor','socket-failed-target','different-package','corrupt'])
def test_reuse_only_full_exact_inactive_nonrollback_candidate(tmp_path,case):
    layout=m.Layout(opt_root=tmp_path/'opt',state_root=tmp_path/'state',
                    unit_path=tmp_path/'units/node@.service')
    old=layout.versions_root()/(OLD+'-1')
    old.mkdir(parents=True,mode=0o755)
    (old/'manifest.json').write_text(json.dumps(dict(git_commit=OLD,build_version=1273)))
    m.switch_current(layout,old)
    candidate=layout.versions_root()/(NEW+'-1')
    package=tmp_path/'candidate.tar.gz'
    manifest=tiny_verified_deadline_package(package)
    m.verify_and_extract(package,'amd64',candidate)
    previous=layout.versions_root()/('3'*40+'-1')
    if case=='previous':
        m.atomic_link(layout.previous_link(),candidate)
    elif case not in ('implicit-anchor','socket-failed-target'):
        previous.mkdir()
        m.atomic_link(layout.previous_link(),previous)
    if case=='socket-failed-target':
        # The terminal journal says this newest implicit alternative failed;
        # reusing it read-only does not consume a genuine old rollback anchor.
        m.write_release_receipt(layout,dict(phase='rolled-back',instance='primary',
            previous_dir=old.name,previous_commit=OLD,target_dir=candidate.name,target_commit=NEW))
    if case=='different-package':
        manifest=dict(manifest,other_fixture_metadata=True)
    if case=='corrupt':
        (candidate/'bin/gptadmin-node').write_bytes(b'corrupt')
    refs=[str(candidate/'bin/gptadmin-node')] if case=='in-use' else []
    with patch.object(m,'release_process_paths',return_value=refs,
                      side_effect=OSError('fixture inaccessible proc') if case=='unreadable-process' else None):
        if case=='socket-failed-target':
            assert m.reusable_release_slot(layout,'primary',manifest)==candidate
        elif case in ('different-package','in-use','previous','implicit-anchor'):
            assert m.reusable_release_slot(layout,'primary',manifest) is None
        else:
            with pytest.raises(m.PreflightError):
                m.reusable_release_slot(layout,'primary',manifest)
    assert candidate.exists() and m.current_target(layout)==old
