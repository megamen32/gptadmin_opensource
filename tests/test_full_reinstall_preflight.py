"""CLI contract for candidate-only Full + native Linux verification."""
import hashlib
import io
import json
from pathlib import Path
import subprocess
import sys
import tarfile

import pytest

ENTRY = Path(__file__).resolve().parents[1] / "tools/preflight_full_reinstall.py"
COMMIT = "4" * 40
NODE = b"fixture integrated Node"

def sha(blob):
    return hashlib.sha256(blob).hexdigest()

def archive(path, files):
    with tarfile.open(path, "w:gz") as tg:
        for name, value in files:
            member = tarfile.TarInfo(name)
            member.size = len(value)
            tg.addfile(member, io.BytesIO(value))

def asset(path):
    payload = path.read_bytes()
    return {"file": path.name, "size": len(payload), "sha256": sha(payload)}

@pytest.mark.parametrize(("variant", "error"), [
    ("valid", None),
    ("wrong_native_revision", "native_identity_mismatch"),
    ("duplicate", "unsafe_archive_member"),
    ("unsafe", "unsafe_archive_member"),
    ("missing_client", "required_member_missing"),
    ("wrong_node", "bundled_node_mismatch"),
    ("ambiguous_matrix", "matrix_asset_invalid"),
    ("corrupt_after_matrix", "archive_digest_mismatch"),
    ("wrong_matrix_pin", "matrix_digest_mismatch"),
])
def test_preflight_validates_archive_pair_without_mutation(tmp_path, variant, error):
    full = tmp_path / "gptadmin-ubuntu-x64-full.tar.gz"
    node = tmp_path / "gptadmin-node-linux-amd64.tar.gz"
    identity = {"build_version": 1261, "git_commit": "5" * 40 if variant == "wrong_native_revision" else COMMIT,
                "platform": "linux", "arch": "amd64"}
    members = [("./bin/gptadmin-node", NODE), ("./bin/shellmcp", b"standalone full"),
               ("./bin/gptadmin-hub", b"standalone Hub"), ("./cli/gptadmin.py", b"fresh Full CLI")]
    if variant == "duplicate":
        members.append(("bin/gptadmin-node", NODE))
    if variant == "unsafe":
        members.append(("../state", b"must not touch"))
    if variant == "missing_client":
        members.pop(1)
    archive(full, members)
    archive(node, [("bin/gptadmin-node", NODE + b"mismatch" if variant == "wrong_node" else NODE),
                   ("bin/shellmcp", b"standalone native, intentionally different"),
                   ("manifest.json", json.dumps(identity).encode()),
                   ("scripts/gptadmin_node_manage.py", b"fresh manager")])
    matrix = {"schema": "gptadmin.release-matrix/v2", "build_version": 1261, "git_commit": COMMIT,
              "artifacts": [asset(full)], "node_artifacts": [asset(node)]}
    # Published native companion entries contain digest and identity, not size.
    native_entry = matrix["node_artifacts"][0]
    del native_entry["size"]
    native_entry.update(platform="linux", arch="amd64")
    if variant == "ambiguous_matrix":
        matrix["node_artifacts"].append(native_entry.copy())
    mpath = tmp_path / "matrix.json"
    mpath.write_text(json.dumps(matrix))
    if variant == "corrupt_after_matrix":
        full.write_bytes(full.read_bytes() + b"corrupt")
    pins = "0" * 64 if variant == "wrong_matrix_pin" else sha(mpath.read_bytes())
    before = {p.name: sha(p.read_bytes()) for p in tmp_path.iterdir()}
    result = subprocess.run([sys.executable, str(ENTRY), "--full", str(full), "--native", str(node),
                             "--matrix", str(mpath), "--matrix-sha256", pins, "--revision", COMMIT,
                             "--build", "1261", "--arch", "amd64"], cwd=tmp_path, text=True, capture_output=True)
    assert before == {p.name: sha(p.read_bytes()) for p in tmp_path.iterdir()}
    assert result.stderr == ""
    receipt = json.loads(result.stdout)
    if error is None:
        assert result.returncode == 0
        assert receipt["status"] == "verified"
        assert receipt["git_commit"] == COMMIT
        assert receipt["node_sha256"] == sha(NODE)
        assert receipt["component_mode"] == "integrated-node"
        assert not receipt["activation_performed"]
    else:
        assert result.returncode != 0
        assert receipt == {"status": "refused", "reason": error}
