import json
import subprocess
import sys
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[1] / 'tools/publication_report.py'


def git(root, *args):
    return subprocess.check_output(['git', '-C', str(root), *args], text=True).strip()


def fixture(tmp_path):
    private, public = tmp_path / 'private', tmp_path / 'public'
    for root in (private, public):
        root.mkdir()
        git(root, 'init', '-q')
        git(root, 'config', 'user.name', 'Fixture')
        git(root, 'config', 'user.email', 'fixture@example.invalid')
        git(root, 'commit', '--allow-empty', '-qm', 'initial')
    source = git(private, 'rev-parse', 'HEAD')
    parent = git(public, 'rev-parse', 'HEAD')
    (public / 'cli.py').write_text('fixture public CLI\n')
    git(public, 'add', 'cli.py')
    git(public, 'commit', '-qm', 'sanitized', '-m', 'Source-Commit: ' + source)
    commit = git(public, 'rev-parse', 'HEAD')
    git(private, 'update-ref', 'refs/remotes/origin/main', source)
    git(public, 'update-ref', 'refs/remotes/origin/main', commit)
    receipt = {'private_source': source, 'public_parent': parent, 'public_commit': commit,
               'pushed': True, 'scanner_passed': True,
               'site_gate': {'source': source, 'passed': True}}
    path = tmp_path / 'receipt.json'
    path.write_text(json.dumps(receipt))
    return private, public, path


def run_report(private, public, receipt, *extra):
    return subprocess.run([sys.executable, str(SCRIPT), '--receipt', str(receipt),
                           '--private-repo', str(private), '--public-repo', str(public),
                           '--public-ref', 'refs/remotes/origin/main', *extra],
                          capture_output=True, text=True)


def test_stale_receipt_is_not_current(tmp_path):
    private, public, receipt = fixture(tmp_path)
    git(private, 'commit', '--allow-empty', '-qm', 'new source')
    git(private, 'update-ref', 'refs/remotes/origin/main', git(private, 'rev-parse', 'HEAD'))
    result = run_report(private, public, receipt)
    assert result.returncode != 0
    assert json.loads(result.stdout)['publication'] == 'stale'


def test_current_receipt_without_consumer_is_unverified(tmp_path):
    private, public, receipt = fixture(tmp_path)
    value = json.loads(receipt.read_text())
    value['consumer'] = {'status': 'verified', 'command': 'do not execute'}
    value['release'] = {'status': 'verified'}
    receipt.write_text(json.dumps(value))
    result = run_report(private, public, receipt)
    assert result.returncode == 0
    assert json.loads(result.stdout)['consumer'] == 'unverified'
    assert json.loads(result.stdout)['release'] == 'unverified'


def test_stale_public_ref_and_untrusted_claim_cannot_verify_consumer(tmp_path):
    private, public, receipt = fixture(tmp_path)
    data = json.loads(receipt.read_text())
    data['consumer'] = {'status': 'verified', 'command': 'do not execute'}
    receipt.write_text(json.dumps(data))
    git(public, 'commit', '--allow-empty', '-qm', 'new public source')
    git(public, 'update-ref', 'refs/remotes/origin/main', git(public, 'rev-parse', 'HEAD'))
    result = run_report(private, public, receipt)
    assert result.returncode != 0
    assert json.loads(result.stdout)['publication'] == 'stale'
    assert json.loads(result.stdout)['consumer'] == 'unverified'


def test_fixed_public_cli_consumer_fixture(tmp_path):
    private, public, receipt = fixture(tmp_path)
    downloaded = tmp_path / 'downloaded-cli.py'
    downloaded.write_bytes((public / 'cli.py').read_bytes())
    result = run_report(private, public, receipt, '--consumer-cli', str(downloaded))
    assert result.returncode == 0
    assert json.loads(result.stdout)['consumer'] == 'verified_public_cli_bytes'
    downloaded.write_text('different bytes\n')
    result = run_report(private, public, receipt, '--consumer-cli', str(downloaded))
    assert result.returncode != 0
    assert json.loads(result.stdout)['consumer'] == 'unverified'
