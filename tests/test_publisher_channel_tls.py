"""Disposable repository and verified TLS reader; never configuration or rollout."""
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import ssl
import subprocess
import threading
import time

import pytest

from scripts import gptadmin_node_autoupdate as updater
from tools import release_channel_head
from tools.channel_git_repository import open_publisher_repository, channel_read_response
from tools.publish_node_release import asset_matches

REPOSITORY = updater.REPOSITORY


def authority(tmp_path):
    repo = tmp_path / 'channels.git'
    subprocess.run(['git', 'init', '--bare', '-q', str(repo)], check=True)
    config = {'repository': REPOSITORY, 'bare_directory': repo.name, 'page_size': 2}
    store = open_publisher_repository(tmp_path, config)
    return store, config


def test_publisher_repository_config_is_exact_and_local(tmp_path):
    store, config = authority(tmp_path)
    assert store.path == tmp_path / 'channels.git'
    with pytest.raises(ValueError):
        open_publisher_repository(tmp_path, config | {'repository': 'wrong/repo'})
    with pytest.raises(ValueError):
        open_publisher_repository(tmp_path, config | {'bare_directory': '../outside.git'})
    with pytest.raises(ValueError):
        open_publisher_repository(tmp_path, config | {'page_size': 100000})
    (tmp_path / 'alias.git').symlink_to(tmp_path / 'channels.git')
    with pytest.raises(ValueError):
        open_publisher_repository(tmp_path, config | {'bare_directory': 'alias.git'})


def test_publisher_state_over_verified_read_only_tls(tmp_path):
    store, config = authority(tmp_path)
    writer = release_channel_head.Producer(store, now=lambda: 100, validity_seconds=10)
    path = tmp_path / 'gptadmin-node-linux-amd64.tar.gz'
    certificate, key = tmp_path / 'cert.pem', tmp_path / 'key.pem'
    subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes',
                    '-keyout', str(key), '-out', str(certificate), '-days', '1',
                    '-subj', '/CN=127.0.0.1', '-addext', 'subjectAltName=IP:127.0.0.1'],
                   check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    calls = []

    class Reader(BaseHTTPRequestHandler):
        def do_GET(self):
            calls.append(self.path)
            status, value = channel_read_response(store, self.path, now=100)
            body = json.dumps(value).encode()
            self.send_response(status)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *_):
            pass

    with ThreadingHTTPServer(('127.0.0.1', 0), Reader) as server:
        server_tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        server_tls.load_cert_chain(certificate, key)
        server.socket = server_tls.wrap_socket(server.socket, server_side=True)
        client_tls = ssl.create_default_context(cafile=str(certificate))
        origin = f'https://127.0.0.1:{server.server_port}'
        thread = threading.Thread(target=server.serve_forever, kwargs={'poll_interval': .02})
        thread.start()
        try:
            def receive(channel, version, context=client_tls, reference=None):
                return updater.run_http_update_shadow(
                    origin=origin, channel=channel, installed={'version': version, 'source': f'{version:040x}'},
                    arch='amd64', now=100, deadline=time.monotonic() + 5, tls_context=context,
                    reference=reference or (lambda: pytest.fail('must not select')))
            native = {}
            for channel, versions in [('fleet', (1250, 1251, 1252, 1253)), ('stable', (1251,))]:
                for version in versions:
                    source = f'{version:040x}'
                    tag = f'v{version}' if channel == 'fleet' else f'node-v{version}-{source[:12]}'
                    pending = writer.begin(REPOSITORY, channel, version, tag, source)
                    if version == 1251:
                        assert receive(channel, version)['status'] == 'deferred'
                    path.write_bytes(f'checked native {channel} {version}'.encode())
                    asset = {'name': path.name, 'size': path.stat().st_size,
                             'digest': 'sha256:' + hashlib.sha256(path.read_bytes()).hexdigest()}
                    writer.confirm(pending, {'tag_name': tag, 'draft': False, 'prerelease': False,
                                             'published_at': '2026-01-01T00:00:00Z', 'assets': [asset]},
                                   [path], asset_matches)
                    native[channel, version] = ({'tag_name': tag}, asset | {
                        'browser_download_url': f'https://github.com/{REPOSITORY}/releases/download/{tag}/{path.name}'},
                        source, False)
            before = len(calls)
            insecure = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
            insecure.check_hostname = False
            insecure.verify_mode = ssl.CERT_NONE
            with pytest.raises(ValueError, match='verify certificate and hostname'):
                receive('fleet', 1253, insecure)
            assert receive('fleet', 1253, None)['status'] == 'deferred'
            assert len(calls) == before  # untrusted TLS never reached handler
            assert receive('stable', 1251)['status'] == 'current'
            assert len(calls) == before + 1
            received = receive('fleet', 1251, reference=lambda: native['fleet', 1252])
            assert received['status'] == 'match'
            assert received['calls']['ordered_pages'] == 2
            assert len(calls) == before + 4
            fleet = store.probe_head(REPOSITORY, 'fleet', 100)['snapshot']
            isolated = channel_read_response(
                store, f'/gptadmin/channel/v1/stable/{fleet}/ordered-1.json', now=100)
            assert isolated[0] == 404
        finally:
            server.shutdown()
            thread.join(timeout=3)
