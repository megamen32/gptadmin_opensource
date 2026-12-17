"""Stage the matrix-bound Node package set the full-release publisher uploads."""
import hashlib
import json


def stage_node_assets(directory, source='a' * 40, version=1078):
    """Write four fake Node packages, their sidecars and the matching matrix node_artifacts."""
    entries = []
    for platform in ('linux', 'darwin'):
        for arch in ('amd64', 'arm64'):
            name = f'gptadmin-node-{platform}-{arch}.tar.gz'
            path = directory / name
            path.write_bytes(f'node asset fixture {name}\n'.encode())
            digest = hashlib.sha256(path.read_bytes()).hexdigest()
            path.with_name(path.name + '.sha256').write_text(digest + '  ' + name + '\n')
            entries.append({'file': name, 'platform': platform, 'arch': arch, 'sha256': digest})
    matrix_path = directory / 'gptadmin-release-matrix.json'
    if matrix_path.is_file():
        matrix = json.loads(matrix_path.read_text())
    else:
        matrix = {'schema': 'gptadmin.release-matrix/v2', 'build_version': version,
                  'git_commit': source, 'artifacts': []}
    matrix['node_artifacts'] = sorted(entries, key=lambda entry: entry['file'])
    matrix_path.write_text(json.dumps(matrix, indent=2) + '\n')
    paths = []
    for entry in matrix['node_artifacts']:
        package = directory / entry['file']
        paths += [package, package.with_name(package.name + '.sha256')]
    return paths
