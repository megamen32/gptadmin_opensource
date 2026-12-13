"""Linux socket handoff with one accepted write and one backlogged MCP read."""
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from http.client import HTTPConnection
import json
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit

from topology_fixture import Hub, secret, wait
from update_continuity import instruction_context, strict_rpc, exact_stdout, node


def activate(hub, listener):
    wrapper = '''import os,sys
os.dup2(int(sys.argv[1]),3,inheritable=True)
os.environ.update(LISTEN_PID=str(os.getpid()),LISTEN_FDS='1')
os.execv(sys.argv[2],[sys.argv[2]])'''
    log = hub.stack.enter_context((hub.path / 'runtime.log').open('ab'))
    hub.proc = subprocess.Popen([sys.executable, '-IB', '-c', wrapper, str(listener.fileno()), hub.binary],
                                pass_fds=[listener.fileno()], env=hub.env, cwd=hub.path, stdout=log, stderr=log)
    hub.stack.callback(hub.stop)


def run(binary):
    assert __debug__ and sys.platform == 'linux'
    with tempfile.TemporaryDirectory() as tmp, ExitStack() as stack:
        hub = Hub(stack, Path(tmp), 'fixture', binary)
        hub.env.update(GPTADMIN_MESH_MODE='ordered', GPTADMIN_SHUTDOWN_GRACE_SECS='70', MCP_RELAY_AGENT_TOKEN=secret())
        addr = urlsplit(hub.origin)
        listener = stack.enter_context(socket.socket())
        listener.bind((addr.hostname, addr.port))
        listener.listen()
        activate(hub, listener)
        wait('local poll', lambda: hub.registered(hub.name, 'online'))
        context = instruction_context(hub)
        call = strict_rpc(hub, context)
        assert call(1, 'ro', 'return "before"') == 'before'
        marker = hub.path / 'writes'
        code = '''return await mcp.call("shell:fixture","shell_exec",{cmd:"printf x >> writes; cat writes",timeout:10,run_as_user:"root"},{idempotency_key:"handoff-accepted-write"});'''
        body = json.dumps(dict(jsonrpc='2.0', id=2, method='tools/call', params=dict(
            name='exec', arguments=dict(code=code, context=context)))).encode()
        # A 100 response proves admission before the fence without timing sleeps.
        write = HTTPConnection(addr.netloc, timeout=15)
        stack.callback(write.close)
        write.request('POST', '/mcp', headers={'Authorization': 'Bearer '+hub.owner,
                      'Content-Type': 'application/json', 'Expect': '100-continue', 'Content-Length': str(len(body))})
        interim = b'HTTP/1.1 100 Continue\r\n\r\n'
        with write.sock.makefile('rb') as stream:
            assert stream.read(len(interim)) == interim
        idle = HTTPConnection(addr.netloc, timeout=15)
        stack.callback(idle.close)
        idle.request('GET', '/queue/idle?timeout=45', headers={'Authorization':'Bearer '+hub.env['SHELL_TOKEN']})
        node.writer_handoff(hub.origin, hub.owner, operation_id='handoff-accepted-write')
        started = time.monotonic()
        with ThreadPoolExecutor(1) as pool:
            read = pool.submit(call, 3, 'ro', 'return "during"')
            hub.proc.terminate()
            assert not json.load(idle.getresponse()).get('job_id')
            write.send(body)
            try:
                hub.proc.wait(timeout=15)
            except subprocess.TimeoutExpired:
                print('old writer still alive; accepted write executed:', marker.exists(), flush=True)
                read.result(timeout=2)
                raise
            assert hub.proc.returncode == 0
            activate(hub, listener)
            assert read.result(timeout=15) == 'during'
            latency = time.monotonic() - started
            assert latency < 15, latency
            answer = json.load(write.getresponse())['result']['structuredContent']['result']
            assert exact_stdout(answer) == 'x' and marker.read_text() == 'x', answer
            assert call(4, 'ro', 'return "after"') == 'after'
            print(f'PASS accepted write once; queued read {latency:.3f}s; successor read OK')


if __name__ == '__main__':
    run(Path(sys.argv[1]))
