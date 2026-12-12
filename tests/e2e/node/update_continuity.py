"""Exercise the installed Linux socket handoff with real clients and kernel budgets."""
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import sys
import tempfile
from threading import Event
import time
from types import SimpleNamespace

from topology_fixture import Hub

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / 'scripts'))
import gptadmin_node_manage as node
from live_canary_native import exact_stdout


def rpc(hub, seq, tool, code):
    args = {'code': code}
    request = {'jsonrpc': '2.0', 'id': seq, 'method': 'tools/call', 'params': {'name': tool, 'arguments': args}}
    payload = hub.api('/mcp', request)
    detail = payload.get('result', {}).get('structuredContent') or {}
    if detail.get('executed') is False and (detail.get('error') or {}).get('code') == 'instructions_required':
        args['context'] = detail['context']
        payload = hub.api('/mcp', request)
    assert payload['id'] == seq and not payload['result'].get('isError'), str(payload)[:300]
    answer = payload['result']['structuredContent']
    assert 'result' in answer, str(answer)[:550]
    return answer['result']


def traffic(hub, started, done):
    count, longest = 0, 0
    while not done.is_set():
        marker = secrets.token_hex(12)
        before = time.monotonic()
        assert rpc(hub, count, 'ro', 'return ' + json.dumps(marker)) == marker
        longest = max(longest, time.monotonic() - before)
        count += 1
        started.set()
        done.wait(.025)
    return count, longest


def verify(hub, unit):
    pid = subprocess.check_output(['systemctl', 'show', unit, '-p', 'MainPID', '--value'], text=True).strip()
    group = Path(f'/proc/{pid}/cgroup').read_text().strip().removeprefix('0::')
    root = Path('/sys/fs/cgroup') / group.lstrip('/')
    limit = (root / 'memory.max').read_text().strip()
    assert limit == str(1 << 30), (group, limit)
    assert (root / 'memory.swap.max').read_text().strip() == '0'
    cmd = json.dumps({'cmd': 'cat /proc/self/cgroup', 'run_as_user': 'root'})
    worker = exact_stdout(rpc(hub, 1, 'exec', f'return await mcp.call("shell:{hub.name}","shell_exec",{cmd})'))
    assert worker.strip() == '0::' + str(Path(group).with_name('work')), worker
    print('verified:', pid, group, limit, 'bytes; command in sibling cgroup', flush=True)
    return pid


def run(package):
    assert os.geteuid() == 0 and sys.platform == 'linux' and __debug__
    with tempfile.TemporaryDirectory(prefix='node-switch-') as tmp, ExitStack() as stack:
        root = Path(tmp)
        name = 'switch-' + secrets.token_hex(6)
        unit = f'gptadmin-node@{name}.service'
        service = Path('/run/systemd/system') / unit
        layout = node.Layout(root / 'opt', root / 'state', root / 'config', service)
        layout.versions_root().mkdir(parents=True)
        layout.state('primary').mkdir(parents=True)
        layout.config(name).mkdir(parents=True)
        blue = layout.versions_root() / 'blue'
        manifest = node.verify_and_extract(package, 'amd64', blue)
        sha = manifest['git_commit']
        layout.current_link().symlink_to(blue)
        hub = Hub(stack, root, name, blue / 'bin/gptadmin-node')
        hub.env['MCP_RELAY_AGENT_TOKEN'] = secrets.token_hex(32)
        hub.env['GPTADMIN_HUB_PORT'] = hub.origin.rsplit(':', 1)[1]
        node.write_env_file(layout.env_file(name), hub.env)
        runner = node.Runner()
        sock = node.socket_unit_path(name)
        drop = sock.parent / (unit + '.d')
        assert not any(p.exists() for p in (sock, service, drop))
        try:
            node.write_unit_template(layout)
            node.install_node_socket_activation(runner, name, hub.env)
            node.systemctl(runner, 'start', unit)
            node.wait_healthy(hub.origin, sha)
            pid = verify(hub, unit)
            for direction in ('upgrade', 'rollback'):
                stage = root / direction
                if direction == 'upgrade':
                    shutil.copytree(blue, stage)
                started, done = Event(), Event()
                with ThreadPoolExecutor(max_workers=4) as pool:
                    polls = [pool.submit(hub.api, path + '?timeout=45', token=hub.env[key])
                             for path, key in [('/queue/idle', 'SHELL_TOKEN'),
                                               ('/mcp-relay/poll/idle', 'MCP_RELAY_AGENT_TOKEN')]]
                    clients = [pool.submit(traffic, hub, started, done) for _ in range(2)]
                    try:
                        if not started.wait(10):
                            clients[0].result(timeout=1)
                            raise AssertionError('no successful requests before switching')
                        for poll in polls:
                            if poll.done():
                                raise AssertionError(('expected an outstanding poll', poll.result()))
                        if direction == 'upgrade':
                            result = node.update_socket_controller(layout, runner, name=name, staging=stage,
                                manifest=manifest, env=hub.env, token=hub.owner, expected_revision=sha)
                            assert result['ok'] and result['mode'] == 'socket'
                        else:
                            node.cmd_rollback(SimpleNamespace(name=name, to='blue'), layout, runner)
                            assert layout.current_link().resolve() == blue
                            receipt = json.loads(layout.release_receipt().read_text())
                            assert receipt['phase'] == 'committed' and receipt['target_dir'] == 'blue', receipt['target_dir']
                        successor = verify(hub, unit)
                        assert successor != pid
                        pid = successor
                        for poll in polls:
                            assert not poll.result(timeout=2).get('job_id')
                    finally:
                        done.set()
                    for client in clients:
                        count, longest = client.result()
                        assert count >= 2 and longest < 15, (count, longest)
                        print(direction, count, 'MCP responses; max latency', round(longest, 3), flush=True)
            node.remove_node_socket_activation(runner, name, hub.env)
            assert not any(path.exists() for path in node.node_socket_files(name, hub.env))
        finally:
            node.systemctl(runner, 'stop', sock.name, unit, check=False)
            service.unlink(missing_ok=True)
            sock.unlink(missing_ok=True)
            if drop.exists():
                (drop / 'zzzzzz-node-socket.conf').unlink(missing_ok=True)
                drop.rmdir()
            node.systemctl(runner, 'daemon-reload')


if __name__ == '__main__':
    run(Path(sys.argv[1]).resolve())
