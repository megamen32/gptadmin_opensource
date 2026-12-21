"""Private transport fixture for TestV06OfflineRightsLifecycle."""
from contextlib import ExitStack
import json
import os
from pathlib import Path
import socket
import subprocess as sp
import sys
import tempfile

from direct_stdio_mesh import keygen
from ordered_mesh import stop, wait


def write(path, data):
    tmp = path.with_suffix('.tmp')
    tmp.write_text(json.dumps(data))
    tmp.chmod(0o600)
    tmp.replace(path)


def run(stack, root, mesh, binary, dest, source_id, dest_id, owner, revoke):
    signer = mesh / 'mesh-roster'
    domain = keygen(signer, root / 'domain')
    source = dest.parent / 'source'
    export = source / 'export.json'
    write(export, [json.loads((dest.parent / 'conflict.json').read_bytes())])
    write(source / 'v06-authority-anchor.json', dict(domain='offline', executor=source_id, owner_public_key=owner))
    nodes = []
    with ExitStack() as ports:
        for i, name in enumerate(('source', 'dest')):
            udp = ports.enter_context(socket.socket(socket.AF_INET, socket.SOCK_DGRAM))
            udp.bind(('127.0.0.1', 0))
            nodes.append(dict(name=name, node_id=keygen(signer, root / name), priority=i,
                              roles=['candidate'], addrs_hint=['127.0.0.1:%s' % udp.getsockname()[1]]))
        write(root / 'draft', dict(domain_id='offline', version=1, nodes=nodes, relays=[],
                                   issued_at_hlc=dict(physical_ms=1, logical=0)))
        (root / 'signed').write_bytes(sp.check_output([signer, 'sign', root / 'draft', '--key', root / 'domain']))

    def start(args, env, path):
        proc = stack.enter_context(sp.Popen(args, env=env, cwd=root, stdin=sp.DEVNULL, stdout=sp.DEVNULL))
        stack.callback(stop, proc)
        wait('socket ' + path.name, lambda: proc.poll() is not None or path.is_socket())
        if proc.poll() is not None:
            raise RuntimeError('failed to start ' + path.name)
        return proc

    for i, identity in enumerate((source, dest)):
        node = nodes[i]
        name = node['name']
        path = root / (name + '.sock')
        service = root / (name + '.rights')
        cfg = dict(key_path=str(root / name), domain_pubkey=domain, roster_file=str(root / 'signed'),
                   roster_cache=str(root / (name + '.cache')), status_file=str(root / (name + '.status')),
                   socket_path=str(path), use_n0_public_relays=False, bind_addr=node['addrs_hint'][0])
        config = root / (name + '.toml')
        config.write_text(''.join(f'{k} = {json.dumps(v)}\n' for k, v in cfg.items()) +
                          f'[services]\nbezhands-rights-v1 = "{service}"\n')
        daemon = start([mesh / 'meshd', '--config', config], None, path)
        peer = dict(pull=True) if i else dict(recipient=dest_id, export=str(export))
        write(identity / 'sync.json', dict(meshd_socket=str(path), service_socket=str(service),
                                           interval_seconds=1, peers={nodes[1-i]['node_id']: peer}))
        env = dict(PATH=os.environ['PATH'], HOME=str(identity), SHELL_HOST='127.0.0.1', SHELL_PORT='0',
                   SHELLMCP_NAME=name, SHELLMCP_MODE='webhook', SHELLMCP_AUTO_UPDATE='0',
                   SHELLMCP_IDENTITY_DIR=str(identity), SHELLMCP_SPOOL_DIR=str(identity / 'spool'),
                   SHELLMCP_V06_AUTHORITY_ANCHOR=str(identity / 'v06-authority-anchor.json'),
                   SHELLMCP_V06_RIGHTS_SYNC=str(identity / 'sync.json'))
        start([binary], env, service)
    if sys.stdin.readline() != 'next\n':
        raise RuntimeError('expected conflict fence')
    stop(daemon)
    write(export, [json.loads(revoke.read_bytes())])
    path.unlink(missing_ok=True)
    start([mesh / 'meshd', '--config', config], None, path)
    if sys.stdin.readline() != 'next\n':
        raise RuntimeError('expected revocation')


if __name__ == '__main__':
    with tempfile.TemporaryDirectory() as tmp, ExitStack() as stack:
        run(stack, Path(tmp), Path(sys.argv[1]), Path(sys.argv[2]), Path(sys.argv[3]),
            *sys.argv[4:7], Path(sys.argv[7]))
