"""Exercise the updater as a process with a disposable launchd boundary."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[1]


def test_concurrent_service_start_is_never_interrupted(tmp_path):
    scripts = tmp_path / 'scripts'
    scripts.mkdir()
    shutil.copy(ROOT / 'scripts/gptadmin_node_macos_autoupdate.py', scripts)
    # The shipped Darwin package includes the shared successor decision.
    shutil.copy(ROOT / 'scripts/gptadmin_node_autoupdate.py', scripts)
    manager = scripts / 'gptadmin_node_macos_manage.py'
    manager.write_text('''
import os
from pathlib import Path
def roots():
    root = Path(os.environ["FIXTURE_ROOT"])
    return root, root / "node.plist"
def loaded(plist):
    return False
def load_service(plist):
    (plist.parent / "bootout").write_text("interrupted")
def bootstrap_if_unloaded(plist):
    (plist.parent / "bootstrap_attempt").write_text("already active")
    return False
''')
    (tmp_path / 'node.plist').write_text('fixture')
    (tmp_path / 'state.json').write_text(json.dumps({'build_version': 999999, 'git_commit': 'a' * 40}))
    (tmp_path / 'autoupdate.json').write_text('{"enabled":true}')
    env = {**os.environ, 'FIXTURE_ROOT': str(tmp_path), 'GPTADMIN_NODE_MACOS_ROOT': str(tmp_path)}
    subprocess.run([sys.executable, str(scripts / 'gptadmin_node_macos_autoupdate.py')],
                   env=env, capture_output=True, timeout=30)
    assert not (tmp_path / 'bootout').exists(), 'running service was interrupted'
    assert (tmp_path / 'bootstrap_attempt').exists()
