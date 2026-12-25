"""Static smoke tests for install scripts.

Validates that install scripts exist, have correct shebangs, and reference
the expected download URLs — without actually executing them.
"""

import re
import os
import runpy
import shutil
import subprocess
import sys
from pathlib import Path
import pytest

ROOT = Path(__file__).resolve().parent.parent
DEPLOY = ROOT / "deploy"
EXPECTED_URL_FRAGMENT = "github.com/megamen32/gptadmin_opensource"
API_FIRST = 'https://api.github.com/repos/megamen32/gptadmin_opensource/releases?per_page=100&page=1'

# Shared by the isolated curl executables; no imports from the installer.
FULL_RELEASE = '''#!/usr/bin/env python3
import os, sys, hashlib, json
from pathlib import Path
bundles = [f'bezhands-{platform}-{arch}-{edition}.{ext}'
           for platform, ext in [('windows','zip'), ('ubuntu','tar.gz'), ('macos','tar.gz'), ('android','tar.gz')]
           for arch in ('arm64','x64') for edition in ('full','client')]
nodes = [f'bezhands-full-{platform}-{arch}.tar.gz' for platform in ('linux','darwin') for arch in ('arm64','amd64')]
files = bundles + nodes + [n + '.sha256' for n in nodes] + [
    'bezhands-checksums.txt', 'bezhands-desktop-installers.json', 'bezhands-setup.exe',
    'bezhands-setup.exe.build.json', 'bezhands-setup.exe.sha256', 'bezhands-release-matrix.json']
def release(version, brand='Bez Hands'):
    return dict(tag_name=f'v{version}', name=f'{brand} v{version}', draft=False, prerelease=False,
                assets=[dict(name=name, state='uploaded', size=10) for name in files])
def full_matrix(version, data):
    digest = hashlib.sha256(data).hexdigest()
    return dict(schema='gptadmin.release-matrix/v2', build_version=version, git_commit='a'*40,
                artifacts=[dict(file=name, sha256=digest, size=len(data)) for name in bundles],
                node_artifacts=[dict(file=name, sha256=digest) for name in nodes])
def feed_page(url, tag):
    if url.endswith('/releases/tag/' + tag):
        return f'<include-fragment src="/releases/expanded_assets/{tag}">'
    if url.endswith('/releases/expanded_assets/' + tag):
        return ''.join(f'<a href="/releases/download/{tag}/{name}">' for name in files)
'''


@pytest.fixture(autouse=True)
def _hermetic_managed_node_default(monkeypatch, tmp_path):
    """A real /opt/gptadmin-node install on the test host must not flip installer tests into managed routing."""
    monkeypatch.setenv('GPTADMIN_NODE_BIN', str(tmp_path / 'no-managed-node-here'))


@pytest.mark.parametrize(('role', 'package_var', 'full'), [('executor', 'PKG_SHELLMCP_URL', False), ('node', 'PKG_HUB_URL', False), ('node', 'PKG_HUB_URL', True)])
def test_executor_with_client_mirror_does_not_require_release_feed(tmp_path, role, package_var, full):
    tools = tmp_path / 'tools'
    tools.mkdir()
    curl = tools / 'curl'
    curl.write_text('''#!/bin/sh
while [ "$1" != "-o" ]; do shift; done
printf '#!/bin/sh\\nexit 0\\n' > "$2"
''')
    curl.chmod(0o755)
    env = dict(os.environ, PATH=f'{tools}:{os.environ["PATH"]}', HOME=str(tmp_path),
               GPTADMIN_USER_HOME=str(tmp_path), GPTADMIN_HOME=str(tmp_path / 'home'),
               GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'), GPTADMIN_INSTALL_MODE='user',
               GPTADMIN_INSTALL_ROLE=role, GPTADMIN_SETUP_HUB_URL='https://example.invalid',
               GPTADMIN_INSTALL_SILENT='1', CLI_URL='https://mirror.example/cli')
    for name in ('RELEASES_URL', 'PKG_ALL_URL', 'PKG_HUB_URL', 'PKG_SHELLMCP_URL'):
        env.pop(name, None)
    env[package_var] = 'https://mirror.example/component.tar.gz'
    env.pop('GPTADMIN_CLI_PATH', None)
    if full:
        env['PKG_ALL_URL'] = 'https://mirror.example/full.tar.gz'
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True, text=True)
    assert result.returncode == 0, result.stdout + result.stderr
    assert (tmp_path / '.local/bin/bezhands').is_file()
    assert not (tmp_path / '.local/bin/gptadmin').exists()


@pytest.mark.skipif(sys.platform != "linux", reason="setsid is Linux-only")
@pytest.mark.parametrize('silent_env', [False, True])
def test_install_without_tty_falls_back_to_silent_setup(tmp_path, silent_env):
    """Docker/cloud-init/agent shells have no controlling terminal: pick silent setup instead of crashing."""
    tools = tmp_path / 'tools'
    tools.mkdir()
    cli = tmp_path / 'fixture-cli'
    cli.write_text('#!/bin/sh\nprintf "%s\\n" "$@" >> "$CAPTURE"\n')
    curl = tools / 'curl'
    curl.write_text('#!/bin/sh\nwhile [ "$1" != "-o" ]; do shift; done\ncp "$CLI_FIXTURE" "$2"\n')
    curl.chmod(0o755)
    env = dict(os.environ, PATH=f'{tools}:{os.environ["PATH"]}', HOME=str(tmp_path),
               GPTADMIN_USER_HOME=str(tmp_path), GPTADMIN_HOME=str(tmp_path / 'home'),
               GPTADMIN_CLI_PATH=str(tmp_path / 'bin/gptadmin'),
               GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'), GPTADMIN_INSTALL_MODE='user',
               GPTADMIN_DOWNLOAD_QUIET='1', CLI_URL='https://mirror.example/cli',
               RELEASES_URL='https://mirror.example/releases',
               PKG_ALL_URL='https://mirror.example/full.tar.gz',
               PKG_HUB_URL='https://mirror.example/hub.tar.gz',
               PKG_SHELLMCP_URL='https://mirror.example/client.tar.gz',
               CAPTURE=str(tmp_path / 'args'), CLI_FIXTURE=str(cli))
    env.pop('GPTADMIN_INSTALL_SILENT', None)
    if silent_env:
        env['GPTADMIN_INSTALL_SILENT'] = '1'
    result = subprocess.run(['setsid', 'bash', str(DEPLOY / 'install.sh')], env=env,
                            stdin=subprocess.DEVNULL, capture_output=True, text=True)
    out = result.stdout + result.stderr
    assert result.returncode == 0, out
    assert '--silent' in (tmp_path / 'args').read_text().splitlines()
    if silent_env:
        assert 'Терминала нет' not in out
    else:
        assert 'Терминала нет — ставлю без вопросов' in out


def test_install_sh_checks_openable_tty_not_device_node():
    content = (DEPLOY / "install.sh").read_text()
    assert "tty_usable(){ [ -t 0 ] || { : </dev/tty; } 2>/dev/null; }" in content
    assert "[ -r /dev/tty ]" not in content
    assert "no TTY available" not in content


@pytest.mark.parametrize(('corrupt', 'separate_matrix'), [(False, False), (True, False), (False, True)])
@pytest.mark.parametrize('pinned', [True, False])
def test_dynamic_full_bootstrap_invokes_real_cli(tmp_path, corrupt, separate_matrix, pinned):
    tools = tmp_path / 'tools'
    tools.mkdir()
    curl = tools / 'curl'
    curl.write_text(FULL_RELEASE + '''
url = next(x for x in sys.argv if x.startswith('https://'))
out = Path(sys.argv[sys.argv.index('-o') + 1])
with open(os.environ['REQUESTS'], 'a') as f: f.write(url + '\\n')
if 'raw.githubusercontent.com' in url: sys.exit(22)
if url.endswith('/releases.atom'):
    out.write_text('<feed xmlns="http://www.w3.org/2005/Atom"><entry><id>tag:github.com,2008:Repository/1/v1247</id><title>Bez Hands v1247</title></entry></feed>')
elif feed_page(url, 'v1247'):
    out.write_text(feed_page(url, 'v1247'))
elif url.endswith('/bezhands-release-matrix.json') or url.endswith('/override-matrix'):
    data = Path(os.environ['ARCHIVE']).read_bytes()
    matrix = full_matrix(1247, data)
    if os.environ.get('CORRUPT'):
        for item in matrix['artifacts']: item['sha256'] = '0'*64
    if os.environ.get('SEPARATE') and url.endswith('/override-matrix'): matrix['artifacts'] = [{'file':'other-hub.tar.gz'}]
    out.write_text(json.dumps(matrix))
elif url.endswith('/bezhands-ubuntu-x64-full.tar.gz'):
    out.write_bytes(Path(os.environ['ARCHIVE']).read_bytes())
else: sys.exit(22)
''')
    curl.chmod(0o755)
    uname = tools / 'uname'
    uname.write_text('#!/bin/sh\n[ "$1" = -s ] && echo Linux || echo x86_64\n')
    uname.chmod(0o755)
    import tarfile
    archive = tmp_path / 'full.tar.gz'
    with tarfile.open(archive, 'w:gz') as tar:
        tar.add(ROOT / 'cli.py', arcname='cli/gptadmin.py')
    env = dict(os.environ, PATH=f'{tools}:{os.environ["PATH"]}', HOME=str(tmp_path),
               GPTADMIN_USER_HOME=str(tmp_path), GPTADMIN_HOME=str(tmp_path / 'home'),
               GPTADMIN_CLI_PATH=str(tmp_path / 'bin/gptadmin'),
               GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'), GPTADMIN_INSTALL_MODE='user',
               GPTADMIN_INSTALL_ROLE='executor', GPTADMIN_INSTALL_SILENT='1',
               GPTADMIN_SETUP_HUB_URL='http://example.invalid',
               REQUESTS=str(tmp_path / 'requests'), ARCHIVE=str(archive),
               GPTADMIN_RELEASE_MATRIX_URL='https://mirror.example/override-matrix')
    for name in ('RELEASES_URL', 'CLI_URL', 'PKG_ALL_URL', 'PKG_HUB_URL', 'PKG_SHELLMCP_URL'):
        env.pop(name, None)
    if pinned:
        env['RELEASES_URL'] = 'https://github.com/megamen32/gptadmin_opensource/releases/download/v1247'
    if corrupt:
        env['CORRUPT'] = '1'
    if separate_matrix:
        env['SEPARATE'] = '1'
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True, text=True)
    expected = 'https://github.com/megamen32/gptadmin_opensource/releases/download/v1247/bezhands-ubuntu-x64-full.tar.gz'
    assert expected in (tmp_path / 'requests').read_text().splitlines()
    requests = (tmp_path / 'requests').read_text().splitlines()
    assert ('https://mirror.example/override-matrix' in requests) == pinned
    assert requests.count(expected.rsplit('/', 1)[0] + '/bezhands-release-matrix.json') == int(not pinned or separate_matrix)
    if corrupt:
        assert result.returncode != 0
        assert not (tmp_path / 'bin/gptadmin').exists()
        assert 'digest' in (result.stdout + result.stderr).lower()
        return
    assert (tmp_path / 'bin/gptadmin').read_bytes() == (ROOT / 'cli.py').read_bytes()
    assert result.returncode != 0
    assert 'Нужен корректный HTTPS URL' in result.stdout + result.stderr


VERIFY_CACHED_CLI = b'''#!/bin/sh
set -eu
printf '%s\\n' "$@" > "$CAPTURE"
while [ "$1" != --pkg-all ]; do shift; done
cmp "$ARCHIVE" "$2"
test -s "${2%/*}/bezhands-release-matrix.json"
'''


def assert_cached_package(args, url):
    package = args[args.index('--pkg-all') + 1]
    assert Path(package).name == url.rsplit('/', 1)[1]
    assert args[args.index('--pkg-hub') + 1] == package
    assert args[args.index('--pkg-shellmcp') + 1] == url.replace('-full.tar.gz', '-client.tar.gz')


def test_bootstrap_resolves_full_release_before_cli_fallback(tmp_path):
    tools = tmp_path / 'tools'
    tools.mkdir()
    curl = tools / 'curl'
    curl_source = FULL_RELEASE + '''
url = next(x for x in sys.argv[1:] if x.startswith('https://'))
out = Path(sys.argv[sys.argv.index('-o') + 1])
with open(os.environ['REQUESTS'], 'a') as f: f.write(url + '\\n')
if 'raw.githubusercontent.com' in url: sys.exit(22)
if url.endswith('/releases.atom'):
    full = '<entry><id>tag:github.com,2008:Repository/1/v1247</id><title>Bez Hands v1247</title></entry>'
    out.write_text('<feed xmlns="http://www.w3.org/2005/Atom"><entry><id>tag:github.com,2008:Repository/1/v1188</id><title>Node v1188</title></entry>' + full + '</feed>')
elif feed_page(url, 'v1247'):
    out.write_text(feed_page(url, 'v1247'))
elif url == 'https://api.github.com/repos/megamen32/gptadmin_opensource/releases?per_page=100&page=1':
    if os.environ.get('RATE_LIMITED'): sys.exit(22)
    incomplete = release(1249)
    incomplete['assets'][0]['state'] = 'starter'
    out.write_text(json.dumps([incomplete] + [{'tag_name':'v%s' % (2000 + i), 'name':'GPTAdmin Node', 'draft':False, 'prerelease':False, 'assets':[]} for i in range(99)]))
elif url == 'https://api.github.com/repos/megamen32/gptadmin_opensource/releases?per_page=100&page=2':
    out.write_text(json.dumps([release(1247)]))
elif url.endswith('/v1247/bezhands-release-matrix.json'):
    data = Path(os.environ['ARCHIVE']).read_bytes()
    out.write_text(json.dumps(full_matrix(int(os.environ.get('MATRIX_VERSION', '1247')), data)))
elif url.endswith('/v1247/bezhands-ubuntu-x64-full.tar.gz'):
    out.write_bytes(Path(os.environ['ARCHIVE']).read_bytes())
else: sys.exit(22)
'''
    curl.write_text(curl_source)
    curl.chmod(0o755)
    uname = tools / 'uname'
    uname.write_text('#!/bin/sh\n[ "$1" = -s ] && echo Linux || echo x86_64\n')
    uname.chmod(0o755)
    import io
    import tarfile
    archive = tmp_path / 'fixture.tar.gz'
    with tarfile.open(archive, 'w:gz') as tar:
        data = VERIFY_CACHED_CLI
        info = tarfile.TarInfo('cli/gptadmin.py')
        info.size = len(data)
        tar.addfile(info, io.BytesIO(data))
    env = dict(os.environ, PATH=f'{tools}:{os.environ["PATH"]}', HOME=str(tmp_path),
               GPTADMIN_HOME=str(tmp_path / 'home'), GPTADMIN_CLI_PATH=str(tmp_path / 'bin/gptadmin'),
               GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'), GPTADMIN_INSTALL_MODE='user',
               GPTADMIN_INSTALL_SILENT='1', GPTADMIN_DOWNLOAD_QUIET='1',
               REQUESTS=str(tmp_path / 'requests'), ARCHIVE=str(archive), CAPTURE=str(tmp_path / 'args'))
    for name in ('RELEASES_URL', 'CLI_URL', 'PKG_ALL_URL', 'PKG_HUB_URL', 'PKG_SHELLMCP_URL'):
        env.pop(name, None)
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True, text=True)
    assert result.returncode == 0, result.stderr
    expected = 'https://github.com/megamen32/gptadmin_opensource/releases/download/v1247/bezhands-ubuntu-x64-full.tar.gz'
    assert expected in (tmp_path / 'requests').read_text().splitlines()
    assert_cached_package((tmp_path / 'args').read_text().splitlines(), expected)
    assert expected in result.stdout
    assert 'releases?per_page=100&page=2' in (tmp_path / 'requests').read_text()
    (tmp_path / 'requests').unlink()
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=dict(env, RATE_LIMITED='1'),
                            capture_output=True, text=True)
    assert result.returncode == 0, result.stderr
    assert '/expanded_assets/v1247' in (tmp_path / 'requests').read_text()
    assert expected in (tmp_path / 'requests').read_text().splitlines()
    local = dict(env, RELEASES_URL='https://mirror.example/releases',
                 PKG_ALL_URL='https://mirror.example/full.tar.gz',
                 PKG_HUB_URL='https://mirror.example/hub.tar.gz',
                 PKG_SHELLMCP_URL='https://mirror.example/client.tar.gz',
                 CLI_URL='https://mirror.example/cli')
    # Reuse the real installer with an isolated executable CLI fixture.
    cli = tmp_path / 'fixture-cli'
    cli.write_text('#!/bin/sh\nprintf "%s\\n" "$@" > "$CAPTURE"\n')
    curl.write_text('#!/bin/sh\nwhile [ "$1" != "-o" ]; do shift; done\ncp "$CLI_FIXTURE" "$2"\n')
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=dict(local, CLI_FIXTURE=str(cli)),
                            capture_output=True, text=True)
    assert result.returncode == 0, result.stderr
    args = (tmp_path / 'args').read_text().splitlines()
    assert all(local[name] in args for name in ('PKG_ALL_URL', 'PKG_HUB_URL', 'PKG_SHELLMCP_URL'))
    # Restore the feed fixture for the malformed-matrix check below.
    curl.write_text(curl_source)
    entry = tmp_path / 'bin/gptadmin'
    entry.write_text('preserve existing CLI')
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=dict(env, MATRIX_VERSION='1188'),
                            capture_output=True, text=True)
    assert result.returncode != 0
    assert 'Release matrix does not match the selected Full release version' in result.stderr
    assert entry.read_text() == 'preserve existing CLI'


@pytest.mark.parametrize('mode', ['atom', 'api'])
def test_install_sh_accepts_bez_hands_release_title(tmp_path, mode):
    """A release titled "Bez Hands v<N>" must win over an obsolete title."""
    tools = tmp_path / 'tools'
    tools.mkdir()
    curl = tools / 'curl'
    curl.write_text(FULL_RELEASE + '''
url = next(x for x in sys.argv[1:] if x.startswith('https://'))
out = Path(sys.argv[sys.argv.index('-o') + 1])
with open(os.environ['REQUESTS'], 'a') as f: f.write(url + '\\n')
if 'raw.githubusercontent.com' in url: sys.exit(22)
if url.endswith('/releases.atom'):
    full = '<entry><id>tag:github.com,2008:Repository/1/v1248</id><title>Bez Hands v1248</title></entry><entry><id>tag:github.com,2008:Repository/1/v1247</id><title>GPTAdmin v1247</title></entry>'
    if os.environ.get('API_FALLBACK'):
        full = '<entry><id>tag:github.com,2008:Repository/1/v1188</id><title>Node v1188</title></entry>'
    out.write_text('<feed xmlns="http://www.w3.org/2005/Atom">' + full + '</feed>')
elif url == 'https://api.github.com/repos/megamen32/gptadmin_opensource/releases?per_page=100&page=1':
    if not os.environ.get('API_FALLBACK'): sys.exit(22)
    releases = [release(1247, 'GPTAdmin'), release(1248)]
    out.write_text(json.dumps(releases))
elif feed_page(url, 'v1248'):
    out.write_text(feed_page(url, 'v1248'))
elif url.endswith('/v1248/bezhands-release-matrix.json'):
    data = Path(os.environ['ARCHIVE']).read_bytes()
    out.write_text(json.dumps(full_matrix(1248, data)))
elif url.endswith('/v1248/bezhands-ubuntu-x64-full.tar.gz'):
    out.write_bytes(Path(os.environ['ARCHIVE']).read_bytes())
elif url.endswith('/v1247/bezhands-release-matrix.json'):
    data = b'v1247 package'
    out.write_text(json.dumps(full_matrix(1247, data)))
elif url.endswith('/v1247/bezhands-ubuntu-x64-full.tar.gz'):
    out.write_bytes(b'v1247 package')
else: sys.exit(22)
''')
    curl.chmod(0o755)
    uname = tools / 'uname'
    uname.write_text('#!/bin/sh\n[ "$1" = -s ] && echo Linux || echo x86_64\n')
    uname.chmod(0o755)
    import io
    import tarfile
    archive = tmp_path / 'fixture.tar.gz'
    with tarfile.open(archive, 'w:gz') as tar:
        data = VERIFY_CACHED_CLI
        info = tarfile.TarInfo('cli/gptadmin.py')
        info.size = len(data)
        tar.addfile(info, io.BytesIO(data))
    env = dict(os.environ, PATH=f'{tools}:{os.environ["PATH"]}', HOME=str(tmp_path),
               GPTADMIN_HOME=str(tmp_path / 'home'), GPTADMIN_CLI_PATH=str(tmp_path / 'bin/gptadmin'),
               GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'), GPTADMIN_INSTALL_MODE='user',
               GPTADMIN_INSTALL_SILENT='1', GPTADMIN_DOWNLOAD_QUIET='1',
               REQUESTS=str(tmp_path / f'requests-{mode}'), ARCHIVE=str(archive),
               CAPTURE=str(tmp_path / f'args-{mode}'))
    for name in ('RELEASES_URL', 'CLI_URL', 'PKG_ALL_URL', 'PKG_HUB_URL', 'PKG_SHELLMCP_URL'):
        env.pop(name, None)
    if mode == 'api':
        env['API_FALLBACK'] = '1'
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True, text=True)
    out = result.stdout + result.stderr
    assert result.returncode == 0, out
    requests = (tmp_path / f'requests-{mode}').read_text().splitlines()
    v1248_package = 'https://github.com/megamen32/gptadmin_opensource/releases/download/v1248/bezhands-ubuntu-x64-full.tar.gz'
    v1248_matrix = 'https://github.com/megamen32/gptadmin_opensource/releases/download/v1248/bezhands-release-matrix.json'
    assert v1248_package in requests, out
    assert v1248_matrix in requests, out
    assert_cached_package((tmp_path / f'args-{mode}').read_text().splitlines(), v1248_package)
    assert v1248_package in result.stdout
    assert not any('v1247' in url for url in requests), requests
    assert any(url.endswith('/releases.atom') for url in requests) == (mode == 'atom')
    if mode == 'api':
        assert 'releases?per_page=100&page=1' in (tmp_path / f'requests-{mode}').read_text(), requests


def test_install_sh_exists():
    assert (DEPLOY / "install.sh").exists(), "deploy/install.sh not found"


def test_install_sh_has_shebang():
    content = (DEPLOY / "install.sh").read_text()
    assert content.startswith("#!/usr/bin/env bash") or content.startswith("#!/bin/bash"), \
        "install.sh missing bash shebang"


def test_install_sh_has_set_strict():
    content = (DEPLOY / "install.sh").read_text()
    assert "set -euo pipefail" in content or "set -e" in content, \
        "install.sh should use set -e for fail-fast"


def test_install_sh_references_download_url():
    content = (DEPLOY / "install.sh").read_text()
    assert EXPECTED_URL_FRAGMENT in content, \
        f"install.sh should reference {EXPECTED_URL_FRAGMENT}"


def test_explicit_executor_with_hub_is_noninteractive(tmp_path):
    tools = tmp_path / 'tools'
    tools.mkdir()
    curl = tools / 'curl'
    curl.write_text('#!/bin/sh\nwhile [ "$1" != "-o" ]; do shift; done\nprintf "#!/bin/sh\\nprintf \\\"%%s\\\\n\\\" \\\"\\$@\\\" > \\\"\\$CAPTURE\\\"\\n" > "$2"\n')
    curl.chmod(0o755)
    env = dict(os.environ, PATH=f'{tools}:{os.environ["PATH"]}', HOME=str(tmp_path),
               GPTADMIN_HOME=str(tmp_path / 'home'), GPTADMIN_CLI_PATH=str(tmp_path / 'bin/gptadmin'),
               GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'), GPTADMIN_INSTALL_MODE='user',
               GPTADMIN_INSTALL_ROLE='executor', GPTADMIN_SETUP_HUB_URL='https://fixture.example',
               GPTADMIN_DOWNLOAD_QUIET='1', RELEASES_URL='https://fixture.example/releases', CAPTURE=str(tmp_path / 'args'))
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env,
                            stdin=subprocess.DEVNULL, capture_output=True, text=True)
    assert result.returncode == 0, result.stderr
    args = (tmp_path / 'args').read_text().splitlines()
    assert '--silent' in args and '--user' in args and '--role' in args
    assert 'executor' in args and 'https://fixture.example' in args
    (tmp_path / 'config').mkdir()
    (tmp_path / 'config/gptadmin.env').touch()
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env,
                            stdin=subprocess.DEVNULL, capture_output=True, text=True)
    assert result.returncode == 0, result.stderr


def test_role_install_cannot_bypass_release_verification(tmp_path, monkeypatch):
    import pytest
    cli = runpy.run_path(str(ROOT / 'cli.py'), run_name='installer_test')
    monkeypatch.setenv('GPTADMIN_UPDATE_SKIP_MANIFEST', '1')
    archive = tmp_path / 'client.tar.gz'
    archive.write_bytes(b'not a verified release')
    with pytest.raises((SystemExit, ValueError)):
        cli['_verify_role_install_download'](
            'https://github.com/megamen32/gptadmin_opensource/releases/download/v1246/client.tar.gz', archive)


def test_bootstrap_replaces_file_and_symlink_and_cleans_temp(tmp_path):
    tools = tmp_path / 'tools'
    tools.mkdir()
    curl = tools / 'curl'
    curl.write_text('#!/bin/sh\nwhile [ "$1" != "-o" ]; do shift; done\nprintf "#!/bin/sh\\nexit 0\\n" > "$2"\n')
    curl.chmod(0o755)
    uname = tools / 'uname'
    uname.write_text('#!/bin/sh\nif [ "$1" = -s ]; then echo "$FAKE_OS"; else echo "$FAKE_ARCH"; fi\n')
    uname.chmod(0o755)
    entry = tmp_path / 'bin' / 'gptadmin'
    entry.parent.mkdir()
    slot = tmp_path / 'old-cli'
    slot.write_text('rollback')
    env = dict(os.environ, PATH=f'{tools}:{os.environ["PATH"]}',
               GPTADMIN_CLI_PATH=str(entry), GPTADMIN_HOME=str(tmp_path / 'home'),
               GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'), GPTADMIN_INSTALL_ACTION='update',
               GPTADMIN_DOWNLOAD_QUIET='1')
    for name in ('RELEASES_URL', 'CLI_URL', 'PKG_ALL_URL', 'PKG_HUB_URL', 'PKG_SHELLMCP_URL'):
        env.pop(name, None)
    env['RELEASES_URL'] = 'https://fixture.example/releases'
    for symlink, system, arch, package in ((False, 'Linux', 'x86_64', 'ubuntu-x64'),
                                           (True, 'Linux', 'aarch64', 'ubuntu-arm64'),
                                           (False, 'Darwin', 'x86_64', 'macos-x64'),
                                           (True, 'Darwin', 'arm64', 'macos-arm64')):
        env.update(FAKE_OS=system, FAKE_ARCH=arch)
        if entry.exists() or entry.is_symlink():
            entry.unlink()
        entry.symlink_to(slot) if symlink else entry.write_text('old executable')
        result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, check=True, capture_output=True, text=True)
        assert 'https://fixture.example/releases/' in result.stdout
        assert f'bezhands-{package}-full.tar.gz' in result.stdout
        assert not entry.is_symlink() and entry.read_text().startswith('#!/bin/sh')
        assert slot.read_text() == 'rollback'
        assert not list(entry.parent.glob('gptadmin.new.*'))
    entry.unlink()
    entry.mkdir()  # os.replace fails; the temporary file must still be removed.
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True)
    assert result.returncode != 0 and entry.is_dir()
    assert not list(entry.parent.glob('gptadmin.new.*'))


MANAGED_RELEASES = 'https://mirror.example/releases'


def _managed_node_fixture(tmp_path, manifest_commit='a' * 40, matrix_commit=None, node_artifacts='1'):
    """Fake host layout, release feed and Node package for managed-routing tests."""
    import io
    import json
    import tarfile
    tools = tmp_path / 'tools'
    tools.mkdir()
    for name, body in (
            ('uname', '#!/bin/sh\n[ "$1" = -s ] && echo Linux || echo x86_64\n'),
            ('id', '#!/bin/sh\necho 0\n')):
        tool = tools / name
        tool.write_text(body)
        tool.chmod(0o755)
    curl = tools / 'curl'
    curl.write_text(FULL_RELEASE + f'''
url = next(x for x in sys.argv[1:] if x.startswith('https://'))
out = Path(sys.argv[sys.argv.index('-o') + 1])
with open(os.environ['REQUESTS'], 'a') as handle: handle.write(url + '\\n')
repository = 'https://github.com/megamen32/gptadmin_opensource'
releases = os.environ.get('RELEASES_URL', repository + '/releases/download/v' + os.environ.get('MANAGED_RELEASE', '1260'))
matrix = {{'schema': 'gptadmin.release-matrix/v2', 'git_commit': os.environ['MATRIX_COMMIT'],
           'build_version': int(os.environ.get('MANAGED_MATRIX_VERSION', '1260'))}}
package_url = os.environ.get('GPTADMIN_NODE_PACKAGE_URL', releases + '/bezhands-full-linux-amd64.tar.gz')
_entry = {{'file': 'bezhands-full-linux-amd64.tar.gz', 'platform': 'linux', 'arch': 'amd64'}}
if os.environ.get('MATRIX_SUM') != 'absent':
    _entry['sha256'] = 'f' * 64 if os.environ.get('MATRIX_SUM') == 'wrong' else hashlib.sha256(Path(os.environ['ARCHIVE']).read_bytes()).hexdigest()
if os.environ.get('NODE_ARTIFACTS') == '1':
    matrix['node_artifacts'] = [_entry]
elif os.environ.get('NODE_ARTIFACTS') == 'malformed':
    matrix['node_artifacts'] = 'bezhands-full-linux-amd64.tar.gz'
elif os.environ.get('NODE_ARTIFACTS') == 'arm64-only':
    matrix['node_artifacts'] = [{{'file': 'bezhands-full-linux-arm64.tar.gz', 'platform': 'linux', 'arch': 'arm64'}}]
published = os.environ.get('PUBLISHED', '').split()
if published and url.startswith('https://api.github.com/') and not os.environ.get('API_DOWN'):
    out.write_text(json.dumps([release(int(version)) for version in published]))
elif published and url == repository + '/releases.atom':
    out.write_text('<feed xmlns="http://www.w3.org/2005/Atom">' + ''.join(
        f'<entry><id>tag:github.com,2008:Repository/123/v{{version}}</id><title>Bez Hands v{{version}}</title></entry>'
        for version in published) + '</feed>')
elif published and ('/releases/tag/v' in url or '/releases/expanded_assets/v' in url):
    out.write_text(feed_page(url, url.rsplit('/', 1)[1]))
elif url == repository + '/releases.atom':
    out.write_text('<feed xmlns="http://www.w3.org/2005/Atom">'
                   '<entry><id>tag:github.com,2008:Repository/123/node-v1188-bf482efe9972</id><title>GPTAdmin Node 1188</title></entry>'
                   '<entry><id>tag:github.com,2008:Repository/123/v1260</id><title>Bez Hands v1260</title></entry>'
                   '</feed>')
elif feed_page(url, 'v1260'):
    out.write_text(feed_page(url, 'v1260'))
elif url == releases + '/bezhands-release-matrix.json':
    if not os.environ.get('RELEASES_URL'):
        complete = full_matrix(matrix['build_version'], Path(os.environ['ARCHIVE']).read_bytes())
        matrix['artifacts'] = complete['artifacts']
        matrix['node_artifacts'] += [item for item in complete['node_artifacts'] if item['file'] != _entry['file']]
    out.write_text(json.dumps(matrix))
elif url == package_url:
    out.write_bytes(Path(os.environ['ARCHIVE']).read_bytes())
elif url == package_url + '.sha256':
    digest = '0' * 64 if os.environ.get('WRONG_SUM') else hashlib.sha256(Path(os.environ['ARCHIVE']).read_bytes()).hexdigest()
    out.write_text(digest + '  bezhands-full-linux-amd64.tar.gz\\n')
else:
    sys.exit(22)
''')
    curl.chmod(0o755)
    helper = ('import os, sys\n'
              'with open(os.environ["CAPTURE"], "a") as handle:\n'
              '    handle.write("\\n".join(sys.argv[1:]) + "\\n")\n'
              '    handle.write("unbuffered=%s\\n" % bool(sys.stdout.write_through or sys.stdout.line_buffering))\n')
    archive = tmp_path / 'node-pkg.tar.gz'
    with tarfile.open(archive, 'w:gz') as tar:
        for name, data in (
                ('manifest.json', json.dumps({'git_commit': manifest_commit, 'platform': 'linux', 'build_version': 1248}).encode()),
                ('scripts/gptadmin_node_manage.py', helper.encode()),
                ('scripts/gptadmin_node_probe.py', b''), ('scripts/gptadmin_node_autoupdate.py', b''),
                ('scripts/gptadmin_dns_sweb.py', b''), ('cli.py', b'')):
            info = tarfile.TarInfo(name)
            info.size = len(data)
            tar.addfile(info, io.BytesIO(data))
    binary = tmp_path / 'node/bin/gptadmin-node'
    binary.parent.mkdir(parents=True)
    binary.write_text('#!/bin/sh\n')
    binary.chmod(0o755)
    return dict(os.environ, PATH=f'{tools}:{os.environ["PATH"]}', HOME=str(tmp_path),
                GPTADMIN_CONFIG_DIR=str(tmp_path / 'config'), GPTADMIN_HOME=str(tmp_path / 'home'),
                GPTADMIN_CLI_PATH=str(tmp_path / 'bin/gptadmin'), GPTADMIN_NODE_BIN=str(binary),
                GPTADMIN_DOWNLOAD_QUIET='1', RELEASES_URL=MANAGED_RELEASES,
                ARCHIVE=str(archive), REQUESTS=str(tmp_path / 'requests'), CAPTURE=str(tmp_path / 'capture'),
                MATRIX_COMMIT=matrix_commit or manifest_commit, NODE_ARTIFACTS=node_artifacts)


@pytest.mark.parametrize("legacy_env", [False, True])
def test_invalid_install_action_leaves_existing_install_untouched(tmp_path, legacy_env):
    env = _managed_node_fixture(tmp_path)
    cli = Path(env['GPTADMIN_CLI_PATH'])
    # Stable original CLI must not be overwritten before dispatch validation.
    cli.parent.mkdir()
    cli.write_bytes(b'old-cli')
    if legacy_env:
        config = Path(env['GPTADMIN_CONFIG_DIR'])
        config.mkdir()
        (config / 'gptadmin.env').write_text('FIXTURE_MODE=1\n')
    env['GPTADMIN_INSTALL_ACTION'] = 'unrecognized'
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True, text=True)
    assert result.returncode != 0
    assert 'unknown GPTADMIN_INSTALL_ACTION' in result.stderr
    assert cli.read_bytes() == b'old-cli'
    assert not Path(env['REQUESTS']).exists()
    assert not Path(env['CAPTURE']).exists()


def test_managed_node_routes_to_guarded_site_upgrade(tmp_path):
    env = _managed_node_fixture(tmp_path)
    """A managed unified Node host must upgrade via the guarded helper, never set up a split copy."""
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True, text=True)
    assert result.returncode == 0, result.stdout + result.stderr
    assert (tmp_path / 'requests').read_text().splitlines() == [
        MANAGED_RELEASES + '/bezhands-release-matrix.json',
        MANAGED_RELEASES + '/bezhands-full-linux-amd64.tar.gz',
        MANAGED_RELEASES + '/bezhands-full-linux-amd64.tar.gz.sha256',
    ]
    args = (tmp_path / 'capture').read_text().splitlines()
    assert len(args) == 6 and args[0] == 'site-upgrade' and args[1] == '--package' and args[3] == '--target-revision'
    assert args[2].endswith('/bezhands-full-linux-amd64.tar.gz') and args[4] == 'a' * 40
    assert args[5] == 'unbuffered=True'  # the guard's step lines must stream live to systemd
    assert not (tmp_path / 'bin/gptadmin').exists() and not (tmp_path / 'home').exists()


def test_managed_node_default_resolves_full_tag_before_matrix(tmp_path):
    env = _managed_node_fixture(tmp_path)
    del env['RELEASES_URL']
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True, text=True)
    public = 'https://github.com/megamen32/gptadmin_opensource/releases'
    pinned = public + '/download/v1260'
    assert (tmp_path / 'requests').read_text().splitlines() == [
        API_FIRST, public + '.atom', public + '/tag/v1260', public + '/expanded_assets/v1260',
        pinned + '/bezhands-release-matrix.json',
        pinned + '/bezhands-full-linux-amd64.tar.gz',
        pinned + '/bezhands-full-linux-amd64.tar.gz.sha256',
    ]
    assert result.returncode == 0, result.stdout + result.stderr
    assert (tmp_path / 'capture').read_text().splitlines()[0] == 'site-upgrade'
    assert not (tmp_path / 'bin/gptadmin').exists() and not (tmp_path / 'home').exists()


@pytest.mark.parametrize('api_down', [False, True])
@pytest.mark.parametrize(('installed', 'published', 'chosen'), [
    (1273, '1278 1277 1276', 1276), (1276, '1278 1277 1276', 1277),
    (1277, '1277 1276', 1277), (1279, '1277 1276', 1277), (None, '1278 1277 1276', 1278)])
def test_managed_node_moves_one_release_at_a_time(tmp_path, api_down, installed, published, chosen):
    import json
    env = _managed_node_fixture(tmp_path)
    download = f'https://github.com/megamen32/gptadmin_opensource/releases/download/v{chosen}'
    del env['RELEASES_URL']
    # The fake network serves only this release; the installer has to choose it.
    env.update(PUBLISHED=published, MANAGED_RELEASE=str(chosen), MANAGED_MATRIX_VERSION=str(chosen))
    if api_down:
        env['API_DOWN'] = '1'
    if installed:
        (tmp_path / 'node/manifest.json').write_text(json.dumps({'build_version': installed}))
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True, text=True)
    assert result.returncode == 0, result.stdout + result.stderr
    assert download + '/bezhands-release-matrix.json' in (tmp_path / 'requests').read_text().splitlines()
    assert (tmp_path / 'capture').read_text().splitlines()[0] == 'site-upgrade'
    waits = installed and not api_down and chosen < max(map(int, published.split()))
    assert ('повторите команду' in result.stdout) == bool(waits)


def test_managed_node_default_refuses_wrong_full_matrix_before_package(tmp_path):
    env = _managed_node_fixture(tmp_path)
    del env['RELEASES_URL']
    env['MANAGED_MATRIX_VERSION'] = '1188'
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True, text=True)
    public = 'https://github.com/megamen32/gptadmin_opensource/releases'
    assert result.returncode != 0
    assert 'matrix does not match the selected Full release version' in result.stderr
    assert (tmp_path / 'requests').read_text().splitlines() == [
        API_FIRST, public + '.atom', public + '/tag/v1260', public + '/expanded_assets/v1260',
        public + '/download/v1260/bezhands-release-matrix.json']
    assert not (tmp_path / 'capture').exists()


def test_managed_node_preserves_explicit_package_and_release_urls(tmp_path):
    env = _managed_node_fixture(tmp_path)
    override = 'https://mirror.example/other-node-package.tar.gz'
    env['GPTADMIN_NODE_PACKAGE_URL'] = override
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True, text=True)
    assert result.returncode == 0, result.stdout + result.stderr
    assert (tmp_path / 'requests').read_text().splitlines() == [
        MANAGED_RELEASES + '/bezhands-release-matrix.json', override, override + '.sha256']
    assert (tmp_path / 'capture').read_text().splitlines()[0] == 'site-upgrade'


def test_managed_node_with_split_marker_reports_mixed_layout(tmp_path):
    """A managed Node next to split-install markers must fail closed before any download."""
    env = _managed_node_fixture(tmp_path)
    (tmp_path / 'home').mkdir()
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True, text=True)
    assert result.returncode == 1 and 'mixed layout' in result.stderr
    assert not (tmp_path / 'requests').exists()


@pytest.mark.parametrize('node_artifacts', ['0', 'malformed'])
def test_managed_node_refuses_release_without_node_artifacts_list(tmp_path, node_artifacts):
    """No usable node_artifacts list: no package is selected, so the helper can never run."""
    env = _managed_node_fixture(tmp_path, node_artifacts=node_artifacts)
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True, text=True)
    assert result.returncode == 1 and 'node_artifacts' in result.stderr, result.stdout + result.stderr
    assert (tmp_path / 'requests').read_text().splitlines() == [MANAGED_RELEASES + '/bezhands-release-matrix.json']
    assert not (tmp_path / 'capture').exists()


def test_managed_node_checksum_mismatch_stops_before_helper(tmp_path):
    """A package whose sha256 file disagrees must abort instead of handing over."""
    env = _managed_node_fixture(tmp_path)
    env['WRONG_SUM'] = '1'
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True, text=True)
    assert result.returncode == 1 and 'sha256 mismatch' in result.stderr
    assert (tmp_path / 'requests').read_text().splitlines() == [
        MANAGED_RELEASES + '/bezhands-release-matrix.json',
        MANAGED_RELEASES + '/bezhands-full-linux-amd64.tar.gz',
        MANAGED_RELEASES + '/bezhands-full-linux-amd64.tar.gz.sha256',
    ]
    assert not (tmp_path / 'capture').exists()


@pytest.mark.parametrize(('matrix_sum', 'message'), [
    ('wrong', 'matrix sha256'),
    ('absent', 'matrix sha256'),
    ('sidecar', 'sha256 mismatch'),
])
def test_managed_node_digest_binds_matrix_sidecar_and_package(tmp_path, matrix_sum, message):
    """The executed helper is bound to matrix sha256 == sidecar == package; any gap aborts before the helper."""
    env = _managed_node_fixture(tmp_path)
    if matrix_sum == 'sidecar':
        env['WRONG_SUM'] = '1'   # matrix is right, sidecar lies
    else:
        env['MATRIX_SUM'] = matrix_sum
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True, text=True)
    assert result.returncode == 1 and message in result.stderr, result.stderr
    assert not (tmp_path / 'capture').exists()


def test_managed_node_rejects_manifest_matrix_commit_mismatch(tmp_path):
    """Package manifest and release matrix must agree on the built commit."""
    env = _managed_node_fixture(tmp_path, manifest_commit='b' * 40, matrix_commit='a' * 40)
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True, text=True)
    assert result.returncode == 1 and 'does not match' in result.stderr
    assert not (tmp_path / 'capture').exists()


def test_managed_node_matrix_without_host_node_artifact_exits_before_package_download(tmp_path):
    """A matrix without a linux/<arch> node_artifacts entry must fail before any package download."""
    env = _managed_node_fixture(tmp_path, node_artifacts='arm64-only')
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True, text=True)
    assert result.returncode == 1 and 'release lists no node package for linux/amd64' in result.stderr
    assert (tmp_path / 'requests').read_text().splitlines() == [MANAGED_RELEASES + '/bezhands-release-matrix.json']


def test_android_installer_configures_github_self_repair():
    """Android must use the public GitHub client bundle and the unified self-repair path."""
    content = (DEPLOY / "install_android.sh").read_text()
    assert "bezhands-android-arm64-client.tar.gz" in content
    assert "SHELLMCP_AUTO_UPDATE=0" in content
    assert "SHELLMCP_SELF_REPAIR_DISABLE=0" in content
    assert "SHELLMCP_LEGACY_MANIFEST_UPDATE=0" in content
    assert "raw.githubusercontent.com/megamen32/gptadmin_opensource/main/deploy/install_android.sh" in content


def test_android_installer_reuses_existing_shellmcp_credentials():
    """Rerunning Android install must not rotate the stored agent credential."""
    content = (DEPLOY / "install_android.sh").read_text()
    assert '"$ENV_FILE"' in content
    assert 'SHELLMCP_TOKEN=$(read_existing_env SHELLMCP_TOKEN)' in content
    assert 'HUB_URL=$(read_existing_env HUB_URL)' in content


def test_android_installer_persists_explicit_hub_dns_server():
    """Android must preserve the resolver used by the Hub transport."""
    content = (DEPLOY / "install_android.sh").read_text()
    assert 'SHELLMCP_HUB_DNS_SERVER=${SHELLMCP_HUB_DNS_SERVER:-1.1.1.1:53}' in content
    assert 'SHELLMCP_HUB_DNS_SERVER=$SHELLMCP_HUB_DNS_SERVER' in content
    assert 'SHELLMCP_HUB_RESOLVE_TO=${SHELLMCP_HUB_RESOLVE_TO:-}' in content
    assert 'SHELLMCP_HUB_RESOLVE_TO=$SHELLMCP_HUB_RESOLVE_TO' in content


def test_install_win_exists():
    """Windows install script should exist in deploy/ or public/."""
    p1 = DEPLOY / "install_win.ps1"
    p2 = ROOT / "public" / "install_win.ps1"
    assert p1.exists() or p2.exists(), "install_win.ps1 not found in deploy/ or public/"


@pytest.mark.skipif(not shutil.which('pwsh'), reason='requires PowerShell')
def test_windows_maintenance_resolves_complete_release(tmp_path):
    build = runpy.run_path(str(ROOT / 'tools/build-windows-installer.py'))
    script = tmp_path / 'maintenance.ps1'
    script.write_text(build['maintenance_script'](
        (DEPLOY / 'install_win.ps1').read_text(encoding='utf-8-sig'),
        (DEPLOY / 'windows-gui/maintenance.ps1').read_text(encoding='utf-8-sig')),
        encoding='utf-8-sig')
    subprocess.run(['pwsh', '-NoProfile', '-File', ROOT / 'tests/e2e/install/windows_release_resolution.ps1',
                    '-Installer', script], check=True)


def test_install_win_has_powershell_syntax():
    """Windows installer should use iwr/Invoke-WebRequest."""
    for p in [DEPLOY / "install_win.ps1", ROOT / "public" / "install_win.ps1"]:
        if p.exists():
            content = p.read_text()
            assert "iwr" in content or "Invoke-WebRequest" in content, \
                "install_win.ps1 should use iwr or Invoke-WebRequest"
            return
    assert False, "install_win.ps1 not found"


def test_cli_has_version():
    """VERSION file should exist and be non-empty."""
    v = ROOT / "VERSION"
    assert v.exists(), "VERSION file not found"
    assert v.read_text().strip(), "VERSION file is empty"


def test_cli_setup_completion_does_not_print_raw_bearer_credentials():
    """Setup completion must keep the AdminPassword/OAuth boundary secret-safe."""
    content = (ROOT / "cli.py").read_text(encoding="utf-8")
    assert "API-Ключ (Bearer)" not in content
    assert "вставьте ключ" not in content
    assert 'became.bezrabotnyi.com/api.json' not in content


def test_install_completion_uses_product_auth_vocabulary():
    """The installer quickstart must not teach operators legacy credential names."""
    content = (DEPLOY / "install.sh").read_text(encoding="utf-8")
    assert "CTL_TOKEN" not in content
    assert "AdminPassword/OAuth" in content


def test_cli_bootstrap_runs_without_optional_cryptography_dependency():
    """A curl-installed CLI must reach setup even on stock Python.

    ``-S`` skips site-packages, matching the Ubuntu user-install failure mode
    where no project dependencies have been installed yet.
    """
    result = subprocess.run(
        [sys.executable, "-S", str(ROOT / "cli.py"), "--help"],
        check=False,
        capture_output=True,
        text=True,
    )
    assert result.returncode == 0, result.stderr


def test_node_dispatch_runs_without_site_packages_or_optional_python_dependencies():
    """The real Node CLI dispatch chain uses the Python standard library only."""
    result = subprocess.run(
        [sys.executable, "-S", str(ROOT / "cli.py"), "node", "--help"],
        check=False,
        capture_output=True,
        text=True,
    )
    assert result.returncode == 0, result.stderr
    assert "install" in result.stdout and "status" in result.stdout


def test_installed_node_cli_uses_managed_helper_without_touching_rollback(tmp_path):
    namespace = runpy.run_path(str(ROOT / 'cli.py'), run_name='gptadmin_test')
    select = namespace['_node_manager']
    slot = tmp_path / 'versions' / 'old'
    neighbor = slot / 'scripts' / 'gptadmin_node_manage.py'
    neighbor.parent.mkdir(parents=True)
    neighbor.write_text('old slot')
    (slot / 'cli.py').touch()
    entry = tmp_path / 'bin' / 'gptadmin'
    entry.parent.mkdir()
    entry.symlink_to(slot / 'cli.py')
    managed = tmp_path / 'lib' / 'gptadmin_node_manage.py'
    managed.parent.mkdir()
    managed.write_text('public helper')
    select.__globals__.update(CLI_PATH=entry, NODE_MANAGED_HELPER=managed,
                              INSTALL_DIR=tmp_path / 'install')
    assert select(entry) == managed
    assert select(slot / 'cli.py') == neighbor  # explicit portable bootstrap
    managed.unlink()
    assert select(entry) == neighbor  # clean bootstrap before helper exists
    assert entry.is_symlink() and neighbor.read_text() == 'old slot'


def test_openapi_schema_exists():
    """OpenAPI schema should be available for Custom GPT import."""
    p = ROOT / "public" / "openapi.yaml"
    assert p.exists(), "public/openapi.yaml not found"
    content = p.read_text()
    assert "openapi: 3.1.0" in content, "public/openapi.yaml should use OpenAPI 3.1.0"
    assert 'version: "1.0.0"' in content, "public/openapi.yaml should use a stable semver info.version"


def test_userscript_installable_url():
    """The userscript should be servable (file exists in public/)."""
    p = ROOT / "public" / "mcp-bridge.user.js"
    assert p.exists(), "public/mcp-bridge.user.js not found"


def test_cli_installs_zero_downtime_handover_components_on_system_linux():
    """System Linux installs must materialize the standby unit and handover helper."""
    content = (ROOT / "cli.py").read_text(encoding="utf-8")
    assert "gptadmin-hub-standby.service" in content
    assert "gptadmin-handover" in content
    assert "GPTADMIN_HANDOVER_DRAIN_SECONDS" in content
    assert "UNIT_PATH_HUB_STANDBY.write_text" in content


def test_handover_helper_requires_managed_nginx_upstream():
    """Zero-downtime switching must fail closed when nginx is not managed by GPTAdmin."""
    content = (ROOT / "cli.py").read_text(encoding="utf-8")
    assert "managed nginx upstream missing" in content
    assert "nginx -t; systemctl reload nginx" in content


def test_linux_cli_materializes_handover_helper_and_standby(tmp_path):
    """Linux branch must define and actually write both handover components."""
    if not sys.platform.startswith("linux"):
        return
    import runpy
    ns = runpy.run_path(str(ROOT / "cli.py"), run_name="gptadmin_install_contract")
    assert callable(ns.get("_write_handover_helper"))
    write_hub = ns["write_hub_unit"]
    g = write_hub.__globals__
    g["BIN_DIR"] = tmp_path / "bin"
    g["UNIT_PATH_HUB"] = tmp_path / "gptadmin-hub.service"
    g["UNIT_PATH_HUB_STANDBY"] = tmp_path / "gptadmin-hub-standby.service"
    g["IS_USER_INSTALL"] = False
    g["env_read"] = lambda: {}
    g["process_hardening_for_env"] = lambda _env: ""
    g["render_unit_with_hardening"] = lambda text, _hardening: text
    g["BIN_DIR"].mkdir(parents=True)
    write_hub(True, False)
    helper = g["BIN_DIR"] / "gptadmin-handover"
    assert helper.exists() and helper.stat().st_mode & 0o111
    assert g["UNIT_PATH_HUB_STANDBY"].exists()
    standby = g["UNIT_PATH_HUB_STANDBY"].read_text()
    assert "ExecStart=/usr/bin/env GPTADMIN_HUB_HOST=127.0.0.1 GPTADMIN_HUB_PORT=19001 HUB_PORT=19001" in standby
    assert "DRAIN_SECONDS=${GPTADMIN_HANDOVER_DRAIN_SECONDS:-65}" in helper.read_text()


def test_linux_node_install_writes_delegated_budget_unit(tmp_path):
    if not sys.platform.startswith("linux"):
        return
    import runpy
    ns = runpy.run_path(str(ROOT / "cli.py"), run_name="gptadmin_node_unit_contract")
    write_hub = ns["write_hub_unit"]
    g = write_hub.__globals__
    g["UNIT_PATH_HUB"] = tmp_path / "gptadmin-hub.service"
    g["IS_USER_INSTALL"] = False
    g["env_read"] = lambda: {"GPTADMIN_INSTALL_ROLE": "node"}
    g["process_hardening_for_env"] = lambda _env: ""
    write_hub(True, False)
    unit = g["UNIT_PATH_HUB"].read_text()
    assert f"ExecStart={g['BIN_DIR']}/gptadmin-node" in unit
    assert "Delegate=cpu memory" in unit
    assert "Environment=GPTADMIN_NODE_BUDGET=1" in unit
    g["IS_USER_INSTALL"] = True
    write_hub(True, False)
    unit = g["UNIT_PATH_HUB"].read_text()
    assert "Delegate=cpu memory" in unit
    assert "Environment=GPTADMIN_NODE_BUDGET=1" in unit


def test_android_installer_fails_closed_without_registered_hub_credential():
    source = (DEPLOY / "install_android.sh").read_text(encoding="utf-8")
    assert "unregistered random credential" in source
    assert "openssl rand -hex 16" not in source


def test_android_installer_takes_newest_release_with_its_package(tmp_path):
    """GitHub "Latest" and even the highest number may be Node-only; dev builds are not for phones."""
    bindir = tmp_path / 'bin'
    bindir.mkdir()
    curl = bindir / 'curl'
    curl.write_text("""#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$REQUESTS"
case "$*" in *api.github.com*)
  for row in node-v1301-aaaaaaaaaaaa:bezhands-android-arm64-client.tar.gz v1300:bezhands-full-linux-amd64.tar.gz \\
      v999:bezhands-android-arm64-client.tar.gz v1278-dev.1-aaaaaaaaaaaa:bezhands-android-arm64-client.tar.gz \\
      v1277:bezhands-android-arm64-client.tar.gz v1276:bezhands-android-arm64-client.tar.gz; do
    printf '    "tag_name": "%s",\\n        "name": "%s",\\n' "${row%%:*}" "${row#*:}"
  done ;;
*) exit 22 ;; esac
""")
    curl.chmod(0o755)
    env = {'PATH': f"{bindir}:{os.environ['PATH']}", 'PREFIX': str(tmp_path), 'HOME': str(tmp_path / 'home'),
           'REQUESTS': str(tmp_path / 'requests'), 'HUB_URL': 'https://hub.example',
           'SHELLMCP_TOKEN': 'fixture-token-0123456789', 'SHELLMCP_NAME': 'phone'}
    result = subprocess.run(['bash', str(DEPLOY / 'install_android.sh')], env=env, capture_output=True, text=True)
    assert result.returncode == 22, result.stderr
    assert '/releases/download/v1277/bezhands-android-arm64-client.tar.gz' in \
        (tmp_path / 'requests').read_text().splitlines()[-1]


def test_android_installer_recreates_termux_service_parent_before_autostart():
    source = (DEPLOY / "install_android.sh").read_text(encoding="utf-8")
    marker = 'if command -v sv-enable >/dev/null 2>&1; then\n  mkdir -p "${PREFIX:-/data/data/com.termux/files/usr}/var/service"'
    assert marker in source
    assert source.index(marker) < source.index('sv-enable "$SERVICE_NAME"')


def test_android_installer_rejects_malformed_multiline_credentials():
    source = (DEPLOY / "install_android.sh").read_text(encoding="utf-8")
    assert "must be one non-whitespace line" in source
    assert '[[ "$SHELLMCP_TOKEN" =~ [[:space:]] ]]' in source


def test_android_installer_requires_real_autostart_process():
    source = (DEPLOY / "install_android.sh").read_text(encoding="utf-8")
    assert 'sv status "$SERVICE_NAME"' in source
    assert "did not remain running after install" in source
    assert 'kill -0 "$shellmcp_pid"' in source
