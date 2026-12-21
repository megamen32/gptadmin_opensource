"""Run the stdio contract over two real isolated MeshD peers without a Hub."""
import argparse
import contextlib
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time


def keygen(tool, path):
    subprocess.run([tool, 'keygen', '--key', path], check=True, stdout=subprocess.DEVNULL)
    return Path(str(path) + '.pub').read_text().strip()


def echo(listener, caller, seen, interrupt=None):
    for _ in range(20 if interrupt else 8):
        conn, _ = listener.accept()
        with conn:
            envelope = json.loads(conn.makefile('rb').read(131073))
            if envelope['peer'] != caller:
                return
            req = envelope['body']
            method = req['method']
            seen.append(envelope['task_id'])
            if method == 'initialize':
                result = dict(protocolVersion='2025-11-25', capabilities={'tools': {}},
                              serverInfo={'name': 'mesh-echo', 'version': '1'})
            elif method == 'notifications/initialized':
                conn.sendall(b'null')
                continue
            elif method == 'tools/list':
                result = {'tools': [{'name': 'echo', 'inputSchema': {'type': 'object'}}]}
            elif method == 'tools/call' and req['params']['name'] == 'echo':
                result = {'content': [{'type': 'text', 'text': req['params']['arguments']['value']}]}
                if interrupt and len(seen) in (12, 20):
                    interrupt(len(seen))
            else:
                return
            conn.sendall(json.dumps(dict(jsonrpc='2.0', id=req['id'], result=result)).encode())


def run(root, mesh, binary, stack, guest=False, nat=False, relay=None, offline=False):
    prefixes = [[], []]
    relays = [{'url': 'http://192.0.2.1:3340/', 'class': 'own'}] if relay else []
    if nat:
        import stdio_nat
        prefixes, relay_proc = stdio_nat.setup(stack, root, relay)
    signer = mesh / 'mesh-roster'
    domain = keygen(signer, root / 'domain')
    nodes = []
    with contextlib.ExitStack() as ports:
        for i, name in enumerate(('client', 'qa')):
            udp = ports.enter_context(socket.socket(socket.AF_INET, socket.SOCK_DGRAM))
            udp.bind(('127.0.0.1', 0))
            key = keygen(signer, root / name)
            nodes.append(dict(name=name, node_id=key, priority=i, roles=['candidate'],
                              addrs_hint=['127.0.0.1:%s' % udp.getsockname()[1]]))
            if nat:
                nodes[-1]['addrs_hint'] = [f'192.0.2.{i+2}:{udp.getsockname()[1]}']
            if relay:
                nodes[-1]['relay_url'] = relays[0]['url']
        draft = root / 'draft'
        draft.write_text(json.dumps(dict(domain_id='stdio', version=1, nodes=nodes, relays=relays,
                                         issued_at_hlc=dict(physical_ms=1, logical=0))))
        (root / 'signed').write_bytes(subprocess.check_output([signer, 'sign', draft, '--key', root / 'domain']))
    listener = stack.enter_context(socket.socket(socket.AF_UNIX))
    listener.bind(str(root / 'echo.sock'))
    listener.listen()
    seen = []
    for i, node in enumerate(nodes):
        name = node['name']
        roster = root / 'signed'
        if guest:
            roster = root / (name + '.signed')
            draft.write_text(json.dumps(dict(domain_id=name, version=1, nodes=[node], relays=relays,
                                             issued_at_hlc=dict(physical_ms=1, logical=0))))
            roster.write_bytes(subprocess.check_output([signer, 'sign', draft, '--key', root / 'domain']))
        cfg = dict(key_path=str(root / name), domain_pubkey=domain, roster_file=str(roster),
                   roster_cache=str(root / (name + '.cache')), status_file=str(root / (name + '.status')),
                   socket_path=str(root / (name + '.sock')), use_n0_public_relays=False, bind_addr=node['addrs_hint'][0])
        if nat:
            cfg['bind_addr'] = f'10.0.{i+2}.2:' + node['addrs_hint'][0].split(':')[1]
        config = root / (name + '.toml')
        config.write_text(''.join(f'{k} = {json.dumps(v)}\n' for k, v in cfg.items()) +
                          (f'[services]\necho = "{root}/echo.sock"\nbezhands-pair = "{root}/pair.sock"\n' if name == 'qa' else ''))
        proc = stack.enter_context(subprocess.Popen([*prefixes[i], mesh / 'meshd', '--config', config], cwd=root))
        stack.callback(proc.kill)
        deadline = time.monotonic() + 10
        while not Path(cfg['socket_path']).is_socket():
            if proc.poll() is not None or time.monotonic() > deadline:
                raise RuntimeError('MeshD startup failed')
            time.sleep(.05)
    if nat:
        for name in ('client', 'qa'):
            stdio_nat.wait('NAT transport ' + name, lambda: stdio_nat.ready(root / (name + '.sock'), relay))
    (root / 'bin').mkdir()
    (root / 'bin/gptadmin-node').symlink_to(binary.resolve())
    cli = root / 'bezhands'
    shutil.copyfile(Path(__file__).resolve().parents[3] / 'cli.py', cli)
    cli.chmod(0o700)
    env = dict(os.environ, HOME=str(root), GPTADMIN_HOME=str(root), GPTADMIN_CONFIG_DIR=str(root), GPTADMIN_INSTALL_MODE='user')
    env['GPTADMIN_MESH_CORE_SOCKET'] = str(root / 'client.sock')
    (root / 'owner').mkdir(mode=0o700)
    owner = dict(env, GPTADMIN_MESH_CORE_SOCKET=str(root / 'qa.sock'), GPTADMIN_CONFIG_DIR=str(root / 'owner'))
    def issue(ttl=30):
        proc = stack.enter_context(subprocess.Popen([cli, 'invite', 'qa/echo', '--peer', nodes[0]['node_id'],
            '--socket', root / 'pair.sock', '--ttl', str(ttl), '--json',
            *(['--address', nodes[1]['addrs_hint'][0]] if guest else [])], env=owner, stdout=subprocess.PIPE,
            stderr=subprocess.PIPE, text=True))
        stack.callback(proc.kill)
        line = proc.stdout.readline()
        if not line:
            raise RuntimeError('invite did not start')
        offer = json.loads(line)
        if offer['target'] != 'qa/echo' or offer['expires_ms'] < int(time.time()*1000) + ttl*1000 - 100:
            raise RuntimeError('missing service or truncated invitation lifetime')
        return proc, offer['invitation']
    def pair(value, check=True):
        return subprocess.run([cli, 'pair', '-', '--json'], input=value, env=env, capture_output=True,
                              text=True, timeout=10, check=check)
    expired, ticket = issue(1)
    if expired.wait(timeout=4) == 0 or pair(ticket, False).returncode == 0:
        raise RuntimeError('expired invitation accepted')
    invite, ticket = issue()
    if pair(ticket[:20] + ('A' if ticket[20] != 'A' else 'B') + ticket[21:], False).returncode == 0:
        raise RuntimeError('modified invitation accepted')
    result = pair(ticket, False)
    if result.returncode:
        if nat:
            for node in nodes:
                path = root / (node['node_id'] + '.pairs.json')
                state = json.loads(path.read_bytes()) if path.exists() else {}
                print(node['name'], 'ready', stdio_nat.ready(root / (node['name'] + '.sock'), relay),
                      'spent', len(state.get('spent', {})), 'routes', len(state.get('routes', [])))
        raise RuntimeError('pair failed: ' + result.stderr.replace(ticket, '[invitation]')[:300])
    joined = json.loads(result.stdout)
    accepted = json.loads(invite.communicate(timeout=10)[0])
    if invite.returncode or len(joined['words']) != 3 or joined['words'] != accepted['words']:
        raise RuntimeError('pairing confirmation mismatch')
    confirmation = json.loads((root / 'owner/direct-mcp/pair-confirmation.json').read_text())
    if confirmation['words'] != joined['words'] or confirmation['peer'] != nodes[0]['node_id']:
        raise RuntimeError('owner confirmation not bound to guest')
    if pair(ticket, False).returncode == 0:
        raise RuntimeError('invitation reused')
    path = root / 'connections/qa/echo.json'
    saved = path.read_bytes()
    path.write_bytes(b'{}')
    conflict, ticket = issue()
    rejected = pair(ticket, False)
    if conflict.wait(timeout=4) or not rejected.returncode or 'connection_conflict' not in rejected.stderr or path.read_bytes() != b'{}':
        raise RuntimeError('existing connection not protected')
    path.write_bytes(saved)
    interrupted = threading.Event()
    def interrupt(count):
        if count == 12:
            stdio_nat.stop(relay_proc)
        else:
            stdio_nat.revoke(root / 'qa.sock', nodes[0]['node_id'])
        interrupted.set()
    threading.Thread(target=echo, args=(listener, nodes[0]['node_id'], seen,
                     interrupt if relay and guest else None), daemon=True).start()
    subprocess.run([sys.executable, Path(__file__).with_name('bezhands_stdio_contract.py'),
                    '--binary', cli, '--target', 'qa/echo'], env=env, check=True, timeout=20)
    example = root / 'paired-stdio'
    repo = Path(__file__).resolve().parents[3]
    client = root / 'consumer'
    client.mkdir()
    shutil.copyfile(repo / 'go-shellmcp/go.sum', client / 'go.sum')
    shutil.copyfile(repo / 'go-shellmcp/examples/paired-stdio/main.go', client / 'main.go')
    (client / 'local_test.go').write_text('''package main
import (
    "bytes"
    "context"
    "encoding/json"
    "strings"
    "testing"
    mesh "github.com/megamen32/gptadmin/go-shellmcp/sdk/mesh/v1"
)
func TestLocalExecutor(t *testing.T) {
    node := mesh.NewNode("", mesh.Config{Name:"embedded-qa", IdentityDir:t.TempDir()})
    defer node.Close()
    input := strings.NewReader(`{"jsonrpc":"2.0","id":17,"method":"tools/call","params":{"name":"system_resource_summary","arguments":{}}}`)
    var out bytes.Buffer
    if err := node.ServeMCPStdio(context.Background(), input, &out); err != nil { t.Fatal(err) }
    var reply struct { ID int; Result struct { Content []struct{ Text string }; StructuredContent map[string]any } }
    if json.Unmarshal(out.Bytes(), &reply) != nil || reply.ID != 17 || len(reply.Result.Content) != 1 ||
        reply.Result.Content[0].Text != "resource sample for embedded-qa" || len(reply.Result.StructuredContent) == 0 {
        t.Fatal("missing local executor result")
    }
}
''')
    module = 'github.com/megamen32/gptadmin/go-shellmcp'
    (client / 'go.mod').write_text(f'module example.org/consumer\n\ngo 1.26.4\n'
                                   f'require {module} v0.0.0\nreplace {module} => {repo / "go-shellmcp"}\n')
    subprocess.run(['go', 'test', '-mod=mod', '-count=1', '.'], cwd=client,
                   env=dict(os.environ, GOWORK='off', GOPROXY='off'), check=True)
    subprocess.run(['go', 'build', '-mod=mod', '-o', example, '.'], cwd=client,
                   env=dict(os.environ, GOWORK='off', GOPROXY='off'), check=True)
    invite, ticket = issue()
    subprocess.run([sys.executable, Path(__file__).with_name('bezhands_stdio_contract.py'),
                    '--binary', example, '--target', 'qa/echo'], env=dict(env, QA_INVITATION=ticket),
                   check=True, timeout=20)
    if invite.wait(timeout=5) or len(seen) != 8 or len(set(seen)) != 8 or any(len(key) != 64 for key in seen):
        raise RuntimeError('missing or reused transport operation ID')
    if guest and relay:
        probe = [sys.executable, Path(__file__).with_name('bezhands_stdio_contract.py'),
                 '--binary', cli, '--target', 'qa/echo']
        if offline:
            from bezhands_stdio_contract import StdioMCP
            session = stack.enter_context(subprocess.Popen([cli, 'connect', 'qa/echo'], env=env,
                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, bufsize=0))
            stack.callback(stdio_nat.stop, session)
            rpc = StdioMCP(session, 12)
            rpc.send('initialize', 1, dict(protocolVersion='2025-11-25', capabilities={}, clientInfo=dict(name='qa', version='1')))
            rpc.response(1)
            rpc.send('notifications/initialized')
            rpc.send('tools/list', 2)
            assert rpc.response(2)['tools'][0]['name'] == 'echo'
            stdio_nat.stop(proc)
            rpc.send('tools/call', 4, dict(name='echo', arguments=dict(value='offline')))
            _, err = session.communicate(timeout=20)
            if not session.returncode or b'task_outcome_unknown' not in err or len(seen) != 11:
                raise RuntimeError('offline call did not return unknown without delivery')
            print('GREEN: offline call reported unknown, zero deliveries')
            return
        denied = subprocess.run(probe, env=env, capture_output=True, timeout=20)
        if not interrupted.is_set() or not denied.returncode or len(seen) != 12:
            raise RuntimeError('in-flight relay loss was not reported or call was repeated')
        interrupted.clear()
        replacement = stack.enter_context(subprocess.Popen(relay_proc.args))
        stack.callback(stdio_nat.stop, replacement)
        for name in ('client', 'qa'):
            stdio_nat.wait('relay reconnect ' + name, lambda: stdio_nat.ready(root / (name + '.sock'), relay))
        subprocess.run(probe, env=env, check=True, timeout=20)
        if len(seen) != 16 or len(set(seen)) != 16:
            raise RuntimeError('unexpected delivery after relay recovery')
        print('GREEN: relay loss during call, no duplicate and fresh call after reconnect')
        denied = subprocess.run(probe, env=env, capture_output=True, timeout=20)
        if not interrupted.is_set() or not denied.returncode or len(seen) != 20:
            raise RuntimeError('guest received a response after in-flight revocation')
        if subprocess.run(probe, env=env, capture_output=True, timeout=20).returncode == 0:
            raise RuntimeError('revoked guest regained access')
        listener.settimeout(.3)
        try:
            listener.accept()
        except socket.timeout:
            print('GREEN: in-flight result withheld and next guest request refused')
        else:
            raise RuntimeError('revoked request reached the service')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--mesh', type=Path, required=True)
    parser.add_argument('--node', type=Path, required=True)
    parser.add_argument('--guest', action='store_true')
    parser.add_argument('--offline', action='store_true', help='stop the guest service host before tools/call')
    parser.add_argument('--nat', action='store_true')
    parser.add_argument('--relay', type=Path, help='local iroh-relay binary; block UDP between NATs')
    args = parser.parse_args()
    if args.offline and not (args.guest and args.relay):
        parser.error('--offline requires --guest --nat --relay PATH')
    if args.relay and not args.nat or args.nat and args.guest and not args.relay:
        parser.error('use --nat for direct roster peers or --nat --relay PATH for relay transport')
    with tempfile.TemporaryDirectory() as tmp, contextlib.ExitStack() as stack:
        run(Path(tmp), args.mesh.resolve(), args.node, stack, args.guest, args.nat, args.relay, args.offline)
