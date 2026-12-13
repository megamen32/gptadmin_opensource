#!/usr/bin/env python3
"""Run inside an isolated container: sample a real service and exercise MCP."""
import base64
import hashlib
import hmac
import json
import os
from pathlib import Path
import subprocess
import sys
import threading
import time
import urllib.request


def summarize(samples):
    if not samples:
        raise ValueError("no RSS samples")
    return {"samples": len(samples), "process_peak_kib": max(x for x, _ in samples),
            "children_peak_kib": max(y for _, y in samples),
            "tree_peak_kib": max(x + y for x, y in samples)}


def tree_rss(root):
    processes = {}
    for path in Path('/proc').iterdir():
        if not path.name.isdigit():
            continue
        try:
            status = (path / 'status').read_text().splitlines()
            fields = dict(line.split(':', 1) for line in status if ':' in line)
            processes[int(path.name)] = (int(fields['PPid']), int(fields.get('VmRSS', '0 kB').split()[0]))
        except (OSError, KeyError, ValueError):
            continue
    descendants = {root}
    while True:
        expanded = descendants | {pid for pid, (parent, _) in processes.items() if parent in descendants}
        if expanded == descendants:
            break
        descendants = expanded
    return processes.get(root, (0, 0))[1], sum(processes[pid][1] for pid in descendants - {root} if pid in processes)


def token(secret, origin):
    def encode(data):
        return base64.urlsafe_b64encode(data).rstrip(b'=').decode()
    now = int(time.time())
    header = encode(json.dumps({'alg': 'HS256', 'typ': 'JWT'}, separators=(',', ':')).encode())
    claims = {'sub': 'benchmark', 'client_id': 'benchmark', 'scope': 'gptadmin.read gptadmin.exec',
              'access_mode': 'full', 'aud': origin, 'resource': origin, 'iat': now, 'exp': now + 3600,
              'kid': 'gptadmin-hs256-v1'}
    body = header + '.' + encode(json.dumps(claims, separators=(',', ':')).encode())
    return body + '.' + encode(hmac.new(secret.encode(), body.encode(), hashlib.sha256).digest())


def rpc(origin, bearer, method, params):
    body = json.dumps({'jsonrpc': '2.0', 'id': 1, 'method': method, 'params': params}).encode()
    req = urllib.request.Request(origin + '/mcp', data=body, headers={'Authorization': 'Bearer ' + bearer,
        'Content-Type': 'application/json', 'Accept': 'application/json, text/event-stream',
        'MCP-Protocol-Version': '2025-03-26'})
    with urllib.request.urlopen(req, timeout=10) as response:
        raw = response.read().decode()
    if raw.startswith('event:') or '\ndata:' in raw:
        raw = '\n'.join(line[5:].strip() for line in raw.splitlines() if line.startswith('data:'))
    result = json.loads(raw)
    if 'error' in result or result.get('result', {}).get('isError'):
        raise RuntimeError(str(result)[:600])
    return result


def run(component, seconds):
    origin = 'http://127.0.0.1:19091'
    secret = 'disposable-benchmark-secret-not-for-production'
    env = {'PATH': '/usr/bin:/bin', 'HOME': '/tmp', 'GPTADMIN_ROOT': '/tmp/bench',
           'GPTADMIN_CONFIG_DIR': '/tmp/bench/config', 'GPTADMIN_HUB_HOST': '127.0.0.1',
           'GPTADMIN_HUB_PORT': '19091', 'SHELL_HOST': '127.0.0.1',
           'SHELL_PORT': '19091' if component == 'shell' else '0', 'SHELL_TOKEN': secret,
           'SHELLMCP_QUEUE': '0', 'SHELL_DEFAULT_USER': 'root', 'SHELL_DEFAULT_CWD': '/tmp/bench',
           'SHELL_IDENTITY_DIR': '/tmp/bench/config', 'SHELL_SPOOL_DIR': '/tmp/bench/spool',
           'GPTADMIN_INSTRUCTION_CONTEXT_REQUIRED': '0', 'GPTADMIN_DISABLE_LHC': '1',
           'PUBLIC_ORIGIN': origin, 'MCP_RESOURCE': origin, 'OAUTH_CLIENT_SECRET': secret}
    Path('/tmp/bench/config').mkdir(parents=True, exist_ok=True)
    bearer = secret if component == 'shell' else token(secret, origin)
    init = {'protocolVersion': '2025-03-26', 'capabilities': {}, 'clientInfo': {'name': 'benchmark', 'version': '1'}}
    samples = {'startup': [], 'idle': [], 'load': []}
    phase = ['startup']
    stop = threading.Event()
    with open('/tmp/bench/runtime.log', 'wb') as log:
        process = subprocess.Popen(['/bench/' + component], env=env, cwd='/tmp/bench', stdout=log, stderr=log)
        def sample():
            while not stop.is_set():
                samples[phase[0]].append(tree_rss(process.pid))
                stop.wait(0.1)
        thread = threading.Thread(target=sample, daemon=True)
        thread.start()
        try:
            deadline = time.monotonic() + 30
            while True:
                if process.poll() is not None:
                    raise RuntimeError('service exited at startup: ' + Path('/tmp/bench/runtime.log').read_text()[-2000:])
                try:
                    rpc(origin, bearer, 'initialize', init)
                    break
                except (OSError, ValueError):
                    if time.monotonic() >= deadline:
                        raise
                    time.sleep(0.1)
            phase[0] = 'idle'
            time.sleep(5)
            phase[0] = 'load'
            success = errors = 0
            first_error = ''
            started = time.monotonic()
            end = started + seconds
            while time.monotonic() < end:
                try:
                    name = 'shell_exec' if component == 'shell' else 'exec'
                    args = {'cmd': 'printf benchmark_ok', 'timeout': 5} if component == 'shell' else {'code': "return 'benchmark_ok';"}
                    response = rpc(origin, bearer, 'tools/call', {'name': name, 'arguments': args})
                    if 'benchmark_ok' not in json.dumps(response):
                        raise RuntimeError(str(response)[:600])
                    success += 1
                except Exception as exc:
                    errors += 1
                    first_error = first_error or str(exc)
            elapsed = time.monotonic() - started
            stop.set()
            thread.join()
            result = {'component': component, 'seconds': seconds, 'elapsed_seconds': round(elapsed, 3), 'successful_calls': success,
                      'errors': errors, 'first_error': first_error,
                      'rss': {key: summarize(value) for key, value in samples.items()},
                      'cpu_max': Path('/sys/fs/cgroup/cpu.max').read_text().strip(),
                      'memory_max': Path('/sys/fs/cgroup/memory.max').read_text().strip(),
                      'memory_peak_bytes': int(Path('/sys/fs/cgroup/memory.peak').read_text()),
                      'memory_events': Path('/sys/fs/cgroup/memory.events').read_text().strip()}
            print(json.dumps(result, sort_keys=True), flush=True)
            if not success or errors:
                raise RuntimeError('benchmark had failed MCP calls')
        finally:
            stop.set()
            thread.join()
            process.terminate()
            try:
                process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()


if __name__ == '__main__':
    run(sys.argv[1], int(sys.argv[2]))
