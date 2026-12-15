"""The real update CLI rejects unreachable client origins without a traceback."""

import hashlib
import http.server
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import threading
import pytest


ROOT = Path(__file__).resolve().parents[1]
CLI = Path(os.environ.get('GPTADMIN_TEST_CLI', ROOT / 'cli.py'))


def test_hub_update_selects_explicit_hub_archive_before_stopping(tmp_path):
    class Schema(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b'operationId: discover\noperationId: execute\n')

        def log_message(self, *_args):
            pass

    server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Schema)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        home, config = tmp_path / 'home', tmp_path / 'config'
        home.mkdir()
        config.mkdir()
        (config / 'gptadmin.env').write_text(
            'INSTALL_HUB=true\nINSTALL_SHELLMCP=false\n'
            f'TENANT_ORIGIN=http://127.0.0.1:{server.server_port}\n'
        )
        chosen, other = tmp_path / 'hub.tar.gz', tmp_path / 'all.tar.gz'
        with tarfile.open(chosen, 'w:gz'):
            pass
        other.write_bytes(b'wrong archive')
        (tmp_path / 'gptadmin-release-matrix.json').write_text(json.dumps({
            'schema': 'gptadmin.release-matrix/v2', 'build_version': 1247,
            'artifacts': [{'file': p.name, 'sha256': hashlib.sha256(p.read_bytes()).hexdigest(),
                           'size': p.stat().st_size} for p in (chosen, other)],
        }))
        env = {**os.environ, 'HOME': str(home), 'GPTADMIN_USER_HOME': str(home),
               'GPTADMIN_HOME': str(tmp_path / 'install'), 'GPTADMIN_CONFIG_DIR': str(config),
               'GPTADMIN_INSTALL_MODE': 'user', 'NO_PROXY': '*', 'no_proxy': '*'}
        for key in ('HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'http_proxy', 'https_proxy', 'all_proxy',
                    'GPTADMIN_UPDATE_SKIP_MANIFEST', 'GPTADMIN_RELEASE_MATRIX_URL'):
            env.pop(key, None)
        result = subprocess.run([sys.executable, str(CLI), '--user', 'update', '--force',
                                 '--pkg-hub', str(chosen), '--pkg-all', str(other)],
                                env=env, capture_output=True, text=True, timeout=30)
        output = result.stdout + result.stderr
        assert result.returncode != 0
        assert 'candidate gate: downloaded package contains no Hub binary' in output, output
        assert 'Stopping installed GPTAdmin services' not in output
    finally:
        server.shutdown()
        thread.join()
        server.server_close()


def test_update_reports_unresolvable_client_origin_before_stopping_hub(tmp_path):
    home = tmp_path / 'home'
    config = tmp_path / 'config'
    home.mkdir()
    config.mkdir()
    (config / 'gptadmin.env').write_text(
        'INSTALL_HUB=true\nINSTALL_SHELLMCP=false\n'
        'TENANT_ORIGIN=http://127.0.0.999:1234\n'
        'HUB_URL=http://127.0.0.1:9999\n'
    )
    package = tmp_path / 'full.tar.gz'
    package.write_bytes(b'isolated candidate fixture')
    (tmp_path / 'gptadmin-release-matrix.json').write_text(json.dumps({
        'schema': 'gptadmin.release-matrix/v2', 'build_version': 1247,
        'artifacts': [{'file': package.name, 'sha256': hashlib.sha256(package.read_bytes()).hexdigest(),
                       'size': package.stat().st_size}],
    }))
    env = {**os.environ, 'HOME': str(home), 'GPTADMIN_USER_HOME': str(home),
           'GPTADMIN_HOME': str(tmp_path / 'install'), 'GPTADMIN_CONFIG_DIR': str(config),
           'GPTADMIN_INSTALL_MODE': 'user', 'NO_PROXY': '*', 'no_proxy': '*'}
    for key in ('HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'http_proxy', 'https_proxy', 'all_proxy',
                'GPTADMIN_UPDATE_SKIP_MANIFEST', 'GPTADMIN_RELEASE_MATRIX_URL'):
        env.pop(key, None)
    result = subprocess.run([sys.executable, str(CLI), '--user', 'update', '--force',
                             '--pkg-hub', str(package)], env=env, capture_output=True,
                            text=True, timeout=30)
    output = result.stdout + result.stderr
    assert result.returncode != 0
    assert '[Update] black-box testing downloaded Hub before restart' in output
    assert 'candidate gate:' in output and 'client' in output and 'check' in output.lower()
    assert 'Traceback' not in output
    assert 'Stopping installed GPTAdmin services' not in output


@pytest.mark.parametrize('available_origin', ['hub', 'issuer', 'bad_issuer', 'http_error', 'bad_encoding'])
def test_node_update_probes_configured_hub_not_unresolvable_issuer(tmp_path, available_origin):
    class Schema(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            client = self.headers.get('Host', '').startswith('localhost:')
            self.send_response(404 if client and available_origin == 'http_error' else 200 if self.path == '/actions/openapi.yaml' else 404)
            self.end_headers()
            self.wfile.write(b'\xff' if client and available_origin == 'bad_encoding' else b'invalid schema' if client else b'operationId: discover\noperationId: execute\n')

        def log_message(self, *_args):
            pass

    server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Schema)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        home, config = tmp_path / 'home', tmp_path / 'config'
        home.mkdir()
        config.mkdir()
        base = f'http://127.0.0.1:{server.server_port}'
        (config / 'gptadmin.env').write_text(
            'GPTADMIN_INSTALL_ROLE=node\nINSTALL_HUB=true\nINSTALL_SHELLMCP=false\n'
            'TUNNEL_MODE=manual\nFRP_ENABLE=false\n'
            f'PUBLIC_ORIGIN={base.replace("127.0.0.1", "localhost") if available_origin in ("bad_issuer", "http_error", "bad_encoding") else base if available_origin == "issuer" else "http://127.0.0.1:1"}\n'
            f'HUB_PUBLIC_URL={base if available_origin != "issuer" else "http://127.0.0.1:1"}\n'
            f'HUB_URL={base if available_origin != "issuer" else "http://127.0.0.1:1"}\n'
        )
        package = tmp_path / 'full.tar.gz'
        with tarfile.open(package, 'w:gz'):
            pass
        (tmp_path / 'gptadmin-release-matrix.json').write_text(json.dumps({
            'schema': 'gptadmin.release-matrix/v2', 'build_version': 1247,
            'artifacts': [{'file': package.name, 'sha256': hashlib.sha256(package.read_bytes()).hexdigest(),
                           'size': package.stat().st_size}],
        }))
        env = {**os.environ, 'HOME': str(home), 'GPTADMIN_USER_HOME': str(home),
               'GPTADMIN_HOME': str(tmp_path / 'install'), 'GPTADMIN_CONFIG_DIR': str(config),
               'GPTADMIN_INSTALL_MODE': 'user', 'NO_PROXY': '*', 'no_proxy': '*'}
        for key in ('HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'http_proxy', 'https_proxy', 'all_proxy',
                    'GPTADMIN_UPDATE_SKIP_MANIFEST', 'GPTADMIN_RELEASE_MATRIX_URL'):
            env.pop(key, None)
        result = subprocess.run([sys.executable, str(CLI), '--user', 'update', '--force',
                                 '--pkg-hub', str(package)], env=env, capture_output=True,
                                text=True, timeout=30)
        output = result.stdout + result.stderr
        assert result.returncode != 0
        expected = 'candidate gate: downloaded package contains no Hub binary' if available_origin in ('hub', 'issuer') else 'candidate gate:'
        assert expected in output, output
        if available_origin not in ('hub', 'issuer'):
            assert 'downloaded package contains no Hub binary' not in output
        assert 'Stopping installed GPTAdmin services' not in output
    finally:
        server.shutdown()
        thread.join()
        server.server_close()


def test_real_node_candidate_with_unreachable_issuer(tmp_path):
    root = ROOT
    package = tmp_path / 'full.tar.gz'
    official = os.environ.get('GPTADMIN_TEST_FULL_PACKAGE')
    if official:
        shutil.copyfile(official, package)
    else:
        payload = tmp_path / 'payload'
        (payload / 'bin').mkdir(parents=True)
        subprocess.run(['go', 'build', '-o', str(payload / 'bin/gptadmin-node'), './cmd/gptadmin-node'],
                       cwd=root / 'go-hub', check=True, timeout=180)
        (payload / 'public').mkdir()
        (payload / 'public/openapi.yaml').write_bytes((root / 'public/openapi.yaml').read_bytes())
        with tarfile.open(package, 'w:gz') as archive:
            archive.add(payload / 'bin', arcname='bin')
            archive.add(payload / 'public', arcname='public')
    (tmp_path / 'gptadmin-release-matrix.json').write_text(json.dumps({
        'schema': 'gptadmin.release-matrix/v2', 'build_version': 1247,
        'artifacts': [{'file': package.name, 'sha256': hashlib.sha256(package.read_bytes()).hexdigest(),
                       'size': package.stat().st_size}],
    }))

    with tarfile.open(package, 'r:gz') as archive:
        schema_member = next(member for member in archive.getmembers()
                             if member.name.lstrip('./') == 'public/openapi.yaml')
        schema_bytes = archive.extractfile(schema_member).read()

    class Schema(http.server.BaseHTTPRequestHandler):
        valid = True

        def do_GET(self):
            self.send_response(200)
            self.end_headers()
            self.wfile.write(schema_bytes if self.valid else b'invalid schema')

        def log_message(self, *_args):
            pass

    server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Schema)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        home, config = tmp_path / 'home', tmp_path / 'config'
        home.mkdir()
        config.mkdir()
        base = f'http://127.0.0.1:{server.server_port}'
        (config / 'gptadmin.env').write_text(
            'GPTADMIN_INSTALL_ROLE=node\nINSTALL_HUB=true\nINSTALL_SHELLMCP=false\n'
            'TUNNEL_MODE=manual\nFRP_ENABLE=false\n'
            'PUBLIC_ORIGIN=https://issuer.invalid\nMCP_RESOURCE=https://issuer.invalid\n'
            'OAUTH_CLIENT_SECRET=isolated-test-signing-secret-not-real\n'
            f'HUB_PUBLIC_URL={base}\nHUB_URL={base}\n'
        )
        tools = tmp_path / 'tools'
        tools.mkdir()
        (tools / 'systemctl').write_text('#!/bin/sh\nexit 1\n')
        (tools / 'systemctl').chmod(0o755)
        (tools / 'launchctl').write_text('#!/bin/sh\nkill -TERM "$PPID"\nexit 1\n')
        (tools / 'launchctl').chmod(0o755)
        env = {'PATH': str(tools) + ':' + os.environ['PATH'], 'HOME': str(home),
               'GPTADMIN_USER_HOME': str(home), 'GPTADMIN_HOME': str(tmp_path / 'install'),
               'GPTADMIN_CONFIG_DIR': str(config), 'GPTADMIN_INSTALL_MODE': 'user',
               'NO_PROXY': '*', 'no_proxy': '*', 'PYTHONUNBUFFERED': '1',
               'GPTADMIN_SERVICE_SUFFIX': '.candidatefixture'}
        result = subprocess.run([sys.executable, str(CLI), '--user', 'update', '--force',
                                 '--pkg-hub', str(package)], env=env, capture_output=True,
                                text=True, timeout=90)
        output = result.stdout + result.stderr
        assert 'Candidate gate passed via https://issuer.invalid (hub)' in output, output
        Schema.valid = False
        rejected = subprocess.run([sys.executable, str(CLI), '--user', 'update', '--force',
                                   '--pkg-hub', str(package)], env=env, capture_output=True,
                                  text=True, timeout=90)
        output = rejected.stdout + rejected.stderr
        assert rejected.returncode != 0
        assert 'candidate gate: client OpenAPI does not document discover/execute' in output
        assert 'Stopping installed GPTAdmin services' not in output
    finally:
        server.shutdown()
        thread.join()
        server.server_close()
