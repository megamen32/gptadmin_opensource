"""Run the pinned upstream CLI in the same disposable UDP-blocked NAT lab."""
import argparse
from contextlib import ExitStack
import json
from pathlib import Path
import re
import subprocess as sp
import sys
import tempfile
import time

from bezhands_stdio_contract import StdioMCP
from stdio_nat import setup, stop, wait


def server(root):
    for line in sys.stdin:
        req = json.loads(line)
        if 'id' not in req:
            continue
        if req['method'] == 'initialize':
            result = dict(protocolVersion=req['params']['protocolVersion'], capabilities={'tools': {}},
                          serverInfo={'name': 'echo', 'version': '1'})
        elif req['method'] == 'tools/list':
            result = {'tools': [{'name': 'echo', 'inputSchema': {'type': 'object'}}]}
        elif req['method'] == 'tools/call':
            marker = req['params']['arguments']['value']
            with (root / 'effects').open('a') as out:
                print(marker, file=out)
            if marker == 'interrupt':
                wait('resume echo', (root / 'resume').exists)
            result = {'content': [{'type': 'text', 'text': marker}]}
        else:
            raise ValueError(req['method'])
        print(json.dumps(dict(jsonrpc='2.0', id=req['id'], result=result)), flush=True)


def run(stack, root, binary, relay, scenario):
    clients, proc = setup(stack, root, relay)
    commands = []
    daemons = []
    for prefix, name in zip(clients, ('client', 'qa')):
        home = root / name
        cfg = home / '.config/mcpmesh/config.toml'
        cfg.parent.mkdir(parents=True)
        home.chmod(0o700)
        cfg.write_text(f'[identity]\nnickname = "{name}"\n[network]\nrelay_mode = "custom"\n'
                       'relay_urls = ["http://192.0.2.1:3340/"]\n')
        cmd = [*prefix, 'env', '-i', 'PATH=/usr/bin:/bin', f'HOME={home}', f'XDG_RUNTIME_DIR={home}', binary]
        commands.append(cmd)
        daemon = stack.enter_context(sp.Popen([*cmd, 'internal', 'daemon'], stdout=sp.DEVNULL,
                                             stderr=sp.DEVNULL))
        daemons.append(daemon)
        stack.callback(stop, daemon)
        wait('daemon', lambda: daemon.poll() is not None or (home / 'mcpmesh/mcpmesh.sock').is_socket())
        if daemon.poll() is not None:
            raise RuntimeError('upstream daemon startup failed')
    client, host = commands

    def call(cmd, *args):
        result = sp.run([*cmd, *args], capture_output=True, text=True, timeout=35)
        if result.returncode:
            raise RuntimeError(f'{args[0]} failed: ' + re.sub(r'[A-Za-z0-9:._/-]{24,}', '[redacted]', result.stderr)[:240])
        return result.stdout

    call(host, 'serve', 'echo', '--', sys.executable, '-B', str(Path(__file__).resolve()), 'server', str(root))
    ticket = re.search(r'mcpmesh-invite:[A-Za-z0-9]+', call(host, 'invite', 'echo'))
    if not ticket:
        raise RuntimeError('no invitation')
    paired = call(client, 'pair', ticket.group())
    words = re.search(r'code: ([a-z-]+)', paired)
    if not words or words[0] not in call(host, 'status'):
        raise RuntimeError('pair confirmation mismatch')
    session = stack.enter_context(sp.Popen([*client, 'connect', 'qa/echo'], stdin=sp.PIPE,
                                         stdout=sp.PIPE, stderr=sp.DEVNULL, bufsize=0))
    stack.callback(stop, session)
    rpc = StdioMCP(session, 12)
    rpc.send('initialize', 1, dict(protocolVersion='2025-11-25', capabilities={}, clientInfo=dict(name='qa', version='1')))
    rpc.response(1)
    rpc.send('notifications/initialized')
    rpc.send('tools/list', 2)
    if rpc.response(2)['tools'][0]['name'] != 'echo':
        raise RuntimeError('unexpected tool')
    def send(i, value):
        rpc.send('tools/call', i, dict(name='echo', arguments=dict(value=value)))
    send(3, 'before')
    if rpc.response(3)['content'][0]['text'] != 'before':
        raise RuntimeError('baseline echo failed')
    effects = root / 'effects'
    print('mcpmesh baseline echo verified', flush=True)
    if scenario == 'offline':
        stop(daemons[1])
    else:
        send(4, 'interrupt')
        wait('in-flight call', lambda: 'interrupt' in effects.read_text())
        start = time.monotonic()
        if scenario == 'revoke':
            call(host, 'pair', '--remove', 'client')
        else:
            stop(proc)
        print(scenario, 'elapsed', round(time.monotonic()-start, 3), flush=True)
        (root / 'resume').touch()
    try:
        if scenario == 'offline':
            send(4, 'offline')
        print('response', rpc.response(4).get('isError', False))
    except (AssertionError, BrokenPipeError) as exc:
        print('unavailable:', str(exc)[:90])
    print('effects', effects.read_text().splitlines())


if __name__ == '__main__':
    if sys.argv[1:2] == ['server']:
        server(Path(sys.argv[2]))
    else:
        parser = argparse.ArgumentParser()
        parser.add_argument('binary', type=Path)
        parser.add_argument('relay', type=Path)
        parser.add_argument('scenario', choices=['revoke', 'offline', 'disconnect'])
        args = parser.parse_args()
        with tempfile.TemporaryDirectory() as tmp, ExitStack() as stack:
            run(stack, Path(tmp), args.binary.resolve(), args.relay.resolve(), args.scenario)
