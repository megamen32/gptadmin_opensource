"""Package staging for unit tests of Node update and rollback."""
from contextlib import contextmanager
import hashlib
import json
from pathlib import Path
from shutil import copyfile
from tempfile import TemporaryDirectory
from unittest.mock import patch

from scripts import gptadmin_node_manage as manager
from tools import build_node


def release_fixture(target, commit, build):
    names = manager.FIXED_PACKAGE_FILES | {manager.PROXY_ROUTE_PACKAGE_FILE, manager.ADMIN_UI_INDEX,
                                          'public/admin/assets/a.js'}
    if build >= 1271:
        names |= manager.ORDERED_PACKAGE_FILES
    files = {}
    for name in sorted(names):
        path = target / name
        path.parent.mkdir(parents=True, exist_ok=True)
        # Package fixtures must be safe regardless of the invoking process umask.
        for relative_directory in Path(name).parents:
            (target / relative_directory).chmod(0o755)
        raw = (build_node.ROOT / name).read_bytes() if name.startswith('scripts/') else name.encode()
        path.write_bytes(raw)
        path.chmod(0o755 if name.startswith('bin/') else 0o644)
        files[name] = {'size': len(raw), 'sha256': hashlib.sha256(raw).hexdigest()}
    manifest = {'schema': manager.PACKAGE_SCHEMA, 'platform': 'linux', 'arch': manager.host_arch(),
                'git_commit': commit, 'build_version': build, 'source_dirty': False, 'files': files}
    if build >= 1271:
        manifest['mesh_core_commit'] = build_node.MESH_COMMIT
    manifest_path = target / 'manifest.json'
    manifest_path.write_text(json.dumps(manifest))
    manifest_path.chmod(0o644)
    return manager.checked_release(target)


@contextmanager
def staged_update_package(extract):
    def extract_with_helpers(package, arch, target, *, layout):
        manifest = extract(package, arch, target)
        for member in build_node.LINUX_PAYLOAD:
            if member.startswith("scripts/"):
                path = target / member
                path.parent.mkdir(parents=True, exist_ok=True)
                copyfile(build_node.ROOT / member, path)
        return manifest

    # Exercise the manager's real helper replacement inside each unit's fixture.
    with TemporaryDirectory() as destination, \
            patch.object(manager, "HELPER_INSTALL_DIR", Path(destination)), \
            patch.object(manager, "verify_and_extract", side_effect=extract_with_helpers):
        yield
