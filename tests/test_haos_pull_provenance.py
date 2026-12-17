import pytest
from pathlib import Path
import yaml

import json
import os
import subprocess
import tarfile
import hashlib
import urllib.request
import urllib.parse
from tools import haos_pull_provenance as pull

ROOT = Path(__file__).resolve().parents[1]


def test_pair_has_only_one_writer():
    overlay = ROOT / '.gitpublic/public/.github/workflows/publish-haos-addon.yml'
    if overlay.exists():
        assert 'git@' not in overlay.read_text()
        assert 'workflow_run:' not in overlay.read_text()
    template, = (ROOT / 'deploy').glob('*/gptadmin_hub_standby/public_publish_image_workflow.yml')
    workflow = yaml.safe_load(template.read_text())
    assert 'push' not in workflow['on']
    steps = workflow['jobs']['publish']['steps']
    runs = '\n'.join(s.get('run','') for s in steps)
    assert runs.index('prepare') < runs.index('docker buildx build') < runs.index('promote')
    assert 'push-by-digest=true' in runs


def test_legacy_fence():
    from tools.haos_pull_provenance import fence
    def get(path):
        return {'state': 'disabled_manually', 'id': 350593334} if '?' not in path else {'total_count': 0, 'workflow_runs': []}
    fence(get)
    for bad in ['active', 'queued', 'in_progress', 'waiting', 'pending', 'requested']:
        with pytest.raises(ValueError):
            fence(lambda path: {**get(path), **({'state':bad} if bad=='active' else {'total_count':1,'workflow_runs':[{'status':bad}]})})


def test_snapshot_comparison_uses_content_not_ancestry(tmp_path):
    import subprocess
    from tools.haos_pull_provenance import relevant_tree

    subprocess.run(["git", "init", "-q", str(tmp_path)], check=True)
    def git(*args):
        return subprocess.check_output(["git", "-C", str(tmp_path), *args], text=True).strip()
    (tmp_path / "VERSION").write_text("1\n")
    git("add", "VERSION")
    tree = git("write-tree")
    first = git("-c", "user.name=test", "-c", "user.email=test@example.com", "commit-tree", tree, "-m", "one")
    (tmp_path / "README.md").write_text("docs")
    git("add", "README.md")
    tree = git("write-tree")
    second = git("-c", "user.name=test", "-c", "user.email=test@example.com", "commit-tree", tree, "-m", "two")
    assert relevant_tree(tmp_path, first) == relevant_tree(tmp_path, second)
    (tmp_path / "VERSION").write_text("2\n")
    git("add", "VERSION")
    tree = git("write-tree")
    third = git("-c", "user.name=test", "-c", "user.email=test@example.com", "commit-tree", tree, "-m", "three")
    assert relevant_tree(tmp_path, first) != relevant_tree(tmp_path, third)


@pytest.mark.parametrize('bad', ['failure', 'wrong-attempt', 'fork', 'wrong-main', 'wrong-tag', 'expired', 'missing-job'])
def test_invalid_or_unproven_evidence_fails_closed(bad):
    sha = 'a' * 40
    repo = dict(id=1235588595, full_name=pull.ci.PUBLIC_REPOSITORY)
    product = dict(id=1, workflow_id=381556670, run_attempt=1, head_sha=sha, head_branch='main',
                   path=pull.ci.WORKFLOW_PATH, name='Public Product CI', repository=repo, head_repository=repo,
                   event='push', status='completed', conclusion='success',
                   head_commit=dict(id=sha, message='snapshot\nSource-Commit: ' + sha))
    publisher = dict(product, id=2, workflow_id=390357244, path='.github/workflows/publish-node-release.yml', event='workflow_run')
    if bad == 'failure':
        product['conclusion'] = 'failure'
    if bad == 'fork':
        product['head_repository'] = dict(repo, id=99)
    def read(path):
        if path.startswith('git/'):
            return dict(object=dict(sha='b'*40 if bad == 'wrong-main' else sha))
        if 'head_sha=' in path:
            return dict(total_count=2, workflow_runs=[product, publisher])
        if 'jobs?' in path:
            number = int(path.split('/')[2])
            gate = 'Public product CI gate' if number == 1 else 'build-test-publish'
            return dict(total_count=1, jobs=[dict(product, run_id=number, name='' if bad == 'missing-job' else gate,
                                                 run_attempt=2 if bad == 'wrong-attempt' else 1)])
        if bad == 'wrong-tag':
            raise RuntimeError('release gate reached')
        return dict(total_count=0, artifacts=[])
    if bad == 'wrong-tag':
        with pytest.raises(ValueError, match='tag'):
            pull.ci.verify_completed_release(pull.ci.Identity(repo['full_name'], repo['id'], sha, 1, 1), 1243,
                fetch=lambda path, timeout: dict(tag_name=path.split('/')[-1], target_commitish=sha,
                    draft=False, prerelease=False, published_at='today', object=dict(sha='b'*40)))
        return
    with pytest.raises(ValueError):
        pull.verify(sha, '1243', read)


def test_digest_collision_and_unknown_result():
    value = 'sha256:' + 'a'*64
    for existing in ['sha256:' + 'b'*64, None]:
        registry = {'@' + value: value, ':1.0.2': existing}
        with pytest.raises(ValueError, match='collision|readback'):
            pull.reconcile('1.0.2', value, registry.get, lambda *_: None, lambda: None)


@pytest.fixture
def registry(tmp_path):
    with (tmp_path / 'registry.log').open('w') as log:
        proc = subprocess.Popen([os.environ['HAOS_QA_REGISTRY'], '-port', '0'], stderr=subprocess.PIPE, text=True)
        try:
            port = int(proc.stderr.readline().split()[-1])
            import threading
            drain = threading.Thread(target=lambda: log.writelines(proc.stderr))
            drain.start()
            host = f'localhost:{port}'
            url = f'http://{host}/v2/qa/app/'
            def send(path, method, data, mime='application/octet-stream'):
                target = urllib.parse.urljoin(url, path)
                assert target.startswith(url)
                req = urllib.request.Request(target, data, {'Content-Type': mime}, method=method)
                with urllib.request.urlopen(req, timeout=30) as resp:
                    return resp.headers.get('Location')
            with tarfile.open(os.environ['HAOS_QA_OCI']) as archive:
                def upload(desc):
                    key = desc['digest']
                    data = archive.extractfile('blobs/' + key.replace(':','/')).read()
                    assert 'sha256:' + hashlib.sha256(data).hexdigest() == key
                    if 'manifest.' in desc['mediaType'] or 'index.' in desc['mediaType']:
                        manifest = json.loads(data)
                        for item in manifest.get('manifests', []) + manifest.get('layers', []):
                            upload(item)
                        if 'config' in manifest:
                            upload(manifest['config'])
                        send('manifests/' + key, 'PUT', data, desc['mediaType'])
                    else:
                        location = send('blobs/uploads/', 'POST', b'')
                        send(location + '?digest=' + key, 'PUT', data)
                root, = json.load(archive.extractfile('index.json'))['manifests']
                upload(root)
            yield host + '/qa/app', root['digest']
        finally:
            proc.terminate()
            proc.wait(timeout=10)


@pytest.mark.skipif('HAOS_QA_OCI' not in os.environ, reason='requires local OCI index')
def test_real_registry_resume(registry, monkeypatch):
    image, digest = registry
    monkeypatch.setattr(pull, 'IMAGE', image)
    def interrupted(name, expected):
        pull.promote(name, expected)
        raise TimeoutError('lost acknowledgement')
    def resume(tag):
        pull.reconcile('1.0.1243', digest, pull.inspect, tag, lambda: None)
    with pytest.raises(TimeoutError):
        resume(interrupted)
    assert pull.inspect(':1.0.1243') == digest and pull.inspect(':latest') is None
    resume(pull.promote)
    assert pull.inspect(':latest') == digest
    resume(lambda *_: pytest.fail('duplicate tag'))


@pytest.mark.skipif('HAOS_QA_SOURCE' not in os.environ, reason='requires public release and destination Git objects')
def test_isolated_public_pull_and_partial_retry(tmp_path, monkeypatch, registry):
    git = pull.git
    sha = os.environ['HAOS_QA_SOURCE']
    base = os.environ['HAOS_QA_DEST']
    image, digest = registry
    remote = tmp_path / 'destination.git'
    git('init', '--bare', '-b', 'main', str(remote))
    git('push', str(remote), base + ':refs/heads/main')
    work = tmp_path / 'checkout'
    git('clone', str(remote), str(work))
    git('init', str(work / pull.SOURCE))
    git('remote', 'add', 'origin', 'https://github.com/megamen32/gptadmin_opensource.git', cwd=work / pull.SOURCE)
    git('fetch', '--no-tags', '--depth=1', 'origin', sha, cwd=work / pull.SOURCE)
    git('checkout', '--detach', 'FETCH_HEAD', cwd=work / pull.SOURCE)
    monkeypatch.chdir(work)
    original = pull.get
    def read(path):
        if path.startswith(pull.LEGACY):
            return dict(state='disabled_manually', id=350593334, total_count=0, workflow_runs=[])
        return original(path)
    monkeypatch.setattr(pull, 'get', read)
    lookup, promote = pull.inspect, pull.promote
    def local(fn, *args):
        with monkeypatch.context() as m:
            m.setattr(pull, 'IMAGE', image)
            return fn(*args)
    monkeypatch.setattr(pull, 'inspect', lambda ref: local(lookup, ref))
    assert pull.inspect('@' + digest) == digest
    assert pull.inspect(':latest') is None
    calls = []
    def tag(name, value):
        calls.append(name)
        local(promote, name, value)
        if len(calls) == 1:
            raise TimeoutError('lost acknowledgement')
    monkeypatch.setattr(pull, 'promote', tag)
    def prepare(n):
        tmp = tmp_path / str(n)
        tmp.mkdir()
        return pull.prepare(tmp)
    assert prepare(1) == 'publish'
    (tmp_path / '1/haos-image-metadata.json').write_text(json.dumps({'containerimage.digest': digest}))
    with pytest.raises(TimeoutError):
        pull.record(tmp_path / '1')
    head = git('rev-parse', 'HEAD')
    assert git('rev-parse', 'main', cwd=remote) == head != base
    assert git('diff', '--name-only', base, head, '--', '.github') == ''
    assert prepare(2) == prepare(3) == 'unchanged'
    assert calls == [json.loads(Path('SOURCE.json').read_text())['app_version'], 'latest']
    assert git('rev-parse', 'main', cwd=remote) == head
    git('update-ref', 'refs/heads/main', base, cwd=remote)
    with pytest.raises(ValueError, match='destination main moved'):
        prepare(4)


@pytest.mark.skipif('HAOS_QA_RECEIPT' not in os.environ, reason='requires completed isolated Git publication')
def test_restart_from_persisted_receipt(tmp_path, monkeypatch, registry):
    image, digest = registry
    origin = Path(os.environ['HAOS_QA_RECEIPT']).resolve()
    assert origin.is_dir()
    remote = tmp_path / 'copy.git'
    pull.git('clone', '--bare', str(origin), str(remote))
    work = tmp_path / 'checkout'
    pull.git('clone', str(remote), str(work))
    monkeypatch.chdir(work)
    receipt = json.loads(Path('IMAGE.json').read_text())
    assert receipt['digest'] == digest
    head = pull.git('rev-parse', 'HEAD')
    version = receipt['source']['app_version']
    pull.git('clone', '--depth=1', '--no-tags', 'https://github.com/megamen32/gptadmin_opensource.git', str(pull.SOURCE))
    assert pull.git('rev-parse', 'HEAD', cwd=pull.SOURCE) == receipt['source']['source_ref']
    monkeypatch.setattr(pull, 'IMAGE', image)
    pull.promote(version, digest)
    pull.promote('latest', digest)
    def disabled(path):
        assert path.startswith(pull.LEGACY)
        return dict(state='disabled_manually', id=350593334, total_count=0, workflow_runs=[])
    monkeypatch.setattr(pull, 'get', disabled)
    monkeypatch.setattr(pull, 'promote', lambda *_: pytest.fail('duplicate tag'))
    assert pull.prepare(tmp_path) == 'unchanged'
    assert pull.git('rev-parse', 'main', cwd=remote) == head
    pull.git('update-ref', 'refs/heads/main', head + '^', cwd=remote)
    with pytest.raises(ValueError, match='destination main moved'):
        pull.prepare(tmp_path)


def test_haos_provenance_decides_the_node_release_from_the_matrix(monkeypatch):
    sha = 'a' * 40
    repo = dict(id=1235588595, full_name=pull.ci.PUBLIC_REPOSITORY)
    product = dict(id=1, workflow_id=381556670, run_attempt=1, head_sha=sha, head_branch='main',
                   path=pull.ci.WORKFLOW_PATH, name='Public Product CI', repository=repo,
                   head_repository=repo, event='push', status='completed', conclusion='success',
                   head_commit=dict(id=sha, message='snapshot\nSource-Commit: ' + sha))
    publisher = dict(product, id=2, workflow_id=390357244,
                     path='.github/workflows/publish-node-release.yml', event='workflow_run')
    seen = {}
    def staged_verify(identity, version, *, fetch, fetch_asset, node):
        seen['version'], seen['node'], seen['fetch_asset'] = version, node, fetch_asset
        return [1, 1, 2, 1]
    monkeypatch.setattr(pull.ci, 'verify_completed_release', staged_verify)
    monkeypatch.setattr(pull.ci, 'validate_artifacts', lambda *args: {'node': 'full'})
    def read(path):
        if path.startswith('git/'):
            return dict(object=dict(sha=sha))
        if 'head_sha=' in path:
            return dict(total_count=2, workflow_runs=[product, publisher])
        if 'jobs?' in path:
            number = int(path.split('/')[2])
            gate = 'Public product CI gate' if number == 1 else 'build-test-publish'
            return dict(total_count=1, jobs=[dict(product, run_id=number, name=gate)])
        return dict(total_count=0, artifacts=[])
    assert pull.verify(sha, '1248', read) == [1, 1, 2, 1]
    assert seen['version'] == 1248
    assert seen['node'] is None and callable(seen['fetch_asset'])
