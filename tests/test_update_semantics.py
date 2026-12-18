from pathlib import Path
from types import SimpleNamespace
import json
import hashlib
import re
import pytest
import subprocess
import os
import sys

import cli

ROOT = Path(__file__).resolve().parents[1]
CLI = ROOT / "cli.py"


@pytest.mark.parametrize(('hub', 'shell', 'hub_url', 'expected'), [
    (True, True, 'hub', ('all', 'all')),
    (True, False, 'hub', ('hub', 'hub')),
    (True, False, None, ('hub', 'all')),
    (False, True, 'hub', ('shellmcp', 'client')),
])
def test_update_package_choice(hub, shell, hub_url, expected):
    assert cli._update_package_choice(hub, shell, 'all', hub_url, 'client') == expected


def test_newer_installed_version_skip_preserves_existing_config_bytes(tmp_path):
    config = tmp_path / 'config'
    config.mkdir()
    original = b'# unchanged legacy file\nINSTALL_HUB=false\nINSTALL_SHELLMCP=true\nGPTADMIN_AUTO_UPDATE=false\n'
    (config / 'gptadmin.env').write_bytes(original)
    install = tmp_path / 'install'
    install.mkdir()
    (install / 'gptadmin_installed_build.json').write_text('{"build_version": 9999}')
    package = tmp_path / 'gptadmin-ubuntu-x64-client.tar.gz'
    package.write_bytes(b'candidate')
    (tmp_path / 'gptadmin-release-matrix.json').write_text(json.dumps({
        'build_version': 1246, 'artifacts': [{'file': package.name, 'size': 9, 'sha256': hashlib.sha256(b'candidate').hexdigest()}]}))
    env = dict(os.environ, GPTADMIN_INSTALL_MODE='user', GPTADMIN_USER_HOME=str(tmp_path / 'home'),
               GPTADMIN_CONFIG_DIR=str(config), GPTADMIN_HOME=str(install),
               GPTADMIN_CLI_PATH=str(tmp_path / 'bin/gptadmin'), PYTHONDONTWRITEBYTECODE='1')
    for key in ('GPTADMIN_AUTH_MODE', 'GPTADMIN_UPDATE_SKIP_MANIFEST', 'GPTADMIN_RELEASE_MATRIX_URL'):
        env.pop(key, None)
    result = subprocess.run([sys.executable, str(CLI), '--user', 'update', '--pkg-shellmcp', str(package)],
                            env=env, capture_output=True, text=True, timeout=15)
    assert result.returncode == 0 and 'already up to date' in result.stdout, result.stderr
    assert (config / 'gptadmin.env').read_bytes() == original


@pytest.mark.parametrize(('flags', 'artifact'), [
    ((True, True), 'gptadmin-ubuntu-x64-full.tar.gz'),
    ((True, False), 'gptadmin-ubuntu-x64-full.tar.gz'),
    ((False, True), 'gptadmin-ubuntu-x64-client.tar.gz'),
])
def test_legacy_update_resolves_numeric_full_release_before_manifest(monkeypatch, tmp_path, flags, artifact):
    base = 'https://github.com/megamen32/gptadmin_opensource/releases/'
    monkeypatch.setattr(cli, 'need_root', lambda: None)
    monkeypatch.setattr(cli, '_reject_legacy_update_for_unified_node', lambda: None)
    monkeypatch.setattr(cli, '_update_runtime_paths', lambda: [])
    monkeypatch.setattr(cli, 'env_read', lambda: {'INSTALL_HUB': str(flags[0]).lower(), 'INSTALL_SHELLMCP': str(flags[1]).lower()})
    monkeypatch.setattr(cli, 'env_set_many', lambda *_: None)
    monkeypatch.setattr(cli, 'env_remove_keys', lambda *_: None)
    monkeypatch.setattr(cli, 'ensure_shellmcp_default_user', lambda *_: None)
    monkeypatch.setattr(cli, 'ensure_shellmcp_identity_env', lambda *_: None)
    monkeypatch.setattr(cli, '_remove_known_legacy_standalone_token', lambda *_: None)
    monkeypatch.setattr(cli, '_known_standalone_admin_credentials', lambda *_: [])
    monkeypatch.setattr(cli, '_prepare_standalone_credentials', lambda *_: None)
    monkeypatch.setattr(cli, '_published_full_release', lambda: (1246, {artifact}))
    monkeypatch.delenv('GPTADMIN_UPDATE_SKIP_MANIFEST', raising=False)
    seen = []
    def metadata(url):
        seen.append(url)
        return {'sha256': 'a' * 64, 'size': 1, 'build_version': 1246}
    monkeypatch.setattr(cli, '_remote_artifact_build_info', metadata)
    monkeypatch.setattr(cli, '_installed_build_info', lambda *_: {'build_version': 1247})
    args = SimpleNamespace(hub=False, shellmcp=False, no_hub=False, no_shellmcp=False,
        pkg_all=base+'latest/download/gptadmin-ubuntu-x64-full.tar.gz',
        pkg_hub=base+'latest/download/gptadmin-ubuntu-x64-full.tar.gz',
        pkg_shellmcp=base+'latest/download/gptadmin-ubuntu-x64-client.tar.gz', force=False, auto=False)
    cli.cmd_update(args)
    assert seen == [base+'download/v1246/'+artifact]


@pytest.mark.parametrize(('entries', 'expected_version'), [
    (((1248, 'Bez Hands v1248'), (1247, 'GPTAdmin v1247')), 1248),
    (((1249, 'GPTAdmin v1249'), (1248, 'Bez Hands v1248')), 1249),
    (((1247, 'GPTAdmin v1247'),), 1247),
    (((1248, 'Bez Hands 1248'), (1247, 'GPTAdmin v1247')), 1247),
])
def test_published_full_release_accepts_bez_hands_title(monkeypatch, entries, expected_version):
    """_published_full_release must accept "Bez Hands v<N>" titles next to "GPTAdmin v<N>", taking the highest."""
    cli._published_full_release.cache_clear()
    feed = '<feed xmlns="http://www.w3.org/2005/Atom">' + ''.join(
        f'<entry><id>tag:github.com,2008:Repository/1/v{version}</id><title>{title}</title></entry>'
        for version, title in entries) + '</feed>'

    def metadata(url, limit):
        if url.endswith('/releases.atom'):
            return feed.encode()
        if url.endswith('/gptadmin-release-matrix.json'):
            version = int(re.search(r'/v(\d+)/', url).group(1))
            return json.dumps({'schema': 'gptadmin.release-matrix/v2', 'build_version': version,
                               'artifacts': [{'file': 'gptadmin-ubuntu-x64-full.tar.gz'}]}).encode()
        raise AssertionError(url)

    monkeypatch.setattr(cli, '_read_release_metadata', metadata)
    version, assets = cli._published_full_release()
    assert version == expected_version
    assert assets == {'gptadmin-ubuntu-x64-full.tar.gz'}


def test_local_hub_health_accepts_current_go_hub_version_contract(monkeypatch):
    """The updater must accept the live Go Hub name, not only the old underscore spelling."""
    monkeypatch.setattr(
        cli.subprocess,
        "run",
        lambda *_args, **_kwargs: subprocess.CompletedProcess(
            [], 0, stdout='{"ok":true,"name":"gptadmin-go-hub","build_version":"148"}', stderr=""
        ),
    )

    assert cli.wait_local_hub_health({"HUB_PORT": "9001"}, timeout_s=1) is True


def test_update_reads_canonical_release_manifest_artifact_list(monkeypatch):
    class Response:
        def __enter__(self):
            return self

        def __exit__(self, *_args):
            return False

        def read(self):
            return json.dumps(
                {
                    "schema": "gptadmin.release-matrix/v2",
                    "build_version": 9,
                    "git_commit": "b" * 40,
                    "artifacts": [
                        {
                            "file": "gptadmin-ubuntu-x64-full.tar.gz",
                            "sha256": "a" * 64,
                            "size": 42,
                        }
                    ],
                }
            ).encode()

    monkeypatch.setattr(cli.urllib.request, "urlopen", lambda *_args, **_kwargs: Response())

    info = cli._remote_artifact_build_info("https://mirror.example/gptadmin-ubuntu-x64-full.tar.gz")

    assert info["sha256"] == "a" * 64
    assert info["size"] == 42
    assert info["build_version"] == 9
    assert info["git_commit"] == "b" * 40



def test_download_accepts_plain_local_package_path(tmp_path: Path):
    source = tmp_path / "candidate.tar.gz"
    destination = tmp_path / "downloaded.tar.gz"
    source.write_bytes(b"local package bytes")

    cli.download(str(source), destination)

    assert destination.read_bytes() == source.read_bytes()


def test_update_reads_sibling_matrix_for_plain_local_package(monkeypatch, tmp_path: Path):
    package = tmp_path / "gptadmin-linux-amd64.tar.gz"
    payload = b"exact local artifact"
    package.write_bytes(payload)
    matrix = {
        "schema": "gptadmin.release-matrix/v2",
        "build_version": 1002,
        "build_ts": "2026-09-06T00:00:00Z",
        "git_commit": "c" * 40,
        "artifacts": [
            {
                "file": package.name,
                "sha256": hashlib.sha256(payload).hexdigest(),
                "size": len(payload),
                "build_version": 1002,
                "git_commit": "c" * 40,
            }
        ],
    }
    (tmp_path / "gptadmin-release-matrix.json").write_text(json.dumps(matrix))
    monkeypatch.delenv("GPTADMIN_RELEASE_MATRIX_URL", raising=False)
    monkeypatch.delenv("GPTADMIN_UPDATE_SKIP_MANIFEST", raising=False)

    info = cli._remote_artifact_build_info(str(package))

    assert info["sha256"] == hashlib.sha256(payload).hexdigest()
    assert info["size"] == len(payload)
    assert info["build_version"] == 1002
    assert info["git_commit"] == "c" * 40


def test_update_reads_sibling_matrix_for_file_url(monkeypatch, tmp_path: Path):
    package = tmp_path / "gptadmin-linux-amd64.tar.gz"
    payload = b"file url artifact"
    package.write_bytes(payload)
    (tmp_path / "gptadmin-release-matrix.json").write_text(json.dumps({
        "schema": "gptadmin.release-matrix/v2",
        "build_version": 1003,
        "artifacts": [{
            "file": package.name,
            "sha256": hashlib.sha256(payload).hexdigest(),
            "size": len(payload),
        }],
    }))
    monkeypatch.delenv("GPTADMIN_RELEASE_MATRIX_URL", raising=False)
    monkeypatch.delenv("GPTADMIN_UPDATE_SKIP_MANIFEST", raising=False)

    info = cli._remote_artifact_build_info(package.as_uri())

    assert info["sha256"] == hashlib.sha256(payload).hexdigest()
    assert info["size"] == len(payload)
    assert info["build_version"] == 1003

def test_update_rejects_download_that_does_not_match_manifest(tmp_path: Path):
    package = tmp_path / "package.tar.gz"
    package.write_bytes(b"actual bytes")
    metadata = {"sha256": hashlib.sha256(b"expected bytes").hexdigest(), "size": len(b"expected bytes")}

    with pytest.raises(SystemExit):
        cli._verify_downloaded_artifact(package, metadata)


def test_update_rejects_missing_manifest_metadata_when_required(monkeypatch, tmp_path: Path):
    """Normal updates must not install an artifact that has no published digest."""
    monkeypatch.delenv("GPTADMIN_UPDATE_SKIP_MANIFEST", raising=False)
    package = tmp_path / "package.tar.gz"
    package.write_bytes(b"unsigned bytes")

    with pytest.raises(SystemExit):
        try:
            cli._verify_downloaded_artifact(package, {}, require_metadata=True)
        except SystemExit:
            raise
        except Exception as exc:
            pytest.fail(f"missing metadata raised the wrong error: {exc}")


def test_runtime_binary_install_replaces_running_binary_atomically(tmp_path: Path):
    """Updating a live executable must not write through the existing inode."""
    source = tmp_path / "source"
    destination = tmp_path / "bin" / "gptadmin_hub"
    source.write_bytes(b"version-new")
    destination.parent.mkdir()
    destination.write_bytes(b"version-old")

    cli._install_runtime_binary(source, destination)

    assert destination.read_bytes() == b"version-new"
    assert destination.stat().st_mode & 0o111
    assert not list(destination.parent.glob("*.new"))


def test_update_restores_auth_material_if_package_install_rewrites_env(monkeypatch, tmp_path):
    """An interrupted/package update must not invalidate existing JWTs."""
    monkeypatch.setenv("GPTADMIN_UPDATE_SKIP_MANIFEST", "1")
    env_file = tmp_path / "gptadmin.env"
    original = {
        "CTL_TOKEN": "ctl-before",
        "SHELLMCP_TOKEN": "shell-before",
        "SHELL_TOKEN": "shell-before",
        "ROOTD_TOKEN": "rootd-before",
        "ROOTD_UPDATE_TOKEN": "rootd-update-before",
        "ADMIN_PASSWORD": "admin-before",
        "OAUTH_CLIENT_SECRET": "oauth-before",
        "GPTADMIN_CODEX_MCP_BEARER": "jwt-before",
        "GPTADMIN_SLOT_COMPUTER_USE": "disabled",
        "GPTADMIN_SLOT_BROWSER_USE": "inherit",
        "GPTADMIN_SLOT_SECRETS": "builtin",
        "INSTALL_HUB": "true",
    }
    env_file.write_text("\n".join(f"{key}={value}" for key, value in original.items()) + "\n")

    monkeypatch.setattr(cli, "ENV_FILE", env_file)
    monkeypatch.setattr(cli, "UNIT_PATH_HUB", tmp_path / "hub.unit")
    monkeypatch.setattr(cli, "UNIT_PATH_SHELLMCP", tmp_path / "shell.unit")
    monkeypatch.setattr(cli, "BIN_DIR", tmp_path / "bin")
    monkeypatch.setattr(cli, "INSTALL_DIR", tmp_path / "install")
    monkeypatch.setattr(cli, "CLI_PATH", tmp_path / "bin" / "gptadmin")
    monkeypatch.setattr(cli, "need_root", lambda: None)
    monkeypatch.setattr(cli, "download", lambda _url, path: path.write_bytes(b"package"))
    monkeypatch.setattr(cli, "install_component_from_pkg", lambda _pkg, _component: env_file.write_text("HUB_URL=http://127.0.0.1:9001\n"))
    monkeypatch.setattr(cli, "_remote_artifact_build_info", lambda _url: {})
    monkeypatch.setattr(cli, "_installed_build_info", lambda _env, _hub: {})
    monkeypatch.setattr(cli, "svc_stop_multi", lambda _pairs: None)
    monkeypatch.setattr(cli, "_write_installed_build_marker", lambda _info, _pkg: None)
    monkeypatch.setattr(cli, "_cleanup_obsolete_runtime_files", lambda: None)
    monkeypatch.setattr(cli, "write_hub_unit", lambda *_args: None)
    monkeypatch.setattr(cli, "write_shellmcp_unit", lambda *_args: None)
    monkeypatch.setattr(cli, "svc_daemon_reload", lambda: None)
    monkeypatch.setattr(cli, "svc_enable_start", lambda *_args: None)
    monkeypatch.setattr(cli, "wait_local_hub_health", lambda *_args, **_kwargs: True)
    monkeypatch.setattr(cli, "svc_autoupdate_enable_start", lambda *_args: None)
    monkeypatch.setattr(cli, "auto_configure_ai_mcp_clients", lambda *_args: None)
    monkeypatch.setattr(cli, "_run_hub_candidate_pre_restart_gate", lambda *_args, **_kwargs: {"status": "passed", "client_origin": "https://client.example", "target": "shell:test"})
    monkeypatch.setattr(cli, "_update_runtime_paths", lambda: [])

    cli.cmd_update(SimpleNamespace(
        hub=False,
        shellmcp=False,
        no_hub=False,
        no_shellmcp=True,
        pkg_all="https://example.test/all.tgz",
        pkg_hub="https://example.test/hub.tgz",
        pkg_shellmcp=None,
        force=True,
        auto=False,
    ))

    after = cli.env_read()
    for key, value in original.items():
        if key == "INSTALL_HUB":
            continue
        assert after[key] == value


def test_update_node_role_installs_node_binary_not_hub(monkeypatch, tmp_path):
    """A node-role install updating Hub+ShellMCP must install the node binary."""
    monkeypatch.setenv("GPTADMIN_UPDATE_SKIP_MANIFEST", "1")
    env_file = tmp_path / "gptadmin.env"
    env_file.write_text(
        "\n".join([
            "INSTALL_HUB=true",
            "INSTALL_SHELLMCP=true",
            "GPTADMIN_INSTALL_ROLE=node",
        ]) + "\n"
    )

    monkeypatch.setattr(cli, "ENV_FILE", env_file)
    monkeypatch.setattr(cli, "UNIT_PATH_HUB", tmp_path / "hub.unit")
    monkeypatch.setattr(cli, "UNIT_PATH_SHELLMCP", tmp_path / "shell.unit")
    monkeypatch.setattr(cli, "UNIT_PATH_GREPMESH", tmp_path / "grepmesh.unit")
    monkeypatch.setattr(cli, "BIN_DIR", tmp_path / "bin")
    monkeypatch.setattr(cli, "INSTALL_DIR", tmp_path / "install")
    monkeypatch.setattr(cli, "CLI_PATH", tmp_path / "bin" / "gptadmin")
    monkeypatch.setattr(cli, "need_root", lambda: None)
    monkeypatch.setattr(cli, "download", lambda _url, path: path.write_bytes(b"package"))
    installed = []
    monkeypatch.setattr(cli, "install_component_from_pkg", lambda _pkg, component: installed.append(component))
    monkeypatch.setattr(cli, "_remote_artifact_build_info", lambda _url: {})
    monkeypatch.setattr(cli, "_installed_build_info", lambda _env, _hub: {})
    monkeypatch.setattr(cli, "svc_stop_multi", lambda _pairs: None)
    monkeypatch.setattr(cli, "_write_installed_build_marker", lambda _info, _pkg: None)
    monkeypatch.setattr(cli, "_cleanup_obsolete_runtime_files", lambda: None)
    monkeypatch.setattr(cli, "write_hub_unit", lambda *_args: None)
    monkeypatch.setattr(cli, "write_shellmcp_unit", lambda *_args: None)
    monkeypatch.setattr(cli, "write_grepmesh_unit", lambda *_args: None)
    monkeypatch.setattr(cli, "svc_daemon_reload", lambda: None)
    monkeypatch.setattr(cli, "svc_enable_start", lambda *_args: None)
    monkeypatch.setattr(cli, "svc_restart", lambda *_args: None)
    monkeypatch.setattr(cli, "svc_disable_stop", lambda *_args: None)
    monkeypatch.setattr(cli, "wait_local_hub_health", lambda *_args, **_kwargs: True)
    monkeypatch.setattr(cli, "svc_autoupdate_enable_start", lambda *_args: None)
    monkeypatch.setattr(cli, "auto_configure_ai_mcp_clients", lambda *_args: None)
    monkeypatch.setattr(cli, "maybe_autoapprove_local_shellmcp", lambda *_args: None)
    monkeypatch.setattr(cli, "_require_real_local_shell_exec", lambda *_args, **_kwargs: {"target": "shell:test"})
    monkeypatch.setattr(cli, "_require_reader_origin", lambda *_args: None)
    monkeypatch.setattr(cli, "_require_coordinated_standby", lambda: None)
    monkeypatch.setattr(cli, "_configure_builtin_grepmesh", lambda _env, _enabled: False)
    monkeypatch.setattr(cli, "_run_hub_candidate_pre_restart_gate", lambda *_args, **_kwargs: {"status": "passed", "client_origin": "https://client.example", "target": "shell:test"})
    monkeypatch.setattr(cli, "_update_runtime_paths", lambda: [])

    cli.cmd_update(SimpleNamespace(
        hub=False,
        shellmcp=False,
        no_hub=False,
        no_shellmcp=False,
        pkg_all="https://example.test/all.tgz",
        pkg_hub="https://example.test/hub.tgz",
        pkg_shellmcp=None,
        force=True,
        auto=False,
    ))

    assert installed == ["node", "shellmcp"]


def test_update_prefers_explicit_component_flags_over_stale_files():
    text = CLI.read_text()
    assert "if 'INSTALL_HUB' in env else" in text
    assert "if 'INSTALL_SHELLMCP' in env else" in text


def test_sync_oauth_origin_repairs_stale_internal_fallback_when_frp_is_enabled():
    """FRP installs must not publish a loopback/private Hub origin after update."""
    env = {
        "FRP_ENABLE": "true",
        "FRP_SUBDOMAIN": "your-subdomain",
        "FRP_DOMAIN": "t.became.bezrabotnyi.com",
        "HUB_PUBLIC_URL": "http://203.0.113.10:9001",
        "HUB_URL": "http://127.0.0.1:9001",
    }

    cli.sync_oauth_origin_env(env)

    expected = "https://your-subdomain.t.became.bezrabotnyi.com"
    assert env["HUB_PUBLIC_URL"] == expected
    assert env["PUBLIC_ORIGIN"] == expected
    assert env["MCP_RESOURCE"] == expected


def test_sync_oauth_origin_preserves_explicit_public_origin_over_loopback_hub():
    """Token issuance must not silently replace the Hub's published identity."""
    env = {
        "HUB_URL": "http://127.0.0.1:9001",
        "PUBLIC_ORIGIN": "https://u-example.t.became.bezrabotnyi.com/",
        "MCP_RESOURCE": "https://u-example.t.became.bezrabotnyi.com/",
    }

    cli.sync_oauth_origin_env(env)

    expected = "https://u-example.t.became.bezrabotnyi.com"
    assert env["PUBLIC_ORIGIN"] == expected
    assert env["MCP_RESOURCE"] == expected


def test_sync_oauth_origin_preserves_explicit_public_origin_when_frp_is_enabled():
    """A transport hostname must not replace the owner-selected MCP identity."""
    env = {
        "FRP_ENABLE": "true",
        "FRP_SUBDOMAIN": "your-subdomain",
        "FRP_DOMAIN": "t.became.bezrabotnyi.com",
        "HUB_PUBLIC_URL": "https://mcp.bezrabotnyi.com",
        "PUBLIC_ORIGIN": "https://mcp.bezrabotnyi.com",
        "MCP_RESOURCE": "https://mcp.bezrabotnyi.com",
    }

    cli.sync_oauth_origin_env(env)

    expected = "https://mcp.bezrabotnyi.com"
    assert env["HUB_PUBLIC_URL"] == expected
    assert env["PUBLIC_ORIGIN"] == expected
    assert env["MCP_RESOURCE"] == expected



def test_bundled_shellmcp_normalizes_legacy_public_hub_url_to_loopback():
    env = {
        "HUB_PORT": "9001",
        "HUB_PUBLIC_URL": "https://u-example.t.became.bezrabotnyi.com",
        "PUBLIC_ORIGIN": "https://u-example.t.became.bezrabotnyi.com",
        "MCP_RESOURCE": "https://u-example.t.became.bezrabotnyi.com",
        "HUB_URL": "https://u-example.t.became.bezrabotnyi.com",
        "SHELLMCP_TRANSPORT": "polling",
        "SHELLMCP_QUEUE": "1",
        "QUEUE_URL": "https://u-example.t.became.bezrabotnyi.com/queue",
    }

    cli.normalize_bundled_shellmcp_hub_url(env, True, True)

    assert env["HUB_URL"] == "http://127.0.0.1:9001"
    assert env["QUEUE_URL"] == "http://127.0.0.1:9001/queue"
    assert env["HUB_PUBLIC_URL"] == "https://u-example.t.became.bezrabotnyi.com"
    assert env["PUBLIC_ORIGIN"] == "https://u-example.t.became.bezrabotnyi.com"
    assert env["MCP_RESOURCE"] == "https://u-example.t.became.bezrabotnyi.com"


def test_node_role_install_keeps_standalone_executor_hub_url():
    """A role-node update must not re-point a standalone executor to the local Hub.

    The node runtime serves its local queue through its own embedded executor, so
    a pre-existing standalone executor on that host keeps polling its own Hub;
    against the local Hub its credential 401s and it cannot self-enroll.
    """
    env = {
        "HUB_PORT": "9001",
        "HUB_URL": "https://fleet.example",
        "QUEUE_URL": "https://fleet.example/queue",
        "SHELLMCP_TRANSPORT": "polling",
        "SHELLMCP_QUEUE": "1",
        "GPTADMIN_INSTALL_ROLE": "node",
    }

    cli.normalize_bundled_shellmcp_hub_url(env, True, True)

    assert env["HUB_URL"] == "https://fleet.example"
    assert env["QUEUE_URL"] == "https://fleet.example/queue"


def test_shell_only_install_keeps_remote_hub_url():
    env = {
        "HUB_URL": "https://remote-hub.example",
        "SHELLMCP_TRANSPORT": "polling",
        "QUEUE_URL": "https://remote-hub.example/queue",
    }

    cli.normalize_bundled_shellmcp_hub_url(env, False, True)

    assert env["HUB_URL"] == "https://remote-hub.example"
    assert env["QUEUE_URL"] == "https://remote-hub.example/queue"

def test_cleanup_removes_obsolete_shellmcp_primary_override(monkeypatch, tmp_path):
    """Updates must stop an old drop-in from splitting Hub and Shell credentials."""
    systemd_dir = tmp_path / "systemd"
    dropins = systemd_dir / "shellmcp.service.d"
    dropins.mkdir(parents=True)
    obsolete = dropins / "90-go-primary.conf"
    newer_obsolete = dropins / "95-go-primary.conf"
    preserved = dropins / "80-spool-readable.conf"
    legacy_user = dropins / "100-gptadmin-user-mode.conf"
    legacy_no_update = dropins / "110-user-mode-no-self-update.conf"
    legacy_access = dropins / "120-config-dir-access.conf"
    legacy_zz = dropins / "zz-user-mode-no-self-update.conf"
    obsolete.write_text("[Service]\nEnvironmentFile=/etc/gptadmin/go-shellmcp-primary.env\n")
    newer_obsolete.write_text("[Service]\nEnvironmentFile=/etc/gptadmin/go-shellmcp.env\n")
    preserved.write_text("[Service]\nExecStartPre=/usr/bin/true\n")
    legacy_user.write_text("[Service]\nUser=admin\nGroup=admin\n")
    legacy_no_update.write_text("[Service]\nEnvironment=SHELLMCP_AUTO_UPDATE=0\n")
    legacy_access.write_text("[Service]\nExecStartPre=/usr/bin/true\n")
    legacy_zz.write_text("[Service]\nEnvironment=ROOTD_AUTO_UPDATE=0\n")

    monkeypatch.setattr(cli, "IS_MACOS", False)
    monkeypatch.setattr(cli, "IS_USER_INSTALL", False)
    monkeypatch.setattr(cli, "SYSTEMD_DIR", systemd_dir)
    monkeypatch.setattr(cli, "SYSTEMD_SHELLMCP", "shellmcp.service")
    monkeypatch.setattr(cli, "BIN_DIR", tmp_path / "bin")
    monkeypatch.setattr(cli, "CLI_PATH", tmp_path / "bin" / "gptadmin")

    cli._cleanup_obsolete_runtime_files()

    assert not obsolete.exists()
    assert not newer_obsolete.exists()
    assert preserved.exists()
    assert not legacy_user.exists()
    assert not legacy_no_update.exists()
    assert not legacy_access.exists()
    assert not legacy_zz.exists()



def test_local_shell_exec_verifier_retries_a_stranded_job(monkeypatch):
    clock = [0.0]
    posted: list[tuple[str, str]] = []

    monkeypatch.setattr(cli.time, "monotonic", lambda: clock[0])
    monkeypatch.setattr(cli.time, "sleep", lambda seconds: clock.__setitem__(0, clock[0] + seconds))
    monkeypatch.setattr(cli, "_load_local_shellmcp_identity", lambda *_args, **_kwargs: {"public_key": "pk"})
    monkeypatch.setattr(cli, "_normalize_local_shell_identity", lambda identity: identity)
    monkeypatch.setattr(cli, "_server_matches_local_shell_identity", lambda *_args, **_kwargs: True)
    monkeypatch.setattr(cli, "make_mcp_bearer_token", lambda *_args, **_kwargs: "token")

    def fake_http(_base, method, path, **kwargs):
        if method == "GET" and path.startswith("/mcp-relay/servers"):
            return {"servers": [{"server_id": "shell:local", "status": "online"}], "instructions": "Verifier fixture instructions.", "context": "verifier-context"}
        if method == "POST" and path == "/mcp-relay/call":
            assert kwargs["payload"]["context"] == "verifier-context"
            marker = kwargs["payload"]["arguments"]["cmd"].split("'")[1]
            job_id = f"job-{len(posted) + 1}"
            posted.append((job_id, marker))
            return {"status": "running", "job_id": job_id}
        if method == "POST" and path == "/mcp" and kwargs["payload"]["method"] == "tasks/get":
            assert kwargs["extra_headers"]["MCP-Protocol-Version"] == "2026-07-28"
            assert kwargs["extra_headers"]["Mcp-Method"] == "tasks/get"
            assert "io.modelcontextprotocol/tasks" in kwargs["payload"]["params"]["_meta"]["io.modelcontextprotocol/clientCapabilities"]["extensions"]
            job_id = kwargs["payload"]["params"]["taskId"]
            return {"jsonrpc": "2.0", "id": 2, "result": {
                "resultType": "complete", "taskId": job_id,
                "status": "working" if job_id == "job-1" else "completed",
                "pollIntervalMs": 1000,
                **({"result": {"structuredContent": {"stdout": posted[1][1]}}} if job_id == "job-2" else {}),
            }}
        raise AssertionError((method, path, kwargs))

    monkeypatch.setattr(cli, "_candidate_http", fake_http)

    result = cli._require_real_local_shell_exec({"HUB_PORT": "9001"}, timeout_s=9)

    assert result["status"] == "passed"
    assert result["job_id"] == "job-2"
    assert result["attempts"] == 2


def test_local_shell_exec_verifier_fails_when_all_probe_jobs_stall(monkeypatch):
    clock = [0.0]
    posted: list[str] = []

    monkeypatch.setattr(cli.time, "monotonic", lambda: clock[0])
    monkeypatch.setattr(cli.time, "sleep", lambda seconds: clock.__setitem__(0, clock[0] + seconds))
    monkeypatch.setattr(cli, "_load_local_shellmcp_identity", lambda *_args, **_kwargs: {"public_key": "pk"})
    monkeypatch.setattr(cli, "_normalize_local_shell_identity", lambda identity: identity)
    monkeypatch.setattr(cli, "_server_matches_local_shell_identity", lambda *_args, **_kwargs: True)
    monkeypatch.setattr(cli, "make_mcp_bearer_token", lambda *_args, **_kwargs: "token")

    def fake_http(_base, method, path, **kwargs):
        if method == "GET" and path.startswith("/mcp-relay/servers"):
            return {"servers": [{"server_id": "shell:local", "status": "online"}], "instructions": "Verifier fixture instructions.", "context": "verifier-context"}
        if method == "POST" and path == "/mcp-relay/call":
            assert kwargs["payload"]["context"] == "verifier-context"
            job_id = f"job-{len(posted) + 1}"
            posted.append(job_id)
            return {"status": "running", "job_id": job_id}
        if method == "POST" and path == "/mcp" and kwargs["payload"]["method"] == "tasks/get":
            job_id = kwargs["payload"]["params"]["taskId"]
            return {"jsonrpc": "2.0", "id": 2, "result": {
                "resultType": "complete", "taskId": job_id,
                "status": "working", "pollIntervalMs": 1000,
            }}
        raise AssertionError((method, path, kwargs))

    monkeypatch.setattr(cli, "_candidate_http", fake_http)

    with pytest.raises(RuntimeError, match=r"after 3 attempt\(s\).+status running"):
        cli._require_real_local_shell_exec({"HUB_PORT": "9001"}, timeout_s=9)
    assert posted == ["job-1", "job-2", "job-3"]


def test_candidate_task_status_legacy_fallback_only_for_unsupported_method(monkeypatch):
    calls = []

    def http(_base, method, path, **kwargs):
        calls.append((method, path))
        if method == "POST" and path == "/mcp":
            assert kwargs["payload"]["params"]["taskId"] == "fixture-task"
            return {"jsonrpc": "2.0", "id": 2, "error": {"code": -32601, "message": "method not found"}}
        if method == "GET" and path == "/mcp-relay/job/fixture-task":
            return {"status": "completed", "response": {"stdout": "verified"}}
        raise AssertionError((method, path))

    monkeypatch.setattr(cli, "_candidate_http", http)
    got = cli._candidate_task_job_receipt("http://localhost:9001", "fixture-task", token="fixture-token")
    assert got["status"] == "completed"
    assert got["response"]["stdout"] == "verified"
    assert calls == [("POST", "/mcp"), ("GET", "/mcp-relay/job/fixture-task")]


def test_candidate_task_get_sends_protocol_headers_on_real_http_request(monkeypatch):
    inspected = []

    class Response:
        status = 200
        headers = {"Content-Type": "application/json"}

        def __enter__(self):
            return self

        def __exit__(self, *_args):
            return False

        def read(self, *_args):
            return json.dumps({"jsonrpc": "2.0", "id": 2, "result": {
                "resultType": "complete", "taskId": "task-123",
                "status": "completed", "result": {"content": [{"type": "text", "text": "done"}]},
            }}).encode()

    def open_url(request, timeout):
        headers = {k.lower(): v for k, v in request.header_items()}
        assert request.full_url == "http://127.0.0.1:9001/mcp"
        assert request.get_method() == "POST"
        assert headers["authorization"] == "Bearer local-token"
        assert headers["mcp-protocol-version"] == "2026-07-28"
        assert headers["mcp-method"] == "tasks/get"
        assert headers["host"] == "local.example"
        inspected.append(True)
        return Response()

    monkeypatch.setattr(cli.urllib.request, "urlopen", open_url)
    result = cli._candidate_task_job_receipt(
        "http://127.0.0.1:9001", "task-123", token="local-token", host="local.example",
    )
    assert inspected == [True]
    assert result["task_transport"] == "mcp"
    assert result["status"] == "completed"
    assert result["result"]["content"][0]["text"] == "done"


def test_candidate_task_status_does_not_fallback_for_bad_task_or_authorization(monkeypatch):
    calls = []

    def bad_task(_base, method, path, **kwargs):
        calls.append((method, path))
        return {"jsonrpc": "2.0", "id": 2, "result": {
            "resultType": "complete", "taskId": "different-task", "status": "completed",
        }}

    monkeypatch.setattr(cli, "_candidate_http", bad_task)
    with pytest.raises(RuntimeError, match="invalid task receipt"):
        cli._candidate_task_job_receipt("http://localhost:9001", "expected-task", token="fixture-token")
    assert calls == [("POST", "/mcp")]

    def denied(_base, method, path, **kwargs):
        raise cli.urllib.error.HTTPError(
            "http://localhost:9001/mcp", 403, "forbidden", {}, None,
        )

    monkeypatch.setattr(cli, "_candidate_http", denied)
    with pytest.raises(RuntimeError, match="HTTP 403"):
        cli._candidate_task_job_receipt("http://localhost:9001", "expected-task", token="fixture-token")


def test_update_requires_fresh_local_shell_registration_before_success():
    text = CLI.read_text()
    start = text.index("def cmd_update(args):")
    end = text.index("\n\n# ===== AI client MCP auto-configuration =====", start)
    block = text[start:end]
    restart = block.index("svc_restart(svc_shellmcp_name(), UNIT_PATH_SHELLMCP)")
    ready = block.index("maybe_autoapprove_local_shellmcp(env_read(), install_hub, install_shellmcp)")
    execute = block.index("_require_real_local_shell_exec(env_read(), timeout_s=90)")
    assert ready > restart
    assert execute > ready
    assert "auto_configure_ai_mcp_clients(env_read(), install_hub)" in block


def test_update_transaction_restores_runtime_snapshot_after_failed_canary(tmp_path: Path):
    """A failed update must restore replaced runtime files before rethrowing."""

    binary = tmp_path / "bin" / "gptadmin_hub"
    binary.parent.mkdir()
    binary.write_bytes(b"version-old")
    rollback_callbacks: list[str] = []

    def failed_update() -> None:
        binary.write_bytes(b"version-new")
        raise RuntimeError("health check failed")

    with pytest.raises(RuntimeError, match="health check failed"):
        cli._run_update_transaction(
            [binary],
            failed_update,
            rollback_callback=lambda: rollback_callbacks.append("restarted"),
        )

    assert binary.read_bytes() == b"version-old"
    assert rollback_callbacks == ["restarted"]


def test_transactional_update_restarts_services_after_pre_download_failure(monkeypatch):
    """A failed automatic update must not strand the already-stopped Hub."""

    restarts: list[str] = []
    monkeypatch.setattr(cli, "need_root", lambda: None)
    monkeypatch.setattr(cli, "_update_runtime_paths", lambda: [])
    monkeypatch.setattr(cli, "_restart_update_services_after_rollback", lambda: restarts.append("restart"))

    def failed_before_download(_args) -> None:
        cli._mark_update_runtime_started()
        raise RuntimeError("release manifest unavailable")

    wrapped = cli._transactional_update(failed_before_download)
    with pytest.raises(RuntimeError, match="release manifest unavailable"):
        wrapped(SimpleNamespace())

    assert restarts == ["restart"]
    assert cli._active_update_snapshot is None


def test_update_stages_release_before_stopping_services():
    """A transient release failure must leave the running Hub untouched."""

    source = CLI.read_text()
    start = source.index("def cmd_update(args):")
    end = source.index("\n\n# ===== AI client MCP auto-configuration =====", start)
    update = source[start:end]

    assert update.index("with tempfile.TemporaryDirectory()") < update.index("svc_stop_multi(")


def test_macos_install_schedules_without_starting_update(monkeypatch, tmp_path):
    import plistlib
    import runpy
    import sys
    monkeypatch.setattr(sys, 'platform', 'darwin')
    monkeypatch.setenv('GPTADMIN_INSTALL_MODE', 'user')
    monkeypatch.setenv('GPTADMIN_USER_HOME', str(tmp_path))
    schedule = runpy.run_path(str(CLI))['svc_autoupdate_enable_start']
    calls = []
    schedule.__globals__.update(svc_daemon_reload=lambda: None,
        svc_enable=lambda label, path: calls.append(('load', path)),
        svc_enable_start=lambda label, path: calls.append(('start', path)))
    schedule({'GPTADMIN_AUTO_UPDATE': 'true'})
    assert all(action == 'load' for action, _ in calls)
    assert plistlib.loads(calls[-1][1].read_bytes())['StartInterval'] == 21600
    schedule({'GPTADMIN_AUTO_UPDATE': 'true'}, run_now=True)
    assert calls[-1][0] == 'start'


def test_macos_launchd_bootout_is_not_duplicated_before_bootstrap():
    # After the fix that splits svc_enable_start into svc_enable (load-only)
    # + svc_enable_start (load + kickstart), the bootstrap call lives in
    # svc_enable. timer_disable must use svc_enable (not svc_enable_start)
    # so a config reload never fires an unintended kickstart.
    text = CLI.read_text()
    enable_start = text.index("    def svc_enable_start(label: str, unit_path: Path):")
    enable_end = text.index("\n    def svc_restart", enable_start)
    enable_block = text[enable_start:enable_end]
    # svc_enable_start now delegates the bootout + bootstrap to svc_enable.
    assert "bootout', domain, str(unit_path)" not in enable_block
    assert "bootstrap = _launchctl_capture" not in enable_block
    assert "svc_enable(label, unit_path)" in enable_block

    # svc_enable owns the bootout + bootstrap + enable + load -w fallback.
    enable_fn = text.index("    def svc_enable(label: str, unit_path: Path):")
    enable_fn_end = text.index("\n    def svc_enable_start", enable_fn)
    load_block = text[enable_fn:enable_fn_end]
    assert "bootout', domain, str(unit_path)" not in load_block
    assert "bootstrap = _launchctl_capture" in load_block

    # timer_disable must use svc_enable (load-only) so the kickstart does
    # NOT fire on disable — that was the original CRITICAL bug.
    timer_disable_start = text.index("    def timer_disable(timer_unit: str):")
    timer_disable_end = text.index("\n    def timer_status", timer_disable_start)
    disable_block = text[timer_disable_start:timer_disable_end]
    assert "svc_enable(SVC_AUTO_UPDATE_LABEL" in disable_block
    assert "svc_enable_start(SVC_AUTO_UPDATE_LABEL" not in disable_block


def test_install_component_accepts_user_facing_full_bundle_layout(monkeypatch, tmp_path: Path):
    import io, tarfile
    package = tmp_path / "bundle.tar.gz"
    hub = b"hub-binary"
    shell = b"shell-binary"
    cli_src = b"#!/usr/bin/env python3\nprint('cli')\n"
    with tarfile.open(package, "w:gz") as tf:
        for name, data, mode in (("bin/gptadmin-hub", hub, 0o755), ("bin/shellmcp", shell, 0o755), ("cli/gptadmin.py", cli_src, 0o755)):
            info = tarfile.TarInfo(name); info.size = len(data); info.mode = mode; tf.addfile(info, io.BytesIO(data))
    monkeypatch.setattr(cli, "BIN_DIR", tmp_path / "bin")
    monkeypatch.setattr(cli, "INSTALL_DIR", tmp_path / "install")
    monkeypatch.setattr(cli, "CLI_PATH", tmp_path / "local" / "gptadmin")
    monkeypatch.setattr(cli, "IS_MACOS", False)
    cli.install_component_from_pkg(package, "hub")
    cli.install_component_from_pkg(package, "shellmcp")
    assert (tmp_path / "bin" / "gptadmin_hub").read_bytes() == hub
    assert (tmp_path / "bin" / "shellmcp").read_bytes() == shell
    assert (tmp_path / "local" / "gptadmin").read_bytes() == cli_src


def test_standalone_installed_cli_recovers_known_receipt_without_repo_modules(tmp_path):
    import shutil
    import subprocess
    import sys
    from pathlib import Path

    path = tmp_path / "cli.py"
    shutil.copyfile(Path(cli.__file__), path)
    proof = """
import runpy, sys, urllib.error
read=runpy.run_path(sys.argv[1])['_candidate_task_job_receipt']
calls=[]
def send(*args, **kw):
    request=kw['payload']
    calls.append((request['method'], request['params']['taskId']))
    if len(calls)==1:
        raise urllib.error.HTTPError('http://127.0.0.1/mcp', 502, 'synthetic cut', {}, None)
    return {'result':{'resultType':'complete','taskId':'prior','status':'completed','result':'done'}}
read.__globals__['_candidate_http']=send
assert read('http://127.0.0.1', 'prior', token='fixture')['result']=='done'
assert calls==[('tasks/get','prior'),('tasks/get','prior')]
"""
    completed = subprocess.run([sys.executable, "-I", "-c", proof, str(path)],
                               cwd=tmp_path, capture_output=True, timeout=6, text=True)
    assert completed.returncode == 0, completed.stderr
