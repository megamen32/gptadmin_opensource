"""Check the packaged mesh executables, not the builder's implementation.

Set GPTADMIN_TEST_NODE_PACKAGE to the Linux amd64 archive to run this test.
"""
import os
from pathlib import Path
import re
import subprocess
import tarfile

import pytest
import yaml


def test_public_node_builder_installs_musl_prerequisites():
    root = Path(__file__).resolve().parents[1]
    overlay = root / '.gitpublic/public'
    workflow = yaml.safe_load(((overlay if overlay.is_dir() else root) /
                               '.github/workflows/public-ci.yml').read_text())
    steps = workflow['jobs']['node-artifact']['steps']
    setup = next(step for step in steps if step.get('name') == 'Install pinned Rust toolchain for MeshD')
    assert 'x86_64-unknown-linux-musl' in setup['run']
    assert 'musl-tools' in setup['run']


@pytest.mark.skipif(not os.environ.get('GPTADMIN_TEST_NODE_PACKAGE'),
                    reason='requires a built Linux amd64 node package')
def test_mesh_binaries_run_on_ubuntu_2204(tmp_path):
    with tarfile.open(os.environ['GPTADMIN_TEST_NODE_PACKAGE'], 'r:gz') as package:
        for name in ('meshd', 'mesh-node', 'mesh-roster'):
            binary = tmp_path / name
            binary.write_bytes(package.extractfile('bin/' + name).read())
            binary.chmod(0o755)
            versions = subprocess.check_output(['readelf', '--version-info', str(binary)], text=True)
            required = {tuple(map(int, v.split('.'))) for v in re.findall(r'GLIBC_(\d+\.\d+)', versions)}
            assert all(v <= (2, 35) for v in required), (name, sorted(required))
            result = subprocess.run([binary, '--help'], capture_output=True, timeout=10)
            assert b'usage:' in result.stderr.lower(), (name, result.returncode, result.stderr)
