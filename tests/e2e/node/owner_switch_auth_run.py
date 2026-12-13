#!/usr/bin/env python3
"""Real owner-switch auth regression: active legacy A over retained stale B.

Two real Node processes, no mocks and no fake health:

- nodeS is a legacy writer whose root stores hold the current authority set A.
- nodeT first boots once in writer mode so the Node itself writes an authentic
  auth-continuity slot, then receives a B-only managed token, and finally gets
  the transferred A stores at its config root exactly like the stopped-state
  SCP workaround does. The continuity generation is raised above the transferred
  A records to reproduce the fleet state (stale B, higher generation).
- GREEN regression: in legacy mode the transferred A client keeps executing on
  nodeT's real local executor (file readback proves the physical host), the
  B-only credential is rejected, and both hold across a restart.
- Switching back to writer must refuse the retained slot until resynchronized.

No fixture ever fabricates store bytes for the Node: every store is written by
a real process; only the numeric generation field is raised by the harness.
"""
import argparse
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import tempfile
import time
import urllib.error
import urllib.request


def main():
    if not __debug__:
        raise RuntimeError('assertions must be enabled')
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('binary', type=Path)
    args = parser.parse_args()
    binary = args.binary.resolve(strict=True)
    project = Path(__file__).resolve().parents[3]
    project_tmp = project / '.tmp'
    project_tmp.mkdir(exist_ok=True)
    root = Path(tempfile.mkdtemp(prefix='owner-switch-auth-', dir=project_tmp))
    os.chmod(root, 0o700)
    signer = secrets.token_urlsafe(32)
    nodes = {}

    def build(name, mode, port, extra=None):
        directory = root / name
        directory.mkdir(mode=0o700)
        env = dict(PATH=os.defpath, HOME=str(directory), GPTADMIN_CONFIG_DIR=str(directory), GPTADMIN_ROOT=str(directory),
                   GPTADMIN_ENV_FILE=str(directory / 'absent.env'), GPTADMIN_HUB_HOST='127.0.0.1',
                   GPTADMIN_HUB_PORT=str(port), CTL_TOKEN=secrets.token_urlsafe(32),
                   SHELL_TOKEN=secrets.token_urlsafe(32), OAUTH_CLIENT_SECRET=signer,
                   PUBLIC_ORIGIN='https://owner-switch.test', MCP_RESOURCE='https://owner-switch.test/mcp',
                   GPTADMIN_AUTH_MODE=mode, GPTADMIN_AUTH_SNAPSHOT_MAX_BYTES=str(256 << 10),
                   GPTADMIN_NODE_PEERS='{}', GPTADMIN_MESH_MODE='raft',
                   SHELL_NAME=name, SHELL_IDENTITY_DIR=str(directory),
                   SHELL_SPOOL_DIR=str(directory / 'spool'), SHELL_OUTBOX_DIR=str(directory / 'spool/outbox'),
                   SHELL_DEFAULT_CWD=str(directory), SHELL_DEFAULT_HOME=str(directory),
                   SHELLMCP_MCP_CONFIG=str(directory / 'no-mcp.json'),
                   SHELLMCP_SELF_REPAIR_DISABLE='1', HUB_URL='http://127.0.0.1:1',
                   GPTADMIN_RELAX_AUTH_CHECKS='0')
        env.update(extra or {})
        nodes[name] = {'dir': directory, 'env': env, 'mode': mode,
                       'ctl': env['CTL_TOKEN'], 'url': f'http://127.0.0.1:{port}'}

    import socket
    with socket.socket() as probe:
        probe.bind(('127.0.0.1', 0))
        source_port = probe.getsockname()[1]
    build('nodeS', 'legacy', source_port)
    with socket.socket() as probe:
        probe.bind(('127.0.0.1', 0))
        target_port = probe.getsockname()[1]
    build('nodeT', 'writer', target_port)

    def request(name, path, body=None, token=None, method=None, headers=None):
        headers = dict(headers or {})
        headers.update({'Content-Type': 'application/json', 'Accept': 'application/json'})
        if token:
            headers['Authorization'] = 'Bearer ' + token
        req = urllib.request.Request(nodes[name]['url'] + path, headers=headers,
                                     data=None if body is None else json.dumps(body).encode(), method=method)
        try:
            response = urllib.request.urlopen(req, timeout=20)
        except urllib.error.HTTPError as error:
            response = error
        with response:
            raw = response.read()
            return response.status, json.loads(raw) if raw else None

    def wait_for(fn, timeout=20):
        end = time.monotonic() + timeout
        while time.monotonic() < end:
            try:
                value = fn()
                if value:
                    return value
            except (OSError, urllib.error.URLError, json.JSONDecodeError):
                pass
            time.sleep(.1)
        raise AssertionError('condition timed out; evidence in ' + str(root))

    processes = {}

    def start(name, mode=None, expect_fence=False):
        node = nodes[name]
        if mode:
            node['env']['GPTADMIN_AUTH_MODE'] = mode
        node['log'] = (node['dir'] / ('runtime-' + node['env']['GPTADMIN_AUTH_MODE'] + '.log')).open('ab')
        node['process'] = subprocess.Popen([str(binary)], cwd=node['dir'], env=node['env'],
                                           stdout=node['log'], stderr=node['log'])
        processes[name] = node['process']
        if expect_fence:
            wait_for(lambda: node['process'].poll() is not None or request(name, '/healthz')[0] == 200)
            assert node['process'].poll() not in (None, 0), 'retained writer started after legacy use'
            assert b'retained authority requires fresh snapshot after legacy use' in Path(node['log'].name).read_bytes()
            return
        wait_for(lambda: request(name, '/healthz')[0] == 200)

    def stop(name):
        process = processes.pop(name, None)
        if process and process.poll() is None:
            process.terminate()
            try:
                assert process.wait(timeout=12) == 0
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
                raise
        if node_log_handle := nodes[name].get('log'):
            node_log_handle.close()

    def issue(name, client_id):
        def try_issue():
            code, body = request(name, '/admin/api/mcp/issue-token',
                                 {'client_id': client_id, 'role': 'client', 'access_mode': 'full',
                                  'ttl_days': 7}, nodes[name]['ctl'])
            return body if code == 200 else None
        body = wait_for(lambda: try_issue(), timeout=45)  # raft leader election admits the writer
        return body['access_token']

    def execute_on(name, token, label):
        def raw_call(context=None):
            headers = {'X-GPTAdmin-Context': context} if context else None
            return request(name, '/mcp', {'jsonrpc': '2.0', 'id': 1, 'method': 'tools/call',
                                          'params': {'name': 'exec', 'arguments': {'call': {
                                              'target': 'shell:' + name, 'tool': 'shell_exec',
                                              'args': {'cmd': f'printf "%s\\n" {label} > {label}.txt',
                                                       'timeout': 10}}}}}, token, headers=headers)
        code, response = raw_call()
        structured = response.get('result', {}).get('structuredContent', {})
        context = structured.get('context')
        if code == 200 and structured.get('executed') is False and context:
            # Instruction-context admission: repeat the unexecuted call with context.
            code, response = raw_call(context)
        return code, response

    report = {'ok': False, 'evidence_dir': str(root)}
    try:
        start('nodeS')
        token_a = issue('nodeS', 'current-client-a')

        # nodeT writes its own authentic continuity slot (slot 0, generation 1).
        start('nodeT')
        token_b = issue('nodeT', 'stale-b-only')
        # Realistic client call through the real executor before the transfer.
        code, response = execute_on('nodeT', token_b, 'b-before-transfer')
        assert code == 200 and 'error' not in response and not response['result'].get('isError'), response
        wait_for(lambda: (nodes['nodeT']['dir'] / 'b-before-transfer.txt').exists())
        stop('nodeT')
        stop('nodeS')
        # Raise the retained generation above anything A will ever declare.
        state_path = nodes['nodeT']['dir'] / 'auth-continuity' / 'state.json'
        state = json.loads(state_path.read_text())
        assert state.get('generation') == 1 and state.get('slot') in (0, 1), state
        retained_slot = state['slot']
        state['generation'] = 2596
        state_path.write_text(json.dumps(state, indent=2) + '\n')
        assert (nodes['nodeT']['dir'] / 'auth-continuity' / ('slot-%d' % retained_slot) / 'mcp_tokens_state.json').exists()

        # Stopped-state transfer: copy exactly the current root authority files
        # that exist (optional stores may be absent on a fresh source).
        transferred = []
        for name in ('mcp_tokens_state.json', 'oauth_clients_state.json',
                     'access_profiles_state.json', 'instruction_sets_state.json'):
            source = nodes['nodeS']['dir'] / name
            if source.exists():
                shutil.copyfile(source, nodes['nodeT']['dir'] / name)
                transferred.append(name)
        assert (nodes['nodeT']['dir'] / 'mcp_tokens_state.json').exists()

        # GREEN regression: legacy mode serves transferred A; B-only rejected.
        start('nodeT', mode='legacy')
        code, response = execute_on('nodeT', token_a, 'a-after-transfer')
        assert code == 200 and 'error' not in response and not response['result'].get('isError'), response
        wait_for(lambda: (nodes['nodeT']['dir'] / 'a-after-transfer.txt').exists())
        assert request('nodeT', '/mcp', token=token_b)[0] == 401
        report['legacy_a_works'] = True
        report['legacy_b_rejected'] = True
        stop('nodeT')
        start('nodeT', mode='legacy')
        code, response = execute_on('nodeT', token_a, 'a-after-restart')
        assert code == 200 and 'error' not in response and not response['result'].get('isError'), response
        wait_for(lambda: (nodes['nodeT']['dir'] / 'a-after-restart.txt').exists())
        assert request('nodeT', '/mcp', token=token_b)[0] == 401
        report['legacy_survives_restart'] = True
        stop('nodeT')

        start('nodeT', mode='writer', expect_fence=True)
        report['stale_writer_fenced'] = True
        stop('nodeT')

        # No secrets in any harness artifact.
        for path in root.rglob('*'):
            if path.is_file() and path.name.startswith('runtime-'):
                raw = path.read_bytes()
                for value in (token_a, token_b, signer, nodes['nodeS']['ctl'], nodes['nodeT']['ctl']):
                    assert value.encode() not in raw, 'secret leaked into runtime log'
        report['ok'] = True
        (root / 'report.json').write_text(json.dumps(report, indent=2) + '\n')
        print(json.dumps(report))
    finally:
        for name in list(processes):
            stop(name)


if __name__ == '__main__':
    main()
