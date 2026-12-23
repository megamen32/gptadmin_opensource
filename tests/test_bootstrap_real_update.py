"""Isolated bootstrap-to-CLI update and transactional rollback contract."""

import hashlib
import io
import json
from pathlib import Path
import shutil
import subprocess
import tarfile

import pytest

ROOT = Path(__file__).resolve().parent.parent


@pytest.mark.skipif(not shutil.which('docker'), reason='Docker is required for the isolated CLI test')
def test_real_bootstrap_updates_and_rolls_back_without_network(tmp_path):
    image = 'gptadmin-systemd-acceptance:24.04'
    if subprocess.run(['docker', 'image', 'inspect', image], stdout=subprocess.DEVNULL,
                      stderr=subprocess.DEVNULL).returncode:
        pytest.skip('isolated test image unavailable')
    fixture = tmp_path / 'fixture'
    fixture.mkdir(mode=0o755)
    (fixture / 'cli.py').write_bytes((ROOT / 'cli.py').read_bytes())
    (fixture / 'install.sh').write_bytes((ROOT / 'deploy/install.sh').read_bytes())
    package = fixture / 'gptadmin-ubuntu-x64-full.tar.gz'
    with tarfile.open(package, 'w:gz') as archive:
        binary = b'#!/bin/sh\nprintf "candidate\\n"\n'
        entry = tarfile.TarInfo('bin/shellmcp')
        entry.mode = 0o755
        entry.size = len(binary)
        archive.addfile(entry, io.BytesIO(binary))
    blob = package.read_bytes()
    (fixture / 'gptadmin-release-matrix.json').write_text(json.dumps({
        'schema': 'gptadmin.release-matrix/v2', 'build_version': 1247,
        'artifacts': [{'file': package.name, 'sha256': hashlib.sha256(blob).hexdigest(), 'size': len(blob)}],
    }))
    script = r'''set -eu
mkdir -p /fixture-state/bin /fixture-state/config /fixture-state/tools /fixture-state/user
printf '#!/bin/sh\necho previous\n' > /fixture-state/bin/shellmcp
chmod +x /fixture-state/bin/shellmcp
printf 'INSTALL_HUB=false\nINSTALL_SHELLMCP=true\nGREPMESH_ENABLE=false\nGPTADMIN_AUTO_UPDATE=false\n' > /fixture-state/config/gptadmin.env
cat > /fixture-state/tools/systemctl <<'EOF'
#!/bin/sh
printf '%s\n' "$*" >> /fixture-state/systemctl.log
case "$*" in *restart*shellmcp*) if [ -f /fixture-state/fail ]; then /fixture-state/bin/shellmcp > /fixture-state/at-failure; rm /fixture-state/fail; : > /fixture-state/failed; exit 1; elif [ -f /fixture-state/failed ]; then /fixture-state/bin/shellmcp > /fixture-state/after-rollback; fi;; esac
exit 0
EOF
chmod +x /fixture-state/tools/systemctl
export PATH=/fixture-state/tools:$PATH HOME=/fixture-state/user GPTADMIN_USER_HOME=/fixture-state/user
export GPTADMIN_HOME=/fixture-state GPTADMIN_CONFIG_DIR=/fixture-state/config GPTADMIN_CLI_PATH=/fixture-state/user/gptadmin
export GPTADMIN_INSTALL_MODE=user GPTADMIN_INSTALL_ACTION=update GPTADMIN_DOWNLOAD_QUIET=1
export CLI_URL=file:///fixture/cli.py PKG_ALL_URL=/fixture/gptadmin-ubuntu-x64-full.tar.gz PKG_HUB_URL=/fixture/gptadmin-ubuntu-x64-full.tar.gz PKG_SHELLMCP_URL=/fixture/gptadmin-ubuntu-x64-full.tar.gz
bash /fixture/install.sh
test "$(/fixture-state/bin/shellmcp)" = candidate
printf '#!/bin/sh\necho rollback-previous\n' > /fixture-state/bin/shellmcp
chmod +x /fixture-state/bin/shellmcp
cp /fixture-state/config/gptadmin.env /fixture-state/env-before
rm -f /fixture-state/gptadmin_installed_build.json
touch /fixture-state/fail
if bash /fixture/install.sh; then exit 90; fi
test ! -e /fixture-state/fail
test "$(cat /fixture-state/at-failure)" = candidate
test "$(cat /fixture-state/after-rollback)" = rollback-previous
test "$(/fixture-state/bin/shellmcp)" = rollback-previous
cmp /fixture-state/env-before /fixture-state/config/gptadmin.env
echo REAL_BOOTSTRAP_UPDATE_AND_ROLLBACK_OK
'''
    result = subprocess.run(['docker', 'run', '--rm', '--network', 'none', '--read-only',
                             '--tmpfs', '/tmp:rw,nosuid,nodev,exec', '--tmpfs', '/fixture-state:rw,nosuid,nodev,exec',
                             '-v', f'{fixture}:/fixture:ro', '--entrypoint', '/bin/sh', image, '-c', script],
                            capture_output=True, text=True, timeout=120)
    assert result.returncode == 0, result.stdout + '\n' + result.stderr
    assert 'Bez Hands updated in-place.' in result.stdout
    assert 'REAL_BOOTSTRAP_UPDATE_AND_ROLLBACK_OK' in result.stdout
