"""Opt-in real guided CLI smoke; set GPTADMIN_MCP_ADD_TEST_NODE to a candidate.

Reuse the real two-Node fixture, including its supported isolated writer setup,
owner-bound managed connection and credential-leak checks. This requires no
installed npm bridge and does not change the fixture's authentication policy.
"""
import json
import os
from pathlib import Path
import subprocess
import sys

import pytest

import cli


@pytest.mark.skipif(not os.environ.get('GPTADMIN_MCP_ADD_TEST_NODE'), reason='candidate node not supplied')
def test_real_cli_add_list_tools_remove(tmp_path):
    runner = Path(__file__).parent / 'e2e' / 'node' / 'unified_mcp_cli_real.py'
    result = subprocess.run(
        [sys.executable, str(runner), '--node-binary', os.environ['GPTADMIN_MCP_ADD_TEST_NODE'],
         '--cli', str(Path(cli.__file__)), '--scratch', str(tmp_path), '--guided'],
        capture_output=True, text=True, timeout=150,
    )
    assert result.returncode == 0, (result.stdout, result.stderr)
    report = json.loads(result.stdout)
    assert report['result'] == 'PASS'
    assert 'production guided CLI stdio add/tools-list/conditional remove' in report['checks']
    assert 'production guided CLI native private header-file registration' in report['checks']
    assert 'owner-bound managed initialize/tools-list/discover through actual upstream Node' in report['checks']
