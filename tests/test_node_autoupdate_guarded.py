"""From 1248 the enrolled Node timer must upgrade a writer+readers site through one
guarded site-upgrade run, and must stay idle on full-release metadata (v1248) that
only binds an installed node-v1247 copy as already current."""
import json
import os
import pathlib
import subprocess
import tempfile
import types
import unittest
from unittest.mock import patch

from scripts import gptadmin_node_autoupdate as update

REAL_EUID=os.geteuid()
OLD_SOURCE,NEW_SOURCE='1'*40,'2'*40
OLD_SHORT,NEW_SHORT='1'*12,'2'*12
TAG_OLD='node-v1247-'+OLD_SHORT
TAG_NEW='node-v1248-'+NEW_SHORT
FULL_TAG='v1248'
NAMES=['writer-a','reader-b']
READERS=['reader-b']
WRITERS=['writer-a']
ASSET='bezhands-full-linux-amd64.tar.gz'
DIGEST='c'*64
PACKAGE_URL='https://github.com/'+update.REPOSITORY+'/releases/download/'+TAG_NEW+'/'+ASSET

_real_stat=pathlib.Path.stat
def _root_stat(path,root,*,follow_symlinks=True):
    """Adapt only fixture-owned UID; preserve type, mode and no-follow semantics."""
    st=_real_stat(path,follow_symlinks=follow_symlinks)
    if path.is_relative_to(root) and st.st_uid==REAL_EUID:
        fields=list(st);fields[4]=0
        st=os.stat_result(fields)
    return st


class _FakeSpec:
    def __init__(self,module):
        self.name='node_manager';self.loader=self;self.parent=None
        self.loader_state=None;self.cached=None;self.origin='<fixture>'
        self.submodule_search_locations=None;self.has_location=False
        self._module=module
    def create_module(self,spec):
        return self._module
    def exec_module(self,module):
        pass


def fake_manager(candidate_source=NEW_SOURCE, candidate_version=1248):
    """The installed manager surface main() reads; verify extracts real helper files."""
    module=types.ModuleType('node_manager')
    module.DEFAULT_LAYOUT=object()
    module.host_arch=lambda:'amd64'
    module.current_target=lambda layout:pathlib.Path('/unused-current')
    module.manifest_summary=lambda path:{'git_commit':OLD_SOURCE,'build_version':1247}
    module.active_node_versions=lambda layout,names:{
        name:{'git_commit':OLD_SOURCE,'build_version':1247} for name in names}

    def verify_and_extract(package,arch,destination,only=None):
        scripts=pathlib.Path(destination)/'scripts'
        scripts.mkdir(parents=True,exist_ok=True)
        for name in ('manage','probe','autoupdate'):
            (scripts/('gptadmin_node_%s.py'%name)).write_text('# verified helper\n')
        return {'source_dirty':False,'git_commit':candidate_source,'build_version':candidate_version}
    module.verify_and_extract=verify_and_extract
    return module


def release_row(tag,short,published='2026-12-10T00:00:00Z'):
    return {'tag_name':tag,'published_at':published,'draft':False,'prerelease':False,
            'assets':[{'name':ASSET,'size':100,'digest':'sha256:'+DIGEST,
                       'browser_download_url':'https://github.com/'+update.REPOSITORY+
                       '/releases/download/'+tag+'/'+ASSET}]}


def full_release_row():
    """The v1248 full release: node artifacts, but no node-v<N>-<sha12> tag."""
    return release_row(FULL_TAG,NEW_SHORT,published='2026-12-15T00:00:00Z')


def plan_line(readers):
    return (json.dumps({'step':'plan','command':'site-upgrade','dry_run':True,
                        'target_revision':NEW_SOURCE,'readers':readers,'writers':WRITERS,
                        'order':readers+WRITERS},sort_keys=True)+ '\n').encode()


def ok_line():
    return (json.dumps({'ok':True,'dry_run':False,'command':'site-upgrade',
                        'target_revision':NEW_SOURCE,'readers':READERS,'writers':WRITERS,
                        'order':READERS+WRITERS},sort_keys=True)+'\n').encode()


def update_receipt(name):
    return (json.dumps({'ok':True,'command':'update','name':name,'git_commit':NEW_SOURCE,
                        'version_dir':'v1248-slot','mode':None})+'\n').encode()


class NodeAutoupdateGuardedTests(unittest.TestCase):
    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root=pathlib.Path(self.tmp.name)
        self.state=self.root/'state'
        self.helpers=self.root/'helpers';self.helpers.mkdir()
        self.manager_path=self.root/'installed-manager.py'
        self.manager_path.write_text('# installed manager\n')
        self.manager_path.chmod(0o600)
        self.hub_calls=[]
        self.downloads=[]

    def run_main(self,names,rows,results,resolve=NEW_SOURCE,live=False,candidate_version=1248,**kwargs):
        """Run update.main() over staged public metadata and scripted manager calls."""
        config=self.root/'autoupdate.json'
        config.write_text(json.dumps({'enabled':True,'names':names,
                                      'minimum_build_version':0,'minimum_sources':[]}))
        config.chmod(0o600)
        units=''.join('gptadmin-node@%s.service loaded active running node\n'%n for n in names)

        def fake_run(argv,stdout=None,stderr=None,timeout=None,check=False):
            if argv[:2]==['systemctl','is-active']:
                return subprocess.CompletedProcess(argv,1,'','')
            self.hub_calls.append(list(argv))
            return results.pop(0) if results else subprocess.CompletedProcess(argv,0,b'',b'')

        def fake_get(url,maximum,deadline,destination=None):
            self.downloads.append(url)
            if destination is not None:
                destination.write_bytes(b'x'*100)
            return DIGEST

        previous_umask=os.umask(0o077)
        try:
            with patch('os.geteuid',return_value=0), \
                 patch('sys.argv',['gptadmin_node_autoupdate.py']), \
                 patch.object(pathlib.Path,'stat',lambda path,*,follow_symlinks=True: \
                     _root_stat(path,self.root,follow_symlinks=follow_symlinks)), \
                 patch.object(pathlib.Path,'lstat',lambda path:_root_stat(path,self.root,follow_symlinks=False)), \
                 patch.object(update,'CONFIG',config), \
                 patch.object(update,'MANAGER',self.manager_path), \
                 patch.object(update,'STATE',self.state), \
                 patch.object(update,'HELPER_INSTALL_DIR',self.helpers), \
                 patch('importlib.util.spec_from_file_location',
                       lambda name,path:_FakeSpec(fake_manager(resolve,candidate_version))), \
                 patch.object(update,'get_release_index',return_value=json.dumps(rows).encode()), \
                 patch.object(update,'resolve_tag',return_value=resolve), \
                 patch.object(update,'get',side_effect=fake_get), \
                 patch.object(update,'live_matches',return_value=live), \
                 patch.object(update,'confirm_live_matches',return_value=True), \
                 patch.object(update.shutil,'disk_usage',
                              return_value=types.SimpleNamespace(free=2**31)), \
                 patch.object(update.subprocess,'check_output',lambda *a,**k:units.encode()), \
                 patch.object(update.subprocess,'run',side_effect=fake_run), \
                 patch('builtins.print'):
                update.main(**kwargs)
        finally:
            os.umask(previous_umask)

    def test_admitted_single_voter_uses_exact_revision_and_drain(self):
        rows=[release_row(TAG_NEW,NEW_SHORT),release_row(TAG_OLD,OLD_SHORT)]
        self.run_main(['node-100'], rows, [subprocess.CompletedProcess([],0,update_receipt('node-100'),b'')],
                      admitted_voter=('node-100', OLD_SOURCE))
        call, = self.hub_calls
        self.assertEqual(call[2:5], ['update','--name','node-100'])
        self.assertEqual(call[call.index('--expected-revision')+1], OLD_SOURCE)
        self.assertIn('--require-drain', call)

    def test_admission_cannot_cover_another_revision_or_site(self):
        for names, rev in [(['node-100'], NEW_SOURCE), (NAMES, OLD_SOURCE)]:
            with self.assertRaisesRegex(ValueError,'admission'):
                self.run_main(names, [], [], admitted_voter=('node-100',rev))
        self.assertEqual(self.hub_calls, [])

    def test_v1248_full_release_with_node_artifacts_keeps_timer_idle(self):
        self.run_main(NAMES,[full_release_row(),release_row(TAG_OLD,OLD_SHORT)],
                      [],resolve=OLD_SOURCE,live=True)
        self.assertEqual(self.downloads,[])
        self.assertEqual(self.hub_calls,[])
        receipt=json.loads((self.state/'last-update.json').read_text())
        self.assertEqual(receipt,{'updated':False,'complete':True,'reason':'already_current',
                                  'tag':TAG_OLD,'source':OLD_SOURCE,'instances':NAMES})
        self.assertFalse((self.state/'hold.json').exists())
        self.assertFalse((self.state/'partial-update.json').exists())

    def test_guarded_site_upgrade_replaces_per_instance_update_when_readers_exist(self):
        rows=[release_row(TAG_NEW,NEW_SHORT),release_row(TAG_OLD,OLD_SHORT)]
        self.run_main(NAMES,rows,[subprocess.CompletedProcess([],0,plan_line(READERS),b''),
                                  subprocess.CompletedProcess([],0,ok_line(),b'')])
        self.assertEqual(self.downloads,[PACKAGE_URL])
        self.assertEqual(len(self.hub_calls),2)
        dry,guarded=self.hub_calls
        self.assertTrue(dry[1].endswith('/verify/scripts/gptadmin_node_manage.py'))
        self.assertEqual(dry,['python3',dry[1],'site-upgrade','--dry-run',
                              '--package',dry[5],'--target-revision',NEW_SOURCE])
        self.assertEqual(guarded,['python3',dry[1],'site-upgrade',
                                  '--package',dry[5],'--target-revision',NEW_SOURCE,
                                  '--wait-secs','130','--operation-deadline-secs','180'])
        self.assertTrue(all(call[2:3]!=['update'] for call in self.hub_calls))
        receipt=json.loads((self.state/'last-update.json').read_text())
        self.assertTrue(receipt['updated'] and receipt['complete'])
        self.assertEqual(receipt['mode'],'site-upgrade')
        self.assertEqual(receipt['source'],NEW_SOURCE)
        self.assertEqual(receipt['tag'],TAG_NEW)
        self.assertEqual(receipt['instances'],NAMES)
        self.assertEqual(receipt['verified_instances'],NAMES)
        self.assertFalse((self.state/'hold.json').exists())
        self.assertFalse((self.state/'partial-update.json').exists())

    def test_no_reader_plan_keeps_per_instance_updates_unchanged(self):
        rows=[release_row(TAG_NEW,NEW_SHORT),release_row(TAG_OLD,OLD_SHORT)]
        self.run_main(['writer-a'],rows,[subprocess.CompletedProcess([],0,plan_line([]),b''),
                                         subprocess.CompletedProcess([],0,update_receipt('writer-a'),b'')])
        self.assertEqual(len(self.hub_calls),2)
        dry,per_instance=self.hub_calls
        self.assertEqual(dry[2:5],['site-upgrade','--dry-run','--package'])
        self.assertEqual(per_instance,['python3',dry[1],'update','--name','writer-a',
                                       '--package',dry[5],'--expected-revision',OLD_SOURCE,
                                       '--wait-secs','130','--require-drain',
                                       '--operation-deadline-secs','180'])
        receipt=json.loads((self.state/'last-update.json').read_text())
        self.assertTrue(receipt['updated'])
        self.assertFalse((self.state/'hold.json').exists())

    def test_safe_retry_is_persisted_and_backed_off_between_timer_runs(self):
        rows = [release_row(TAG_NEW, NEW_SHORT), release_row(TAG_OLD, OLD_SHORT)]
        now = [1_800_000_000.0]
        names = ['writer-a']
        def refusal():
            return subprocess.CompletedProcess([], 1, b'', b'not ready')
        with patch.object(update.time, 'time', side_effect=lambda: now[0]):
            self.run_main(names, rows, [refusal()])
            self.assertEqual(len(self.hub_calls), 1)
            first = json.loads((self.state / 'last-deferred.json').read_text())
            self.run_main(names, rows, [refusal()])
            self.assertEqual(len(self.hub_calls), 1, 'same release must not retry before due time')
            self.assertEqual(len(self.downloads), 1, 'cooldown must precede package download')
            self.assertEqual(first['attempt'], 1)
            self.assertGreater(first['next_retry_at'], now[0])
            self.assertFalse((self.state / 'hold.json').exists())
            now[0] = first['next_retry_at']
            self.run_main(names, rows, [refusal()])
            second = json.loads((self.state / 'last-deferred.json').read_text())
            self.assertEqual(len(self.hub_calls), 2)
            self.assertEqual(second['attempt'], 2)
            self.assertGreater(second['next_retry_at'] - now[0],
                               first['next_retry_at'] - 1_800_000_000.0)
            self.assertFalse((self.state / 'hold.json').exists())

    def test_unknown_hold_is_not_reclassified_even_with_new_release(self):
        rows = [release_row(TAG_NEW, NEW_SHORT), release_row(TAG_OLD, OLD_SHORT)]
        self.state.mkdir(mode=0o700)
        hold = self.state / 'hold.json'
        hold.write_text(json.dumps({'complete': False, 'reason': 'unknown',
                                    'source': OLD_SOURCE, 'instance': 'writer-a'}))
        hold.chmod(0o600)
        before = hold.read_bytes()
        with self.assertRaisesRegex(RuntimeError, 'previous manager failure'):
            self.run_main(['writer-a'], rows, [])
        self.assertEqual(hold.read_bytes(), before)
        self.assertEqual(self.hub_calls, [])
        self.assertEqual(self.downloads, [])

    def test_new_release_ignores_previous_release_cooldown(self):
        rows = [release_row(TAG_NEW, NEW_SHORT), release_row(TAG_OLD, OLD_SHORT)]
        now = 1_800_000_000.0
        refusal = lambda: subprocess.CompletedProcess([], 1, b'', b'not ready')
        newer = '3' * 40
        newer_tag = 'node-v1249-' + newer[:12]
        with patch.object(update.time, 'time', return_value=now):
            self.run_main(['writer-a'], rows, [refusal()])
            self.run_main(['writer-a'], [release_row(newer_tag,newer[:12]), release_row(TAG_OLD,OLD_SHORT)],
                          [refusal()], resolve=newer, candidate_version=1249)
        self.assertEqual(len(self.hub_calls), 2)
        receipt = json.loads((self.state / 'last-deferred.json').read_text())
        self.assertEqual((receipt['source'], receipt['attempt']), (newer, 1))

    def test_confirmed_deadline_rollback_retries_only_with_fresh_previous_proof(self):
        rows = [release_row(TAG_NEW, NEW_SHORT), release_row(TAG_OLD, OLD_SHORT)]
        proof = json.dumps({'ok': False, 'command': 'update', 'name': 'node-100',
                            'reason': 'verified_deadline_rollback', 'target_commit': NEW_SOURCE,
                            'restored_commit': OLD_SOURCE, 'version_dir': 'old-slot',
                            'rollback_verified': True}).encode()
        with patch.object(update, 'verify_completed_manager_runtime', return_value=True) as verify:
            self.run_main(['node-100'], rows, [subprocess.CompletedProcess([],4,proof,b'operation deadline')],
                          admitted_voter=('node-100',OLD_SOURCE))
        verify.assert_called_once()
        self.assertFalse((self.state / 'hold.json').exists())
        receipt = json.loads((self.state / 'last-deferred.json').read_text())
        self.assertEqual(receipt['reason'], 'verified_deadline_rollback')
        self.assertEqual(receipt['attempt'], 1)
        self.assertEqual(len(self.hub_calls),1)

    def test_unverified_deadline_rollback_keeps_hold(self):
        rows = [release_row(TAG_NEW, NEW_SHORT), release_row(TAG_OLD, OLD_SHORT)]
        proof = json.dumps({'ok': False, 'command': 'update', 'name': 'node-100',
                            'reason': 'verified_deadline_rollback', 'target_commit': NEW_SOURCE,
                            'restored_commit': OLD_SOURCE, 'version_dir': 'old-slot',
                            'rollback_verified': True}).encode()
        with patch.object(update, 'verify_completed_manager_runtime', return_value=False):
            with self.assertRaisesRegex(RuntimeError,'native Node update failed'):
                self.run_main(['node-100'], rows, [subprocess.CompletedProcess([],4,proof,b'operation deadline')],
                              admitted_voter=('node-100',OLD_SOURCE))
        hold = json.loads((self.state / 'hold.json').read_text())
        self.assertEqual(hold['reason'], 'manager_update_failed_review_required')
        self.assertFalse((self.state / 'retry.json').exists())

    def test_retry_state_survives_fresh_process_and_delay_is_capped(self):
        import sys
        rows=[release_row(TAG_NEW,NEW_SHORT),release_row(TAG_OLD,OLD_SHORT)]
        now=1000
        with patch.object(update.time,'time',return_value=now):
            self.run_main(['writer-a'],rows,[subprocess.CompletedProcess([],1,b'',b'not ready')])
        probe=("import json,sys; from pathlib import Path; "
               "from scripts import gptadmin_node_autoupdate as u; "
               "u.STATE=Path(sys.argv[1]); v=u.read_retry_state(); "
               "print(json.dumps([v['attempt'],u.retry_is_due(v,sys.argv[2],1001)]))")
        self.assertEqual(json.loads(subprocess.check_output([sys.executable,'-c',probe,str(self.state),NEW_SOURCE])),
                         [1,False])
        old=None
        for i in range(10):
            old=update.retry_state_after_deferral(old,NEW_SOURCE,'site_upgrade_plan_refused',now)
            delay=old['next_retry_at']-now
            self.assertEqual(delay,min(21600,600*(2**i)))
            now=old['next_retry_at']
        self.assertTrue(update.retry_is_due(old,NEW_SOURCE,now))

    def test_corrupt_retry_state_does_not_run_manager_or_clear_hold(self):
        rows=[release_row(TAG_NEW,NEW_SHORT),release_row(TAG_OLD,OLD_SHORT)]
        self.state.mkdir(mode=0o700)
        p=self.state/'retry.json'
        p.write_text('{"unknown":"disposition"}')
        p.chmod(0o600)
        before=p.read_bytes()
        with self.assertRaisesRegex(RuntimeError,'native retry state is invalid'):
            self.run_main(['writer-a'],rows,[])
        self.assertEqual(p.read_bytes(),before)
        self.assertEqual(self.hub_calls,[])
        self.assertEqual(self.downloads,[])

    def test_retry_state_rejects_symlink_and_group_readable_file(self):
        rows=[release_row(TAG_NEW,NEW_SHORT),release_row(TAG_OLD,OLD_SHORT)]
        self.state.mkdir(mode=0o700)
        p=self.state/'retry.json'
        other=self.root/'foreign-retry.json'
        payload=json.dumps(update.retry_state_after_deferral(None,NEW_SOURCE,'site_upgrade_plan_refused',1000))
        other.write_text(payload)
        other.chmod(0o600)
        p.symlink_to(other)
        with self.assertRaisesRegex(RuntimeError,'native retry state is not protected'):
            self.run_main(['writer-a'],rows,[])
        self.assertTrue(p.is_symlink())
        self.assertEqual(other.read_text(),payload)
        p.unlink()
        p.write_text(payload)
        p.chmod(0o640)
        with self.assertRaisesRegex(RuntimeError,'native retry state is not protected'):
            self.run_main(['writer-a'],rows,[])
        self.assertEqual(p.read_text(),payload)
        self.assertEqual(self.hub_calls,[])
        self.assertEqual(self.downloads,[])

    def test_fixture_stat_preserves_foreign_owner_and_file_type(self):
        import stat
        p=self.root/'retry.json'
        p.write_text('fixture')
        link=self.root/'retry-link'
        link.symlink_to(p)
        self.assertTrue(stat.S_ISLNK(_root_stat(link,self.root,follow_symlinks=False).st_mode))
        self.assertTrue(stat.S_ISREG(_root_stat(link,self.root,follow_symlinks=True).st_mode))
        actual=_real_stat(p,follow_symlinks=False)
        foreign_uid=REAL_EUID+1
        fields=list(actual);fields[4]=foreign_uid
        with patch(__name__+'._real_stat',return_value=os.stat_result(fields)):
            self.assertEqual(_root_stat(p,self.root,follow_symlinks=False).st_uid,foreign_uid)
        self.assertEqual(_root_stat(p,self.root/'unrelated').st_uid,actual.st_uid)

    def test_already_current_is_not_hidden_by_retry_cooldown(self):
        self.state.mkdir(mode=0o700)
        p=self.state/'retry.json'
        p.write_text(json.dumps(update.retry_state_after_deferral(None,OLD_SOURCE,'site_upgrade_plan_refused',1000)))
        p.chmod(0o600)
        with patch.object(update.time,'time',return_value=1001):
            self.run_main(['writer-a'],[release_row(TAG_OLD,OLD_SHORT)],[],resolve=OLD_SOURCE,live=True)
        self.assertFalse(p.exists())
        self.assertEqual(json.loads((self.state/'last-update.json').read_text())['reason'],'already_current')
        self.assertEqual(self.hub_calls,[])

    def test_next_timer_recovers_after_read_only_plan_deferral(self):
        rows = [release_row(TAG_NEW, NEW_SHORT), release_row(TAG_OLD, OLD_SHORT)]
        clock = [1000.0]
        names = ['writer-a']
        with patch.object(update.time, 'monotonic', side_effect=lambda: clock[0]), \
             patch.object(update.time, 'time', side_effect=lambda: clock[0]):
            # A native admission gate observes the protected hold at the start of
            # every invocation. It does not open or auto-clear an existing hold.
            try:
                self.run_main(names, rows, [subprocess.CompletedProcess([], 1, b'', b'not ready')])
            except RuntimeError as err:
                self.assertIn('plan unavailable', str(err))
            self.assertFalse((self.state / 'last-update.json').exists())
            self.assertEqual(len(self.hub_calls), 1)
            self.assertEqual(self.hub_calls[0][2:4], ['site-upgrade', '--dry-run'])
            self.assertFalse((self.state / 'hold.json').exists(),
                             'read-only deferral must not block native admission on the next timer')
            deferred = json.loads((self.state / 'last-deferred.json').read_text())
            self.assertEqual(deferred, {
                'complete': False, 'updated': False, 'deferred': True,
                'source': NEW_SOURCE, 'reason': 'site_upgrade_plan_refused',
                'retryable': True, 'retry': 'next_timer',
                'attempt': 1, 'last_attempt_at': 1000, 'next_retry_at': 1600,
            })

            clock[0] += 6 * 60 * 60
            self.run_main(names, rows, [
                subprocess.CompletedProcess([], 0, plan_line([]), b''),
                subprocess.CompletedProcess([], 0, update_receipt('writer-a'), b''),
            ])
            self.assertEqual([call[2] for call in self.hub_calls], [
                'site-upgrade', 'site-upgrade', 'update',
            ])
            terminal = json.loads((self.state / 'last-update.json').read_text())
            self.assertTrue(terminal['updated'])
            self.assertEqual(terminal['source'], NEW_SOURCE)
            self.assertFalse((self.state / 'hold.json').exists())

    def test_dry_run_refusal_records_retryable_deferral_without_update(self):
        def refusal():
            return subprocess.CompletedProcess([],1,b'',
                b'Traceback (most recent call last):\ngptadmin_node_manage.PreflightError: '
                b'writer drain status is unreachable; refusing to upgrade without a verified fence')
        rows=[release_row(TAG_NEW,NEW_SHORT),release_row(TAG_OLD,OLD_SHORT)]
        with patch.object(update.time,'time',return_value=1000):
            self.run_main(NAMES,rows,[refusal()])
        self.assertEqual(len(self.hub_calls),1)
        self.assertEqual(self.hub_calls[0][2:4],['site-upgrade','--dry-run'])
        self.assertEqual(self.downloads,[PACKAGE_URL])
        self.assertFalse((self.state/'hold.json').exists())
        receipt = json.loads((self.state/'last-deferred.json').read_text())
        self.assertEqual(receipt, {'complete': False, 'updated': False, 'deferred': True,
                                   'source': NEW_SOURCE, 'reason': 'site_upgrade_plan_refused',
                                   'retryable': True, 'retry': 'next_timer',
                                   'attempt': 1, 'last_attempt_at': 1000, 'next_retry_at': 1600})
        self.assertFalse((self.state/'last-update.json').exists())
        self.assertFalse((self.state/'partial-update.json').exists())
        # Retryable: a due tick may repeat the read-only plan, not an update.
        with patch.object(update.time,'time',return_value=1599):
            self.run_main(NAMES,rows,[refusal()])
        self.assertEqual(len(self.hub_calls),1)
        with patch.object(update.time,'time',return_value=1600):
            self.run_main(NAMES,rows,[refusal()])
        self.assertEqual(len(self.hub_calls),2)
        self.assertEqual(self.downloads,[PACKAGE_URL,PACKAGE_URL])

    def test_unparsable_plan_records_retryable_deferral_without_update(self):
        rows=[release_row(TAG_NEW,NEW_SHORT),release_row(TAG_OLD,OLD_SHORT)]
        with patch.object(update.time,'time',return_value=1000):
            self.run_main(NAMES,rows,[subprocess.CompletedProcess([],0,b'not-json\n',b'')])
        self.assertEqual(len(self.hub_calls),1)
        self.assertEqual(self.hub_calls[0][2:4],['site-upgrade','--dry-run'])
        self.assertFalse((self.state/'hold.json').exists())
        receipt = json.loads((self.state/'last-deferred.json').read_text())
        self.assertEqual(receipt, {'complete': False, 'updated': False, 'deferred': True,
                                   'source': NEW_SOURCE, 'reason': 'site_upgrade_plan_refused',
                                   'retryable': True, 'retry': 'next_timer',
                                   'attempt': 1, 'last_attempt_at': 1000, 'next_retry_at': 1600})
        self.assertFalse((self.state/'last-update.json').exists())


if __name__=='__main__':
    unittest.main()
