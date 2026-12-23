#!/usr/bin/env python3
"""Real static peer routing: B owns the job even when ingress A disappears."""
import argparse
import hashlib
import shlex
import json
import os
from pathlib import Path
import secrets
import socket
import socketserver
import select
import ssl
import threading
import subprocess
import tempfile
import time
import urllib.error
import urllib.request
import urllib.parse


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('binary', type=Path)
    parser.add_argument('--protocol', choices=('rest', 'mcp', 'both'), default='both')
    parser.add_argument('--legacy-probe', type=Path, help='optional preserved probe expected to fail peer receipt reads')
    parser.add_argument('--file-share', action='store_true', help='probe remote file sharing over MCP')
    parser.add_argument('--share-bytes', type=int, default=4096)
    parser.add_argument('--share-copy', action='store_true')
    parser.add_argument('--archive-reconnect', action='store_true',
                        help='scoped synthetic 13-member archive across sender restart')
    args = parser.parse_args()
    if args.archive_reconnect and (args.protocol != 'mcp' or args.file_share or args.share_copy):
        parser.error('--archive-reconnect requires --protocol mcp and no other file-share scenario')
    for protocol in (('rest', 'mcp') if args.protocol == 'both' else (args.protocol,)):
        run_canary(args.binary.resolve(), protocol, args.legacy_probe, args.file_share or args.archive_reconnect, args.share_bytes, args.share_copy, args.archive_reconnect)


def run_canary(binary, protocol, legacy_probe=None, file_share=False, share_bytes=4096, share_copy=False, archive_reconnect=False):
    project = Path(__file__).resolve().parents[3]
    root = Path(tempfile.mkdtemp(prefix='node-peer-canary-', dir=project / '.tmp'))
    token = secrets.token_urlsafe(32)
    owner_token = token
    signer = secrets.token_urlsafe(32)
    nodes = {}
    # Keep both ports reserved while assigning the independent proxy ports.
    for name in ('nodeA', 'nodeB'):
        sock = socket.socket()
        sock.bind(('127.0.0.1', 0))
        directory = root / name
        directory.mkdir()
        nodes[name] = dict(directory=directory, port=sock.getsockname()[1], reservation=sock)
    for node in nodes.values():
        node['origin'] = f'http://127.0.0.1:{node["port"]}'

    versions = {}
    proxy = None
    ingress = None
    peer_route = nodes['nodeB']['origin']
    peer_origin = peer_route

    def request(name, path, body=None, authenticated=True):
        headers = {'Content-Type': 'application/json'}
        if path == '/mcp' and name in versions:
            headers['MCP-Protocol-Version'] = versions[name]
            headers['Mcp-Method'] = body['method']
            if body['method'] == 'tools/call':
                headers['Mcp-Name'] = body['params']['name']
        if authenticated:
            headers['Authorization'] = 'Bearer ' + token
        req = urllib.request.Request(nodes[name]['origin'] + path, headers=headers,
                                     data=None if body is None else json.dumps(body).encode())
        with urllib.request.urlopen(req, timeout=120 if share_copy else 20) as response:
            return None if response.status == 204 else json.load(response)

    def initialize(name):
        response = request(name, '/mcp', {'jsonrpc': '2.0', 'id': 1, 'method': 'initialize',
            'params': {'protocolVersion': '2025-03-26', 'capabilities': {},
                       'clientInfo': {'name': 'node-peer-canary', 'version': '1'}}})
        assert 'result' in response, response
        versions[name] = response['result']['protocolVersion']
        request(name, '/mcp', {'jsonrpc': '2.0', 'method': 'notifications/initialized'})

    def mcp_tool(name, tool, arguments, authenticated=True, expect_error=False):
        response = request(name, '/mcp', {'jsonrpc': '2.0', 'id': 2, 'method': 'tools/call',
            'params': {'name': tool, 'arguments': arguments}}, authenticated)
        assert 'error' not in response, response
        result = response['result']
        if file_share and result.get('isError'):
            detail = result.get('structuredContent', {})
            error = detail.get('error')
            if isinstance(error, dict) and error.get('code') == 'instructions_required' and 'context' not in arguments:
                return mcp_tool(name, tool, {**arguments, 'context': detail['context']}, authenticated, expect_error)
            if expect_error:
                return detail
            raise AssertionError((tool, error.get('message', 'call failed') if isinstance(error, dict) else error))
        assert not result.get('isError'), result
        payload = dict(result['structuredContent'])
        payload.update({key: value for key, value in result.get('_meta', {}).items()
                        if key in ('owner_target', 'owner_endpoint')})
        return payload

    def call(name, body, authenticated=True):
        return request(name, '/mcp-relay/call', {**body, 'detail': 'full'}, authenticated)

    def get_receipt(name, job_id, owner_target=None):
        if protocol == 'mcp':
            arguments = {'id': job_id, 'detail': 'full'}
            if owner_target:
                arguments['owner_target'] = owner_target
            return mcp_tool(name, 'job', arguments)
        return request(name, '/mcp-relay/job/' + job_id)

    def stop(node):
        proc = node.get('proc')
        if proc is not None and proc.poll() is None:
            proc.terminate()
            try:
                code = proc.wait(timeout=12)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
                raise AssertionError('node did not stop after SIGTERM')
            assert code == 0, f'node shutdown exit {code}'

    try:
        if protocol == 'mcp':
            certificate, key = root / 'peer.crt', root / 'peer.key'
            subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1',
                '-subj', '/CN=peer-route.test', '-addext', 'subjectAltName=DNS:peer-route.test,DNS:peer-auth.example,IP:127.0.0.1',
                '-keyout', str(key), '-out', str(certificate)], check=True, capture_output=True)
            tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            tls.load_cert_chain(certificate, key)
            class TLSForward(socketserver.BaseRequestHandler):
                def handle(self):
                    try:
                        with tls.wrap_socket(self.request, server_side=True) as client, \
                                socket.create_connection(('127.0.0.1', self.server.upstream_port), timeout=3) as upstream:
                            while True:
                                ready, _, _ = select.select([client, upstream], [], [], 10)
                                if client.pending() and client not in ready:
                                    ready.append(client)
                                if not ready:
                                    return
                                for source in ready:
                                    data = source.recv(65536)
                                    if not data:
                                        return
                                    if self.server.record_ranges:
                                        if source is client and data.startswith(b'GET /_file-share/'):
                                            for header in data.split(b'\r\n'):
                                                if header.lower().startswith(b'range:'):
                                                    self.server.requests.append(header.split(b':', 1)[1].strip().decode('ascii'))
                                        if source is upstream and data.startswith(b'HTTP/1.1 206 '):
                                            head = data.split(b'\r\n\r\n', 1)[0]
                                            fields = dict(line.lower().split(b':', 1) for line in head.split(b'\r\n')[1:] if b':' in line)
                                            self.server.ranges.append((fields[b'content-range'].strip().decode('ascii'),
                                                                       int(fields[b'content-length'])))
                                    (upstream if source is client else client).sendall(data)
                                    if source is upstream and self.server.cut_after:
                                        self.server.sent += len(data)
                                        if self.server.sent >= self.server.cut_after:
                                            self.server.cut_after = 0
                                            return
                    except (OSError, ssl.SSLError):
                        pass
            proxy = socketserver.ThreadingTCPServer(('127.0.0.1', 0), TLSForward)
            proxy.upstream_port = nodes['nodeB']['port']
            proxy.cut_after = proxy.sent = 0
            proxy.record_ranges = False
            proxy.requests, proxy.ranges = [], []
            if file_share:
                ingress = socketserver.ThreadingTCPServer(('127.0.0.1', 0), TLSForward)
                ingress.daemon_threads = True
                ingress.upstream_port = nodes['nodeA']['port']
                ingress.cut_after = ingress.sent = 0
                ingress.record_ranges = False
                ingress_origin = f'https://127.0.0.1:{ingress.server_address[1]}'
                threading.Thread(target=ingress.serve_forever, daemon=True).start()
            proxy.daemon_threads = True
            threading.Thread(target=proxy.serve_forever, daemon=True).start()
            peer_origin = f'https://peer-route.test:{proxy.server_address[1]}'
            peer_route = {'url': peer_origin, 'connect_to': '127.0.0.1'}
        for name, node in nodes.items():
            directory = node['directory']
            env = dict(os.environ, GPTADMIN_CONFIG_DIR=str(directory), GPTADMIN_ROOT=str(directory),
                       GPTADMIN_ENV_FILE=str(directory / 'absent.env'), GPTADMIN_HUB_HOST='127.0.0.1',
                       GPTADMIN_HUB_PORT=str(node['port']), CTL_TOKEN=token,
                       SHELL_TOKEN=secrets.token_urlsafe(32), OAUTH_CLIENT_SECRET=secrets.token_urlsafe(32),
                       PUBLIC_ORIGIN=node['origin'], SHELL_NAME=name, SHELL_IDENTITY_DIR=str(directory),
                       SHELL_SPOOL_DIR=str(directory / 'spool'),
                       SHELL_OUTBOX_DIR=str(directory / 'spool/outbox'),
                       SHELL_DEFAULT_CWD=str(directory), SHELL_DEFAULT_HOME=str(directory),
                       SHELLMCP_MCP_CONFIG=str(directory / 'no-child-mcp.json'),
                       HUB_URL='http://127.0.0.1:1', SHELLMCP_SELF_REPAIR_DISABLE='1',
                       GPTADMIN_NODE_PEERS=json.dumps({'shell:nodeB': peer_route} if name == 'nodeA' else {}))
            if protocol == 'mcp':
                source_id = ''
                if name == 'nodeB':
                    # This static peer pins the snapshot writer by executor identity.
                    identity_file = nodes['nodeA']['directory'] / 'shellmcp_identity.json'
                    deadline = time.monotonic() + 15
                    while not identity_file.exists() and time.monotonic() < deadline:
                        if nodes['nodeA']['proc'].poll() is not None:
                            raise AssertionError(f'nodeA exited; see {identity_file.parent / "runtime.log"}')
                        time.sleep(.05)
                    assert identity_file.exists(), 'nodeA did not publish its executor identity'
                    source_id = json.loads(identity_file.read_text())['server_id']
                env.update(SSL_CERT_FILE=str(certificate), GPTADMIN_AUTH_MODE='writer' if name == 'nodeA' else 'reader',
                           GPTADMIN_AUTH_SOURCE_ID=source_id, OAUTH_CLIENT_SECRET=signer,
                           PUBLIC_ORIGIN='https://peer-auth.example', MCP_RESOURCE='https://peer-auth.example/mcp')
            if file_share:
                # Root-boundary checks need an explicitly scoped client, not owner access.
                env['HUB_PUBLIC_URL'] = ingress_origin
            node['env'] = env
            node['log'] = (directory / 'runtime.log').open('w')
            node['reservation'].close()
            node['proc'] = subprocess.Popen([str(binary)], cwd=directory, env=env,
                                            stdout=node['log'], stderr=node['log'])
        if protocol == 'mcp':
            for name, node in nodes.items():
                deadline = time.monotonic() + 15
                while time.monotonic() < deadline:
                    if node['proc'].poll() is not None:
                        raise AssertionError(f'{name} exited; see {node["directory"] / "runtime.log"}')
                    try:
                        request(name, '/healthz')
                        break
                    except (urllib.error.URLError, TimeoutError, ConnectionResetError):
                        time.sleep(.05)
                else:
                    raise AssertionError('node health unavailable before auth sync')
            if file_share:
                profile = {'name': 'Peer file scope', 'access_mode': 'full', 'approval_mode': 'bounded_autonomous',
                           'allowed_targets': ['*'], 'allowed_tools': ['*'],
                           'read_roots': [str(nodes['nodeB']['directory'])], 'write_roots': [str(nodes['nodeB']['directory'])]}
                headers = {'Authorization': 'Bearer ' + token, 'Content-Type': 'application/json', 'If-Match': '*'}
                req = urllib.request.Request(nodes['nodeA']['origin'] + '/admin/api/access-profiles/peer-file-scope',
                                             data=json.dumps(profile).encode(), headers=headers, method='PUT')
                with urllib.request.urlopen(req) as response:
                    assert response.status == 200
            managed = request('nodeA', '/admin/api/mcp/issue-token',
                {'client_id': 'peer-receipt-canary', 'role': 'client', 'access_mode': 'full', 'ttl_days': 7,
                 **({'profile_id': 'peer-file-scope'} if file_share else {})})
            assert managed['role'] == 'client'
            snapshot = request('nodeA', '/admin/api/auth-snapshot/export', {})
            try:
                ack = request('nodeB', '/admin/api/auth-snapshot/apply', snapshot)
            except urllib.error.HTTPError as error:
                raise AssertionError(f'auth snapshot apply: HTTP {error.code}: {error.read().decode()}') from error
            assert ack['generation'] == snapshot['generation']
            state = json.loads((nodes['nodeB']['directory'] / 'auth-continuity/state.json').read_text())
            assert state['read_only'] and state['writer_id'] == ack['writer_id'] == source_id
        stream_versions = {}
        for name, node in nodes.items():
            deadline = time.monotonic() + 20
            while time.monotonic() < deadline:
                if node['proc'].poll() is not None:
                    raise AssertionError(f'{name} exited; see {node["directory"] / "runtime.log"}')
                try:
                    inventory = request(name, '/servers?detail=full' if share_copy else '/servers')
                    row = next((x for x in inventory['servers'] if x['name'] == name and x['status'] == 'online'), None)
                    if row is not None:
                        stream_versions[name] = row.get('meta', {}).get('file_stream_version')
                        break
                except (urllib.error.URLError, TimeoutError, ConnectionResetError):
                    pass
                time.sleep(.1)
            else:
                raise AssertionError(f'{name} executor not ready')
        identities = [json.loads((node['directory'] / 'shellmcp_identity.json').read_text()) for node in nodes.values()]
        assert identities[0]['server_id'] != identities[1]['server_id'], 'nodes share an executor identity'
        assert identities[0]['public_key'] != identities[1]['public_key'], 'nodes share an executor key'
        if protocol == 'mcp':
            token = managed['access_token']
            assert token != owner_token
        for name in nodes:
            # The original caller must receive the current instructions from
            # each independently authorizing endpoint before it can write.
            initialize(name)
            request(name, '/mcp-relay/servers')
        if protocol == 'mcp':
            tools = request('nodeA', '/mcp', {'jsonrpc': '2.0', 'id': 3, 'method': 'tools/list'})['result']['tools']
            job_schema = next(tool['inputSchema'] for tool in tools if tool['name'] == 'job')
            assert 'owner_target' in job_schema['properties']
        if file_share:
            discovery = mcp_tool('nodeA', 'discover', {'query': 'download link'})
            assert discovery.get('files', {}).get('tool') == 'file_share', 'discover omitted the file tool'
            search = mcp_tool('nodeA', 'search', {'query': 'share file', 'target': 'hub'})
            assert '"file_share"' in json.dumps(search), 'search omitted the file tool'
            schema = mcp_tool('nodeA', 'schema', {'target': 'hub', 'tool': 'file_share'})
            assert 'download_url' in json.dumps(schema) and 'upload_url' in json.dumps(schema), 'schema omitted actions'
            sandbox = root / 'curl-client'
            sandbox.mkdir()
            local = sandbox / 'share.bin'
            def digest(path):
                result = hashlib.sha256()
                with path.open('rb') as file:
                    for chunk in iter(lambda: file.read(1 << 20), b''):
                        result.update(chunk)
                return result.hexdigest()

            with local.open('wb') as file:
                remaining = share_bytes
                while remaining:
                    chunk = secrets.token_bytes(min(1 << 20, remaining))
                    file.write(chunk)
                    remaining -= len(chunk)
            expected = digest(local)
            remote = nodes['nodeB']['directory'] / local.name
            curl = ['curl', '--disable', '--silent', '--show-error', '--noproxy', '*',
                    '--cacert', str(certificate)]
            ingress_status = Path(f'/proc/{nodes["nodeA"]["proc"].pid}/status')

            def rss(key):
                return int(next(line.split()[1] for line in ingress_status.read_text().splitlines()
                                if line.startswith(key + ':')))

            def check_missing(link):
                status = subprocess.run(curl + ['--head', '-o', '/dev/null', '-w', '%{http_code}', link],
                                        cwd=sandbox, capture_output=True, timeout=30, check=True)
                assert status.stdout in (b'404', b'410'), status.stdout

            if archive_reconnect:
                from peer_archive_reconnect import exercise

                def restart_sender():
                    node = nodes['nodeB']
                    assert node['proc'].poll() == 0, 'old sender did not stop cleanly'
                    versions.pop('nodeB', None)
                    node['proc'] = subprocess.Popen([str(binary)], cwd=node['directory'],
                                                    env=node['env'], stdout=node['log'], stderr=node['log'])
                    deadline = time.monotonic() + 20
                    while time.monotonic() < deadline:
                        assert node['proc'].poll() is None, 'restarted sender exited'
                        try:
                            request('nodeB', '/healthz')
                            inventory = request('nodeB', '/mcp-relay/servers?query=nodeB&status=online')
                            if any(row.get('name') == 'nodeB' and row.get('state') == 'online'
                                   for row in inventory['servers']):
                                break
                        except urllib.error.HTTPError as error:
                            # A real authorization denial is not a readiness delay.
                            if error.code not in (502, 503):
                                raise
                        except (urllib.error.URLError, TimeoutError, ConnectionResetError):
                            pass
                        time.sleep(.1)
                    else:
                        raise AssertionError('restarted sender did not become ready')
                    identity = json.loads((node['directory'] / 'shellmcp_identity.json').read_text())
                    assert all(identity[key] == identities[1][key] for key in ('server_id', 'public_key')), 'sender identity changed'
                    initialize('nodeB')

                exercise(nodes['nodeB']['directory'], sandbox, curl,
                         lambda args, **kw: mcp_tool('nodeA', 'file_share', args, **kw),
                         lambda: stop(nodes['nodeB']), restart_sender, ingress_origin, check_missing)
                return

            baseline = rss('VmRSS')
            for action in ('upload_url', 'download_url'):
                grant = mcp_tool('nodeA', 'file_share', {
                    'action': action, 'target': 'file:nodeB', 'path': str(remote)})
                if 'url' not in grant or 'next_step' not in grant:
                    raise AssertionError(f"{action}: {grant.get('error')!r}")
                url = urllib.parse.urlsplit(grant['url'])
                assert f'{url.scheme}://{url.netloc}' == ingress_origin
                argv = shlex.split(grant['next_step'])
                assert argv[0] == 'curl' and grant['url'] in argv
                check_missing(grant['url'] + 'x')
                started = time.monotonic()
                offset = 0
                opts = []
                if share_bytes >= 8 << 20:
                    with subprocess.Popen(curl + ['--limit-rate', '96M'] + argv[1:],
                                          cwd=sandbox, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL) as first:
                        deadline = time.monotonic() + 90
                        while first.poll() is None and time.monotonic() < deadline:
                            if action == 'upload_url':
                                partials = list(remote.parent.glob('.gptadmin-upload-*'))
                                staged = max((item.stat().st_size for item in partials if item.exists()), default=0)
                            else:
                                staged = local.stat().st_size if local.exists() else 0
                            if staged >= share_bytes // 2:
                                first.terminate()
                                break
                            time.sleep(.05)
                        assert first.wait(timeout=10) != 0, f'{action}: transfer did not interrupt'
                    if action == 'upload_url':
                        deadline = time.monotonic() + 10
                        while True:
                            head = subprocess.run(curl + ['--head', '-w', '\n%{http_code}', grant['url']],
                                                  cwd=sandbox, capture_output=True, timeout=10)
                            assert head.returncode == 0, f'upload HEAD: curl exit {head.returncode}'
                            headers, code = head.stdout.rsplit(b'\n', 1)
                            if code == b'200':
                                break
                            assert code == b'409' and time.monotonic() < deadline, f'upload HEAD HTTP {code!r}'
                            time.sleep(.1)
                        offset = int(next(line.split(b':', 1)[1] for line in headers.splitlines()
                                          if line.lower().startswith(b'upload-offset:')))
                        assert not remote.exists(), 'interrupted upload was published'
                        opts = ['-C', str(offset)]
                    else:
                        offset = local.stat().st_size
                    assert 0 < offset < share_bytes, f'{action}: invalid offset {offset}'
                proc = subprocess.run(curl + opts + argv[1:], cwd=sandbox, capture_output=True, timeout=120)
                assert proc.returncode == 0, f'{action}: curl exit {proc.returncode}'
                duration = time.monotonic() - started
                if action == 'upload_url':
                    assert digest(remote) == expected
                    assert json.loads(proc.stdout)['sha256'] == expected
                    local.unlink()
                else:
                    assert digest(local) == expected
                print(json.dumps({'action': action, 'bytes': share_bytes, 'resume_offset': offset,
                                  'sha256': expected, 'elapsed_seconds': round(duration, 3),
                                  'MB_per_second': round(share_bytes / duration / 1e6, 2),
                                  'hub_baseline_kib': baseline, 'hub_peak_kib': max(baseline, rss('VmHWM'))}), flush=True)
                mcp_tool('nodeA', 'file_share', {'action': 'revoke', 'id': grant['id']})
                check_missing(grant['url'])

            outside = mcp_tool('nodeA', 'file_share', {
                'action': 'upload_url', 'target': 'file:nodeB', 'path': str(sandbox / 'denied.bin')}, expect_error=True)
            assert 'url' not in outside and outside.get('error'), 'outside roots unexpectedly permitted'
            expired = mcp_tool('nodeA', 'file_share', {
                'action': 'download_url', 'target': 'file:nodeB', 'path': str(remote), 'ttl_seconds': 1})
            assert expired.get('url'), f"expiry fixture was not admitted: {expired.get('error')!r}"
            time.sleep(1.2)
            check_missing(expired['url'])
            small = remote.with_name('single.bin')
            small.write_bytes(b'one completion')
            single = mcp_tool('nodeA', 'file_share', {
                'action': 'download_url', 'target': 'file:nodeB', 'path': str(small), 'single_use': True, 'hash': True})
            assert single.get('sha256') == digest(small)
            received = subprocess.run(curl + ['--fail', single['url']], capture_output=True, timeout=30, check=True)
            assert received.stdout == small.read_bytes()
            check_missing(single['url'])
            print('Remote upload/download, outside-root denial, expiry and single-use verified', flush=True)
            if share_copy:
                assert stream_versions == {'nodeA': 1, 'nodeB': 1}, stream_versions
                copied = nodes['nodeA']['directory'] / 'copied.bin'
                started = time.monotonic()
                copy_args = {
                    'source': 'file:nodeB', 'destination': 'file:nodeA',
                    'source_path': str(remote), 'destination_path': str(copied)}
                offset = 0
                if share_bytes >= 8 << 20:
                    proxy.sent = 0
                    proxy.record_ranges = True
                    proxy.cut_after = share_bytes // 2
                    partial = mcp_tool('nodeA', 'fleet_transfer', copy_args)
                    assert partial.get('path') == 'node_stream' and partial.get('status') == 'interrupted', partial
                    offset = partial['received']
                    assert 0 < offset < share_bytes, offset
                    assert not copied.exists(), 'partial copy was published'
                    copy_args['resume_id'] = partial['resume_id']
                receipt = mcp_tool('nodeA', 'fleet_transfer', copy_args)
                assert receipt.get('path') == 'node_stream', {
                    'path': receipt.get('path'), 'error': receipt.get('error'), 'advertised': stream_versions}
                assert receipt.get('verified') and copied.stat().st_size == share_bytes
                assert digest(copied) == expected == receipt.get('sha256')
                if offset:
                    assert proxy.requests[-1] == f'bytes={offset}-{share_bytes - 1}', proxy.requests
                    assert proxy.ranges[-1] == (f'bytes {offset}-{share_bytes - 1}/{share_bytes}',
                                                share_bytes - offset), proxy.ranges
                    proxy.record_ranges = False
                elapsed = time.monotonic() - started
                print(json.dumps({'action':'fleet_transfer','bytes':share_bytes,
                                  'elapsed_seconds':round(elapsed, 3), 'resume_offset': offset,
                                  'MB_per_second':round(share_bytes / elapsed / 1e6, 2),
                                  'receipt': {field: receipt[field] for field in ('path', 'status', 'size', 'received', 'sha256', 'verified')},
                                  'hub_baseline_kib': baseline, 'hub_peak_kib': max(baseline, rss('VmHWM')),
                                  'wire_request_range': proxy.requests[-1] if offset else None,
                                  'wire_response_range': proxy.ranges[-1] if offset else None,
                                  'advertised': stream_versions}), flush=True)
                local_source = copied.with_name('small-source.bin')
                local_source.write_bytes(b'remote destination pulls from the writer ingress')
                remote_destination = remote.with_name('remote-destination.bin')
                inverse = mcp_tool('nodeA', 'fleet_transfer', {
                    'source': 'file:nodeA', 'destination': 'file:nodeB',
                    'source_path': str(local_source), 'destination_path': str(remote_destination)})
                assert inverse.get('path') == 'node_stream' and inverse.get('verified'), inverse
                assert digest(remote_destination) == digest(local_source) == inverse['sha256']
                print(json.dumps({'action': 'fleet_transfer', 'destination': 'nodeB',
                                  'receipt': {field: inverse[field] for field in ('path', 'status', 'size', 'received', 'sha256', 'verified')}}), flush=True)
            return
        marker = secrets.token_hex(16)
        body = {'target': 'shell:nodeB', 'tool': 'shell_exec', 'background': True,
                'idempotency_key': 'peer-' + marker,
                'args': {'cmd': f'printf "%s\\n" {marker} >> peer-marker.txt; pwd; cat peer-marker.txt', 'timeout': 10}}
        for name in nodes:
            try:
                call(name, body, authenticated=False)
                raise AssertionError(f'{name} allowed anonymous execution')
            except urllib.error.HTTPError as exc:
                assert exc.code == 401, exc.code
        result = call('nodeA', body)
        job_id = result.get('job_id') or result.get('task_id')
        assert job_id, result
        assert result.get('owner_target') == 'shell:nodeB', result
        assert result.get('owner_endpoint') == peer_origin, result
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline:
            receipt = get_receipt('nodeA', job_id, result['owner_target']) if protocol == 'mcp' else get_receipt('nodeB', job_id)
            if receipt.get('status') == 'completed':
                break
            time.sleep(.1)
        else:
            raise AssertionError(f'B job did not finish: {receipt}')
        output = nodes['nodeB']['directory'] / 'peer-marker.txt'
        assert output.read_text().splitlines() == [marker], receipt
        assert str(nodes['nodeB']['directory']) in json.dumps(receipt), receipt
        assert not (nodes['nodeA']['directory'] / 'peer-marker.txt').exists(), 'A executed B command'
        if protocol == 'mcp':
            assert get_receipt('nodeA', job_id, result['owner_target']) == receipt, 'repeated same-ingress read changed receipt'
            for unknown_id, owner in [(secrets.token_hex(16), 'shell:nodeB'), (job_id, 'shell:nodeA'),
                                      (job_id, 'shell:unconfigured')]:
                try:
                    failure = mcp_tool('nodeA', 'job', {'id': unknown_id, 'owner_target': owner})
                except urllib.error.HTTPError as error:
                    assert error.code in (400, 403, 404, 508)
                else:
                    assert failure.get('status') == 'failed', 'unknown/nonowned job returned data'
        if protocol == 'mcp':
            probe_env = dict(os.environ, NODE_PEER_CANARY_TOKEN=token)
            probes = [('current', project / 'scripts/gptadmin_node_probe.py', 0)]
            if legacy_probe:
                probes.insert(0, ('legacy', legacy_probe.resolve(), 1))
            for label, script, expected in probes:
                probe = subprocess.run(['python3', str(script), '--url', nodes['nodeA']['origin'],
                    '--target', 'shell:nodeB', '--token-env', 'NODE_PEER_CANARY_TOKEN', '--timeout', '10'],
                    env=probe_env, capture_output=True, text=True, timeout=15)
                (root / f'probe-{label}.json').write_text(probe.stdout or probe.stderr)
                assert probe.returncode == expected, f'{label} probe unexpected exit: {probe.stdout} {probe.stderr}'
                if expected == 0:
                    assert json.loads(probe.stdout)['ok']
                else:
                    assert 'probe job did not complete successfully' in probe.stderr, probe.stderr
        stop(nodes['nodeA'])
        if protocol == 'mcp':
            initialize('nodeB')
        try:
            call('nodeB', body, authenticated=False)
            raise AssertionError('B allowed anonymous replay after A stopped')
        except urllib.error.HTTPError as exc:
            assert exc.code == 401, exc.code
        replay = call('nodeB', body)
        assert (replay.get('job_id') or replay.get('task_id')) == job_id, replay
        assert replay.get('status') == 'completed', replay
        assert marker in json.dumps(replay), replay
        direct = get_receipt('nodeB', job_id)
        without_hints = lambda value: {k: v for k, v in value.items() if k not in ('owner_target', 'owner_endpoint')}
        assert without_hints(direct) == without_hints(receipt)
        assert output.read_text().splitlines() == [marker], 'duplicate side effect after ingress loss'
        fresh = call('nodeB', {
            'target': 'shell:nodeB', 'tool': 'shell_exec', 'idempotency_key': 'fresh-' + marker,
            'args': {'cmd': 'printf alive > after-a.txt; cat after-a.txt', 'timeout': 10}})
        fresh_id = fresh.get('job_id') or fresh.get('task_id')
        deadline = time.monotonic() + 20
        while fresh.get('status') != 'completed' and time.monotonic() < deadline:
            time.sleep(.1)
            fresh = get_receipt('nodeB', fresh_id)
        assert fresh.get('status') == 'completed', fresh
        assert (nodes['nodeB']['directory'] / 'after-a.txt').read_text() == 'alive', fresh
        assert not (nodes['nodeA']['directory'] / 'after-a.txt').exists()
        print(json.dumps({'ok': True, 'protocol': protocol, 'owner': 'shell:nodeB', 'job_id': job_id,
                          'ingress_a_stopped': True, 'replayed_receipt': True,
                          'distinct_executor_identities': True, 'fresh_command_after_a_loss': True,
                          'side_effect_count': 1, 'unauthorized_status': 401,
                          'ordinary_managed_client': protocol == 'mcp', 'same_entrypoint_repeated_receipt': protocol == 'mcp',
                          'unknown_nonowned_receipts_rejected': protocol == 'mcp', 'peer_forced_https': protocol == 'mcp',
                          'evidence_dir': str(root)}))
    finally:
        if ingress:
            ingress.shutdown()
            ingress.server_close()
        if proxy:
            proxy.shutdown(); proxy.server_close()
        for node in nodes.values():
            node['reservation'].close()
            try:
                stop(node)
            finally:
                if 'log' in node:
                    node['log'].close()


if __name__ == '__main__':
    main()
