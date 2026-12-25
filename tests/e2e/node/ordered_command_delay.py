"""Time an empty command on the coordinator and on another member.

The member's executor also waits for work at the coordinator; a command queued
at the member itself must start at once. With --delay-ms every fsync of the
coordinator takes that long, as on a loaded disk.
Needs strace for --delay-ms. Run inside a fresh network namespace:
sudo unshare -n python3 ordered_command_delay.py NODE MESH_BIN_DIR [--delay-ms 100]
"""
import argparse
from contextlib import ExitStack
import json
from pathlib import Path
import subprocess as sp
from tempfile import TemporaryDirectory
import time
from urllib.error import HTTPError
from urllib.request import Request, urlopen

from ordered_mesh import main, stop, wait

SCRIPT = '''const one = async () => {
  const from = Date.now();
  let r = await mcp.call('%s', 'shell_exec', {cmd: 'true', run_as_user: 'root'});
  if (r.wait) r = await mcp.tasks.wait(r.wait.args, {timeout_ms: 60000});
  return Date.now() - from;
};
return await Promise.all(Array.from({length: %d}, one));'''


def exercise(root, stack, namespaces, nodes, processes, configs, token, in_node, owner, reader_ready):
    def times(target, count):
        body = dict(jsonrpc='2.0', id=1, method='tools/call', params=dict(
            name='exec', arguments=dict(code=SCRIPT % (target, count), timeout_ms=60000)))
        request = Request('http://127.0.0.1:4300/mcp', json.dumps(body).encode(), {
            'Content-Type': 'application/json', 'Accept': 'application/json, text/event-stream',
            'Authorization': 'Bearer ' + token})
        try:
            with in_node(0), urlopen(request, timeout=90) as reply:
                answer = json.load(reply)['result']['structuredContent']
        except HTTPError as error:
            raise AssertionError((error.code, error.read()[:300])) from error
        return [ms / 1000 for ms in sorted(answer['result'])] if answer['status'] == 'completed' else None

    for target in ('shell:a', 'shell:b'):
        wait(target + ' answers', lambda: times(target, 1))
    member = []
    for _ in range(5):
        time.sleep(1.5)  # the executor is waiting at the coordinator again
        member += times('shell:b', 1)
    print(f'member: {member} s', flush=True)
    assert max(member) < 1, member
    if args.delay_ms:
        tracer = sp.Popen(['strace', '-f', '-qq', '-o', '/dev/null', '-e', 'trace=fsync,fdatasync', '-e',
                           f'inject=fsync,fdatasync:delay_exit={args.delay_ms * 1000}', '-p', str(processes[0][1].pid)])
        stack.callback(stop, tracer)
        time.sleep(2)
        assert tracer.poll() is None, f'strace did not attach: exit {tracer.returncode}'
    for count in (1, 8):
        print(f'coordinator, {count} at once: {times("shell:a", count)} s', flush=True)
        time.sleep(2)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('binary', type=Path)
    parser.add_argument('mesh', type=Path)
    parser.add_argument('--delay-ms', type=int, default=0)
    args = parser.parse_args()
    args.binary, args.mesh = args.binary.resolve(strict=True), args.mesh.resolve(strict=True)
    with TemporaryDirectory(prefix='gptadmin-delay-') as tmp, ExitStack() as resources:
        main(Path(tmp), resources, args.binary, args.mesh, member_recovery=True, update=exercise, third_member=True)
