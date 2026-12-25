"""Fast units for updater selection/security; expected1/max15s, no runtime claims."""
import json
import hashlib
import io
import os
from pathlib import Path
import stat
import tarfile
import tempfile
import time
import unittest
import urllib.error
from types import SimpleNamespace
from contextlib import ExitStack
from unittest.mock import patch
from node_update_fixture import release_fixture, staged_update_package
from scripts import gptadmin_node_autoupdate as update
from scripts import gptadmin_node_manage as manager
from tools import build_node as node_builder

TAG='node-v123-'+'1'*12


def build_fixture_package(root, commit, version):
    for name in (*node_builder.LINUX_PAYLOAD, node_builder.PROXY_ROUTE_UNIT_SOURCE, node_builder.SECRET_INPUT_PAGE,
                 'public/custom-gpt-instructions.md', 'go-hub/internal/hub/custom_gpt_instructions.md'):
        path = root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes((node_builder.ROOT / name).read_bytes())
    ui = root / 'public/admin'
    (ui / 'assets').mkdir(parents=True)
    (ui / 'index.html').write_text('<script src="/admin/assets/a.js"></script>')
    (ui / 'assets/a.js').write_text('ui')

    def fake_go_build(argv, **kwargs):
        if argv[1:3] == ['version', '-m']:
            commands = {
                'gptadmin-node': 'go-hub/cmd/gptadmin-node',
                'shellmcp': 'go-shellmcp/cmd/shellmcp-go',
                'gptadmin-mcp-bridge': 'go-shellmcp/cmd/gptadmin-mcp-bridge',
            }
            command = commands[Path(argv[-1]).name]
            return SimpleNamespace(returncode=0, stdout=(
                f'fixture: go1.26\n\tpath\tgithub.com/megamen32/gptadmin/{command}\n'
                '\tbuild\tGOOS=linux\n\tbuild\tGOARCH=amd64\n'), stderr='')
        binary = Path(argv[argv.index('-o') + 1])
        binary.write_bytes(b'\x7fELF' + argv[-1].encode())
        return SimpleNamespace(returncode=0, stdout='', stderr='')

    tools = {}
    for name in sorted(manager.ORDERED_PACKAGE_FILES):
        tools[name] = root / 'mesh-fixture' / Path(name).name
        tools[name].parent.mkdir(exist_ok=True)
        tools[name].write_bytes(b'\x7fELF' + name.encode())

    with patch.object(node_builder, 'ROOT', root), \
         patch.object(node_builder, 'build_admin_ui', return_value={
             'public/admin/index.html': ui / 'index.html', 'public/admin/assets/a.js': ui / 'assets/a.js'}), \
         patch.object(node_builder, 'probe_node_binary', return_value={
             'git_commit': commit, 'build_version': str(version), 'handoff_capable': True}), \
         patch.object(node_builder, 'ordered_tools', return_value=tools), \
         patch.object(node_builder.subprocess, 'run', side_effect=fake_go_build) as go_build:
        archive = node_builder.build('amd64', root / '.tmp/packages', commit, version, False)
    return Path(archive['path']), go_build.call_args_list


def package(root):
    archive, _ = build_fixture_package(Path(root), '1' * 40, 123)
    return archive


def index(**changes):
    name='bezhands-full-linux-amd64.tar.gz'
    value={'tag_name':TAG,'published_at':'2026-10-12T00:00:00Z','draft':False,'prerelease':False,
           'assets':[{'name':name,'size':100,'digest':'sha256:'+'1'*64,
                      'browser_download_url':'https://github.com/'+update.REPOSITORY+'/releases/download/'+TAG+'/'+name}]}
    value.update(changes);return value


class NodeAutoupdateTests(unittest.TestCase):
    def test_update_budget_covers_selection_each_instance_and_rollback(self):
        self.assertEqual(update.RELEASE_SELECTION_BUDGET_SECS,90)
        self.assertEqual(update.NODE_UPDATE_BUDGET_SECS,275)
        self.assertEqual(update.UPDATE_FINALIZATION_MARGIN_SECS,30)
        self.assertEqual(update.RELEASE_SELECTION_BUDGET_SECS+
                         update.NODE_UPDATE_BUDGET_SECS*update.MAX_MANAGED_NODES+
                         update.UPDATE_FINALIZATION_MARGIN_SECS,2320)

    def test_shellmcp_queue_transport_has_no_local_version_endpoint(self):
        with tempfile.TemporaryDirectory() as d:
            env=Path(d)/'go-shellmcp.env'
            env.write_text('SHELL_HOST=0.0.0.0\nSHELL_PORT=25900\nSHELLMCP_MODE=long_poll\nSHELLMCP_QUEUE=1\n')
            layout=manager.Layout(shellmcp_env_file=env)
            self.assertIsNone(manager.shellmcp_version_url(layout))

    def test_shellmcp_queue_process_readback_requires_stable_manifest_verified_executable(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d); env=root/'go-shellmcp.env'; env.write_text('SHELLMCP_MODE=long_poll\nSHELLMCP_QUEUE=1\n')
            binary=root/'versions'/'a'
            binary.parent.mkdir(); binary.write_bytes(b'verified-shellmcp')
            proc=root/'proc'; (proc/'221').mkdir(parents=True); (proc/'221'/'exe').symlink_to(binary)
            layout=manager.Layout(shellmcp_env_file=env,shellmcp_proc_root=proc)
            class ServiceRunner:
                def __init__(self,pids): self.pids=iter(pids)
                def run(self,argv,timeout=None):
                    return SimpleNamespace(returncode=0,stdout=next(self.pids),stderr='')
            with patch.object(manager,'systemctl',return_value=SimpleNamespace(returncode=0,stdout='active',stderr='')):
                proof=manager.shellmcp_process_snapshot(layout,ServiceRunner(['221','221']),binary,hashlib.sha256(binary.read_bytes()).hexdigest())
                self.assertEqual(proof['pid'],221)
                with self.assertRaises(manager.RuntimeFailure):
                    manager.shellmcp_process_snapshot(layout,ServiceRunner(['221','221']),binary,'0'*64)
                duplicate=root/'other-copy'; duplicate.write_bytes(binary.read_bytes())
                with self.assertRaises(manager.RuntimeFailure):
                    manager.shellmcp_process_snapshot(layout,ServiceRunner(['221','221']),duplicate,hashlib.sha256(duplicate.read_bytes()).hexdigest())
                with self.assertRaises(manager.RuntimeFailure):
                    manager.shellmcp_process_snapshot(layout,ServiceRunner(['221','222']),binary,hashlib.sha256(binary.read_bytes()).hexdigest())

    def test_shellmcp_queue_status_reports_process_only_and_requires_external_heartbeat(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);env=root/'go-shellmcp.env';env.write_text('SHELLMCP_MODE=long_poll\nSHELLMCP_QUEUE=1\n')
            legacy=root/'legacy/shellmcp';legacy.parent.mkdir();legacy.write_bytes(b'legacy-shellmcp');legacy.chmod(0o755)
            proc=root/'proc';(proc/'221').mkdir(parents=True);(proc/'221'/'exe').symlink_to(legacy)
            layout=manager.Layout(shellmcp_env_file=env,shellmcp_service_dropin=root/'dropin.conf',shellmcp_proc_root=proc)
            class ServiceRunner:
                def run(self,argv,timeout=None):
                    key=argv[4]
                    value={'MainPID':'221','User':'root','EnvironmentFiles':f'{env} (ignore_errors=no)',
                           'ExecStart':'{ path='+str(legacy)+' ; argv[]='+str(legacy)+' ; ignore_errors=no ; }'}[key]
                    return SimpleNamespace(returncode=0,stdout=value,stderr='')
            with patch.object(manager,'SHELLMCP_LEGACY_BINARY',legacy), \
                 patch.object(manager,'systemctl',return_value=SimpleNamespace(returncode=0,stdout='active',stderr='')), \
                 patch.object(manager,'shellmcp_live_version',side_effect=AssertionError('queue mode has no local HTTP version')):
                with patch('builtins.print') as output:
                    manager.cmd_shellmcp_status(SimpleNamespace(),layout,ServiceRunner())
            result=json.loads(output.call_args.args[0])
            self.assertIsNone(result['version'])
            self.assertTrue(result['hub_heartbeat_required'])
            self.assertEqual(result['runtime_status'],'pending_external_hub_heartbeat')

    def test_shellmcp_queue_update_verifies_process_and_marks_hub_readback_pending(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d); env=root/'go-shellmcp.env'
            env.write_text('SHELL_HOST=0.0.0.0\nSHELL_PORT=25900\nSHELLMCP_MODE=long_poll\nSHELLMCP_QUEUE=1\n')
            legacy=root/'legacy/shellmcp'; legacy.parent.mkdir(); legacy.write_bytes(b'legacy-shellmcp'); legacy.chmod(0o755)
            package_path=package(root)
            proc=root/'proc'; current_pid=[221]
            (proc/'221').mkdir(parents=True); (proc/'221'/'exe').symlink_to(legacy)
            layout=manager.Layout(shellmcp_opt_root=root/'shellmcp',shellmcp_service_dropin=root/'systemd/dropin.conf',
                                  shellmcp_env_file=env,shellmcp_proc_root=proc)
            class ServiceRunner:
                def run(self,argv,timeout=None):
                    key=argv[4]
                    if key=='MainPID': value=str(current_pid[0])
                    elif key=='User': value='root'
                    elif key=='EnvironmentFiles': value=f'{env} (ignore_errors=no)'
                    elif key=='ExecStart':
                        expected=(str(layout.shellmcp_current_link()/'bin'/'shellmcp')
                                  if layout.shellmcp_service_dropin.is_file() else str(legacy))
                        value='{ path='+expected+' ; argv[]='+expected+' ; ignore_errors=no ; }'
                    else: raise AssertionError(key)
                    return SimpleNamespace(returncode=0,stdout=value,stderr='')
            system_calls=[]
            def fake_systemctl(runner,*args,check=True):
                system_calls.append(args)
                if args[:1]==('restart',):
                    old=proc/str(current_pid[0])/'exe'; old.unlink()
                    current_pid[0]=222
                    (proc/'222').mkdir(); (proc/'222'/'exe').symlink_to(layout.shellmcp_current_link()/'bin'/'shellmcp')
                return SimpleNamespace(returncode=0,stdout='active' if args[:1]==('is-active',) else '',stderr='')
            with patch.object(manager,'SHELLMCP_LEGACY_BINARY',legacy), patch.object(manager,'require_root'), \
                 patch.object(manager,'check_disk_floor'), patch.object(manager,'host_arch',return_value='amd64'), \
                 patch.object(manager,'systemctl',side_effect=fake_systemctl), \
                 patch.object(manager,'shellmcp_live_version',side_effect=AssertionError('queue mode must not require /version')):
                with patch('builtins.print') as output:
                    manager.cmd_shellmcp_update(SimpleNamespace(package=str(package_path)),layout,ServiceRunner())
            receipt=json.loads(output.call_args.args[0])
            self.assertTrue(receipt['hub_heartbeat_required'])
            self.assertEqual(receipt['runtime_status'],'pending_external_hub_heartbeat')
            self.assertEqual(receipt['process']['sha256'],manager.shellmcp_version_manifest(layout.shellmcp_current_link().resolve())['sha256'])
            self.assertEqual([call for call in system_calls if call[:1]!=('is-active',)],
                             [('daemon-reload',),('restart',manager.SHELLMCP_SERVICE)])
            self.assertEqual(sum(call==('is-active',manager.SHELLMCP_SERVICE) for call in system_calls),6)

    def test_shellmcp_queue_update_failure_restores_verified_previous_package(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);env=root/'go-shellmcp.env';env.write_text('SHELLMCP_MODE=long_poll\nSHELLMCP_QUEUE=1\n')
            layout=manager.Layout(shellmcp_opt_root=root/'shellmcp',shellmcp_service_dropin=root/'dropin.conf',
                                  shellmcp_env_file=env,shellmcp_proc_root=root/'proc')
            previous=layout.shellmcp_versions_root()/('0'*40+'-1');binary=previous/'bin/shellmcp'
            binary.parent.mkdir(parents=True);binary.write_bytes(b'\x7fELFprevious');binary.chmod(0o755)
            previous_sha=hashlib.sha256(binary.read_bytes()).hexdigest()
            (previous/'manifest.json').write_text(json.dumps({'schema':manager.PACKAGE_SCHEMA,'git_commit':'0'*40,
                'build_version':122,'sha256':previous_sha,'size':binary.stat().st_size}))
            manager.atomic_symlink(previous,layout.shellmcp_current_link())
            layout.shellmcp_service_dropin.write_text(manager.shellmcp_dropin_text(layout))
            package_path=package(root);proc=layout.shellmcp_proc_root;pid=[221]
            (proc/'221').mkdir(parents=True);(proc/'221'/'exe').symlink_to(binary)
            class ServiceRunner:
                def run(self,argv,timeout=None):
                    key=argv[4]
                    value={'MainPID':str(pid[0]),'User':'root','EnvironmentFiles':f'{env} (ignore_errors=no)',
                           'ExecStart':'{ path='+str(layout.shellmcp_current_link()/'bin'/'shellmcp')+
                           ' ; argv[]='+str(layout.shellmcp_current_link()/'bin'/'shellmcp')+' ; ignore_errors=no ; }'}[key]
                    return SimpleNamespace(returncode=0,stdout=value,stderr='')
            restarts=[]
            def fake_systemctl(runner,*args,check=True):
                if args[:1]==('restart',):
                    restarts.append(args);old=proc/str(pid[0])/'exe';old.unlink();pid[0]+=1
                    (proc/str(pid[0])).mkdir();(proc/str(pid[0])/'exe').symlink_to(layout.shellmcp_current_link()/'bin'/'shellmcp')
                return SimpleNamespace(returncode=0,stdout='active' if args[:1]==('is-active',) else '',stderr='')
            with patch.object(manager,'require_root'),patch.object(manager,'check_disk_floor'), \
                 patch.object(manager,'host_arch',return_value='amd64'),patch.object(manager,'systemctl',side_effect=fake_systemctl), \
                 patch.object(manager,'wait_shellmcp_process',side_effect=[manager.RuntimeFailure('process mismatch'),
                       {'pid':222,'sha256':previous_sha}]), \
                 patch.object(manager,'shellmcp_live_version',side_effect=AssertionError('queue mode has no local HTTP version')):
                with self.assertRaisesRegex(manager.RuntimeFailure,'previous version restored and read back'):
                    manager.cmd_shellmcp_update(SimpleNamespace(package=str(package_path)),layout,ServiceRunner())
            self.assertEqual(layout.shellmcp_current_link().resolve(),previous)
            self.assertEqual(layout.shellmcp_service_dropin.read_text(),manager.shellmcp_dropin_text(layout))
            self.assertEqual(len(restarts),2)

    def test_shellmcp_queue_rollback_verifies_previous_and_target_process_manifests(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);env=root/'go-shellmcp.env';env.write_text('SHELLMCP_MODE=long_poll\nSHELLMCP_QUEUE=1\n')
            layout=manager.Layout(shellmcp_opt_root=root/'shellmcp',shellmcp_service_dropin=root/'dropin.conf',
                                  shellmcp_env_file=env,shellmcp_proc_root=root/'proc')
            versions=[]
            for commit,build in (('1'*40,123),('2'*40,122)):
                version=layout.shellmcp_versions_root()/f'{commit}-1';binary=version/'bin/shellmcp'
                binary.parent.mkdir(parents=True,exist_ok=True);binary.write_bytes(b'\x7fELF'+commit.encode());binary.chmod(0o755)
                meta={'schema':manager.PACKAGE_SCHEMA,'git_commit':commit,'build_version':build,
                      'sha256':hashlib.sha256(binary.read_bytes()).hexdigest(),'size':binary.stat().st_size}
                (version/'manifest.json').write_text(json.dumps(meta));versions.append(version)
            manager.atomic_symlink(versions[0],layout.shellmcp_current_link())
            layout.shellmcp_service_dropin.write_text(manager.shellmcp_dropin_text(layout))
            pid=[221];proc=layout.shellmcp_proc_root
            (proc/'221').mkdir(parents=True);(proc/'221'/'exe').symlink_to(versions[0]/'bin/shellmcp')
            class ServiceRunner:
                def run(self,argv,timeout=None):
                    key=argv[4]
                    value={'MainPID':str(pid[0]),'User':'root','EnvironmentFiles':f'{env} (ignore_errors=no)',
                           'ExecStart':'{ path='+str(layout.shellmcp_current_link()/'bin'/'shellmcp')+
                           ' ; argv[]='+str(layout.shellmcp_current_link()/'bin'/'shellmcp')+' ; ignore_errors=no ; }'}[key]
                    return SimpleNamespace(returncode=0,stdout=value,stderr='')
            calls=[]
            def fake_systemctl(runner,*args,check=True):
                calls.append(args)
                if args[:1]==('restart',):
                    old=proc/str(pid[0])/'exe';old.unlink();pid[0]+=1
                    (proc/str(pid[0])).mkdir();(proc/str(pid[0])/'exe').symlink_to(layout.shellmcp_current_link()/'bin'/'shellmcp')
                return SimpleNamespace(returncode=0,stdout='active' if args[:1]==('is-active',) else '',stderr='')
            with patch.object(manager,'require_root'),patch.object(manager,'systemctl',side_effect=fake_systemctl), \
                 patch.object(manager,'shellmcp_live_version',side_effect=AssertionError('queue mode has no local HTTP version')):
                with patch('builtins.print') as output:
                    manager.cmd_shellmcp_rollback(SimpleNamespace(to=versions[1].name),layout,ServiceRunner())
            result=json.loads(output.call_args.args[0])
            self.assertEqual(layout.shellmcp_current_link().resolve(),versions[1])
            self.assertTrue(result['hub_heartbeat_required'])
            self.assertEqual(result['runtime_status'],'pending_external_hub_heartbeat')
            self.assertEqual(result['process']['sha256'],manager.shellmcp_version_manifest(versions[1])['sha256'])
            self.assertEqual([call for call in calls if call[:1]!=('is-active',)],
                             [('restart',manager.SHELLMCP_SERVICE)])
            self.assertEqual(sum(call==('is-active',manager.SHELLMCP_SERVICE) for call in calls),6)

    def test_package_component_manager_commands_are_narrow_and_non_activating(self):
        parsed=manager.build_parser().parse_args(['proxy-route','install','--package','node.tar.gz'])
        self.assertIs(parsed.func,manager.cmd_proxy_route_install)
        parsed=manager.build_parser().parse_args(['shellmcp','update','--package','node.tar.gz'])
        self.assertIs(parsed.func,manager.cmd_shellmcp_update)
        parsed=manager.build_parser().parse_args(['shellmcp','rollback','--to','abc'])
        self.assertIs(parsed.func,manager.cmd_shellmcp_rollback)

    def test_shellmcp_service_contract_rejects_extra_environment_files_and_arguments(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);env=root/'go-shellmcp.env';env.write_text('SHELL_PORT=25900\n')
            layout=manager.Layout(opt_root=root/'node',shellmcp_opt_root=root/'shellmcp',
                shellmcp_service_dropin=root/'systemd/gptadmin-shellmcp-go.service.d/80-node.conf',
                shellmcp_env_file=env)
            expected=str(manager.SHELLMCP_LEGACY_BINARY)
            cases=[
                (f'{env} (ignore_errors=no) {root}/unexpected.env (ignore_errors=no)',
                 f'{{ path={expected} ; argv[]={expected} ; ignore_errors=no ; }}'),
                (f'{env} (ignore_errors=no)',
                 f'{{ path={expected} ; argv[]={expected} ; argv[1]=--config ; ignore_errors=no ; }}'),
                (f'{env} (ignore_errors=no)',
                 f'prefix {{ path={expected} ; argv[]={expected} ; ignore_errors=no ; }} suffix'),
            ]
            for env_files,exec_start in cases:
                class ServiceRunner:
                    def run(self,argv,timeout=None):
                        value={'User':'root','EnvironmentFiles':env_files,
                            'ExecStart':exec_start}[argv[4]]
                        return SimpleNamespace(returncode=0,stdout=value,stderr='')
                with self.subTest(env_files=env_files,exec_start=exec_start), \
                     patch.object(manager,'systemctl',return_value=SimpleNamespace(
                         returncode=0,stdout='active',stderr='')):
                    with self.assertRaises(manager.PreflightError):
                        manager.verify_shellmcp_service_contract(layout,ServiceRunner())
            systemd_exec=('{ path='+expected+' ; argv[]='+expected+
                ' ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }')
            self.assertTrue(manager.shellmcp_environment_files_match(
                f'{{ {env} (ignore_errors=no) }}',env))
            self.assertTrue(manager.shellmcp_execstart_matches(systemd_exec,expected))

    def test_shellmcp_update_switches_fixed_binary_and_reads_back_exact_version(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);env=root/'go-shellmcp.env';env.write_text('SHELLMCP_HOST=127.0.0.1\nSHELLMCP_PORT=25900\nSHELLMCP_QUEUE=0\n')
            layout=manager.Layout(opt_root=root/'node',shellmcp_opt_root=root/'shellmcp',
                shellmcp_service_dropin=root/'systemd/gptadmin-shellmcp-go.service.d/80-node.conf',
                shellmcp_env_file=env)
            archive=package(root)
            before={'component':'shellmcp-go','status':'ready','git_commit':'0'*40,'build_version':122}
            after={'component':'shellmcp-go','status':'ready','git_commit':'1'*40,'build_version':123}
            class ServiceRunner:
                def run(self,argv,timeout=None):
                    prop=argv[4]
                    value={'User':'root','EnvironmentFiles':f'{env} (ignore_errors=no)',
                        'ExecStart':'{ path=/opt/gptadmin/bin/shellmcp ; argv[]=/opt/gptadmin/bin/shellmcp ; ignore_errors=no ; }'}[prop]
                    return SimpleNamespace(returncode=0,stdout=value,stderr='')
            system_calls=[]
            def fake_systemctl(runner,*args,check=True):
                system_calls.append(args)
                return SimpleNamespace(returncode=0,stdout='active' if args[:1]==('is-active',) else '',stderr='')
            original_env=hashlib.sha256(env.read_bytes()).hexdigest()
            with patch.object(manager,'require_root'),patch.object(manager,'check_disk_floor'), \
                 patch.object(manager,'host_arch',return_value='amd64'), \
                 patch.object(manager,'systemctl',side_effect=fake_systemctl), \
                 patch.object(manager,'shellmcp_live_version',side_effect=[before,after]):
                manager.cmd_shellmcp_update(SimpleNamespace(package=str(archive)),layout,ServiceRunner())
            self.assertEqual(layout.shellmcp_current_link().resolve().name,'1'*40+'-1')
            self.assertEqual(layout.shellmcp_service_dropin.read_text(),manager.shellmcp_dropin_text(layout))
            self.assertEqual(hashlib.sha256(env.read_bytes()).hexdigest(),original_env)
            self.assertEqual(system_calls,[('is-active',manager.SHELLMCP_SERVICE),('daemon-reload',),('restart',manager.SHELLMCP_SERVICE)])

    def test_shellmcp_update_failure_restores_legacy_execstart_and_verifies_old_version(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);env=root/'go-shellmcp.env';env.write_text('SHELL_PORT=25900\nSHELLMCP_QUEUE=0\n')
            layout=manager.Layout(opt_root=root/'node',shellmcp_opt_root=root/'shellmcp',
                shellmcp_service_dropin=root/'systemd/gptadmin-shellmcp-go.service.d/80-node.conf',
                shellmcp_env_file=env)
            archive=package(root)
            before={'component':'shellmcp-go','status':'ready','git_commit':'0'*40,'build_version':122}
            class ServiceRunner:
                def run(self,argv,timeout=None):
                    value={'User':'root','EnvironmentFiles':f'{env} (ignore_errors=no)',
                        'ExecStart':'{ path=/opt/gptadmin/bin/shellmcp ; argv[]=/opt/gptadmin/bin/shellmcp ; ignore_errors=no ; }'}[argv[4]]
                    return SimpleNamespace(returncode=0,stdout=value,stderr='')
            def fake_systemctl(runner,*args,check=True):
                return SimpleNamespace(returncode=0,stdout='active' if args[:1]==('is-active',) else '',stderr='')
            with patch.object(manager,'require_root'),patch.object(manager,'check_disk_floor'), \
                 patch.object(manager,'host_arch',return_value='amd64'), \
                 patch.object(manager,'systemctl',side_effect=fake_systemctl), \
                 patch.object(manager,'shellmcp_live_version',return_value=before), \
                 patch.object(manager,'wait_shellmcp_version',side_effect=manager.RuntimeFailure('wrong commit')):
                with self.assertRaisesRegex(manager.RuntimeFailure,'previous version restored and read back'):
                    manager.cmd_shellmcp_update(SimpleNamespace(package=str(archive)),layout,ServiceRunner())
            self.assertFalse(layout.shellmcp_current_link().exists())
            self.assertFalse(layout.shellmcp_service_dropin.exists())

    def test_shellmcp_update_bootstraps_legacy_service_without_version_endpoint(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);env=root/'go-shellmcp.env';env.write_text('SHELL_HOST=0.0.0.0\nSHELL_PORT=25900\nSHELLMCP_QUEUE=0\n')
            legacy=root/'legacy/shellmcp';legacy.parent.mkdir();legacy.write_bytes(b'legacy shellmcp')
            legacy.chmod(0o755)
            layout=manager.Layout(opt_root=root/'node',shellmcp_opt_root=root/'shellmcp',
                shellmcp_service_dropin=root/'systemd/gptadmin-shellmcp-go.service.d/80-node.conf',
                shellmcp_env_file=env)
            archive=package(root)
            after={'component':'shellmcp-go','status':'ready','git_commit':'1'*40,'build_version':123}
            class ServiceRunner:
                def run(self,argv,timeout=None):
                    value={'User':'root','EnvironmentFiles':f'{env} (ignore_errors=no)',
                        'ExecStart':'{ path='+str(legacy)+' ; argv[]='+str(legacy)+' ; ignore_errors=no ; }'}[argv[4]]
                    return SimpleNamespace(returncode=0,stdout=value,stderr='')
            calls=[]
            def fake_systemctl(runner,*args,check=True):
                calls.append(args)
                return SimpleNamespace(returncode=0,stdout='active' if args[:1]==('is-active',) else '',stderr='')
            refused=urllib.error.URLError(ConnectionRefusedError(111,'Connection refused'))
            with patch.object(manager,'SHELLMCP_LEGACY_BINARY',legacy), \
                 patch.object(manager,'require_root'),patch.object(manager,'check_disk_floor'), \
                 patch.object(manager,'host_arch',return_value='amd64'), \
                 patch.object(manager,'systemctl',side_effect=fake_systemctl), \
                 patch.object(manager,'shellmcp_live_version',side_effect=[refused]), \
                 patch.object(manager,'wait_shellmcp_version',return_value=after):
                manager.cmd_shellmcp_update(SimpleNamespace(package=str(archive)),layout,ServiceRunner())
            self.assertEqual(layout.shellmcp_current_link().resolve().name,'1'*40+'-1')
            self.assertTrue(layout.shellmcp_service_dropin.is_file())
            self.assertEqual(calls,[('is-active',manager.SHELLMCP_SERVICE),('daemon-reload',),
                                    ('restart',manager.SHELLMCP_SERVICE)])

    def test_shellmcp_legacy_bootstrap_failure_restores_unmanaged_binary_and_unit(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);env=root/'go-shellmcp.env';env.write_text('SHELL_PORT=25900\nSHELLMCP_QUEUE=0\n')
            legacy=root/'legacy/shellmcp';legacy.parent.mkdir();legacy.write_bytes(b'legacy shellmcp')
            legacy.chmod(0o755)
            layout=manager.Layout(opt_root=root/'node',shellmcp_opt_root=root/'shellmcp',
                shellmcp_service_dropin=root/'systemd/gptadmin-shellmcp-go.service.d/80-node.conf',
                shellmcp_env_file=env)
            archive=package(root)
            class ServiceRunner:
                def run(self,argv,timeout=None):
                    value={'User':'root','EnvironmentFiles':f'{env} (ignore_errors=no)',
                        'ExecStart':'{ path='+str(legacy)+' ; argv[]='+str(legacy)+' ; ignore_errors=no ; }'}[argv[4]]
                    return SimpleNamespace(returncode=0,stdout=value,stderr='')
            calls=[]
            def fake_systemctl(runner,*args,check=True):
                calls.append(args)
                return SimpleNamespace(returncode=0,stdout='active' if args[:1]==('is-active',) else '',stderr='')
            refused=urllib.error.URLError(ConnectionRefusedError(111,'Connection refused'))
            with patch.object(manager,'SHELLMCP_LEGACY_BINARY',legacy), \
                 patch.object(manager,'require_root'),patch.object(manager,'check_disk_floor'), \
                 patch.object(manager,'host_arch',return_value='amd64'), \
                 patch.object(manager,'systemctl',side_effect=fake_systemctl), \
                 patch.object(manager,'shellmcp_live_version',side_effect=[refused]), \
                 patch.object(manager,'wait_shellmcp_version',side_effect=manager.RuntimeFailure('wrong commit')):
                with self.assertRaisesRegex(manager.RuntimeFailure,'legacy service restored'):
                    manager.cmd_shellmcp_update(SimpleNamespace(package=str(archive)),layout,ServiceRunner())
            self.assertFalse(layout.shellmcp_current_link().exists())
            self.assertFalse(layout.shellmcp_service_dropin.exists())
            self.assertEqual(legacy.read_bytes(),b'legacy shellmcp')
            self.assertEqual(calls,[('is-active',manager.SHELLMCP_SERVICE),('daemon-reload',),
                                    ('restart',manager.SHELLMCP_SERVICE),('daemon-reload',),
                                    ('restart',manager.SHELLMCP_SERVICE),
                                    ('is-active',manager.SHELLMCP_SERVICE)])

    def test_shellmcp_explicit_rollback_uses_only_manifest_verified_version_dirs(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);env=root/'go-shellmcp.env';env.write_text('SHELL_PORT=25900\nSHELLMCP_QUEUE=0\n')
            layout=manager.Layout(opt_root=root/'node',shellmcp_opt_root=root/'shellmcp',
                shellmcp_service_dropin=root/'systemd/gptadmin-shellmcp-go.service.d/80-node.conf',
                shellmcp_env_file=env)
            versions=[]
            for commit,build in (('1'*40,123),('2'*40,122)):
                version=layout.shellmcp_versions_root()/f'{commit}-1';binary=version/'bin/shellmcp'
                binary.parent.mkdir(parents=True,exist_ok=True);binary.write_bytes(b'\x7fELF'+commit.encode());binary.chmod(0o755)
                meta={'schema':manager.PACKAGE_SCHEMA,'git_commit':commit,'build_version':build,
                      'sha256':hashlib.sha256(binary.read_bytes()).hexdigest(),'size':binary.stat().st_size}
                (version/'manifest.json').write_text(json.dumps(meta));versions.append(version)
            manager.atomic_symlink(versions[0],layout.shellmcp_current_link())
            layout.shellmcp_service_dropin.parent.mkdir(parents=True)
            layout.shellmcp_service_dropin.write_text(manager.shellmcp_dropin_text(layout))
            before={'component':'shellmcp-go','status':'ready','git_commit':'1'*40,'build_version':123}
            after={'component':'shellmcp-go','status':'ready','git_commit':'2'*40,'build_version':122}
            class ServiceRunner:
                def run(self,argv,timeout=None):
                    value={'User':'root','EnvironmentFiles':f'{env} (ignore_errors=no)',
                        'ExecStart':'{ path='+str(layout.shellmcp_current_link()/'bin/shellmcp')+
                        ' ; argv[]='+str(layout.shellmcp_current_link()/'bin/shellmcp')+' ; ignore_errors=no ; }'}[argv[4]]
                    return SimpleNamespace(returncode=0,stdout=value,stderr='')
            def fake_systemctl(runner,*args,check=True):
                return SimpleNamespace(returncode=0,stdout='active' if args[:1]==('is-active',) else '',stderr='')
            with patch.object(manager,'require_root'),patch.object(manager,'systemctl',side_effect=fake_systemctl), \
                 patch.object(manager,'shellmcp_live_version',side_effect=[before,after]):
                manager.cmd_shellmcp_rollback(SimpleNamespace(to=versions[1].name),layout,ServiceRunner())
            self.assertEqual(layout.shellmcp_current_link().resolve(),versions[1])

    def test_proxy_route_installer_installs_fixed_unit_but_never_starts_it(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);layout=manager.Layout(opt_root=root/'node',
                proxy_route_unit_path=root/'etc/systemd/gptadmin-proxy-route-relay02.service',
                proxy_route_state_file=root/'var/lib/gptadmin-node/proxy-route.json')
            archive=package(root);calls=[]
            class SystemdRunner:
                def run(self,argv,timeout=None):
                    if argv[1:3]==['show',manager.PROXY_ROUTE_SERVICE]:
                        return SimpleNamespace(returncode=0,stdout=str(layout.proxy_route_unit_path),stderr='')
                    raise AssertionError(argv)
            def fake_systemctl(runner,*args,check=True):
                calls.append(args)
                return SimpleNamespace(returncode=0,stdout='active' if args==('is-active',manager.PRIMARY_SERVICE) else '',stderr='')
            with patch.object(manager,'require_root'),patch.object(manager,'host_arch',return_value='amd64'), \
                 patch.object(manager,'systemctl',side_effect=fake_systemctl):
                manager.cmd_proxy_route_install(SimpleNamespace(package=str(archive)),layout,SystemdRunner())
            self.assertIn('User=admin',layout.proxy_route_unit_path.read_text())
            self.assertEqual(calls,[('is-active',manager.PRIMARY_SERVICE),('daemon-reload',)])
            state=json.loads(layout.proxy_route_state_file.read_text())
            self.assertEqual(state['schema'],'gptadmin.proxy-route-package/v1')

    def test_node_builder_bundles_same_commit_shellmcp_and_fixed_proxy_unit(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d)
            archive, calls = build_fixture_package(root, 'a'*40, 1033)
            builds=[c for c in calls if c.args[0][1]=='build']
            self.assertEqual(len(builds),3)
            self.assertEqual([c.kwargs['cwd'] for c in builds],
                             [root/'go-hub',root/'go-shellmcp',root/'go-shellmcp'])
            self.assertEqual(sum(c.args[0][1:3]==['version','-m'] for c in calls),3)
            with tarfile.open(archive,'r:gz') as package:
                manifest=json.load(package.extractfile('manifest.json'))
                expected={'bin/gptadmin-node','bin/shellmcp',node_builder.BRIDGE_PACKAGE_FILE,
                          node_builder.PROXY_ROUTE_UNIT_PACKAGE_PATH,node_builder.SECRET_INPUT_PAGE,
                          'public/admin/index.html','public/admin/assets/a.js',*node_builder.LINUX_PAYLOAD,
                          *manager.ORDERED_PACKAGE_FILES}
                self.assertEqual(set(manifest['files']),expected)
                self.assertEqual(manifest['git_commit'],'a'*40)
                self.assertFalse(manifest['source_dirty'])
                for name in expected:
                    body=package.extractfile(name).read()
                    meta=manifest['files'][name]
                    self.assertEqual(meta,{'sha256':hashlib.sha256(body).hexdigest(),'size':len(body)})
                self.assertEqual(package.getmember('bin/gptadmin-node').mode,0o755)
                self.assertEqual(package.getmember('bin/shellmcp').mode,0o755)
                self.assertEqual(package.getmember(node_builder.BRIDGE_PACKAGE_FILE).mode,0o755)
                self.assertEqual(package.getmember(node_builder.PROXY_ROUTE_UNIT_PACKAGE_PATH).mode,0o644)
                page = node_builder.SECRET_INPUT_PAGE
                self.assertEqual(package.extractfile(page).read(), (node_builder.ROOT / page).read_bytes())
                self.assertEqual(package.getmember(page).mode, 0o644)

    def test_node_builder_packages_the_built_admin_ui_under_public_admin(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);ui=root/'admin-ui';dist=ui/'dist';(dist/'assets').mkdir(parents=True)
            (dist/'index.html').write_text('<script src="/admin/assets/app.js"></script>')
            (dist/'assets/app.js').write_text('ui-bundle')
            with patch.object(node_builder,'ROOT',root), \
                 patch.dict('os.environ',{'GPTADMIN_ADMIN_UI_DEPS_READY':'1'}), \
                 patch.object(node_builder.subprocess,'run') as run:
                run.side_effect=lambda *a,**k: None
                result=node_builder.build_admin_ui()
            self.assertEqual(set(result),{'public/admin/index.html','public/admin/assets/app.js'})
            self.assertEqual(result['public/admin/assets/app.js'].read_text(),'ui-bundle')
            run.assert_called_once_with(['npm','run','build','--','--base=/admin/'],cwd=ui,
                                        env=unittest.mock.ANY,check=True)

    def test_primary_ui_publication_verifies_package_and_preserves_the_previous_tree(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);layout=manager.Layout(opt_root=root/'opt')
            commit='a'*40;version=layout.versions_root()/f'{commit}-1'
            source=version/'public/admin';(source/'assets').mkdir(parents=True)
            (source/'index.html').write_text('new-index')
            (source/'assets/app.js').write_text('new-app')
            manifest={'schema':manager.PACKAGE_SCHEMA,'git_commit':commit,'source_dirty':False,
                      'files':{}}
            for name in ('public/admin/index.html','public/admin/assets/app.js'):
                data=(version/name).read_bytes()
                manifest['files'][name]={'sha256':hashlib.sha256(data).hexdigest(),'size':len(data)}
            (version/'manifest.json').write_text(json.dumps(manifest))
            public=root/'public';(public/'admin').mkdir(parents=True)
            (public/'admin/index.html').write_text('old-index')
            old_assets=public/'admin/assets';old_assets.mkdir()
            (old_assets/'index-oldhash123.js').write_text('old-js')
            (old_assets/'index-oldhash123.css').write_text('old-css')
            args=SimpleNamespace(name='primary')
            output=io.StringIO()
            with patch.object(manager,'require_root'), \
                 patch.object(manager,'resolve_instance_name',return_value='primary'), \
                 patch.object(manager,'current_target',return_value=version), \
                 patch.object(manager,'read_installed_env',return_value={'GPTADMIN_PUBLIC_DIR':str(public)}), \
                 patch.object(manager.sys,'stdout',output), \
                 patch.object(manager.os,'replace',side_effect=AssertionError('must use atomic exchange')), \
                 patch.object(manager.os,'rename',side_effect=AssertionError('must use atomic exchange')):
                manager.cmd_ui_publish(args,layout,manager.Runner())
            receipt=json.loads(output.getvalue())
            self.assertTrue(receipt['ok'])
            self.assertEqual(receipt['git_commit'],commit)
            self.assertEqual((public/'admin/index.html').read_text(),'new-index')
            self.assertEqual((public/Path(receipt['previous']).name/'index.html').read_text(),'old-index')
            self.assertEqual((public/'admin/assets/app.js').read_text(),'new-app')
            self.assertEqual((public/'admin/assets/index-oldhash123.js').read_text(),'old-js')
            self.assertEqual((public/'admin/assets/index-oldhash123.css').read_text(),'old-css')
            manager.restore_admin_ui(receipt,commit)
            self.assertEqual((public/'admin/index.html').read_text(),'old-index')
            self.assertEqual((public/Path(receipt['previous']).name/'index.html').read_text(),'new-index')


    def test_admin_ui_asset_urls_survive_multiple_exchanges(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);public=root/'public';served=public/'admin'
            (served/'assets').mkdir(parents=True)
            (served/'index.html').write_text('old-index')
            (served/'assets/index-oldhash123.js').write_text('old-js')
            first=root/'first';(first/'assets').mkdir(parents=True)
            (first/'index.html').write_text('first-index')
            (first/'assets/index-firsthash123.js').write_text('first-js')
            manager.publish_admin_ui(first,public,'a'*40)
            second=root/'second';(second/'assets').mkdir(parents=True)
            (second/'index.html').write_text('second-index')
            (second/'assets/index-secondhash.js').write_text('second-js')
            manager.publish_admin_ui(second,public,'b'*40)
            self.assertEqual((served/'index.html').read_text(),'second-index')
            self.assertEqual((served/'assets/index-oldhash123.js').read_text(),'old-js')
            self.assertEqual((served/'assets/index-firsthash123.js').read_text(),'first-js')
            self.assertEqual((served/'assets/index-secondhash.js').read_text(),'second-js')

    def test_primary_ui_publication_refuses_non_atomic_fallback(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);source=root/'candidate';source.mkdir()
            (source/'index.html').write_text('new-index')
            public=root/'public';(public/'admin').mkdir(parents=True)
            (public/'admin/index.html').write_text('old-index')
            with patch.object(manager,'rename_exchange',side_effect=OSError('unsupported')):
                with self.assertRaisesRegex(OSError,'unsupported'):
                    manager.publish_admin_ui(source,public,'c'*40)
            self.assertEqual((public/'admin/index.html').read_text(),'old-index')
            self.assertEqual(sorted(p.name for p in public.iterdir()),['admin'])

    def test_admin_ui_publication_refuses_conflicting_asset_fingerprints(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);public=root/'public';served=public/'admin'
            (served/'assets').mkdir(parents=True)
            (served/'assets/index-collision.js').write_text('old-bytes')
            candidate=root/'candidate';(candidate/'assets').mkdir(parents=True)
            (candidate/'index.html').write_text('candidate-index')
            (candidate/'assets/index-collision.js').write_text('different-bytes')
            with self.assertRaisesRegex(manager.PreflightError,'conflicting contents'):
                manager.publish_admin_ui(candidate,public,'e'*40)
            self.assertEqual((served/'assets/index-collision.js').read_text(),'old-bytes')
            self.assertEqual((served/'index.html').exists(),False)

    def test_primary_ui_publication_fails_closed_on_manifest_mismatch(self):
        with tempfile.TemporaryDirectory() as d:
            version=Path(d)/'version';source=version/'public/admin';source.mkdir(parents=True)
            (source/'index.html').write_text('tampered')
            (source/'assets.js').write_text('asset')
            manifest={'schema':manager.PACKAGE_SCHEMA,'git_commit':'b'*40,'source_dirty':False,
                      'files':{'public/admin/index.html':{'sha256':'0'*64,'size':1},
                               'public/admin/assets.js':{'sha256':'0'*64,'size':1}}}
            (version/'manifest.json').write_text(json.dumps(manifest))
            with self.assertRaisesRegex(manager.PreflightError,'manifest verification'):
                manager.verify_ui_payload(version)

    def test_primary_update_publishes_ui_from_the_same_manifest_after_health(self):
        with tempfile.TemporaryDirectory() as d, ExitStack() as stack:
            root=Path(d);layout=manager.Layout(opt_root=root/'opt',
                    config_root=root/'config',state_root=root/'state')
            manager.write_env_file(layout.env_file('primary'), {})
            old=layout.versions_root()/('a'*40+'-1')
            old.mkdir(parents=True);manager.switch_current(layout,old)
            public=root/'public';(public/'admin').mkdir(parents=True)
            (public/'admin/index.html').write_text('old-ui')
            new_commit='b'*40
            def extract(package_path,arch,target):
                source=target/'public/admin';source.mkdir(parents=True)
                (source/'index.html').write_text('candidate-ui')
                (source/'assets.js').write_text('candidate-assets')
                data={name:(target/name).read_bytes() for name in
                      ('public/admin/index.html','public/admin/assets.js')}
                manifest={'schema':manager.PACKAGE_SCHEMA,'git_commit':new_commit,
                          'build_version':1033,'source_dirty':False,'platform':'linux','arch':arch,
                          'files':{name:{'sha256':hashlib.sha256(payload).hexdigest(),'size':len(payload)}
                                   for name,payload in data.items()}}
                (target/'manifest.json').write_text(json.dumps(manifest))
                (target/'bin').mkdir();(target/'bin/gptadmin-node').write_bytes(b'ELF')
                return manifest
            for name,value in [('require_root',None),('resolve_instance_name','primary'),
                ('read_installed_env',{'GPTADMIN_PUBLIC_DIR':str(public)}),('read_admin_token','unit-only'),
                ('origin_from_env','http://unit.invalid'),('host_arch','amd64'),('check_disk_floor',None),
                ('verify_elf_binary',None),('manifest_summary',{'git_commit':'a'*40}),
                ('drain_begin',True),('drain_wait_ready',{'ready_to_stop':True}),('wait_healthy',None),
                ('drain_cancel',True)]:
                stack.enter_context(patch.object(manager,name,return_value=value))
            stack.enter_context(staged_update_package(extract))
            stack.enter_context(patch.object(manager,'PRIMARY_DROPIN',root/'primary.conf'))
            stack.enter_context(patch.object(manager,'systemctl'))
            budget=SimpleNamespace(cleanup=unittest.mock.Mock())
            args=SimpleNamespace(name='primary',package='candidate.tar.gz',wait_secs=20,
                                 require_drain=True,node_public_url=None)
            output=io.StringIO()
            with patch.object(manager.sys,'stdout',output):
                manager.update_with_budget(args,layout,manager.Runner(),budget)
            receipt=json.loads(output.getvalue())
            self.assertEqual(receipt['git_commit'],new_commit)
            self.assertEqual(receipt['admin_ui']['git_commit'],new_commit)
            self.assertEqual((public/'admin/index.html').read_text(),'candidate-ui')
            self.assertEqual((public/Path(receipt['admin_ui']['previous']).name/'index.html').read_text(),'old-ui')

    def test_primary_update_migrates_legacy_hooks_and_reloads_before_restart(self):
        for foreign in (False, True):
            with self.subTest(foreign=foreign), tempfile.TemporaryDirectory() as d, ExitStack() as stack:
                root=Path(d);layout=manager.Layout(opt_root=root/'opt',
                    config_root=root/'config',state_root=root/'state')
                manager.write_env_file(layout.env_file('primary'), {})
                old=layout.versions_root()/('a'*40+'-1');old.mkdir(parents=True)
                manager.switch_current(layout,old)
                dropin=root/'primary.conf'
                original=('[Service]\nExecStart=/foreign/runtime\n' if foreign else
                          '[Service]\nExecStart=\nExecStart=/opt/gptadmin-node/current/bin/gptadmin-node\n')
                dropin.write_text(original)
                calls=[]
                def extract(package_path,arch,target):
                    target.mkdir()
                    return {'git_commit':'b'*40,'build_version':1037,'files':{}}
                def service(runner,*args,**kwargs):
                    self.assertIn('OnFailure=\n',dropin.read_text())
                    for key in ('ExecStop','ExecStopPost','ExecStartPost'):
                        self.assertIn(key+'=\n',dropin.read_text())
                    if args[0]=='daemon-reload':
                        self.assertEqual(layout.current_link().resolve(),old)
                    else:
                        self.assertEqual(calls,[('daemon-reload',)])
                    calls.append(args)
                for name,value in [('require_root',None),('resolve_instance_name','primary'),
                    ('read_installed_env',{}),('read_admin_token','unit-only'),
                    ('origin_from_env','http://unit.invalid'),('host_arch','amd64'),
                    ('check_disk_floor',None),('verify_elf_binary',None),
                    ('manifest_summary',{'git_commit':'a'*40}),
                    ('drain_wait_ready',{'ready_to_stop':True}),('wait_healthy',None),
                    ('drain_cancel',True)]:
                    stack.enter_context(patch.object(manager,name,return_value=value))
                stack.enter_context(patch.object(manager,'PRIMARY_DROPIN',dropin))
                stack.enter_context(staged_update_package(extract))
                stack.enter_context(patch.object(manager,'systemctl',side_effect=service))
                drain=stack.enter_context(patch.object(manager,'drain_begin',return_value=True))
                args=SimpleNamespace(name='primary',package='candidate.tar.gz',wait_secs=20,
                                     require_drain=True,node_public_url=None)
                budget=SimpleNamespace(cleanup=unittest.mock.Mock())
                if foreign:
                    with self.assertRaisesRegex(manager.PreflightError,'different contents'):
                        manager.update_with_budget(args,layout,manager.Runner(),budget)
                    drain.assert_not_called()
                    self.assertEqual(calls,[])
                    self.assertEqual(dropin.read_text(),original)
                    self.assertEqual(layout.current_link().resolve(),old)
                else:
                    with patch.object(manager.sys,'stdout',io.StringIO()):
                        manager.update_with_budget(args,layout,manager.Runner(),budget)
                    self.assertEqual(calls,[('daemon-reload',),('restart','gptadmin-hub.service')])

    def test_public_node_url_is_separate_https_origin_for_install_and_update(self):
        public_origin='https://app.example.test'
        node_url='https://node-44.example.test'
        install=manager.build_parser().parse_args([
            'install','--name','node44','--package','node.tar.gz',
            '--public-origin',public_origin,'--node-public-url',node_url,'--yes'])
        self.assertEqual(install.public_origin,public_origin)
        self.assertEqual(install.node_public_url,node_url)
        update_args=manager.build_parser().parse_args([
            'update','--name','node44','--package','node.tar.gz',
            '--node-public-url',node_url,'--require-drain'])
        self.assertEqual(update_args.node_public_url,node_url)
        values=manager.build_env_values(
            name='node44',layout=manager.Layout(),bind_host='127.0.0.1',bind_port=9001,
            token='x'*32,admin_password=None,public_origin=public_origin,node_public_url=node_url,
            seed=None,peers=None,default_user='root',default_home='/root')
        self.assertEqual(values['PUBLIC_ORIGIN'],public_origin)
        self.assertEqual(values['GPTADMIN_NODE_PUBLIC_URL'],node_url)
        with self.assertRaises(manager.UsageError):
            manager.validate_node_public_url('http://node-44.example.test')

    def test_install_reads_one_time_join_grant_from_stdin(self):
        parsed=manager.build_parser().parse_args([
            'install','--name','node44','--package','node.tar.gz','--join-url',
            'https://mcp.example.test','--join-grant-stdin','--yes'])
        self.assertTrue(parsed.join_grant_stdin)
        valid='ab'*32
        with patch.object(manager.sys,'stdin',io.StringIO(valid+'\n')):
            self.assertEqual(manager.read_join_grant_stdin(),valid)
        for payload in ('','not-a-grant\n',valid+'\nextra'):
            with self.subTest(payload=payload),patch.object(manager.sys,'stdin',io.StringIO(payload)):
                with self.assertRaises(manager.UsageError):manager.read_join_grant_stdin()

    def test_generated_node_unit_has_the_measured_finite_service_budget(self):
        unit=manager.render_unit_template(manager.Layout())
        for line in ('MemoryHigh=3072M','MemoryMax=6144M','MemorySwapMax=0',
                     'Delegate=cpu memory','TasksMax=1024','IOWeight=10','Environment=GOMAXPROCS=1'):
            with self.subTest(line=line):self.assertIn(line,unit)
        self.assertNotIn('CPUQuota=100%',unit)

    def test_autoupdate_service_can_refresh_helpers_under_protect_system(self):
        unit=manager.AUTOUPDATE_SERVICE_TEXT
        self.assertIn('ProtectSystem=full',unit)
        self.assertIn('ReadWritePaths=/usr/local/lib/gptadmin',unit)
        self.assertIn('TimeoutStartSec=2400',unit)

    def test_manual_autoupdate_run_waits_for_the_bounded_service_deadline(self):
        args=manager.build_parser().parse_args(['autoupdate','run'])
        runner=manager.Runner()
        with patch.object(manager,'require_root'), \
             patch.object(manager,'AUTOUPDATE_CONFIG',Path('/does-not-exist')), \
             patch.object(manager,'systemctl') as invoke:
            manager.cmd_autoupdate(args,manager.Layout(),runner)
        invoke.assert_called_once_with(runner,'start',manager.AUTOUPDATE_SERVICE,
                                       timeout=manager.AUTOUPDATE_SERVICE_TIMEOUT_SECS+30)

    def test_intent_record_is_durable_protected_and_replaces_atomically(self):
        import os,stat
        with tempfile.TemporaryDirectory() as d:
            path=Path(d)/'hold.json'
            update.record(path,{'reason':'manager_in_progress'})
            self.assertEqual(json.loads(path.read_text())['reason'],'manager_in_progress')
            self.assertEqual(stat.S_IMODE(path.stat().st_mode),0o600)
            update.record(path,{'reason':'failed_review_required'})
            self.assertEqual(json.loads(path.read_text())['reason'],'failed_review_required')
            self.assertEqual(list(Path(d).iterdir()),[path])
            with patch.object(update,'STATE',Path(d)):update.clear_hold()
            self.assertFalse(path.exists())

    def test_selects_node_channel_without_consuming_legacy_latest_or_drafts(self):
        release,asset,source=update.select_release([index(tag_name='v999'),index(),index(tag_name='node-v124-'+'2'*12,draft=True)],'amd64')
        self.assertEqual(release['tag_name'],TAG);self.assertEqual(source,'1'*12)

    def test_public_node_release_index_accepts_at_most_256_entries(self):
        rows=[index() for _ in range(update.MAX_PUBLIC_NODE_RELEASES)]
        release,asset,source=update.select_release(rows,'amd64')
        self.assertEqual(release['tag_name'],TAG)
        self.assertEqual(source,'1'*12)
        with self.assertRaisesRegex(ValueError,'invalid public Node release index'):
            update.select_release(rows+[index()],'amd64')

    def test_stale_rest_node_candidate_rechecks_immutable_refs_before_refusing(self):
        stale_tag='node-v1177-'+'a'*12
        fresh_tag='node-v1178-'+'b'*12
        stale=index()
        stale['tag_name']=stale_tag
        stale['assets'][0]['browser_download_url']=(
            'https://github.com/'+update.REPOSITORY+'/releases/download/'+stale_tag+'/'
            +'bezhands-full-linux-amd64.tar.gz')
        checksum=('c'*64+'  bezhands-full-linux-amd64.tar.gz').encode()
        with (
            patch.object(update,'get_release_index',return_value=json.dumps([stale]).encode()),
            patch.object(update,'latest_public_tag_from_refs',
                         return_value=(fresh_tag,'b'*40,1178)),
            patch.object(update,'get',return_value=checksum),
            patch.object(update,'resolve_tag') as resolve,
        ):
            release,asset,source,used=update.select_release_with_fallback(
                'amd64',time.monotonic()+5,minimum_version=1178)
        resolve.assert_not_called()
        self.assertTrue(used)
        self.assertEqual(release['tag_name'],fresh_tag)
        self.assertEqual(release['build_version'],1178)
        self.assertEqual(source,'b'*40)

    def test_stale_rest_node_candidate_stays_fail_closed_when_refs_are_stale(self):
        stale_tag='node-v1177-'+'a'*12
        stale=index()
        stale['tag_name']=stale_tag
        stale['assets'][0]['browser_download_url']=(
            'https://github.com/'+update.REPOSITORY+'/releases/download/'+stale_tag+'/'
            +'bezhands-full-linux-amd64.tar.gz')
        with (
            patch.object(update,'get_release_index',return_value=json.dumps([stale]).encode()),
            patch.object(update,'latest_public_tag_from_refs',
                         return_value=(stale_tag,'a'*40,1177)),
            patch.object(update,'resolve_tag') as resolve,
        ):
            with self.assertRaisesRegex(ValueError,'older than an active Node'):
                update.select_release_with_fallback(
                    'amd64',time.monotonic()+5,minimum_version=1178)
        resolve.assert_not_called()

    def test_latest_node_release_cannot_regress_live_build_or_reuse_build_for_other_source(self):
        with self.assertRaisesRegex(ValueError,'older than an active Node'):
            update.validate_release_freshness(1023,'2'*40,1024,['1'*40],time.monotonic()+5)
        with self.assertRaisesRegex(ValueError,'same build version has a different source'):
            update.validate_release_freshness(1024,'2'*40,1024,['1'*40],time.monotonic()+5)
        update.validate_release_freshness(1024,'1'*40,1024,['1'*40])
        update.validate_release_freshness(1025,'2'*40,1024,['1'*40])

    def test_node_ahead_of_the_public_release_is_a_calm_no_op(self):
        # 2026-12-12: a locally installed repair newer than the public release
        # ended every timer run in a traceback and a failed unit on both nodes.
        self.assertEqual(update.public_release_disposition(1227,1229,['1'*40],'2'*40),'ahead')
        for version,baseline in ((1230,1229),(None,1229),('1227',1229),(1227,None)):
            self.assertEqual(update.public_release_disposition(version,baseline,['1'*40],'2'*40),None)
        # The same private repair published later as the public release of the
        # same version: the installed local build differs from the release source.
        self.assertEqual(update.public_release_disposition(1229,1229,['1'*40],'2'*40),'local_build')
        self.assertIsNone(update.public_release_disposition(1229,1229,['1'*40],'1'*40))
        self.assertIsNone(update.public_release_disposition(1230,1229,['1'*40],'2'*40))
        self.assertEqual(update.ahead_receipt(1229,1229,['a'],'local_build')['reason'],'node_on_local_build_of_release_version')
        receipt=update.ahead_receipt(1227,1229,['node-44','node-100'])
        self.assertEqual(receipt,{'updated':False,'complete':True,'reason':'node_ahead_of_public_release',
                                  'public_build':1227,'active_build':1229,'instances':['node-44','node-100']})

    def test_higher_live_build_retires_the_older_configured_source_baseline(self):
        config={'minimum_build_version':1027,'minimum_sources':['f'*40]}
        live={'primary':{'build_version':1028,'git_commit':'9'*40}}
        minimum,sources=update.freshness_baseline(config,live)
        self.assertEqual(minimum,1028)
        self.assertEqual(sources,['9'*40])
        update.validate_release_freshness(1028,'9'*40,minimum,sources)

    def test_same_highest_live_build_still_rejects_multiple_sources(self):
        config={'minimum_build_version':1027,'minimum_sources':['f'*40]}
        live={
            'primary':{'build_version':1028,'git_commit':'9'*40},
            'replica':{'build_version':1028,'git_commit':'8'*40},
        }
        minimum,sources=update.freshness_baseline(config,live)
        self.assertEqual(minimum,1028)
        with self.assertRaisesRegex(ValueError,'same build version has a different source'):
            update.validate_release_freshness(1028,'9'*40,minimum,sources)

    def test_missing_architecture_wrong_url_digest_or_asset_size_refuses(self):
        for field,value in [('name','bezhands-full-linux-arm64.tar.gz'),('size',129*1024**2),
                            ('browser_download_url','https://github.com/other/repo/release'),('digest','sha256:no')]:
            with self.subTest(field=field):
                row=index();row['assets'][0][field]=value
                with self.assertRaises(ValueError):update.select_release([row],'amd64')

    def test_public_downloads_never_redirect_to_plaintext_or_credentialed_hosts(self):
        for url in ['http://github.com/x','https://github.com:444/x','https://user:secret@github.com/x',
                    'https://untrusted.test/x','https://github.com/x#fragment']:
            with self.subTest(url=url):
                with self.assertRaises(ValueError):update.public_url(url)
        update.public_url('https://release-assets.githubusercontent.com/path?one=signed-public-url')

    def test_explicit_config_rejects_missing_disabled_duplicate_or_external_instance(self):
        for value in [{},{'enabled':False,'names':['a']},{'enabled':True,'names':[]},
                      {'enabled':True,'names':['a','a']},{'enabled':True,'names':['../outside']},
                      {'enabled':True,'names':['a'],'minimum_sources':[{}]},
                      {'enabled':True,'names':['a'],'minimum_build_version':True}]:
            with self.subTest(value=value):
                with self.assertRaises(ValueError):update.validate_config(value)
        self.assertEqual(update.validate_config({'enabled':True,'names':['one','two']}),['one','two'])

    def test_tag_resolution_returns_public_mirror_commit_and_accepts_private_provenance(self):
        mirror='1'*12+'4'*28
        private_source='5'*40
        api=json.dumps({'object':{'sha':mirror,'type':'commit'}}).encode()
        patch_bytes=(f'From {mirror} Mon Sep 17 00:00:00 2001\nSubject: [PATCH] mirror\n\n'
                     f'Source-Commit: {private_source}\n---\n').encode()
        with patch.object(update,'get',side_effect=[api,patch_bytes]):
            self.assertEqual(update.resolve_tag(TAG,time.monotonic()+5),mirror)

    def test_tag_resolution_rejects_public_mirror_with_a_different_tag_prefix(self):
        mirror='2'*12+'4'*28
        api=json.dumps({'object':{'sha':mirror,'type':'commit'}}).encode()
        patch_bytes=(f'From {mirror} Mon Sep 17 00:00:00 2001\nSubject: [PATCH] mirror\n\n'
                     f'Source-Commit: {"5"*40}\n---\n').encode()
        with patch.object(update,'get',side_effect=[api,patch_bytes]):
            with self.assertRaisesRegex(ValueError,'release tag prefix'):
                update.resolve_tag(TAG,time.monotonic()+5)

    def test_rate_limited_api_falls_back_to_immutable_public_feed_tag_and_checksum(self):
        from io import BytesIO
        latest='node-v124-'+'2'*12
        source='2'*12+'3'*28
        api_error=urllib.error.HTTPError(update.API,403,'rate limit exceeded',{},BytesIO(b'API rate limit exceeded'))
        checksum=b'a'*64+b'  bezhands-full-linux-amd64.tar.gz\n'
        with patch.object(update,'get',side_effect=[api_error,checksum]) as get, \
             patch.object(update,'latest_public_tag',return_value=(latest,source,124)):
            release,asset,got_source,fallback=update.select_release_with_fallback('amd64',time.monotonic()+30)
        self.assertTrue(fallback);self.assertEqual(got_source,source)
        self.assertEqual(release['tag_name'],latest)
        self.assertEqual(asset['digest'],'sha256:'+'a'*64)
        self.assertIsNone(asset['size'])
        self.assertTrue(get.call_args_list[1].args[0].endswith('/bezhands-full-linux-amd64.tar.gz.sha256'))

    def test_atom_without_node_entries_falls_back_to_bounded_tag_refs(self):
        latest = 'node-v125-' + '3' * 12
        private_source = '5' * 40
        mirror = '3' * 12 + '4' * 28
        ns = 'http://www.w3.org/2005/Atom'
        feed = (
            f'<feed xmlns="{ns}"><entry><id>tag:github.com,2008:Repository/1/v1172</id>'
            '<updated>2026-11-27T00:00:00Z</updated></entry></feed>'
        ).encode()
        patch_bytes = (f'From {mirror} Mon Sep 17 00:00:00 2001\n'
                       'Subject: [PATCH] mirror snapshot\n\n'
                       f'Source-Commit: {private_source}\n---\n').encode()
        refs = SimpleNamespace(
            returncode=0,
            stdout=(f'{"1" * 40}\trefs/tags/{latest}\n'
                    f'{mirror}\trefs/tags/{latest}^{{}}\n').encode(),
            stderr=b'',
        )
        with patch.object(update, 'get', side_effect=[feed, patch_bytes]) as get, \
             patch.object(update.subprocess, 'run', return_value=refs) as run:
            self.assertEqual(update.latest_public_tag(time.monotonic() + 30),
                             (latest, mirror, 125))
        self.assertEqual(run.call_args.args[0][-2:],
                         ['refs/tags/node-v*', 'refs/tags/node-v*^{}'])
        self.assertTrue(get.call_args_list[1].args[0].endswith('/commit/' + mirror + '.patch'))

    def test_atom_without_node_entries_rejects_unbounded_or_malformed_tag_refs(self):
        latest = 'node-v125-' + '3' * 12
        ns = 'http://www.w3.org/2005/Atom'
        feed = (
            f'<feed xmlns="{ns}"><entry><id>unrelated</id>'
            '<updated>2026-11-27T00:00:00Z</updated></entry></feed>'
        ).encode()
        invalid_refs = SimpleNamespace(
            returncode=0,
            stdout=f'not-a-sha\trefs/tags/{latest}\n'.encode(),
            stderr=b'',
        )
        with patch.object(update, 'get', return_value=feed), \
             patch.object(update.subprocess, 'run', return_value=invalid_refs):
            with self.assertRaisesRegex(ValueError, 'refs'):
                update.latest_public_tag(time.monotonic() + 30)

    def test_stale_atom_feed_reconciles_to_newer_immutable_node_ref(self):
        stale = 'node-v117-' + '1' * 12
        latest = 'node-v118-' + '2' * 12
        mirrors = {stale: '1' * 12 + '3' * 28, latest: '2' * 12 + '4' * 28}
        feed = (
            '<feed xmlns="http://www.w3.org/2005/Atom"><entry><id>'
            f'tag:github.com,2008:Repository/1/{stale}</id>'
            '<updated>2026-11-27T00:00:00Z</updated></entry></feed>'
        ).encode()

        def read_public(url, *args, **kwargs):
            if url == update.ATOM:
                return feed
            for mirror in mirrors.values():
                if url.endswith('/commit/' + mirror + '.patch'):
                    return (f'From {mirror} Mon Sep 17 00:00:00 2001\n'
                            'Subject: [PATCH] mirror snapshot\n\n'
                            f'Source-Commit: {"5" * 40}\n---\n').encode()
            self.fail('unexpected public URL: ' + url)

        def list_refs(argv, **kwargs):
            if argv[-2:] == ['refs/tags/node-v*', 'refs/tags/node-v*^{}']:
                tags = [stale, latest]
            else:
                tags = [tag for tag in mirrors
                        if argv[-2:] == ['refs/tags/' + tag, 'refs/tags/' + tag + '^{}']]
                self.assertEqual(len(tags), 1)
            rows = ''.join(f'{"6" * 40}\trefs/tags/{tag}\n'
                           f'{mirrors[tag]}\trefs/tags/{tag}^{{}}\n' for tag in tags)
            return SimpleNamespace(returncode=0, stdout=rows.encode(), stderr=b'')

        with patch.object(update, 'get', side_effect=read_public), \
             patch.object(update.subprocess, 'run', side_effect=list_refs):
            self.assertEqual(update.latest_public_tag(time.monotonic() + 30),
                             (latest, mirrors[latest], 118))

    def test_public_feed_binds_sanitized_tag_to_exact_source_commit_trailer(self):
        latest='node-v124-'+'2'*12
        private_source='5'*40
        mirror='2'*12+'4'*28
        ns='http://www.w3.org/2005/Atom'
        feed=f'''<feed xmlns="{ns}">
          <entry><id>tag:github.com,2008:Repository/1/node-v123-{'1'*12}</id><updated>2026-10-01T00:00:00Z</updated></entry>
          <entry><id>tag:github.com,2008:Repository/1/{latest}</id><updated>2026-10-02T00:00:00Z</updated></entry>
        </feed>'''.encode()
        patch_bytes=(f'From {mirror} Mon Sep 17 00:00:00 2001\n'
            'From: mirror bot <bot@example.invalid>\n'
            'Date: Thu, 22 Oct 2026 12:00:00 +0000\n'
            'Subject: [PATCH] sanitized source snapshot\n\n'
            f'Source-Commit: {private_source}\n---\n').encode()
        result=SimpleNamespace(returncode=0,stdout=f'{mirror}\trefs/tags/{latest}\n'.encode(),stderr=b'')
        with patch.object(update,'get',side_effect=[feed,patch_bytes]) as get, \
             patch.object(update.subprocess,'run',return_value=result) as run:
            self.assertEqual(update.latest_public_tag(time.monotonic()+30),(latest,mirror,124))
        self.assertEqual(run.call_args.args[0][0:3],['git','-c','credential.helper='])
        self.assertTrue(get.call_args_list[1].args[0].endswith('/commit/'+mirror+'.patch'))

    def test_public_feed_uses_exact_peeled_commit_for_annotated_tag(self):
        latest='node-v124-'+'2'*12
        source='5'*40
        tag_object='5'*40
        peeled='2'*12+'4'*28
        ns='http://www.w3.org/2005/Atom'
        feed=f'<feed xmlns="{ns}"><entry><id>tag:github.com,2008:Repository/1/{latest}</id>' \
             '<updated>2026-10-02T00:00:00Z</updated></entry></feed>'.encode()
        patch_bytes=(f'From {peeled} Mon Sep 17 00:00:00 2001\nSubject: [PATCH] mirror\n\n'
                     f'Source-Commit: {source}\n---\n').encode()
        refs=SimpleNamespace(returncode=0,stdout=(f'{tag_object}\trefs/tags/{latest}\n'
             f'{peeled}\trefs/tags/{latest}^{{}}\n').encode(),stderr=b'')
        with patch.object(update,'get',side_effect=[feed,patch_bytes]) as get, \
             patch.object(update.subprocess,'run',return_value=refs) as run:
            self.assertEqual(update.latest_public_tag(time.monotonic()+30),(latest,peeled,124))
        self.assertEqual(run.call_args.args[0][-2:],['refs/tags/'+latest,'refs/tags/'+latest+'^{}'])
        self.assertTrue(get.call_args_list[1].args[0].endswith('/commit/'+peeled+'.patch'))

    def test_public_feed_rejects_missing_base_and_ambiguous_peeled_refs(self):
        latest='node-v124-'+'2'*12
        ns='http://www.w3.org/2005/Atom'
        feed=f'<feed xmlns="{ns}"><entry><id>tag:github.com,2008:Repository/1/{latest}</id>' \
             '<updated>2026-10-02T00:00:00Z</updated></entry></feed>'.encode()
        bad_refs=[
            f'{"4"*40}\trefs/tags/{latest}^{{}}\n',
            f'{"4"*40}\trefs/tags/{latest}\n{"5"*40}\trefs/tags/{latest}^{{}}\n'
            f'{"6"*40}\trefs/tags/{latest}^{{}}\n',
            f'{"4"*40}\trefs/tags/{latest}\n{"5"*40}\trefs/tags/unexpected\n',
        ]
        for text in bad_refs:
            refs=SimpleNamespace(returncode=0,stdout=text.encode(),stderr=b'')
            with self.subTest(text=text), patch.object(update,'get',return_value=feed), \
                 patch.object(update.subprocess,'run',return_value=refs):
                with self.assertRaisesRegex(ValueError,'refs|invalid|ambiguous|missing'):
                    update.latest_public_tag(time.monotonic()+30)

    def test_public_feed_refuses_missing_duplicate_or_malformed_source_trailers(self):
        latest='node-v124-'+'2'*12
        source='5'*40
        mirror='2'*12+'4'*28
        ns='http://www.w3.org/2005/Atom'
        feed=f'<feed xmlns="{ns}"><entry><id>tag:github.com,2008:Repository/1/{latest}</id>' \
             '<updated>2026-10-02T00:00:00Z</updated></entry></feed>'.encode()
        prefix=f'From {mirror} Mon Sep 17 00:00:00 2001\nSubject: [PATCH] mirror snapshot\n\n'
        cases={
            'missing':prefix+'No provenance trailer\n---\n',
            'duplicate':prefix+f'Source-Commit: {source}\nSource-Commit: {source}\n---\n',
            'malformed':prefix+'Source-Commit: not-a-full-commit\n---\n',
        }
        result=SimpleNamespace(returncode=0,stdout=f'{mirror}\trefs/tags/{latest}\n'.encode(),stderr=b'')
        for label,patch_bytes in cases.items():
            with self.subTest(label=label), \
                 patch.object(update,'get',side_effect=[feed,patch_bytes.encode()]), \
                 patch.object(update.subprocess,'run',return_value=result):
                with self.assertRaisesRegex(ValueError,'source|trailer|provenance'):
                    update.latest_public_tag(time.monotonic()+30)

    def test_public_feed_refuses_ambiguous_tag_ref_mapping(self):
        latest='node-v124-'+'2'*12
        ns='http://www.w3.org/2005/Atom'
        feed=f'<feed xmlns="{ns}"><entry><id>tag:github.com,2008:Repository/1/{latest}</id>' \
             '<updated>2026-10-02T00:00:00Z</updated></entry></feed>'.encode()
        refs=SimpleNamespace(returncode=0,stdout=(f'{"3"*40}\trefs/tags/{latest}\n'
            f'{"4"*40}\trefs/tags/{latest}\n').encode(),stderr=b'')
        with patch.object(update,'get',return_value=feed),patch.object(update.subprocess,'run',return_value=refs):
            with self.assertRaisesRegex(ValueError,'ambiguous'):
                update.latest_public_tag(time.monotonic()+30)

    def test_public_feed_refuses_invalid_source_provenance_and_xml_entity_declarations(self):
        latest='node-v124-'+'2'*12
        mirror='2'*12+'4'*28
        ns='http://www.w3.org/2005/Atom'
        feed=f'<feed xmlns="{ns}"><entry><id>tag:github.com,2008:Repository/1/{latest}</id><updated>2026-10-02T00:00:00Z</updated></entry></feed>'.encode()
        patch_bytes=(f'From {mirror} Mon Sep 17 00:00:00 2001\n'
            'Subject: [PATCH] mirror snapshot\n\n'
            'Source-Commit: invalid\n---\n').encode()
        result=SimpleNamespace(returncode=0,stdout=f'{mirror}\trefs/tags/{latest}\n'.encode(),stderr=b'')
        with patch.object(update,'get',side_effect=[feed,patch_bytes]),patch.object(update.subprocess,'run',return_value=result):
            with self.assertRaisesRegex(ValueError,'source|trailer|provenance'):
                update.latest_public_tag(time.monotonic()+30)
        with patch.object(update,'get',return_value=b'<!DOCTYPE feed [<!ENTITY x "boom">]><feed/>'):
            with self.assertRaisesRegex(ValueError,'forbidden declaration'):
                update.latest_public_tag(time.monotonic()+30)

    def test_only_verified_drain_timeout_is_retryable_without_manual_hold(self):
        busy=SimpleNamespace(returncode=4,stdout=b'',stderr=b'drain did not reach ready_to_stop')
        unknown=SimpleNamespace(returncode=4,stdout=b'',stderr=b'drain admission failed; cancel is unverified')
        rollback=SimpleNamespace(returncode=4,stdout=b'',stderr=b'ROLLBACK ALSO FAILED')
        cancelled=SimpleNamespace(returncode=4,stdout=b'',stderr=b'drain status timed out; cancellation confirmed; retryable')
        lost_begin=SimpleNamespace(returncode=4,stdout=b'',stderr=b'TimeoutError: timed out')
        self.assertTrue(update.safely_deferred_for_busy_node(busy))
        self.assertTrue(update.safely_deferred_for_busy_node(cancelled))
        self.assertFalse(update.safely_deferred_for_busy_node(lost_begin))
        self.assertFalse(update.safely_deferred_for_busy_node(unknown))
        self.assertFalse(update.safely_deferred_for_busy_node(rollback))

    def test_verified_package_refreshes_all_three_protected_runtime_helpers(self):
        with tempfile.TemporaryDirectory() as source_dir, tempfile.TemporaryDirectory() as install_dir:
            source=Path(source_dir)/'scripts';source.mkdir()
            names=('gptadmin_node_manage.py','gptadmin_node_probe.py','gptadmin_node_autoupdate.py')
            for name in names:(source/name).write_text('verified:'+name)
            with patch.object(update,'HELPER_INSTALL_DIR',Path(install_dir)):
                update.refresh_installed_helpers(source_dir)
            for name in names:
                self.assertEqual((Path(install_dir)/name).read_text(),'verified:'+name)

    def test_refresh_helper_modes_survive_restrictive_updater_umask(self):
        with tempfile.TemporaryDirectory() as source_dir, tempfile.TemporaryDirectory() as install_dir:
            source = Path(source_dir) / 'scripts'
            source.mkdir()
            names = ('gptadmin_node_manage.py', 'gptadmin_node_probe.py',
                     'gptadmin_node_autoupdate.py')
            for name in names:
                (source / name).write_text('verified:' + name)
            previous_umask = os.umask(0o077)
            try:
                with patch.object(update, 'HELPER_INSTALL_DIR', Path(install_dir)):
                    update.refresh_installed_helpers(source_dir)
            finally:
                os.umask(previous_umask)
            for name in names:
                with self.subTest(helper=name):
                    installed = Path(install_dir) / name
                    self.assertEqual(installed.read_text(), 'verified:' + name)
                    self.assertEqual(stat.S_IMODE(installed.stat().st_mode), 0o644)

    def test_primary_is_enrolled_only_when_live_service_and_version_identify_unified_node(self):
        class PrimaryRunner:
            def __init__(self, exec_path):self.exec_path=exec_path
            def run(self,argv,timeout=None):
                if argv[:3]==['systemctl','list-units','gptadmin-node@*.service']:
                    return SimpleNamespace(returncode=0,stdout='')
                if argv[:3]==['systemctl','is-active','gptadmin-hub.service']:
                    return SimpleNamespace(returncode=0,stdout='active')
                if argv[:3]==['systemctl','show','gptadmin-hub.service']:
                    return SimpleNamespace(returncode=0,stdout=self.exec_path)
                raise AssertionError(argv)
        with tempfile.TemporaryDirectory() as d:
            env=Path(d)/'primary.env';env.write_text('GPTADMIN_HUB_HOST=127.0.0.1\nGPTADMIN_HUB_PORT=9001\nCTL_TOKEN=unit-only\n')
            base=Path(d)/'gptadmin.env';base.write_text('')
            with patch.object(manager,'PRIMARY_ENV_FILE',env),patch.object(manager,'PRIMARY_BASE_ENV_FILE',base), \
                 patch.object(manager,'http_json',return_value=(200,{
                    'name':'gptadmin-go-hub','git_commit':'1'*40,'build_version':1024})):
                for exec_path in ('/opt/gptadmin/bin/gptadmin-node',
                                  '/opt/gptadmin-node/current/bin/gptadmin-node'):
                    with self.subTest(exec_path=exec_path):
                        self.assertTrue(manager.primary_unified_node(PrimaryRunner(exec_path)))

    def test_active_node_versions_accepts_numeric_build_version_string_from_live_api(self):
        live_version = {
            'name': 'gptadmin-go-hub',
            'git_commit': '1' * 40,
            'build_version': '1024',
        }
        with patch.object(manager, 'read_primary_effective_env', return_value={
            'GPTADMIN_HUB_HOST': '127.0.0.1', 'GPTADMIN_HUB_PORT': '9001',
        }), patch.object(manager, 'http_json', return_value=(200, live_version)):
            versions = manager.active_node_versions(manager.Layout(), ['primary'])
        self.assertEqual(versions, {
            'primary': {'git_commit': '1' * 40, 'build_version': 1024},
        })
        self.assertEqual(manager.parse_build_version(1024), 1024)
        for invalid in (True, 1.5, '0', '01024', 'latest', 0):
            with self.subTest(invalid=invalid):
                self.assertIsNone(manager.parse_build_version(invalid))

    def test_primary_adoption_reads_drain_credential_from_effective_systemd_environment(self):
        import stat
        with tempfile.TemporaryDirectory() as d:
            root=Path(d)
            primary_env=root/'primary.env'
            primary_env.write_text('GPTADMIN_HUB_HOST=127.0.0.1\nGPTADMIN_HUB_PORT=9001\n')
            base_env=root/'gptadmin.env'
            base_env.write_text('CTL_TOKEN=unit-only\n')
            binary=root/'gptadmin-node'
            binary.write_bytes(b'unit-primary-binary')
            layout=manager.Layout(opt_root=root/'opt',state_root=root/'state',config_root=root/'config')
            dropin=root/'systemd'/'gptadmin-hub.service.d'/'zzzzzz-node-autoupdate.conf'
            original_stat=Path.stat
            def stat_with_protected_systemd_files(path,*args,**kwargs):
                if path in (primary_env,binary):
                    return SimpleNamespace(st_uid=0,st_mode=stat.S_IFREG|0o600)
                return original_stat(path,*args,**kwargs)
            with patch.object(manager,'PRIMARY_ENV_FILE',primary_env), \
                 patch.object(manager,'PRIMARY_BASE_ENV_FILE',base_env), \
                 patch.object(manager,'PRIMARY_BINARY',binary), \
                 patch.object(manager,'PRIMARY_DROPIN',dropin), \
                 patch.object(manager,'primary_unified_node',return_value=True), \
                 patch.object(manager,'http_json',return_value=(200,{
                    'name':'gptadmin-go-hub','git_commit':'1'*40,'build_version':'1024'})), \
                 patch.object(manager,'current_target',return_value=None), \
                 patch.object(manager,'host_arch',return_value='amd64'), \
                 patch.object(Path,'stat',stat_with_protected_systemd_files):
                manager.prepare_primary_node(layout,manager.Runner())
                expected_dropin = (
                    '[Unit]\nOnFailure=\n\n[Service]\n'
                    'ExecStop=\nExecStopPost=\nExecStartPost=\n'
                    'ExecStart=\nExecStart=/opt/gptadmin-node/current/bin/gptadmin-node\n'
                )
                self.assertEqual(dropin.read_text(), expected_dropin)
                # Accept the exact drop-in previously written by this manager.
                dropin.write_text('[Service]\nExecStart=\nExecStart=/opt/gptadmin-node/current/bin/gptadmin-node\n')
                with patch.object(manager,'current_target',return_value=layout.current_link().resolve()), \
                     patch.object(manager,'validate_primary_current'):
                    manager.prepare_primary_node(layout,manager.Runner())
                self.assertEqual(dropin.read_text(), expected_dropin)
                # Re-running the migration is safe, but foreign contents are not.
                with patch.object(manager,'current_target',return_value=layout.current_link().resolve()), \
                     patch.object(manager,'validate_primary_current'):
                    manager.prepare_primary_node(layout,manager.Runner())
                    dropin.write_text('[Service]\nExecStart=/foreign/runtime\n')
                    with self.assertRaisesRegex(manager.PreflightError,'different contents'):
                        manager.prepare_primary_node(layout,manager.Runner())
                self.assertEqual(dropin.read_text(),'[Service]\nExecStart=/foreign/runtime\n')
            self.assertTrue(layout.current_link().is_symlink())
            version_dir=next(layout.versions_root().iterdir())
            manifest=json.loads((version_dir/'manifest.json').read_text())
            self.assertEqual(manifest['build_version'],1024)

    def test_primary_adoption_leaves_legacy_lifecycle_untouched(self):
        with patch.object(manager,'primary_unified_node',return_value=False), \
             patch.object(manager,'atomic_write') as write:
            manager.prepare_primary_node(manager.Layout(),manager.Runner())
        write.assert_not_called()

    def test_existing_primary_current_must_match_live_version_and_manifest_digest(self):
        with tempfile.TemporaryDirectory() as d:
            version_dir=Path(d)/'version';binary=version_dir/'bin'/'gptadmin-node'
            binary.parent.mkdir(parents=True);data=b'\x7fELFverified-test-binary';binary.write_bytes(data)
            live={'git_commit':'1'*40,'build_version':1024}
            manifest={'schema':manager.PACKAGE_SCHEMA,'git_commit':live['git_commit'],
                      'build_version':live['build_version'],'source_dirty':False,
                      'platform':'linux','arch':'amd64',
                      'files':{'bin/gptadmin-node':{'sha256':hashlib.sha256(data).hexdigest(),
                                                    'size':len(data)}}}
            (version_dir/'manifest.json').write_text(json.dumps(manifest))
            with patch.object(manager,'host_arch',return_value='amd64'), \
                 patch.object(manager,'verify_elf_binary'):
                manager.validate_primary_current(version_dir,live)
                with self.assertRaisesRegex(manager.PreflightError,'does not match the live primary'):
                    manager.validate_primary_current(version_dir,{'git_commit':'2'*40,'build_version':1024})
                binary.write_bytes(b'\x7fELFtampered')
                with self.assertRaisesRegex(manager.PreflightError,'does not match its manifest'):
                    manager.validate_primary_current(version_dir,live)

    def test_primary_update_reuses_systemd_environment_files_without_copying_credentials(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);base=root/'gptadmin.env';base.write_text('CTL_TOKEN=unit-only\nGPTADMIN_HUB_PORT=9000\n')
            layout=manager.Layout(config_root=root/'node-config')
            env_path=layout.env_file('primary');env_path.parent.mkdir(parents=True)
            env_path.write_text('GPTADMIN_HUB_PORT=9001\nGPTADMIN_HUB_HOST=127.0.0.1\n')
            with patch.object(manager,'PRIMARY_BASE_ENV_FILE',base):
                env=manager.read_installed_env(layout,'primary')
            self.assertEqual(env['CTL_TOKEN'],'unit-only')
            self.assertEqual(env['GPTADMIN_HUB_PORT'],'9001')

    def test_annotated_tag_chain_is_bounded_and_non_commit_refuses(self):
        row={'object':{'sha':'2'*40,'type':'tag'}}
        with patch.object(update,'get',return_value=json.dumps(row).encode()) as get:
            with self.assertRaises(ValueError):update.resolve_tag(TAG,time.monotonic()+5)
            self.assertEqual(get.call_count,5)
        with patch.object(update,'get',return_value=json.dumps({'object':{'sha':'2'*40,'type':'blob'}}).encode()):
            with self.assertRaises(ValueError):update.resolve_tag(TAG,time.monotonic()+5)

    def test_expired_read_budget_never_opens_network(self):
        with patch.object(update.urllib.request,'build_opener') as opener:
            with self.assertRaises(RuntimeError):update.get(update.API,100,time.monotonic()-1)
            opener.assert_not_called()

    def test_native_health_has_no_commit_version_is_authoritative(self):
        with patch.object(manager,'read_installed_env',return_value={}),patch.object(manager,'origin_from_env',return_value='http://unit.invalid'):
            cases = [
                (200, {'ok': True}, '1' * 40, True, True),
                (503, {'ok': False, 'role': 'follower', 'replica_ready': True,
                       'baseline_ready': True, 'leader_id': 'leader', 'node_id': 'follower'},
                 '1' * 40, True, True),
                (503, {'ok': False, 'role': 'follower', 'replica_ready': False,
                       'baseline_ready': True, 'leader_id': 'leader', 'node_id': 'follower'},
                 '1' * 40, False, False),
                (200, {'ok': True}, '2' * 40, False, True),
            ]
            for health_status,health,commit,expected,version_called in cases:
                with patch.object(manager,'http_json',side_effect=[(health_status,health),(200,{'git_commit':commit})]) as http:
                    self.assertEqual(update.live_matches(manager,'one','1'*40),expected)
                    self.assertEqual(len(http.call_args_list), 2 if version_called else 1)
                    self.assertEqual(http.call_args_list[-1].args[1].endswith('/version'), version_called)

    def test_post_update_readback_retries_transient_follower_not_ready(self):
        with patch.object(update, 'live_matches', side_effect=[False, True]) as live, \
                patch.object(update.time, 'sleep'):
            self.assertTrue(update.confirm_live_matches(manager, 'one', '1' * 40,
                                                        time.monotonic() + 10))
            self.assertEqual(live.call_count, 2)

    def test_post_update_readback_does_not_accept_unverified_source(self):
        with patch.object(update, 'live_matches', return_value=False) as live:
            self.assertFalse(update.confirm_live_matches(manager, 'one', '1' * 40,
                                                         time.monotonic() - 1))
            live.assert_called_once()

    def test_manager_rejects_duplicate_or_unbounded_member_count_before_extraction(self):
        for duplicate in (True,False):
            with self.subTest(duplicate=duplicate),tempfile.TemporaryDirectory() as d:
                path=package(d)
                with tarfile.open(path,'r:gz') as archive:rows=[(m,archive.extractfile(m).read()) for m in archive]
                with tarfile.open(path,'w:gz') as archive:
                    for m,raw in rows:archive.addfile(m,io.BytesIO(raw))
                    for n in range(1 if duplicate else 64):
                        m=tarfile.TarInfo('bin/gptadmin-node' if duplicate else 'extra-'+str(n));archive.addfile(m,io.BytesIO(b''))
                target=Path(d)/'extract'
                with self.assertRaises(manager.PreflightError):manager.verify_and_extract(path,'amd64',target)
                self.assertFalse(target.exists())

    def test_require_drain_is_an_explicit_update_flag(self):
        parsed=manager.build_parser().parse_args(['update','--name','one','--package','unit.tar.gz','--require-drain'])
        self.assertTrue(parsed.require_drain)

    def test_program_has_explicit_node_auto_update_opt_in_and_enumerates_every_active_instance(self):
        parsed=manager.build_parser().parse_args(['autoupdate','enable'])
        self.assertEqual(parsed.action,'enable')
        self.assertIs(parsed.func,manager.cmd_autoupdate)
        self.assertEqual(manager.Layout().unit_instance('primary'),'gptadmin-hub.service')
        class ActiveNodes:
            def run(self,argv,timeout=None):
                self.assertion = argv
                return SimpleNamespace(returncode=0,stdout=(
                    'gptadmin-node@node-a.service loaded active running Node A\n'
                    'gptadmin-node@node-b.service loaded active running Node B\n'))
        with patch.object(manager,'primary_unified_node',return_value=False):
            self.assertEqual(manager.active_node_names(ActiveNodes()),['node-a','node-b'])

    def test_enable_writes_opt_in_and_verifies_public_package_before_timer_activation(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);config=root/'etc'/'autoupdate.json';script=root/'lib'/'updater.py'
            installed_manager=root/'lib'/'manager.py';installed_probe=root/'lib'/'probe.py'
            service=root/'systemd'/'service';timer=root/'systemd'/'timer';calls=[]
            order=[]
            args=manager.build_parser().parse_args(['autoupdate','enable','--channel','dev'])
            runner=manager.Runner()
            def record_systemctl(runner,*argv,**kwargs):calls.append(argv)
            def record_prepare(*args,**kwargs):order.append('adopt')
            def record_names(*args,**kwargs):order.append('enumerate');return ['node-a','node-b']
            live={'node-a':{'git_commit':'1'*40,'build_version':1276},
                  'node-b':{'git_commit':'2'*40,'build_version':1277}}
            layout=manager.Layout(unit_path=service.parent/'gptadmin-node@.service',config_root=root/'nodes')
            for name in live:
                manager.write_env_file(layout.env_file(name), {'GPTADMIN_MESH_MODE':'ordered'})
            def record_versions(layout,names):order.append('versions');return live
            def record_check(*args,**kwargs):order.append('check');return SimpleNamespace(returncode=0,stdout=b'',stderr=b'')
            with patch.object(manager,'require_root'), \
                 patch.object(manager,'prepare_primary_node',side_effect=record_prepare), \
                 patch.object(manager,'active_node_names',side_effect=record_names), \
                 patch.object(manager,'active_node_versions',side_effect=record_versions), \
                 patch.object(manager,'AUTOUPDATE_CONFIG',config),patch.object(manager,'AUTOUPDATE_SCRIPT',script), \
                 patch.object(manager,'AUTOUPDATE_MANAGER',installed_manager),patch.object(manager,'AUTOUPDATE_PROBE',installed_probe), \
                 patch.object(manager,'AUTOUPDATE_SERVICE_PATH',service),patch.object(manager,'AUTOUPDATE_TIMER_PATH',timer), \
                 patch.object(manager,'systemctl',side_effect=record_systemctl), \
                 patch.object(manager.subprocess,'run',side_effect=record_check) as check:
                manager.cmd_autoupdate(args,layout,runner)
            for name in ('node-a','node-b'):
                self.assertIn(f'ReadWritePaths=-{layout.config(name)}/ordered-mesh\n',service.read_text())
                self.assertIn(f'ReadWritePaths={service.parent}/gptadmin-node@{name}.service.d\n',service.read_text())
            self.assertEqual(json.loads(config.read_text()),{
                'enabled':True,'names':['node-a','node-b'],'minimum_build_version':1277,
                'minimum_sources':['1'*40,'2'*40],'channel':'dev',
            })
            self.assertTrue(script.is_file());self.assertTrue(installed_manager.is_file());self.assertTrue(installed_probe.is_file())
            self.assertTrue(service.is_file());self.assertTrue(timer.is_file())
            self.assertEqual(check.call_args.args[0][1],str(script))
            self.assertEqual(order,['enumerate','versions','check','adopt'])
            self.assertEqual(calls,[('daemon-reload',),('enable','--now',manager.AUTOUPDATE_TIMER)])

    def test_channel_dev_needs_the_release_right_before_its_builds(self):
        with tempfile.TemporaryDirectory() as d:
            config=Path(d)/'autoupdate.json'
            args=manager.build_parser().parse_args(['autoupdate','enable','--channel','dev'])
            with patch.object(manager,'require_root'),patch.object(manager,'AUTOUPDATE_CONFIG',config), \
                 patch.object(manager,'active_node_names',return_value=['node-a']), \
                 patch.object(manager,'active_node_versions',
                              return_value={'node-a':{'git_commit':'1'*40,'build_version':1275}}), \
                 patch.object(manager,'atomic_write') as write:
                with self.assertRaisesRegex(manager.PreflightError,'starts at v1276'):
                    manager.cmd_autoupdate(args,manager.Layout(),manager.Runner())
            write.assert_not_called();self.assertFalse(config.exists())

    def test_enable_keeps_the_configured_channel_until_another_is_named(self):
        live={'a':{'git_commit':'1'*40,'build_version':124}}
        for existing,requested,want in (({},None,None),({'channel':'fleet'},None,'fleet'),
                                        ({'channel':'dev'},'fleet','fleet'),({},'dev','dev')):
            with self.subTest(existing=existing,requested=requested):
                config=manager.autoupdate_config(existing,['a'],live,requested)
                self.assertEqual(config.get('channel'),want)
                self.assertEqual(config['minimum_build_version'],124)

    def test_enable_failure_restores_opt_in_and_does_not_adopt_or_install_units(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d);config=root/'etc'/'autoupdate.json';script=root/'lib'/'updater.py'
            installed_manager=root/'lib'/'manager.py';installed_probe=root/'lib'/'probe.py'
            service=root/'systemd'/'service';timer=root/'systemd'/'timer'
            args=manager.build_parser().parse_args(['autoupdate','enable'])
            live={'node-a':{'git_commit':'1'*40,'build_version':124}}
            installed_manager.parent.mkdir()
            original_contents = b'# previous manager\r\n# \xff\n'
            installed_manager.write_bytes(original_contents)
            installed_manager.chmod(0o640)
            original_stat = Path.stat

            def simulate_root_ownership(path, *args, **kwargs):
                info = original_stat(path, *args, **kwargs)
                if path == installed_manager:
                    return SimpleNamespace(st_uid=0, st_mode=info.st_mode)
                return info

            with patch.object(manager,'require_root'),patch.object(manager,'prepare_primary_node') as adopt, \
                 patch.object(Path, 'stat', simulate_root_ownership), \
                 patch.object(manager,'active_node_names',return_value=['node-a']), \
                 patch.object(manager,'active_node_versions',return_value=live), \
                 patch.object(manager,'AUTOUPDATE_CONFIG',config),patch.object(manager,'AUTOUPDATE_SCRIPT',script), \
                 patch.object(manager,'AUTOUPDATE_MANAGER',installed_manager),patch.object(manager,'AUTOUPDATE_PROBE',installed_probe), \
                 patch.object(manager,'AUTOUPDATE_SERVICE_PATH',service),patch.object(manager,'AUTOUPDATE_TIMER_PATH',timer), \
                 patch.object(manager,'systemctl') as systemctl, \
                 patch.object(manager.subprocess,'run',return_value=SimpleNamespace(returncode=1,stdout=b'',stderr=b'outdated')):
                with self.assertRaisesRegex(manager.PreflightError,'package verification failed'):
                    manager.cmd_autoupdate(args,manager.Layout(),manager.Runner())
            self.assertEqual(json.loads(config.read_text()),{'enabled':False,'names':['node-a']})
            self.assertEqual(installed_manager.read_bytes(), original_contents)
            self.assertEqual(stat.S_IMODE(installed_manager.stat().st_mode), 0o640)
            self.assertTrue(all(not path.exists() for path in (script,installed_probe,service,timer)))
            adopt.assert_not_called();systemctl.assert_not_called()

    def test_catchable_deadline_restores_previous_code_and_cancels_drain(self):
        # Narrow local lifecycle proof: no native manager/runtime claim.
        with tempfile.TemporaryDirectory() as d, ExitStack() as stack:
            root=Path(d);layout=manager.Layout(opt_root=root/'opt',config_root=root/'config',state_root=root/'state')
            manager.write_env_file(layout.env_file('one'), {})
            old=layout.versions_root()/'v1274';old.mkdir(parents=True)
            (old/'manifest.json').write_text(json.dumps({'git_commit':'1'*40,'build_version':1274}))
            data=root/'state'/'one'/'user-data.bin'
            data.parent.mkdir(parents=True,exist_ok=True)
            original=b'persisted-user-data\x00\xff'
            data.write_bytes(original)
            manager.switch_current(layout,old)
            def extract(package,arch,target):
                target.mkdir()
                manifest={'git_commit':'2'*40,'build_version':1275}
                (target/'manifest.json').write_text(json.dumps(manifest))
                return manifest
            for name,value in [('require_root',None),('resolve_instance_name','one'),
                               ('read_installed_env',{}),('read_admin_token','unit-only'),
                               ('origin_from_env','http://unit.invalid'),('host_arch','amd64'),
                               ('check_disk_floor',None),('verify_elf_binary',None),
                               ('drain_begin',True),
                               ('drain_wait_ready',{'ready_to_stop':True}),('wait_healthy',None)]:
                stack.enter_context(patch.object(manager,name,return_value=value))
            stack.enter_context(staged_update_package(extract))
            cancel=stack.enter_context(patch.object(manager,'drain_cancel',return_value=True))
            states=[]
            def restart(runner,*args):
                states.append(manager.current_target(layout))
                if len(states)==1:manager.UpdateBudget.expired(0,None)
            stack.enter_context(patch.object(manager,'systemctl',side_effect=restart))
            budget=SimpleNamespace(cleanup=unittest.mock.Mock())
            args=SimpleNamespace(name='one',package='unit.tar.gz',wait_secs=20,require_drain=True)
            printed=stack.enter_context(patch('builtins.print'))
            with self.assertRaisesRegex(manager.RuntimeFailure,'rolled back'):
                manager.update_with_budget(args,layout,manager.Runner(),budget)
            receipts=[json.loads(call.args[0]) for call in printed.call_args_list
                      if call.args and isinstance(call.args[0],str) and call.args[0].startswith('{')]
            self.assertIn({'ok':False,'command':'update','name':'one',
                           'reason':'verified_deadline_rollback','target_commit':'2'*40,
                           'restored_commit':'1'*40,'version_dir':'v1274',
                           'rollback_verified':True},receipts)
            self.assertNotEqual(states[0],old);self.assertEqual(states[1],old)
            self.assertEqual(manager.current_target(layout),old)
            self.assertEqual(data.read_bytes(),original)
            self.assertEqual(json.loads((old/'manifest.json').read_text())['build_version'],1274)
            budget.cleanup.assert_called_once();cancel.assert_called_once()

    def test_drained_node_public_url_update_restores_previous_env_on_rollback(self):
        with tempfile.TemporaryDirectory() as d, ExitStack() as stack:
            root=Path(d);layout=manager.Layout(opt_root=root/'opt',config_root=root/'config')
            old=layout.versions_root()/'old-1';old.mkdir(parents=True)
            (old/'manifest.json').write_text(json.dumps({'git_commit':'1'*40}))
            manager.switch_current(layout,old)
            manager.write_env_file(layout.env_file('one'),{
                'CTL_TOKEN':'unit-only','PUBLIC_ORIGIN':'https://app.example.test',
                'GPTADMIN_NODE_PUBLIC_URL':'https://old.example.test'})
            def extract(package,arch,target):
                target.mkdir()
                manifest={'git_commit':'2'*40,'build_version':123}
                (target/'manifest.json').write_text(json.dumps(manifest))
                return manifest
            for name,value in [('require_root',None),('resolve_instance_name','one'),
                ('read_admin_token','unit-only'),('origin_from_env','https://app.example.test'),
                ('host_arch','amd64'),('check_disk_floor',None),('verify_elf_binary',None),
                ('drain_begin',True),
                ('drain_wait_ready',{'ready_to_stop':True})]:
                stack.enter_context(patch.object(manager,name,return_value=value))
            stack.enter_context(staged_update_package(extract))
            stack.enter_context(patch.object(manager,'systemctl'))
            healthy=stack.enter_context(patch.object(manager,'wait_healthy',side_effect=[
                manager.RuntimeFailure('new node URL failed'),None]))
            cancel=stack.enter_context(patch.object(manager,'drain_cancel',return_value=True))
            budget=SimpleNamespace(cleanup=unittest.mock.Mock())
            args=SimpleNamespace(name='one',package='unit.tar.gz',wait_secs=20,require_drain=True,
                                 node_public_url='https://new.example.test')
            with self.assertRaisesRegex(manager.RuntimeFailure,'rolled back'):
                manager.update_with_budget(args,layout,manager.Runner(),budget)
            restored=manager.parse_env_file(layout.env_file('one'))
            self.assertEqual(restored['GPTADMIN_NODE_PUBLIC_URL'],'https://old.example.test')
            self.assertEqual(restored['PUBLIC_ORIGIN'],'https://app.example.test')
            self.assertEqual(manager.current_target(layout),old)
            self.assertEqual(healthy.call_count,2);cancel.assert_called_once()

    def test_legacy_origins_are_validated_and_require_drain(self):
        parsed=manager.build_parser().parse_args([
            'update','--name','node44','--package','node.tar.gz',
            '--legacy-public-origins','https://old.example/,https://other.example','--require-drain'])
        self.assertEqual(manager.validate_legacy_public_origins(parsed.legacy_public_origins),
                         'https://old.example,https://other.example')
        self.assertEqual(manager.validate_legacy_public_origins(''), '')
        for invalid in ('http://old.example', 'https://example.test/path',
                        'https://user:secret@example.test', 'https://example.test,',
                        'https://example.test:notaport'):
            with self.assertRaises(manager.UsageError):
                manager.validate_legacy_public_origins(invalid)
        parsed.require_drain=False
        with patch.object(manager, 'require_root'), patch.object(manager, 'resolve_instance_name', return_value='one'), \
             patch.object(manager, 'read_installed_env', return_value={}):
            with self.assertRaisesRegex(manager.UsageError, 'require-drain'):
                manager.update_with_budget(parsed,manager.Layout(),manager.Runner(),SimpleNamespace())

    def test_legacy_origins_are_restored_on_failed_drained_update(self):
        with tempfile.TemporaryDirectory() as d, ExitStack() as stack:
            root=Path(d);layout=manager.Layout(opt_root=root/'opt',config_root=root/'config')
            old=layout.versions_root()/'old-1';old.mkdir(parents=True);manager.switch_current(layout,old)
            (old/'manifest.json').write_text(json.dumps({'git_commit':'1'*40}))
            manager.write_env_file(layout.env_file('one'),{
                'CTL_TOKEN':'unit-only','PUBLIC_ORIGIN':'https://app.example.test',
                'GPTADMIN_LEGACY_PUBLIC_ORIGINS':'https://existing.example'})
            def extract(package,arch,target):
                target.mkdir()
                manifest={'git_commit':'2'*40,'build_version':123}
                (target/'manifest.json').write_text(json.dumps(manifest))
                return manifest
            for name,value in [('require_root',None),('resolve_instance_name','one'),
                ('read_admin_token','unit-only'),('origin_from_env','https://app.example.test'),
                ('host_arch','amd64'),('check_disk_floor',None),('verify_elf_binary',None),
                ('drain_begin',True),
                ('drain_wait_ready',{'ready_to_stop':True})]:
                stack.enter_context(patch.object(manager,name,return_value=value))
            stack.enter_context(staged_update_package(extract))
            stack.enter_context(patch.object(manager,'systemctl'))
            observed=[]
            def check_health(origin,sha):
                observed.append(manager.parse_env_file(layout.env_file('one')).get('GPTADMIN_LEGACY_PUBLIC_ORIGINS'))
                if len(observed)==1:raise manager.RuntimeFailure('new origin rejected')
            stack.enter_context(patch.object(manager,'wait_healthy',side_effect=check_health))
            stack.enter_context(patch.object(manager,'drain_cancel',return_value=True))
            args=SimpleNamespace(name='one',package='unit.tar.gz',wait_secs=20,require_drain=True,
                                 node_public_url=None,legacy_public_origins='https://old.example/')
            with self.assertRaisesRegex(manager.RuntimeFailure,'rolled back'):
                manager.update_with_budget(args,layout,manager.Runner(),SimpleNamespace(cleanup=unittest.mock.Mock()))
            self.assertEqual(observed,['https://old.example','https://existing.example'])
            self.assertEqual(manager.current_target(layout),old)

    def test_lost_drain_begin_response_is_cancelled_before_any_switch(self):
        with tempfile.TemporaryDirectory() as d, ExitStack() as stack:
            root=Path(d);layout=manager.Layout(opt_root=root/'opt',config_root=root/'config',state_root=root/'state')
            manager.write_env_file(layout.env_file('one'), {})
            old=layout.versions_root()/'old-1';old.mkdir(parents=True);manager.switch_current(layout,old)
            def extract(package,arch,target):return release_fixture(target,'2'*40,1271)
            for name,value in [('require_root',None),('resolve_instance_name','one'),
                ('read_installed_env',{}),('read_admin_token','unit-only'),('origin_from_env','http://unit.invalid'),
                ('host_arch','amd64'),('check_disk_floor',None),('verify_elf_binary',None),
                ('manifest_summary',{'git_commit':'1'*40})]:
                stack.enter_context(patch.object(manager,name,return_value=value))
            stack.enter_context(staged_update_package(extract))
            stack.enter_context(patch.object(manager,'drain_begin',side_effect=manager.RuntimeFailure('lost begin response')))
            cancel=stack.enter_context(patch.object(manager,'drain_cancel',return_value=True))
            restart=stack.enter_context(patch.object(manager,'systemctl'))
            budget=SimpleNamespace(cleanup=unittest.mock.Mock())
            with self.assertRaisesRegex(manager.RuntimeFailure,'lost begin'):
                manager.update_with_budget(SimpleNamespace(name='one',package='unit',wait_secs=20,require_drain=True),layout,manager.Runner(),budget)
            self.assertEqual(manager.current_target(layout),old);restart.assert_not_called()
            cancel.assert_called_once();budget.cleanup.assert_called_once()

    def test_real_alarm_is_catchable_and_cleanup_has_separate_reserve(self):
        import signal
        previous=signal.getsignal(signal.SIGALRM)
        with manager.UpdateBudget(1) as budget:
            with self.assertRaisesRegex(manager.RuntimeFailure,'deadline'):
                time.sleep(1.2)
            budget.cleanup()
            self.assertGreater(signal.getitimer(signal.ITIMER_REAL)[0],79)
        self.assertEqual(signal.getsignal(signal.SIGALRM),previous)
        self.assertEqual(signal.getitimer(signal.ITIMER_REAL)[0],0)

    def test_interrupt_during_drain_cancels_before_any_switch(self):
        import os, signal
        for sig in (signal.SIGTERM, signal.SIGINT):
            with self.subTest(signal=sig), tempfile.TemporaryDirectory() as d, ExitStack() as stack:
                root=Path(d);layout=manager.Layout(opt_root=root/'opt',config_root=root/'config',state_root=root/'state')
                manager.write_env_file(layout.env_file('one'), {})
                old=layout.versions_root()/'old-1';old.mkdir(parents=True);manager.switch_current(layout,old)
                def extract(package,arch,target):return release_fixture(target,'2'*40,1271)
                for name,value in [('require_root',None),('resolve_instance_name','one'),
                    ('read_installed_env',{}),('read_admin_token','unit-only'),('origin_from_env','http://unit.invalid'),
                    ('host_arch','amd64'),('check_disk_floor',None),('verify_elf_binary',None),
                    ('manifest_summary',{'git_commit':'1'*40}),('drain_begin',True)]:
                    stack.enter_context(patch.object(manager,name,return_value=value))
                stack.enter_context(staged_update_package(extract))
                stack.enter_context(patch.object(manager,'drain_wait_ready',side_effect=lambda *a, **kw: os.kill(os.getpid(),sig)))
                cancel=stack.enter_context(patch.object(manager,'drain_cancel',return_value=True))
                restart=stack.enter_context(patch.object(manager,'systemctl'))
                args=SimpleNamespace(name='one',package='unit',wait_secs=20,require_drain=True,operation_deadline_secs=None)
                with self.assertRaisesRegex(manager.RuntimeFailure,'interrupted'):
                    manager.cmd_update(args,layout,manager.Runner())
                self.assertEqual(manager.current_target(layout),old)
                restart.assert_not_called();cancel.assert_called_once()

    def test_systemctl_timeout_is_catchable_not_uncaught_subprocess_error(self):
        import subprocess
        runner=SimpleNamespace(run=unittest.mock.Mock(side_effect=subprocess.TimeoutExpired('systemctl',45)))
        with self.assertRaises(manager.RuntimeFailure):manager.systemctl(runner,'restart','unit-only')

    def test_public_source_fallback_uses_git_when_patch_endpoint_is_forbidden(self):
        commit = "a" * 40
        error = urllib.error.HTTPError("https://github.invalid/commit.patch", 403,
                                        "forbidden", {}, None)
        with patch.object(update, "get", side_effect=error), \
             patch.object(update, "_source_from_public_mirror_git",
                          return_value=commit) as git_fallback:
            self.assertEqual(
                update.source_from_public_mirror(commit, commit[:12], time.monotonic() + 30),
                commit,
            )
        git_fallback.assert_called_once_with(commit, commit[:12], unittest.mock.ANY)

    def test_public_ref_fallback_allows_256_bounded_tags(self):
        lines = []
        for version in range(1, 106):
            tag = f"node-v{version}-{version:012x}"
            base = f"{version:040x}"
            peeled = f"{version + 1000:040x}"
            lines.extend([
                f"{base}\trefs/tags/{tag}",
                f"{peeled}\trefs/tags/{tag}^{{}}",
            ])
        response = SimpleNamespace(returncode=0, stdout=("\n".join(lines) + "\n").encode())
        with patch.object(update.subprocess, "run", return_value=response), \
             patch.object(update, "source_from_public_mirror", return_value="f" * 40):
            tag, source, version = update.latest_public_tag_from_refs(time.monotonic() + 30)
        self.assertEqual(tag, "node-v105-000000000069")
        self.assertEqual(source, "f" * 40)
        self.assertEqual(version, 105)

    def test_public_ref_fallback_rejects_more_than_256_tags(self):
        lines = []
        for version in range(1, 258):
            tag = f"node-v{version}-{version:012x}"
            lines.append(f"{version:040x}\trefs/tags/{tag}")
        response = SimpleNamespace(returncode=0, stdout=("\n".join(lines) + "\n").encode())
        with patch.object(update.subprocess, "run", return_value=response), \
             self.assertRaisesRegex(ValueError, "missing or unbounded"):
            update.latest_public_tag_from_refs(time.monotonic() + 30)

    def test_active_node_discovery_timeout_is_typed_and_bounded(self):
        import subprocess
        runner = SimpleNamespace(run=unittest.mock.Mock(side_effect=subprocess.TimeoutExpired("systemctl", 30)))
        with self.assertRaisesRegex(manager.PreflightError, "discovery exceeded its finite deadline"):
            manager.active_node_names(runner)
        self.assertEqual(runner.run.call_args.kwargs["timeout"], manager.ACTIVE_NODE_DISCOVERY_TIMEOUT)


if __name__=='__main__':unittest.main()


class TestNativeReconcileCompletedManager(unittest.TestCase):
    def test_reconciles_only_a_verified_terminal_receipt(self):
        source='1'*40
        with tempfile.TemporaryDirectory() as d:
            root=Path(d)
            hold={'complete':False,'reason':'manager_completed_readback_pending',
                  'source':source,'instance':'one','verified_instances':[],
                  'manager_receipt':{'ok':True,'command':'update','name':'one','git_commit':source,'version_dir':'slot'}}
            with patch.object(update,'STATE',root):
                update.record(root/'hold.json',hold)
                with patch.object(update,'verify_completed_manager_runtime',return_value=False):
                    self.assertFalse(update.reconcile_completed_hold(manager,['one']))
                    self.assertTrue((root/'hold.json').exists())
                with patch.object(update,'verify_completed_manager_runtime',return_value=True):
                    self.assertTrue(update.reconcile_completed_hold(manager,['one']))
                self.assertFalse((root/'hold.json').exists())
                data=json.loads((root/'recovered-update.json').read_text())
                self.assertEqual(data['source'],source)
                self.assertEqual(data['verified_instances'],['one'])

    def test_unknown_or_foreign_hold_never_cleared(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d)
            with patch.object(update,'STATE',root), patch.object(update,'verify_completed_manager_runtime') as verify:
                for reason in ('manager_in_progress','manager_cleanup_unverified','manager_update_failed_review_required'):
                    update.record(root/'hold.json',{'reason':reason,'source':'1'*40,'instance':'one'})
                    self.assertFalse(update.reconcile_completed_hold(manager,['one']))
                    self.assertTrue((root/'hold.json').exists())
                update.record(root/'hold.json',{'reason':'manager_completed_readback_pending','source':'1'*40,'instance':'other'})
                self.assertFalse(update.reconcile_completed_hold(manager,['one']))
                verify.assert_not_called()

    def test_success_receipt_binds_exact_instance_revision_and_kind(self):
        src='2'*40
        valid={'ok':True,'command':'update','name':'one','git_commit':src,'version_dir':'slot'}
        self.assertEqual(update.completed_manager_receipt(json.dumps(valid).encode(),'one',src)['git_commit'],src)
        for delta in ({'ok':False},{'name':'foreign'},{'git_commit':'3'*40},{'command':'rollback'},{'version_dir':'../foreign'}):
            self.assertIsNone(update.completed_manager_receipt(json.dumps({**valid,**delta}).encode(),'one',src))
        self.assertIsNone(update.completed_manager_receipt(b'unknown','one',src))
        socket={'ok':True,'mode':'socket-primary','git_commit':src,'version_dir':'slot'}
        self.assertIsNotNone(update.completed_manager_receipt(json.dumps(socket).encode(),'primary',src))
        self.assertIsNone(update.completed_manager_receipt(json.dumps(socket).encode(),'one',src))

    def test_native_timer_repairs_only_enabled_and_enrolled_state(self):
        with tempfile.TemporaryDirectory() as d, patch.object(update,'STATE',Path(d)):
            for enabled,active,want in [('enabled','inactive',True),('enabled','failed',True),('enabled','active',False),('disabled','inactive',False),('masked','inactive',False)]:
                with self.subTest(enabled=enabled,active=active):
                    runner=SimpleNamespace(run=lambda args,**kw:SimpleNamespace(returncode=0 if (args[1]=='is-enabled' and enabled=='enabled') or (args[1]=='is-active' and active=='active') else 1,stdout=enabled+'\n' if args[1]=='is-enabled' else active+'\n'))
                    with patch.object(manager,'Runner',return_value=runner),patch.object(manager,'active_node_names',return_value=['one']),patch.object(manager,'active_node_versions',return_value={'one':{}}),patch.object(manager,'systemctl') as control:
                        update.reconcile_native_timer(manager,['one'])
                        self.assertEqual(control.called,want)
                        if want:
                            control.assert_called_once_with(runner,'start','--no-block',manager.AUTOUPDATE_TIMER,timeout=5)

    def test_native_timer_preserves_unknown_hold_and_foreign_enrollment(self):
        with tempfile.TemporaryDirectory() as d,patch.object(update,'STATE',Path(d)),patch.object(manager,'systemctl') as control:
            update.record(Path(d)/'hold.json',{'reason':'manager_in_progress'})
            self.assertEqual(update.reconcile_native_timer(manager,['one'])['code'],'native_recovery_hold')
            self.assertTrue((Path(d)/'hold.json').exists())
            (Path(d)/'hold.json').unlink()
            with patch.object(manager,'active_node_names',return_value=['foreign']):
                self.assertEqual(update.reconcile_native_timer(manager,['one'])['code'],'native_enrollment_mismatch')
            control.assert_not_called()

    def test_legacy_hold_requires_protected_fresh_exact_success_and_live_proof(self):
        src='3'*40
        with tempfile.TemporaryDirectory() as d,patch.object(update,'STATE',Path(d)):
            root=Path(d); hold=root/'hold.json'; log=root/'one-last-private.log'
            update.record(hold,{'complete':False,'reason':'manager_in_progress','instance':'one','source':src,'verified_instances':[]})
            update.record(log,{'ok':True,'command':'update','name':'one','git_commit':src,'version_dir':'slot'})
            with patch.object(update,'verify_completed_manager_runtime',return_value=False):
                self.assertFalse(update.reconcile_completed_hold(manager,['one']))
            with patch.object(update,'verify_completed_manager_runtime',return_value=True):
                self.assertTrue(update.reconcile_completed_hold(manager,['one']))
            self.assertFalse(hold.exists())
            update.record(hold,{'complete':False,'reason':'manager_in_progress','instance':'one','source':src,'verified_instances':[]})
            log.chmod(0o644)
            with patch.object(update,'verify_completed_manager_runtime') as verify:
                self.assertFalse(update.reconcile_completed_hold(manager,['one']))
                verify.assert_not_called()


    def test_named_socket_receipt_requires_exact_instance_revision_and_mode(self):
        # Actual named-controller success shape from the 1205 update.
        source = '29e11fb8d22e120d529f8afaf6942c0d70adb11f'
        receipt = {'ok': True, 'mode': 'socket', 'name': 'node-100',
                   'git_commit': source, 'version_dir': source + '-1',
                   'previous_dir': '8c881d099c751b60f0740da3f2170f29953eac61-1'}
        expected = {key: receipt[key] for key in
                    ('ok', 'mode', 'name', 'git_commit', 'version_dir')}
        self.assertEqual(update.completed_manager_receipt(
            json.dumps(receipt).encode(), 'node-100', source), expected)
        for changes in ({'ok': False}, {'ok': 1}, {'name': 'foreign'},
                        {'git_commit': '3' * 40}, {'version_dir': '../foreign'},
                        {'mode': 'socket-primary'}, {'mode': 'unknown', 'command': 'update'}):
            with self.subTest(changes=changes):
                self.assertIsNone(update.completed_manager_receipt(
                    json.dumps({**receipt, **changes}).encode(), 'node-100', source))
        without_name = {key: value for key, value in receipt.items() if key != 'name'}
        self.assertIsNone(update.completed_manager_receipt(
            json.dumps(without_name).encode(), 'node-100', source))
        for raw in (json.dumps(receipt).encode() + b'\nfailed', b'\xff', b'x' * (2 * 1024**2 + 1)):
            with self.subTest(raw_length=len(raw)):
                self.assertIsNone(update.completed_manager_receipt(raw, 'node-100', source))
        legacy = {'ok': True, 'mode': 'socket-primary',
                  'git_commit': source, 'version_dir': source + '-1'}
        self.assertIsNotNone(update.completed_manager_receipt(
            json.dumps(legacy).encode(), 'primary', source))
        self.assertIsNone(update.completed_manager_receipt(
            json.dumps({**legacy, 'name': 'foreign'}).encode(), 'primary', source))

    def test_named_socket_recovery_requires_full_runtime_and_idle_inherited_socket(self):
        # Unit boundary doubles exercise gating only; real installed readback
        # is performed separately before any production reconciliation.
        source, name = '2' * 40, 'node-100'
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            (root / 'state').mkdir()
            layout = manager.Layout(opt_root=root / 'opt')
            current = layout.versions_root() / (source + '-1')
            (current / 'bin').mkdir(parents=True)
            binary = current / 'bin/gptadmin-node'
            binary.write_bytes(b'local unit fixture')
            (current / 'manifest.json').write_text(json.dumps({'git_commit': source}))
            layout.current_link().symlink_to(current)
            env = {'GPTADMIN_HUB_HOST': '127.0.0.1', 'GPTADMIN_HUB_PORT': '19001'}
            origin = manager.origin_from_env(env)
            receipt = {'ok': True, 'mode': 'socket', 'name': name,
                       'git_commit': source, 'version_dir': current.name}
            state = {}
            calls = []

            def process_identity(runner, unit):
                self.assertEqual(unit, 'gptadmin-node@node-100.service')
                return {'active': state['active'], 'pid': 321,
                        'executable': state['executable']}

            def run(argv, **kwargs):
                self.assertEqual(argv[2], manager.socket_unit_name(name))
                if argv[1] == 'is-active':
                    return SimpleNamespace(returncode=0 if state['socket_active'] else 3,
                                           stdout='active\n' if state['socket_active'] else 'inactive\n')
                self.assertEqual(argv[1:], ['show', manager.socket_unit_name(name), '-p', 'Listen', '--value'])
                return SimpleNamespace(returncode=0, stdout=manager.socket_bind(env))

            def http(method, url, **kwargs):
                calls.append((method, url))
                if url == origin + '/healthz':
                    return 200, {'ok': True}
                if url == origin + '/version':
                    return 200, {'git_commit': state['source']}
                if url == origin + manager.HANDOFF_ENDPOINT:
                    return 200, {'socket_inherited': state['inherited'], 'state': state['handoff']}
                if url == origin + manager.DRAIN_ENDPOINT:
                    return 200, {'draining': state['draining']}
                self.fail('unexpected endpoint: ' + url)

            runner = SimpleNamespace(run=run)
            cases = [('verified', {}, True),
                     ('wrong executable', {'executable': '/unrelated/node'}, False),
                     ('wrong revision', {'source': '3' * 40}, False),
                     ('inactive process', {'active': False}, False),
                     ('inactive socket', {'socket_active': False}, False),
                     ('socket not inherited', {'inherited': False}, False),
                     ('handoff still active', {'handoff': 'handed-off'}, False),
                     ('still draining', {'draining': True}, False)]
            with patch.object(manager, 'DEFAULT_LAYOUT', layout), \
                 patch.object(manager, 'Runner', return_value=runner), \
                 patch.object(manager, 'service_identity', side_effect=process_identity), \
                 patch.object(manager, 'read_installed_env', return_value=env), \
                 patch.object(manager, 'read_admin_token', return_value='unit-test-token'), \
                 patch.object(manager, 'http_json', side_effect=http), \
                 patch.object(update, 'STATE', root / 'state'):
                for label, change, accepted in cases:
                    with self.subTest(case=label):
                        state.clear()
                        state.update(active=True, executable=str(binary), source=source,
                                     socket_active=True, inherited=True, handoff='idle', draining=False)
                        state.update(change)
                        calls.clear()
                        self.assertEqual(update.verify_completed_manager_runtime(
                            manager, name, source, receipt), accepted)
                        if accepted:
                            self.assertIn(('GET', origin + manager.HANDOFF_ENDPOINT), calls)
                            self.assertIn(('POST', origin + manager.DRAIN_ENDPOINT), calls)
                        hold = update.STATE / 'hold.json'
                        update.record(hold, {'complete': False, 'reason': 'manager_in_progress',
                                            'instance': name, 'source': source, 'verified_instances': []})
                        update.record(update.STATE / (name + '-last-private.log'), receipt)
                        self.assertEqual(update.reconcile_completed_hold(manager, [name]), accepted)
                        self.assertEqual(hold.exists(), not accepted)
                state.update(active=True, executable=str(binary), source=source,
                             socket_active=True, inherited=True, handoff='idle', draining=False)
                self.assertFalse(update.verify_completed_manager_runtime(
                    manager, name, source, {**receipt, 'version_dir': 'foreign-slot'}))
