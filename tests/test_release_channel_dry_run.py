"""Exact workflow gate, isolated ordinary push rehearsal and verified TLS reader."""
import json
from pathlib import Path
import ssl
import subprocess
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

from scripts import gptadmin_node_autoupdate as updater
from tools.channel_git_repository import ChannelGitRepository
from tools.release_channel_dry_run import (
    CONCURRENCY_GROUP, dry_run_channel, fresh_read_response, prepare_release_preview,
)
from tools.release_channel_head import Producer, REPOSITORY
from tools.wait_ci_release import Identity, WORKFLOW_PATH
from test_remote_channel_ref_publication import checked_fixture, git, REF
from tools.publish_node_release import asset_matches


SOURCE = f'{1253:040x}'
IDENTITY = Identity(REPOSITORY, 123, SOURCE, 456, 2)


def public_ci(**overrides):
    scope = {'id': IDENTITY.repository_id, 'full_name': REPOSITORY}
    return {'id': IDENTITY.run_id, 'run_attempt': IDENTITY.attempt, 'head_sha': SOURCE,
            'path': WORKFLOW_PATH, 'name': 'Public Product CI', 'event': 'push',
            'head_branch': 'main', 'repository': scope, 'head_repository': scope,
            'status': 'completed', 'conclusion': 'success'} | overrides


@pytest.mark.parametrize('bad,current,reason', [
    ({'run_attempt': 1}, SOURCE, 'attempt'),
    ({'head_repository': {'id': 8, 'full_name': REPOSITORY}}, SOURCE, 'repository'),
    ({'status': 'in_progress', 'conclusion': None}, SOURCE, 'not complete'),
    ({}, 'f' * 40, 'public main'),
])
def test_preview_rejects_nonmatching_ci_before_artifact_or_git(bad, current, reason):
    with pytest.raises(ValueError, match=reason):
        prepare_release_preview(IDENTITY, version=1253, lane='automatic-node-full', node_release='published',
                                run=public_ci(**bad), current_source=current,
                                verify_artifacts=lambda *_: pytest.fail('must not fetch or verify artifacts'))


@pytest.mark.parametrize('lane,node_release', [('manual-full', 'published'),
                                              ('automatic-node-full', 'withheld')])
def test_preview_does_not_forge_stable_pointer_when_node_release_is_out_of_scope(tmp_path, lane, node_release):
    preview = prepare_release_preview(IDENTITY, version=1253, lane=lane, node_release=node_release,
                                      run=public_ci(), current_source=SOURCE,
                                      verify_artifacts=lambda *_: None)
    with pytest.raises(ValueError, match='cannot advance that channel'):
        dry_run_channel(tmp_path, tmp_path / 'not-opened.git', preview, channel='stable')


def test_preview_uses_current_workflows_serial_group():
    root = Path(__file__).resolve().parents[1]
    for name in ('publish-node-release.yml', 'publish-full-release.yml'):
        candidates = [root / '.github/workflows' / name, root / '.gitpublic/public/.github/workflows' / name]
        text = next(path.read_text() for path in candidates if path.is_file())
        assert 'group: ' + CONCURRENCY_GROUP in text
        assert 'cancel-in-progress: false' in text


def test_gated_dry_run_and_live_freshness_over_disposable_tls(tmp_path):
    remote = tmp_path / 'authority.git'
    git(remote, 'init', '--bare', str(remote))
    git(remote, 'config', 'receive.denyNonFastForwards', 'true')
    store = ChannelGitRepository(remote, page_size=2)
    writer = Producer(store, now=lambda: 100, validity_seconds=10)
    path = tmp_path / 'gptadmin-node-linux-amd64.tar.gz'
    native = {}
    def pending(version):
        return writer.begin(REPOSITORY, 'fleet', version, f'v{version}', f'{version:040x}')
    def confirm(candidate):
        receipt = checked_fixture(candidate, path)
        writer.confirm(candidate, receipt, [path], asset_matches)
        native[candidate['version']] = (receipt, receipt['assets'][0] | {
            'browser_download_url': f"https://github.com/{REPOSITORY}/releases/download/{candidate['tag']}/{path.name}"},
            candidate['source'], False)
    for version in (1250, 1251, 1252):
        confirm(pending(version))
    old = git(remote, 'rev-parse', REF).stdout.strip()

    checks = []
    preview = prepare_release_preview(IDENTITY, version=1253, lane='automatic-node-full', node_release='published',
                                      run=public_ci(), current_source=SOURCE,
                                      verify_artifacts=lambda identity, version: checks.append((identity, version)))
    assert checks == [(IDENTITY, 1253)]
    result = dry_run_channel(tmp_path, remote, preview, channel='fleet')
    assert result == {'state': 'dry_run', 'channel': 'fleet', 'version': 1253,
                      'fast_forward': True, 'published': False}
    assert git(remote, 'rev-parse', REF).stdout.strip() == old
    assert not list(tmp_path.glob('channel-preview-*'))

    cert, key = tmp_path / 'cert.pem', tmp_path / 'key.pem'
    subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes',
                    '-keyout', str(key), '-out', str(cert), '-days', '1',
                    '-subj', '/CN=127.0.0.1', '-addext', 'subjectAltName=IP:127.0.0.1'],
                   check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    calls = []

    class Reader(BaseHTTPRequestHandler):
        def do_GET(self):
            calls.append(self.path)
            assert self.headers.get('Cache-Control') == 'no-cache'
            status, value, headers = fresh_read_response(store, self.path, now=100)
            assert headers == {'Cache-Control': 'no-store'}
            body = json.dumps(value).encode()
            self.send_response(status)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(body)))
            for header, val in headers.items():
                self.send_header(header, val)
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *_):
            pass

    with ThreadingHTTPServer(('127.0.0.1', 0), Reader) as server:
        server_tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        server_tls.load_cert_chain(cert, key)
        server.socket = server_tls.wrap_socket(server.socket, server_side=True)
        client_tls = ssl.create_default_context(cafile=str(cert))
        thread = threading.Thread(target=server.serve_forever, kwargs={'poll_interval': .02})
        thread.start()
        try:
            def receive(version, reference=lambda: pytest.fail('unexpected history selector')):
                return updater.run_http_update_shadow(
                    origin=f'https://127.0.0.1:{server.server_port}', channel='fleet',
                    installed={'version': version, 'source': f'{version:040x}'}, arch='amd64',
                    now=100, deadline=time.monotonic() + 5, tls_context=client_tls, reference=reference)

            assert receive(1252)['status'] == 'current'
            assert len(calls) == 1
            candidate = pending(1253)
            assert receive(1252)['status'] == 'deferred'
            assert len(calls) == 2  # cannot reuse previous confirmed head
            confirm(candidate)
            shadow = receive(1251, lambda: native[1252])
            assert shadow['status'] == 'match'
            assert shadow['calls']['ordered_pages'] == 2
            assert len(calls) == 5
        finally:
            server.shutdown()
            thread.join(timeout=3)
