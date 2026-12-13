"""sudo unshare -n python3 -B native_update.py CANDIDATE PEER HERDER_BRIDGE [--fail]"""
import fcntl
import ctypes
import hashlib
import http.client
import json
import os
from contextlib import ExitStack
from pathlib import Path
import secrets
import shutil
import socket
import subprocess as sp
import sys
from tempfile import TemporaryDirectory
import time
import threading

import ordered_mesh as mesh
from recovery_authority import provision, probe

repo = Path(__file__).resolve().parents[3]
sys.path[:0] = [str(repo/'scripts'), '/usr/local/lib/gptadmin']
import gptadmin_node_manage as manager
import gptadmin_node_quorum_admission as gate  # Only the existing local flock, never its transport.
import native_update_window as update

OLD = 'e478872c76de5b16790008139dd500ff018d698c'
NEW = '26d722969c11c14f073266e95bb74ff235e9abac'
source = Path('/opt/gptadmin-node/versions')/(OLD+'-1')


def sha(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def files(directory):
    return {str(p.relative_to(directory)): (sha(p), p.stat().st_mode) for p in directory.rglob('*') if p.is_file()}


def package(layout, binary):
    old, new = [layout.versions_root()/(rev+'-1') for rev in (OLD, NEW)]
    shutil.copytree(source, old)
    data = json.loads((old/'manifest.json').read_bytes())
    assert data['git_commit'] == OLD and data['build_version'] == 1238
    assert all(sha(old/name) == entry['sha256'] for name, entry in data['files'].items())
    shutil.copytree(old, new)
    shutil.copy2(binary, new/'bin/gptadmin-node')
    for helper in (new/'scripts').glob('*.py'):
        shutil.copy2(repo/'scripts'/helper.name, helper)
    data.update(git_commit=NEW, build_version=1244)
    for name in data['files']:
        data['files'][name] = dict(size=(new/name).stat().st_size, sha256=sha(new/name))
    (new/'manifest.json').write_text(json.dumps(data))
    layout.current_link().symlink_to(old)
    return old, new


def exercise(root, stack, namespaces, nodes, processes, configs, bearer, in_node, owner, reader_ready):
    unit = 'gptadmin-node@qa-writer.service'
    mapping = provision(root, unit, bridge)
    ledger, project, target = mapping
    lock = root/'admission/update.lock'
    helpers = root/'helpers'
    helpers.mkdir()
    manager.refresh_installed_helpers(old, helpers)
    original = files(helpers), files(old)
    pins = files(new)
    a, b = root/'a', root/'b'
    ids = [row['node_id'] for row in nodes]
    plan = (*ids, OLD, NEW, NEW, secrets.token_hex(24))
    holds = [(d/'hold.json', d/'hold-aux') for d in (a,b)]
    roster = sha(root/'signed')
    mesh.run(meshbin/'mesh-roster', 'verify', root/'signed', '--pubkey', (root/'domain.key.pub').read_text().strip())
    observer_pids = [p.pid for p,_ in processes]
    state = a/'auth-continuity/state.json'
    def durable():
        s = json.loads(state.read_bytes())
        slot = state.parent/('slot-'+str(s['slot']))
        return (s['generation'], s['writer_id'], files(slot), sha(a/'shellmcp_identity.json'), sha(a/'node.key'), sha(a/'ordered.json'))
    baseline = durable()

    def observe(i, phase=''):
        d = (a,b)[i]
        assert Path(f'/proc/{observer_pids[i]}/exe').resolve() == meshbin/'meshd'
        return update.observe_pair_member(manager, peer, f'http://192.0.2.{2+i}:{4300+i}', d/'status', d/'cache',
                                          roster, ids, i, time.time(), not (d/'updater.active').exists(), phase=='check')

    # Keep both HTTP/1.1 connections open across drain admission, not just SYN probes.
    with in_node(0):
        clients = [http.client.HTTPConnection(host,4300,timeout=4) for host in ('127.0.0.1','::1')]
        for client in clients:
            client.connect()
            stack.callback(client.close)
        try:
            with socket.create_server(('::',4300), family=socket.AF_INET6, dualstack_ipv6=True):
                raise AssertionError('unexpected second listener')
        except OSError as err:
            assert err.errno == 98
    def version(client, revision):
        conn = client.sock
        client.request('GET','/version')
        reply = client.getresponse()
        assert reply.status == 200 and json.load(reply)['git_commit']==revision
        assert conn and conn is client.sock
    for client in clients:
        version(client, OLD)
    for paths in holds:
        for hold in paths:
            hold.touch()
            try:
                update.no_holds(paths)
                raise AssertionError('hold ignored')
            except RuntimeError as err:
                assert 'protected recovery hold' in str(err)
            hold.unlink()  # disposable negative input, before the one actual operation
    authority_path = b/'update.sock'
    pid = os.fork()
    if pid == 0:
        try:
            for client in clients:
                client.close()
            with in_node(1):
                update.authority(peer,authority_path,plan,gate,lock,mapping,lambda:observe(1),holds[1])
        except BaseException:
            import traceback
            traceback.print_exc()
            os._exit(1)
        os._exit(0)
    mesh.wait('authority service',authority_path.exists)
    transmit = update.sender(peer,a/'core.sock',plan,lambda phase:observe(0,phase),holds[0])
    def send(phase):
        with in_node(0):
            return transmit(phase)
    listener = None
    current = processes[0][1]
    activated = 0
    queued = []
    samples = []
    sampling = threading.Event()
    controlled = threading.Event()
    stage = ['before']
    intervals = []
    def traffic(host, kind):
        sequence = 0
        while not sampling.is_set():
            sequence += 1
            stamp = time.monotonic()
            if controlled.is_set():
                samples.append((stamp, host, kind, stage[0], 'paused'))
                time.sleep(.04)
                continue
            client = http.client.HTTPConnection(host,4300,timeout=1)
            try:
                if kind == 'read':
                    payload = dict(jsonrpc='2.0',id=sequence,method='tools/list',params={})
                    path = '/mcp'
                else:
                    payload = dict(target='hub',tool='expose_service',arguments=dict(action='create',target='a',port=8100+sequence))
                    path = '/mcp-relay/call'
                client.request('POST',path,json.dumps(payload),headers={'Authorization':'Bearer '+bearer,'Content-Type':'application/json','Accept':'application/json, text/event-stream'})
                response = client.getresponse()
                body = json.load(response)
                if kind == 'read':
                    outcome = 'ok' if response.status == 200 and body.get('result',{}).get('tools') else 'denied'
                else:
                    outcome = 'ok' if response.status == 200 and body.get('status') == 'completed' and body.get('response',{}).get('id') else 'denied'
                samples.append((stamp,host,kind,stage[0],outcome))
            except (OSError,ValueError,http.client.HTTPException):
                samples.append((stamp,host,kind,stage[0],'transport'))
            finally:
                client.close()
            time.sleep(.04)
    workers=[]
    traffic_gate = None
    if ingress:
        from ingress_traffic import Traffic
        traffic_gate = Traffic(stack,namespaces[0][0],in_node,ingress,bearer)
    with in_node(0):
        for host in (() if ingress else ('127.0.0.1','::1')):
            for kind in ('read','write'):
                thread=threading.Thread(target=traffic,args=(host,kind),daemon=True)
                thread.start()
                workers.append(thread)
    def stop_traffic():
        sampling.set()
        for thread in workers:
            thread.join(timeout=3)
    stack.callback(stop_traffic)
    if not ingress:
        mesh.wait('authenticated baseline traffic',lambda: all(any(s[1]==h and s[2]==k and s[4]=='ok' for s in samples) for h in ('127.0.0.1','::1') for k in ('read','write')))
    def locked():
        for path in [lock, *(root/'authority/store/resources'/ref/'execution.lock' for ref in ('qa-project','qa-node'))]:
            with path.open() as f:
                try:
                    fcntl.flock(f,fcntl.LOCK_SH|fcntl.LOCK_NB)
                except BlockingIOError:
                    continue
                raise AssertionError('lost '+path.name)
    def drain():
        locked()
        origin = 'http://192.0.2.2:4300'
        stage[0]='drain'
        if ingress:
            traffic_gate.control('close')
            traffic_gate.phase='drain'
        if not ingress:
            intervals.append(['controlled-pause',time.monotonic(),None])
        if not handoff and not ingress:
            controlled.set()
        assert manager.drain_begin(origin, configs[0]['CTL_TOKEN'])
        for client in clients:
            version(client, OLD)
            client.close()
        status, sample = manager.http_json('POST',origin+manager.DRAIN_ENDPOINT,token=configs[0]['CTL_TOKEN'],body={'action':'status'})
        print('drain',status,sample.get('counters'),flush=True)
        assert manager.drain_wait_ready(origin, configs[0]['CTL_TOKEN'], 55)['ready_to_stop']
        print('PASS 1238 dual-stack EADDRINUSE, established IPv4/IPv6 completed during drain and closed',flush=True)
    def stop():
        nonlocal listener
        locked()
        if handoff and listener is None:
            inode = None
            with in_node(0):
                for path in ('/proc/net/tcp','/proc/net/tcp6'):
                    for line in Path(path).read_text().splitlines()[1:]:
                        fields=line.split()
                        if fields[1].endswith(':10CC') and fields[3]=='0A':
                            assert inode is None
                            inode=fields[9]
            assert inode
            descriptors=[int(p.name) for p in Path(f'/proc/{current.pid}/fd').iterdir() if os.readlink(p)==f'socket:[{inode}]']
            assert len(descriptors)==1
            pidfd=os.pidfd_open(current.pid)
            libc=ctypes.CDLL(None,use_errno=True)
            fd=libc.syscall(438,pidfd,descriptors[0],0)
            os.close(pidfd)
            if fd<0:
                raise OSError(ctypes.get_errno(),'pidfd_getfd')
            listener=socket.socket(fileno=fd)
            stack.callback(listener.close)
            print('PASS duplicated actual 1238 dual-stack listener before shutdown',flush=True)
        if current.poll() is None:
            if listener is not None:
                origin = 'http://192.0.2.2:4300'
                if ingress:
                    traffic_gate.control('close')
                    traffic_gate.phase='rollback-drain'
                assert manager.drain_begin(origin, configs[0]['CTL_TOKEN'])
                assert manager.drain_wait_ready(origin, configs[0]['CTL_TOKEN'], 55)['ready_to_stop']
                send('check')
            if ingress:
                traffic_gate.phase='stop' if listener is None else 'rollback-stop'
            current.terminate()
            current.wait(timeout=20)
        if ingress and listener is None:
            with in_node(0):
                listener = stack.enter_context(socket.create_server(('::',4300),family=socket.AF_INET6,dualstack_ipv6=True))
            traffic_gate.phase='intermediary-loss'
            traffic_gate.proc.kill()
            assert traffic_gate.proc.wait()==-9
            time.sleep(1)
            traffic_gate.spawn()
            traffic_gate.phase='delay'
            for host in traffic_gate.hosts:
                traffic_gate.worker(host,'read','deadline')
        if listener is None:
            with in_node(0):
                stage[0]='bind-gap'
                gap_start=time.monotonic()
                # Direct external callers that cannot quiesce see the real unbound port.
                for host in ('127.0.0.1','::1'):
                    for kind in ('read','write'):
                        payload = dict(jsonrpc='2.0',id=1,method='tools/list',params={}) if kind=='read' else dict(target='hub',tool='expose_service',arguments=dict(action='create',target='a',port=8999))
                        c=http.client.HTTPConnection(host,4300,timeout=1)
                        try:
                            c.request('POST','/mcp' if kind=='read' else '/mcp-relay/call',json.dumps(payload),headers={'Authorization':'Bearer '+bearer,'Content-Type':'application/json'})
                            response=c.getresponse();response.read();outcome='http-'+str(response.status)
                        except (OSError,http.client.HTTPException):
                            outcome='transport'
                        samples.append((time.monotonic(),host,kind,'bind-gap',outcome))
                        c.close()
                listener = socket.create_server(('::',4300),family=socket.AF_INET6,dualstack_ipv6=True)
                intervals.append(['unbound-observed',gap_start,time.monotonic()])
                stack.callback(listener.close)
                stage[0]='listener'
        with in_node(0):
            for host in ('127.0.0.1','::1'):
                client = http.client.HTTPConnection(host,4300,timeout=30)
                client.request('GET','/version')
                stack.callback(client.close)
                queued.append(client)
    def start(release):
        nonlocal current, activated
        locked()
        assert manager.current_target(layout)==release
        assert files(release)==(pins if release==new else original[1])
        if release==new and delayed:
            assert files(helpers)!=original[0]
            for _ in range(7):
                time.sleep(2)
                send('check')
                locked()
                assert reader_ready()
            print('PASS 14s activation delay, independent mesh and guard checks while writer stopped',flush=True)
        wrapper = '''import os,sys
os.dup2(int(sys.argv[1]),3,inheritable=True)
os.environ.update(LISTEN_PID=str(os.getpid()),LISTEN_FDS='1')
os.execv(sys.argv[2],[sys.argv[2]])'''
        log=stack.enter_context((a/'dev.log').open('ab'))
        if ingress:
            traffic_gate.phase='activation' if release==new else 'restore'
        activated = time.time()
        current=sp.Popen(namespaces[0][0]+[sys.executable,'-IB','-c',wrapper,str(listener.fileno()),str(layout.current_link()/'bin/gptadmin-node')],
                         pass_fds=[listener.fileno()],env=configs[0],cwd=a,stdout=log,stderr=log)
        stack.callback(mesh.stop,current)
    def verify(release):
        locked()
        revision = NEW if release==new else OLD
        while queued:
            client = queued.pop()
            response = client.getresponse()
            assert response.status == 200 and json.load(response)['git_commit'] == revision
            client.close()
        print('PASS queued dual-stack connections accepted by', revision[:8], flush=True)
        with in_node(0):
            for host in ('127.0.0.1','::1'):
                client=http.client.HTTPConnection(host,4300,timeout=12)
                client.connect()
                version(client,revision)
                client.request('POST','/mcp',json.dumps(dict(jsonrpc='2.0',id=1,method='tools/list',params={})),
                               headers={'Authorization':'Bearer '+bearer,'Content-Type':'application/json','Accept':'application/json, text/event-stream'})
                reply=client.getresponse()
                assert reply.status==200 and json.load(reply)['result']['tools']
                client.close()
        assert Path(f'/proc/{current.pid}/exe').resolve()==release/'bin/gptadmin-node'
        mesh.wait('fresh writer mirror', lambda: (a/'status').stat().st_mtime > activated)
        assert durable()==baseline and reader_ready()
        stage[0]='candidate' if release==new else 'rollback'
        controlled.clear()
        if intervals and intervals[-1][0] == 'unbound-observed':
            intervals[0][2]=time.monotonic()
        if ingress:
            send('check')
            traffic_gate.phase=stage[0]
            traffic_gate.control('open')
            traffic_gate.wait('new')
            if release==new:
                traffic_gate.launch('candidate-persistent')
            else:
                traffic_gate.wait('candidate-persistent')
        else:
            mesh.wait('authenticated reads and writes after '+stage[0],lambda: all(any(s[1]==h and s[2]==k and s[3]==stage[0] and s[4]=='ok' for s in samples) for h in ('127.0.0.1','::1') for k in ('read','write')))
        if release==new and delayed:
            print('PASS candidate served both families; injecting failed post-activation acceptance',flush=True)
            if not ingress:
                intervals.append(['rollback-pause',time.monotonic(),None])
                controlled.set()
            raise RuntimeError('injected failed acceptance')
        if release==old:
            assert (files(helpers),files(old))==original
    try:
        terminal=update.migrate(manager,layout,old,new,helpers,plan,send,drain,stop,start,verify)
    except BaseException:
        if not os.waitpid(pid,os.WNOHANG)[0]:
            os.kill(pid,15)
            os.waitpid(pid,0)
        raise
    assert os.waitpid(pid,0)[1]==0 and terminal==('rollback' if delayed else 'commit')
    stop_traffic()
    if ingress:
        traffic_gate.reconcile(a/'ordered-control.json')
    if intervals and intervals[-1][0] == 'rollback-pause':
        intervals[-1][2]=time.monotonic()
    if not handoff and not ingress:
        assert all(any(s[1]==h and s[2]==k and s[3]=='bind-gap' and s[4]=='transport' for s in samples) for h in ('127.0.0.1','::1') for k in ('read','write'))
    if not ingress:
        print('TRAFFIC', {phase:{result:sum(1 for s in samples if s[3]==phase and s[4]==result) for result in ('ok','denied','transport','paused')} for phase in ('before','drain','bind-gap','listener','candidate','rollback')},flush=True)
        print('INTERVALS_MS', {label:round((end-start)*1000,1) for label,start,end in intervals if end is not None},flush=True)
    assert not (layout.opt_root/'.native-update.pending').exists()
    for scope in ({},dict(deploymentTarget=target)):
        assert probe(ledger,action='status',project=project,**scope)['occupancyState']=='free'
    print('PASS',terminal,'dual-stack authenticated MCP, process image, auth generation and pinned identity; guards released')
    if ingress:
        assert all(r[5]=='ok' for r in traffic_gate.rows if r[0]!='deadline'), 'continuity failed'


if __name__=='__main__':
    assert __debug__ and os.stat('/proc/self/ns/net').st_ino != os.stat('/proc/1/ns/net').st_ino
    os.umask(0o077)
    binary,peer,bridge = [Path(p).resolve(strict=True) for p in sys.argv[1:4]]
    delayed = '--fail' in sys.argv[4:]
    handoff = '--handoff' in sys.argv[4:]
    ingress = binary.parent/'ingress' if '--ingress' in sys.argv[4:] else None
    assert not ingress or (delayed and not handoff)
    meshbin=source/'bin'
    with TemporaryDirectory(prefix='nu-') as tmp, ExitStack() as stack:
        root=Path(tmp)
        layout=manager.Layout(root/'opt',root/'state')
        old,new=package(layout,binary)
        mesh.main(root,stack,binary,meshbin,member_recovery=True,routing_writer=old/'bin/gptadmin-node',update=exercise)
