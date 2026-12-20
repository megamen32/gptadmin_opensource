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


def echo(listener, caller, seen):
    for _ in range(4):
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
            else:
                return
            conn.sendall(json.dumps(dict(jsonrpc='2.0', id=req['id'], result=result)).encode())


def run(root, mesh, binary, stack):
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
        draft = root / 'draft'
        draft.write_text(json.dumps(dict(domain_id='stdio', version=1, nodes=nodes, relays=[],
                                         issued_at_hlc=dict(physical_ms=1, logical=0))))
        (root / 'signed').write_bytes(subprocess.check_output([signer, 'sign', draft, '--key', root / 'domain']))
    listener = stack.enter_context(socket.socket(socket.AF_UNIX))
    listener.bind(str(root / 'echo.sock'))
    listener.listen()
    seen = []
    for node in nodes:
        name = node['name']
        cfg = dict(key_path=str(root / name), domain_pubkey=domain, roster_file=str(root / 'signed'),
                   roster_cache=str(root / (name + '.cache')), status_file=str(root / (name + '.status')),
                   socket_path=str(root / (name + '.sock')), use_n0_public_relays=False, bind_addr=node['addrs_hint'][0])
        config = root / (name + '.toml')
        config.write_text(''.join(f'{k} = {json.dumps(v)}\n' for k, v in cfg.items()) +
                          (f'[services]\necho = "{root}/echo.sock"\n' if name == 'qa' else ''))
        proc = stack.enter_context(subprocess.Popen([mesh / 'meshd', '--config', config], cwd=root))
        stack.callback(proc.kill)
        deadline = time.monotonic() + 10
        while not Path(cfg['socket_path']).is_socket():
            if proc.poll() is not None or time.monotonic() > deadline:
                raise RuntimeError('MeshD startup failed')
            time.sleep(.05)
    target = root / 'connections/qa/echo.json'
    target.parent.mkdir(parents=True)
    target.write_text(json.dumps(dict(mesh_socket=str(root / 'client.sock'), peer=nodes[1]['node_id'])))
    target.chmod(0o600)
    (root / 'bin').mkdir()
    (root / 'bin/gptadmin-node').symlink_to(binary.resolve())
    cli = root / 'bezhands'
    shutil.copyfile(Path(__file__).resolve().parents[3] / 'cli.py', cli)
    cli.chmod(0o700)
    env = dict(os.environ, HOME=str(root), GPTADMIN_HOME=str(root), GPTADMIN_CONFIG_DIR=str(root), GPTADMIN_INSTALL_MODE='user')
    threading.Thread(target=echo, args=(listener, nodes[0]['node_id'], seen), daemon=True).start()
    subprocess.run([sys.executable, Path(__file__).with_name('bezhands_stdio_contract.py'),
                    '--binary', cli, '--target', 'qa/echo'], env=env, check=True, timeout=20)
    if len(set(seen)) != 4 or any(len(key) != 64 for key in seen):
        raise RuntimeError('missing or reused transport operation ID')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--mesh', type=Path, required=True)
    parser.add_argument('--node', type=Path, required=True)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as tmp, contextlib.ExitStack() as stack:
        run(Path(tmp), args.mesh.resolve(), args.node, stack)
