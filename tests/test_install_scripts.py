"""Static smoke tests for install scripts.

Validates that install scripts exist, have correct shebangs, and reference
the expected download URLs — without actually executing them.
"""

import re
import os
import runpy
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
DEPLOY = ROOT / "deploy"
EXPECTED_URL_FRAGMENT = "github.com/megamen32/gptadmin_opensource"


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
               GPTADMIN_DOWNLOAD_QUIET='1', CAPTURE=str(tmp_path / 'args'))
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
    for symlink, system, arch, package in ((False, 'Linux', 'x86_64', 'ubuntu-x64'),
                                           (True, 'Linux', 'aarch64', 'ubuntu-arm64'),
                                           (False, 'Darwin', 'x86_64', 'macos-x64'),
                                           (True, 'Darwin', 'arm64', 'macos-arm64')):
        env.update(FAKE_OS=system, FAKE_ARCH=arch)
        if entry.exists() or entry.is_symlink():
            entry.unlink()
        entry.symlink_to(slot) if symlink else entry.write_text('old executable')
        result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, check=True, capture_output=True, text=True)
        assert 'https://github.com/megamen32/gptadmin_opensource/releases/latest/download/' in result.stdout
        assert f'gptadmin-{package}-full.tar.gz' in result.stdout
        assert not entry.is_symlink() and entry.read_text().startswith('#!/bin/sh')
        assert slot.read_text() == 'rollback'
        assert not list(entry.parent.glob('gptadmin.new.*'))
    entry.unlink()
    entry.mkdir()  # os.replace fails; the temporary file must still be removed.
    result = subprocess.run(['bash', str(DEPLOY / 'install.sh')], env=env, capture_output=True)
    assert result.returncode != 0 and entry.is_dir()
    assert not list(entry.parent.glob('gptadmin.new.*'))


def test_android_installer_configures_github_self_repair():
    """Android must use the public GitHub client bundle and the unified self-repair path."""
    content = (DEPLOY / "install_android.sh").read_text()
    assert "gptadmin-android-arm64-client.tar.gz" in content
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


def test_standalone_shellmcp_installer_persists_credentials_without_printing_them():
    """Standalone installer must reuse a state-file credential on upgrades."""
    content = (DEPLOY / "install_shellmcp.sh").read_text()
    assert 'SHELLMCP_TOKEN_FILE=' in content
    assert 'SHELLMCP_TOKEN=$(cat "$SHELLMCP_TOKEN_FILE")' in content
    assert 'printf \'%s\\n\' "$SHELLMCP_TOKEN"' in content
    assert 'Use SHELLMCP_TOKEN=$TOKEN' not in content


def test_install_win_exists():
    """Windows install script should exist in deploy/ or public/."""
    p1 = DEPLOY / "install_win.ps1"
    p2 = ROOT / "public" / "install_win.ps1"
    assert p1.exists() or p2.exists(), "install_win.ps1 not found in deploy/ or public/"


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
