"""Two independent outbound-only NATs inside a disposable network namespace."""
import json
import os
import socket
import subprocess
import time

from ordered_mesh import stop, wait


def command(*args):
    subprocess.run(args, check=True, stdout=subprocess.DEVNULL)


def namespace(stack):
    keeper = stack.enter_context(subprocess.Popen(['unshare', '-n', 'sleep', 'infinity']))
    stack.callback(stop, keeper)
    path = f'/proc/{keeper.pid}/ns/net'
    wait('isolated namespace', lambda: os.stat(path).st_ino != os.stat('/proc/self/ns/net').st_ino)
    prefix = ['nsenter', '-t', str(keeper.pid), '-n']
    command(*prefix, 'ip', 'link', 'set', 'lo', 'up')
    return str(keeper.pid), prefix


def setup(stack, root, relay):
    if os.stat('/proc/self/ns/net').st_ino == os.stat('/proc/1/ns/net').st_ino or socket.if_nameindex() != [(1, 'lo')]:
        raise RuntimeError('run inside a fresh unshare -n')
    command('ip', 'link', 'set', 'lo', 'up')
    command('ip', 'link', 'add', 'wan', 'type', 'bridge')
    command('ip', 'addr', 'add', '192.0.2.1/24', 'dev', 'wan')
    command('ip', 'link', 'set', 'wan', 'up')
    clients = []
    proc = None
    for i in (2, 3):
        router_pid, router = namespace(stack)
        client_pid, client = namespace(stack)
        command('ip', 'link', 'add', f'wan{i}', 'type', 'veth', 'peer', 'name', 'out')
        command('ip', 'link', 'set', 'out', 'netns', router_pid)
        command('ip', 'link', 'set', f'wan{i}', 'master', 'wan')
        command('ip', 'link', 'set', f'wan{i}', 'up')
        command(*router, 'ip', 'link', 'add', 'lan', 'type', 'veth', 'peer', 'name', 'eth0')
        command(*router, 'ip', 'link', 'set', 'eth0', 'netns', client_pid)
        for ns, dev, addr in [(router, 'out', f'192.0.2.{i}'), (router, 'lan', f'10.0.{i}.1'),
                              (client, 'eth0', f'10.0.{i}.2')]:
            command(*ns, 'ip', 'addr', 'add', addr + '/24', 'dev', dev)
            command(*ns, 'ip', 'link', 'set', dev, 'up')
        command(*client, 'ip', 'route', 'add', 'default', 'via', f'10.0.{i}.1')
        command(*router, 'sysctl', '-qw', 'net.ipv4.ip_forward=1')
        command(*router, 'iptables', '-t', 'nat', '-A', 'POSTROUTING', '-o', 'out', '-j', 'MASQUERADE')
        # Unsolicited probes to the router itself must not reserve the outbound UDP tuple.
        for chain in ('INPUT', 'FORWARD'):
            command(*router, 'iptables', '-A', chain, '-i', 'out', '-m', 'conntrack', '--ctstate', 'NEW', '-j', 'DROP')
        if relay:
            command(*router, 'iptables', '-I', 'FORWARD', '-p', 'udp', '-j', 'DROP')
        elif i == 2:
            command(*router, 'iptables', '-A', 'FORWARD', '-o', 'out', '-p', 'udp',
                    '-m', 'statistic', '--mode', 'nth', '--every', '50', '--packet', '0', '-j', 'DROP')
        clients.append(client)
    if relay:
        config = root / 'relay.toml'
        config.write_text('http_bind_addr = "192.0.2.1:3340"\nenable_relay = true\n'
                          'enable_quic_addr_discovery = false\nenable_metrics = false\n')
        proc = stack.enter_context(subprocess.Popen([relay, '--dev', '--config-path', config]))
        stack.callback(stop, proc)
        def ready():
            if proc.poll() is not None:
                raise RuntimeError('local relay exited')
            try:
                with socket.create_connection(('192.0.2.1', 3340), timeout=1):
                    return True
            except ConnectionRefusedError:
                return False
        wait('local relay', ready)
    return clients, proc


def revoke(path, peer):
    body = json.dumps(dict(peer=peer, service='echo')).encode()
    start = time.monotonic()
    with socket.socket(socket.AF_UNIX) as sock:
        sock.settimeout(1)
        sock.connect(str(path))
        sock.sendall(b'POST /v1/pair/revoke HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n'
                     + b'Content-Type: application/json\r\nContent-Length: %d\r\n\r\n' % len(body) + body)
        response = sock.makefile('rb').read()
    elapsed = time.monotonic() - start
    if not response.startswith(b'HTTP/1.1 200 ') or json.loads(response.split(b'\r\n\r\n', 1)[1]) != {'ok': True} or elapsed >= 1:
        raise RuntimeError('host did not confirm revocation within one second')
    print('host revoked guest in %.3fs' % elapsed, flush=True)


def ready(path, relay):
    with socket.socket(socket.AF_UNIX) as sock:
        sock.settimeout(2)
        sock.connect(str(path))
        sock.sendall(b'GET /v1/status HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n')
        status = json.loads(sock.makefile('rb').read().split(b'\r\n\r\n', 1)[1])
    if relay:
        return bool(status.get('relay'))
    # A missed initial probe still reports alive until the miss limit.
    return sum(peer['confirmed'] and peer['status'] == 'alive'
               for peer in (status.get('alive_table') or {}).values()) == 2
