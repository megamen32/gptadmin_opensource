"""Destination-owned HAOS release verification and digest reconciliation."""

import re
import hashlib
import subprocess
import json
import os
from pathlib import Path
import shutil
import sys
import time

if __package__:
    from . import wait_ci_release as ci
else:
    import wait_ci_release as ci

REPO = 'repos/' + ci.PUBLIC_REPOSITORY + '/'
IMAGE = 'ghcr.io/megamen32/gptadmin-haos-addons'
LEGACY = 'actions/workflows/350593334'
SOURCE = Path('gptadmin-source')
APP = 'gptadmin_hub_standby'
PAYLOAD = (APP, 'README.md', 'repository.yaml', 'SOURCE.json')


def get(path):
    for attempt in range(3):
        try:
            return ci.github_get(REPO + path, 30)
        except subprocess.CalledProcessError as error:
            if attempt == 2 or 'TLS handshake timeout' not in (error.stderr or ''):
                raise
            time.sleep(2 ** attempt)


def require(ok, message):
    if not ok:
        raise ValueError(message)


def fence(read):
    workflow = read(LEGACY)
    require(workflow['id'] == 350593334 and workflow['state'] == 'disabled_manually',
            'legacy writer must be disabled and its write access fenced first')
    for status in ('queued', 'in_progress', 'requested', 'waiting', 'pending'):
        result = read(LEGACY + '/runs?status=' + status)
        require(result['total_count'] == 0 and result['workflow_runs'] == [], 'legacy run outstanding')


def page(result, key):
    require(result['total_count'] == len(result[key]), 'incomplete GitHub page')
    return result[key]


def verify(sha, version, read=get):
    require(read('git/ref/heads/main')['object']['sha'] == sha, 'stale public main')
    runs = page(read(f'actions/runs?head_sha={sha}&per_page=100'), 'workflow_runs')
    product, = [r for r in runs if r['workflow_id'] == 381556670 and r['event'] == 'push']
    publisher, = [r for r in runs if r['workflow_id'] == 390357244 and r['conclusion'] == 'success']
    identity = ci.Identity(ci.PUBLIC_REPOSITORY, 1235588595, sha, product['id'], product['run_attempt'])
    ci.validate_run(product, identity)
    require(re.fullmatch(r'.*\nSource-Commit: [a-f0-9]{40}\s*', product['head_commit']['message'], re.S)
            and product['head_commit']['id'] == sha, 'missing snapshot provenance')
    require(publisher['path'] == '.github/workflows/publish-node-release.yml'
            and publisher['event'] == 'workflow_run' and publisher['head_branch'] == 'main'
            and all(publisher[k]['id'] == identity.repository_id and
                    publisher[k]['full_name'] == identity.repository for k in ('repository', 'head_repository')),
            'foreign publisher')
    for run, gate in ((product, 'Public product CI gate'), (publisher, 'build-test-publish')):
        require(run['head_sha'] == sha and run['status'] == 'completed' and run['conclusion'] == 'success',
                'source run not successful')
        jobs = page(read(f"actions/runs/{run['id']}/attempts/{run['run_attempt']}/jobs?per_page=100"), 'jobs')
        require(gate in {j['name'] for j in jobs} and all(j['run_id'] == run['id'] and
                j['run_attempt'] == run['run_attempt'] and j['head_sha'] == sha and
                j['conclusion'] == 'success' and j['status'] == 'completed' for j in jobs), 'incomplete jobs')
    artifacts = page(read(f'actions/runs/{identity.run_id}/artifacts?per_page=100'), 'artifacts')
    require(ci.validate_artifacts(artifacts, identity, time.time()), 'missing CI artifacts')
    private = product['head_commit']['message'].split('Source-Commit: ')[-1].strip()
    def evidence(path, timeout):
        result = read(path.removeprefix(REPO))
        if path == REPO + 'releases/tags/v' + version:
            lines = result['body'].splitlines()
            for key, value in [('Public source', sha), ('Source-Commit', private), ('Public CI run', identity.run_id)]:
                require([line for line in lines if line.startswith(key + ':')] == [f'{key}: {value}'],
                        'release provenance mismatch')
        return result
    # The separate Node release is required only when the full release's matrix
    # does not carry node_artifacts; when it does, the full release is
    # self-contained and the Node release is optional (verified when present).
    def evidence_asset(path, timeout):
        return read(path.removeprefix(REPO))
    ci.verify_completed_release(identity, int(version), fetch=evidence,
                                fetch_asset=evidence_asset, node=None)
    return [identity.run_id, identity.attempt, publisher['id'], publisher['run_attempt']]

RELEVANT = ("VERSION", "deploy/server01/gptadmin_hub_standby/", "go-hub/",
            "go-shellmcp/", "scripts/export_haos_app_repository.sh",
            "scripts/gptadmin_failover_watchdog.py", "scripts/gptadmin_failover_proxy.py",
            "scripts/gptadmin_frpc_processes.py")


def relevant_tree(repo, source):
    require(re.fullmatch('[a-f0-9]{40}', source), 'invalid revision')
    raw = subprocess.check_output(["git", "-C", str(repo), "ls-tree", "-r", "-z",
                                   source, "--", *RELEVANT], timeout=30)
    if not raw:
        raise ValueError("empty relevant source")
    return hashlib.sha1(raw).hexdigest()


def git(*args, cwd='.'):
    return subprocess.check_output(['git', *args], cwd=cwd, timeout=120, text=True).strip()


def current(repo, label):
    sha, ref = git('ls-remote', 'origin', 'refs/heads/main', cwd=repo).split()
    require(ref == 'refs/heads/main' and sha == git('rev-parse', 'HEAD', cwd=repo), label + ' main moved')


def digest(value):
    require(re.fullmatch('sha256:[a-f0-9]{64}', value), 'invalid image digest')
    return value


def inspect(ref):
    p = subprocess.run(['docker', 'buildx', 'imagetools', 'inspect', IMAGE + ref,
                        '--format', '{{json .Manifest.Digest}}'], text=True, capture_output=True, timeout=60)
    if p.returncode and ('manifest unknown' in p.stderr.lower() or
                         (IMAGE + ref + ': not found') in p.stderr):
        return None
    p.check_returncode()
    return digest(json.loads(p.stdout))


def reconcile(version, expected, lookup, tag, guard):
    expected = digest(expected)
    require(lookup('@' + expected) == expected, 'unverified registry digest')
    for name in (version, 'latest'):
        guard()
        found = lookup(':' + name)
        if found == expected:
            continue
        require(name == 'latest' or found is None, 'immutable image collision')
        tag(name, expected)
        require(lookup(':' + name) == expected, 'registry readback mismatch')


def promote(name, expected):
    subprocess.run(['docker', 'buildx', 'imagetools', 'create', '--tag', IMAGE + ':' + name,
                    IMAGE + '@' + expected], check=True, timeout=120)


def guard():
    fence(get)
    current('.', 'destination')
    current(SOURCE, 'public')


def payload(root):
    files = {}
    for name in PAYLOAD:
        path = root / name
        require(path.exists(), 'incomplete app export')
        for item in [path, *path.rglob('*')]:
            require(not item.is_symlink(), 'unexpected link')
            if item.is_file() and item.name != 'SOURCE.json':
                files[str(item.relative_to(root))] = (item.read_bytes(), item.stat().st_mode & 0o111)
    return files


def prepare(tmp):
    guard()
    sha = git('rev-parse', 'HEAD', cwd=SOURCE)
    version = (SOURCE / 'VERSION').read_text().strip()
    require(re.fullmatch('[1-9][0-9]*', version), 'invalid version')
    previous = json.loads(Path('SOURCE.json').read_text())
    old = previous['source_ref']
    require(re.fullmatch('[a-f0-9]{40}', old), 'invalid installed source')
    if old != sha:
        git('fetch', '--no-tags', '--depth=1', 'origin', old, cwd=SOURCE)
    before, after = (relevant_tree(SOURCE, rev) for rev in (old, sha))
    receipt = Path('IMAGE.json')
    if receipt.exists():
        saved = json.loads(receipt.read_text())
        require(saved['source'] == previous, 'receipt source mismatch')
        expected = digest(saved['digest'])
        complete = inspect(':' + previous['app_version']) == expected and inspect(':latest') == expected
        if not complete and old != sha:
            raise ValueError('incomplete previous release: recover before advancing source')
        if before == after and complete:
            require(previous['node_version'] == version, 'installed version mismatch')
            return 'unchanged'
    elif before == after and old != sha:
        require(previous['node_version'] == version and inspect(':' + previous['app_version']), 'missing legacy image')
        return 'unchanged'
    ids = verify(sha, version)
    out = tmp / 'gptadmin-haos-addons'
    subprocess.run(['bash', 'scripts/export_haos_app_repository.sh', '--output', str(out),
                    '--source-ref', sha], cwd=SOURCE, check=True, timeout=60, env={'PATH': os.environ['PATH']})
    meta = json.loads((out / 'SOURCE.json').read_text())
    require(meta == dict(source_ref=sha, app_version='1.0.' + version, node_version=version,
                         architecture='aarch64', image=IMAGE), 'export identity mismatch')
    same = payload(out) == payload(Path('.'))
    require(int(version) >= int(previous['node_version']), 'version regression')
    if int(version) == int(previous['node_version']):
        require(before == after and same and previous == {**meta, 'source_ref': old}, 'version collision')
        if receipt.exists():
            require(saved['runs'] == ids, 'receipt CI attempt changed')
            reconcile(previous['app_version'], saved['digest'], inspect, promote, guard)
        else:
            require(inspect(':' + previous['app_version']), 'missing legacy image receipt')
        return 'unchanged'
    (tmp / 'runs.json').write_text(json.dumps(ids))
    for name in PAYLOAD:
        if name == APP:
            shutil.rmtree(name)
            shutil.copytree(out / name, name)
        else:
            shutil.copyfile(out / name, name)
    return 'publish'


def record(tmp):
    meta = json.loads(Path('SOURCE.json').read_text())
    expected = digest(json.loads((tmp / 'haos-image-metadata.json').read_text())['containerimage.digest'])
    require(inspect('@' + expected) == expected and inspect(':' + meta['app_version']) is None,
            'missing digest or immutable version collision')
    ids = verify(meta['source_ref'], meta['node_version'])
    require(ids == json.loads((tmp / 'runs.json').read_text()), 'CI attempt changed')
    Path('IMAGE.json').write_text(json.dumps(dict(source=meta, digest=expected, runs=ids), indent=2) + '\n')
    git('add', '--', *PAYLOAD, 'IMAGE.json')
    guard()
    git('-c', 'user.name=github-actions[bot]', '-c', 'user.email=41898282+github-actions[bot]@users.noreply.github.com',
        'commit', '-m', 'Sync HAOS ' + meta['app_version'])
    git('push', 'origin', 'HEAD:refs/heads/main')
    reconcile(meta['app_version'], expected, inspect, promote, guard)


if __name__ == '__main__':
    tmp = Path(os.environ['RUNNER_TEMP'])
    if sys.argv[1:] == ['prepare']:
        result = prepare(tmp)
        with open(os.environ['GITHUB_OUTPUT'], 'a') as output:
            print('result=' + result, file=output)
    elif sys.argv[1:] == ['promote']:
        record(tmp)
    elif sys.argv[1:] == ['guard']:
        guard()
    else:
        raise SystemExit('expected prepare, guard or promote')
