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
def _root_stat(self,*,follow_symlinks=True):
    """Show updater-controlled fixtures as root-owned without running as root."""
    st=_real_stat(self,follow_symlinks=follow_symlinks)
    if st.st_uid==REAL_EUID:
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


def fake_manager():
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
        return {'source_dirty':False,'git_commit':NEW_SOURCE,'build_version':1248}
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
        self.hub_calls=[]
        self.downloads=[]

    def run_main(self,names,rows,results,resolve=NEW_SOURCE,live=False,**kwargs):
        """Run update.main() over staged public metadata and scripted manager calls."""
        config=self.root/'autoupdate.json'
        config.write_text(json.dumps({'enabled':True,'names':names,
                                      'minimum_build_version':0,'minimum_sources':[]}))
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
                 patch.object(pathlib.Path,'stat',_root_stat), \
                 patch.object(update,'CONFIG',config), \
                 patch.object(update,'MANAGER',self.manager_path), \
                 patch.object(update,'STATE',self.state), \
                 patch.object(update,'HELPER_INSTALL_DIR',self.helpers), \
                 patch('importlib.util.spec_from_file_location',
                       lambda name,path:_FakeSpec(fake_manager())), \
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
        self.assertEqual(dry,['python3',str(self.manager_path),'site-upgrade','--dry-run',
                              '--package',dry[5],'--target-revision',NEW_SOURCE])
        self.assertEqual(guarded,['python3',str(self.manager_path),'site-upgrade',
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
        self.assertEqual(per_instance,['python3',str(self.manager_path),'update','--name','writer-a',
                                       '--package',dry[5],'--expected-revision',OLD_SOURCE,
                                       '--wait-secs','130','--require-drain',
                                       '--operation-deadline-secs','180'])
        receipt=json.loads((self.state/'last-update.json').read_text())
        self.assertTrue(receipt['updated'])
        self.assertFalse((self.state/'hold.json').exists())

    def test_next_timer_recovers_after_read_only_plan_deferral(self):
        rows = [release_row(TAG_NEW, NEW_SHORT), release_row(TAG_OLD, OLD_SHORT)]
        clock = [1000.0]
        names = ['writer-a']
        with patch.object(update.time, 'monotonic', side_effect=lambda: clock[0]):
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
        self.run_main(NAMES,rows,[refusal()])
        self.assertEqual(len(self.hub_calls),1)
        self.assertEqual(self.hub_calls[0][2:4],['site-upgrade','--dry-run'])
        self.assertEqual(self.downloads,[PACKAGE_URL])
        self.assertFalse((self.state/'hold.json').exists())
        receipt = json.loads((self.state/'last-deferred.json').read_text())
        self.assertEqual(receipt, {'complete': False, 'updated': False, 'deferred': True,
                                   'source': NEW_SOURCE, 'reason': 'site_upgrade_plan_refused',
                                   'retryable': True, 'retry': 'next_timer'})
        self.assertFalse((self.state/'last-update.json').exists())
        self.assertFalse((self.state/'partial-update.json').exists())
        # Retryable: another tick may repeat the read-only plan, not an update.
        self.run_main(NAMES,rows,[refusal()])
        self.assertEqual(len(self.hub_calls),2)
        self.assertEqual(self.downloads,[PACKAGE_URL,PACKAGE_URL])

    def test_unparsable_plan_records_retryable_deferral_without_update(self):
        rows=[release_row(TAG_NEW,NEW_SHORT),release_row(TAG_OLD,OLD_SHORT)]
        self.run_main(NAMES,rows,[subprocess.CompletedProcess([],0,b'not-json\n',b'')])
        self.assertEqual(len(self.hub_calls),1)
        self.assertEqual(self.hub_calls[0][2:4],['site-upgrade','--dry-run'])
        self.assertFalse((self.state/'hold.json').exists())
        receipt = json.loads((self.state/'last-deferred.json').read_text())
        self.assertEqual(receipt, {'complete': False, 'updated': False, 'deferred': True,
                                   'source': NEW_SOURCE, 'reason': 'site_upgrade_plan_refused',
                                   'retryable': True, 'retry': 'next_timer'})
        self.assertFalse((self.state/'last-update.json').exists())


if __name__=='__main__':
    unittest.main()
