"""Loopback HTTP contract; no public publishing, internet or native installer."""
import json
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

from scripts import gptadmin_node_autoupdate as updater

PROJECT = updater.REPOSITORY
S1 = '1' * 40
S2 = '2' * 40
PREFIX = '/gptadmin/channel/v1/'
NAME = 'bezhands-full-linux-amd64.tar.gz'


def row(channel, version):
    source = f'{version:040x}'
    tag = f'v{version}' if channel == 'fleet' else f'node-v{version}-{source[:12]}'
    return {'version': version, 'source': source, 'tag': tag, 'release': {
        'tag_name': tag, 'name': 'Bez Hands ' + tag, 'draft': False, 'prerelease': False,
        'assets': [{'name': NAME, 'size': 25, 'digest': f'sha256:{version:064x}',
                    'browser_download_url': f'https://github.com/{PROJECT}/releases/download/{tag}/{NAME}'}]}}


@pytest.fixture
def loopback():
    calls, responses = [], {}

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            calls.append(self.path)
            response = responses.get(self.path, (404, {}))
            if callable(response):
                response = response()
            status, body, *extra = response
            data = body if isinstance(body, bytes) else json.dumps(
                body, separators=(',', ':')).encode()
            self.send_response(status)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(data)))
            for key, value in (extra[0] if extra else {}).items():
                self.send_header(key, value)
            self.end_headers()
            try:
                self.wfile.write(data)
            except BrokenPipeError:
                pass

        def log_message(self, *_):
            pass

    with ThreadingHTTPServer(('127.0.0.1', 0), Handler) as server:
        thread = threading.Thread(target=server.serve_forever, kwargs={'poll_interval': .02})
        thread.start()
        try:
            yield f'http://127.0.0.1:{server.server_port}', calls, responses
        finally:
            server.shutdown()
            thread.join(timeout=3)


def head(channel, version, snapshot=S1, **overrides):
    return {'repository': PROJECT, 'channel': channel, 'version': version,
            'source': row(channel, version)['source'], 'snapshot': snapshot,
            'fresh_until': 110, 'state': 'confirmed'} | overrides


def page(channel, number, versions, snapshot=S1, **overrides):
    return {'repository': PROJECT, 'channel': channel, 'snapshot': snapshot,
            'complete': True, 'more': True, 'page': number,
            'rows': [row(channel, version) for version in versions]} | overrides


def run(url, channel, reference=lambda: pytest.fail('must not fetch complete history')):
    return updater.run_http_update_shadow(
        origin=url, channel=channel, installed=row(channel, 1251), arch='amd64',
        now=100, deadline=time.monotonic() + 4, reference=reference, allow_loopback=True)


@pytest.mark.parametrize('channel', ('fleet', 'stable'))
def test_equal_http_head_one_request_no_reference_or_install(loopback, monkeypatch, channel):
    origin, calls, responses = loopback
    path = PREFIX + channel + '/head.json'
    responses[path] = (200, head(channel, 1251))
    monkeypatch.setattr(updater, 'get', lambda *_: pytest.fail('no archive HTTP request'))
    assert run(origin, channel)['status'] == 'current'
    assert calls == [path]


def test_frozen_http_pages_stop_at_exact_anchor_despite_head_advancing(loopback, monkeypatch):
    origin, calls, responses = loopback
    path = PREFIX + 'fleet/head.json'
    one = PREFIX + f'fleet/{S1}/ordered-1.json'
    two = PREFIX + f'fleet/{S1}/ordered-2.json'
    def advance():
        responses[path] = (200, head('fleet', 1254, S2))
        return 200, head('fleet', 1253)
    responses[path] = advance
    responses[one] = (200, page('fleet', 1, [1253]))
    responses[two] = (200, page('fleet', 2, [1252, 1251]))
    candidate = row('fleet', 1252)
    reference = []
    def check():
        reference.append(candidate['version'])
        return candidate['release'], candidate['release']['assets'][0], candidate['source'], False
    monkeypatch.setattr(updater, 'get', lambda *_: pytest.fail('no archive HTTP request'))
    assert run(origin, 'fleet', check)['status'] == 'match'
    assert calls == [path, one, two]
    assert reference == [1252]


@pytest.mark.parametrize('response,reason', [
    ((200, head('fleet', 1251, fresh_until=100)), 'head_unverified'),
    ((200, head('fleet', 1251, state='pending')), 'head_unverified'),
    ((200, head('fleet', 1251, repository='wrong/repo')), 'head_unverified'),
    ((200, head('stable', 1251)), 'head_unverified'),
    ((200, b'{' + b' ' * (16 * 1024)), 'head_unverified'),
    ((200, b'{"version":1251,"version":1252}'), 'head_unverified'),
    ((403, b'API rate limit exceeded', {'Retry-After': '20'}), 'release_index_rate_limited'),
    ((302, {}, {'Location': '/unexpected'}), 'head_unverified'),
])
def test_bad_http_head_never_selects(loopback, response, reason):
    origin, calls, responses = loopback
    path = PREFIX + 'fleet/head.json'
    responses[path] = response
    result = run(origin, 'fleet')
    assert result['status'] == 'deferred'
    assert result['reason'] == reason
    assert calls == [path]


def test_mixed_http_snapshot_never_selects(loopback):
    origin, calls, responses = loopback
    path = PREFIX + 'fleet/head.json'
    current = PREFIX + f'fleet/{S1}/ordered-1.json'
    responses[path] = (200, head('fleet', 1253))
    responses[current] = (200, page('fleet', 1, [1253, 1252, 1251], snapshot=S2))
    assert run(origin, 'fleet')['reason'] == 'successor_unavailable'
    assert calls == [path, current]


def test_unapproved_or_expired_http_probe_never_opens_socket(loopback):
    origin, calls, _ = loopback
    args = dict(origin=origin, channel='fleet', installed=row('fleet', 1251), arch='amd64',
                now=100, deadline=time.monotonic() - 1, reference=lambda: pytest.fail('must not select'))
    with pytest.raises(ValueError, match='invalid channel authority'):
        updater.run_http_update_shadow(**args)
    assert updater.run_http_update_shadow(**args, allow_loopback=True)['status'] == 'deferred'
    assert calls == []


def test_http_reads_real_bare_git_publisher_head_without_history(tmp_path, loopback):
    import subprocess
    from local_channel_head_fixture import LocalHeadStore
    from tools.release_channel_head import Producer

    origin, calls, responses = loopback
    path = PREFIX + 'fleet/head.json'
    repo = tmp_path / 'authority.git'
    subprocess.run(['git', 'init', '--bare', '-q', str(repo)], check=True)
    store = LocalHeadStore(repo)
    authority = Producer(store, now=lambda: 100, validity_seconds=10)
    build = row('fleet', 1251)
    pending = authority.begin(PROJECT, 'fleet', 1251, build['tag'], build['source'])
    def latest():
        value = store.probe_head(PROJECT, 'fleet', now=100)
        return 200, (value or {'state': 'pending'}) | {'repository': PROJECT,
                                                        'channel': 'fleet',
                                                        'state': 'confirmed' if value else 'pending'}
    responses[path] = latest
    assert run(origin, 'fleet')['reason'] == 'head_unverified'
    asset = tmp_path / NAME
    asset.write_bytes(b'local checked build fixture')
    receipt = {'tag_name': build['tag'], 'draft': False, 'prerelease': False,
               'published_at': '2026-01-01T00:00:00Z', 'assets': build['release']['assets']}
    authority.confirm(pending, receipt, [asset], lambda observed, _: observed == build['release']['assets'][0])
    assert run(origin, 'fleet')['status'] == 'current'
    assert calls == [path, path]
