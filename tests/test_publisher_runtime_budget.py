"""The real publisher budget must permit its existing Go Git helper to start."""
import subprocess
import sys
from pathlib import Path


def test_publisher_budget_allows_git_credential_helper_runtime():
    publisher = Path(__file__).resolve().parents[1] / 'tools/publish_public_source.py'
    probe = r'''
import resource, runpy, subprocess, sys
original = resource.setrlimit
def check(kind, value):
    original(kind, value)
    if kind == resource.RLIMIT_AS:
        result = subprocess.run(['gh', '--version'], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        sys.exit(result.returncode)
resource.setrlimit = check
path = sys.argv[1]
sys.argv = [path, 'prepare', '--receipt', '/unused']
runpy.run_path(path, run_name='__main__')
'''
    result = subprocess.run([sys.executable, '-c', probe, str(publisher)], capture_output=True, text=True)
    assert result.returncode == 0, 'Git credential helper cannot start under publisher memory budget'
