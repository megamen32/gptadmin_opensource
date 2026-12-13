"""sudo unshare -n python3 -B tests/e2e/node/manual_recovery.py VERIFIED_ARCHIVE BRIDGE"""
import ctypes, json, os, secrets, shutil, socket, subprocess, sys
from contextlib import ExitStack, contextmanager
from pathlib import Path
from tempfile import TemporaryDirectory
from recovery_authority import boundaries, provision, probe
import ordered_mesh as mesh

sys.path.insert(0, str(Path(__file__).resolve().parents[3]/'scripts'))
import gptadmin_node_manage as node
sys.path.insert(0, '/usr/local/lib/gptadmin')
import gptadmin_node_boot_guard as guard


@contextmanager
def host():
    setns = ctypes.CDLL(None).setns
    with open('/proc/self/ns/net') as prev, open('/proc/1/ns/net') as dest:
        assert setns(dest.fileno(), 0) == 0
        try:
            yield
        finally:
            assert setns(prev.fileno(), 0) == 0


def fixture(root, stack, archive):
    assert guard.digest(guard.HELPER) == '9bc272d77f517b223246d10e06b0ebfaf3b8bc1e56c076360069e88b45dd28c1'
    layout = node.Layout(root/'opt', root/'state')
    layout.versions_root().mkdir(parents=True)
    receipt = layout.release_receipt()
    receipt.parent.mkdir(parents=True)
    hold = layout.state_root/'autoupdate/hold.json'
    hold.parent.mkdir()
    for path in (receipt, hold):
        shutil.copyfile(node.DEFAULT_LAYOUT.state_root/path.relative_to(layout.state_root), path)
    original = receipt.read_bytes(), hold.read_bytes(), guard.BASE.read_bytes()
    r = json.loads(original[0])
    old, new = [layout.versions_root()/r[k+'_dir'] for k in ('previous','target')]
    assert old.parent == new.parent == layout.versions_root()
    shutil.copytree(node.DEFAULT_LAYOUT.versions_root()/old.name, old, symlinks=True)
    layout.current_link().symlink_to(old)
    package = root/'archive.tar.gz'
    shutil.copyfile(archive, package)
    assert guard.digest(package) == '0a38471d5b17c721660ebe0aa196a6d1bf3cca9c42f789c887d4abb75b63d11a'
    node.verify_and_extract(package, 'amd64', new)
    name = 'qa-'+secrets.token_hex(5)
    unit = f'gptadmin-node@{name}.service'
    sock = node.socket_unit_name(name)
    service, listener = [Path('/run/systemd/system')/u for u in (unit,sock)]
    layout.unit_path = service
    drop = service.parent/(unit+'.d')
    assert not drop.exists()
    assert not service.exists() and not listener.exists()
    def ctl(*args, check=True):
        return subprocess.run(['systemctl',*args],check=check,capture_output=True,text=True,timeout=30)
    def clean():
        ctl('stop', sock, unit, check=False)
        ctl('reset-failed', unit, sock, check=False)
        service.unlink(missing_ok=True)
        listener.unlink(missing_ok=True)
        if drop.exists():
            (drop/'zzzzzz-node-cpu.conf').unlink(missing_ok=True)
            drop.rmdir()
        ctl('daemon-reload')
    stack.callback(clean)
    with host(), socket.socket() as s:
        s.bind(('127.0.0.1',0))
        port = s.getsockname()[1]
    listener.write_text(f'[Socket]\nListenStream=127.0.0.1:{port}\nService={unit}\n')
    pre = f'ExecStartPre=/usr/bin/python3 -IB -c "import sys;sys.path.insert(0,\'/usr/local/lib/gptadmin\');import gptadmin_node_boot_guard as g;g.ROOT=g.Path(\'{layout.opt_root}\');g.main()"'
    def install(extra, command):
        witness = root/'witness.py'
        witness.write_text('''import fcntl,sys
from pathlib import Path
root = Path(__file__).parent
for ref in ('qa-project','qa-node'):
    with (root/'authority/store/resources'/ref/'execution.lock').open() as lock:
        try:
            fcntl.flock(lock,fcntl.LOCK_SH|fcntl.LOCK_NB)
        except BlockingIOError:
            continue
        raise SystemExit('missing execution lock')
with (root/'observed').open('a') as report:
    print(sys.argv[1],file=report)
''')
        hooks = ''
        if (root/'authority').exists():
            hooks = f'ExecStartPre=/usr/bin/python3 -IB {witness} start\nExecStopPost=/usr/bin/python3 -IB {witness} stop\n'
        service.write_text(f'[Service]\nType=exec\n{pre}\n{hooks}{extra}\nExecStart={command}\nMemoryMax=1G\nCPUQuota=100%\nDelegate=memory\n')
        ctl('daemon-reload')
    install('ExecStartPre=/usr/bin/false', '/usr/bin/false')
    assert ctl('start', unit, check=False).returncode
    log = mesh.run('journalctl','-u',unit,'--no-pager','-n','20')
    assert b'manifest package closure' in log, log[-800:]
    print('PASS systemd boot guard rejects 1239 with 1243 manager; manual-required',flush=True)
    boundaries(root,unit,sys.argv[2])
    ledger,project,target = provision(root,unit,sys.argv[2])
    from recovery_canonical_scope import recovery_window
    def window(scope=target):
        return recovery_window(ledger,project,scope,name)
    try:
        with window(dict(target,unit='missing.service')):
            raise AssertionError('accepted missing target')
    except ValueError as e:
        assert 'mapping' in str(e)
    print('PASS missing target rejected before acquisition',flush=True)
    before = ledger.read_bytes()
    with window() as args:
        install('ExecStartPre=/usr/bin/false', '/usr/bin/false')
        exercise(root,stack,layout,name,unit,sock,receipt,hold,original,old,new,r,drop,ctl,install,port,
                 args,ledger,project,target)
        assert (root/'observed').read_text().splitlines() == ['start','stop']*3+['start']
        print('PASS systemd witnessed both kernel locks on four starts and three stops',flush=True)
        ctl('stop',sock,unit)
    assert ledger.read_bytes() == before
    for scope in ({},dict(deploymentTarget=target)):
        state = probe(ledger,action='status',project=project,**scope)
        assert state['occupancyState']=='free' and not state['deploymentInProgress']
    print('PASS both guards finished and released, ledger unchanged',flush=True)


def exercise(root,stack,layout,name,unit,sock,receipt,hold,original,old,new,r,drop,ctl,install,port,
             args,ledger,project,target):
    from recover_node_1243 import recover
    def held():
        for scope in ({},dict(deploymentTarget=target)):
            state = probe(ledger,action='status',project=project,**scope)
            assert state['deploymentInProgress'] and state['lease']['owner']['nativeSessionId'] == name
            contender = dict(args.owner,nativeSessionId='other')
            result = probe(ledger,action='acquire',project=project,owner=contender,ttlSeconds=300,**scope)
            assert result['acquired'] is False
    held()
    print('PASS concurrent project-wide and target acquisitions denied',flush=True)
    def attempt(check):
        return recover(layout, name, args, guard, check)
    def stopped():
        assert not (drop/'zzzzzz-node-cpu.conf').exists()
        assert layout.current_link().resolve() == old
        assert all(ctl('is-active',u,check=False).stdout.strip() in ('failed','inactive') for u in (unit,sock))
    receipt.write_bytes(original[0]+b' ')
    try:
        attempt(lambda: False)
    except RuntimeError as e:
        assert 'receipt' in str(e), e
    else:
        raise AssertionError('accepted changed receipt')
    stopped()
    receipt.write_bytes(original[0])
    print('PASS changed receipt rejected',flush=True)
    try:
        recover(layout, name+'x', args, guard, lambda: False)
    except RuntimeError as e:
        assert 'scope' in str(e)
    else:
        raise AssertionError('accepted changed unit')
    stopped()
    print('PASS changed unit rejected',flush=True)
    def failed():
        try:
            attempt(lambda: False)
        except subprocess.CalledProcessError as error:
            assert 'start' in error.cmd and unit in error.cmd
        else:
            raise AssertionError('expected failed activation')
        stopped()
    failed()
    held()
    print('PASS failed activation restored stopped state only',flush=True)
    def reader(d, env, ns, admin, agreed, writer):
        env.update(GPTADMIN_HUB_HOST='127.0.0.1',GPTADMIN_HUB_PORT=str(port),GPTADMIN_NODE_BUDGET='1')
        envfile = root/'env'
        envfile.write_text(''.join(f'{k}={v}\n' for k,v in env.items()))
        install(f'NetworkNamespacePath={ns}\nEnvironmentFile={envfile}\nWorkingDirectory={d}',layout.current_link()/'bin/gptadmin-node')
        def verify():
            held()
            with host():
                origin = node.origin_from_env(env)
                node.wait_healthy(origin,r['target_commit'])
                info = node.verify_inherited_socket_for(node.Runner(),name,env,origin,env['CTL_TOKEN'],r['target_commit'],new)
                status, health = node.http_json('GET',origin+'/healthz')
                assert status == 200 and health['role'] == 'reader' and health['ordered']['status_fresh'] and not health['ordered']['writable'], (health.get('role'),health.get('ordered',{}).get('status_fresh'))
                body = dict(target='hub',tool='expose_service',arguments=dict(action='list'))
                status,data = node.http_json('POST',origin+'/mcp-relay/call',token=admin,body=body)
                assert status == 200 and data['status']=='completed' and 'exposures' in data['response'], (status,list(data))
                assert node.http_json('POST',origin+'/mcp-relay/call',body=body)[0] in (401,403)
                print('PASS authenticated consumer on inherited socket PID',info['pid'],flush=True)
                hub = Path('/sys/fs/cgroup')/Path(f"/proc/{info['pid']}/cgroup").read_text().strip()[4:]
                assert hub.name == 'hub' and (hub/'memory.max').read_text().strip() == '1073741824'
                assert all((leaf/'cpu.max').read_text().strip()=='100000 100000' for leaf in (hub,hub.with_name('work')))
                print('PASS managed Hub and work leaf limits',flush=True)
            writer()
            assert agreed()
            return True
        pid = os.fork()
        if not pid:
            def interrupt():
                with host():
                    node.wait_healthy(node.origin_from_env(env),r['target_commit'],timeout=8)
                os._exit(73)
            try:
                attempt(interrupt)
            finally:
                os._exit(1)
        assert os.waitpid(pid,0)[1] == 73 << 8
        assert layout.current_link().resolve() == new
        held()
        assert attempt(verify) == 'stopped'
        stopped()
        held()
        print('PASS interrupted activation contained on re-entry',flush=True)
        try:
            attempt(lambda: verify() and False)
        except RuntimeError as error:
            assert 'consumer proof failed' in str(error)
        else:
            raise AssertionError('ignored failed acceptance')
        stopped()
        held()
        print('PASS failed acceptance after healthy start restored stopped state',flush=True)
        assert attempt(verify) == 'verified'
        assert original == (receipt.read_bytes(),hold.read_bytes(),guard.BASE.read_bytes())
        print('PASS simulated 44 writer + recovered 100 reader; original receipt, hold and trust intact',flush=True)
    mesh.main(root,stack,new/'bin/gptadmin-node',new/'bin',member_recovery=True,recover_reader=reader)


if __name__ == '__main__':
    assert __debug__ and os.geteuid()==0 and os.stat('/proc/self/ns/net').st_ino != os.stat('/proc/1/ns/net').st_ino
    os.umask(0o077)
    with TemporaryDirectory(dir='/srv/agent-scratch/.tmp/expiring/gqa-v2-1243',prefix='gqa-') as tmp, ExitStack() as stack:
        fixture(Path(tmp),stack,sys.argv[1])
