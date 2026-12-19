"""Offline standards and evidence for the 1260 Node package gate."""
import hashlib
import io
import json
from pathlib import Path
import subprocess
import sys
import tarfile

import pytest

ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "tests/e2e/node/exact_node_package_acceptance.py"
sys.path.insert(0, str(SCRIPT.parent))
import exact_node_package_acceptance as gate

SOURCE = "1" * 40


def archive(tmp_path, *, manifest=None, extras=(), claimed_hash=None):
    target = tmp_path / "fixture.tar.gz"
    files = {"bin/gptadmin-node": b"node", "bin/gptadmin-mcp-bridge": b"bridge", "public/admin/index.html": b"ui"}
    meta = {"schema": "gptadmin.node-package/v1", "git_commit": SOURCE, "arch": "amd64",
            "platform": "linux", "build_version": 1260, "source_dirty": False,
            "files": {name: {"size": len(value), "sha256": hashlib.sha256(value).hexdigest()}
                      for name, value in files.items()}}
    if manifest:
        meta.update(manifest)
    if claimed_hash:
        meta["files"]["bin/gptadmin-node"]["sha256"] = claimed_hash
    files["manifest.json"] = json.dumps(meta).encode()
    with tarfile.open(target, "w:gz") as pkg:
        for name, data in [*files.items(), *extras]:
            member = tarfile.TarInfo(name)
            member.size = len(data)
            pkg.addfile(member, io.BytesIO(data))
    return target, hashlib.sha256(target.read_bytes()).hexdigest()


def test_extract_exact_node_but_keep_archive_bytes(tmp_path):
    package, checksum = archive(tmp_path)
    node = tmp_path / "verified-node"
    result = gate.verify_archive(package, checksum, SOURCE, 1260, node)
    assert result == {"archive_sha256": checksum, "node_sha256": hashlib.sha256(b"node").hexdigest(),
                      "git_commit": SOURCE, "build_version": 1260}
    assert node.read_bytes() == b"node" and node.stat().st_mode & 0o777 == 0o700
    assert hashlib.sha256(package.read_bytes()).hexdigest() == checksum


@pytest.mark.parametrize("kind", ["archive_sha","source","version","dirty","platform","payload","duplicate","extra","traversal"])
def test_archive_refuses_untrusted_inputs_without_materializing_binary(tmp_path, kind):
    manifest = {"source": {"git_commit": "2" * 40}, "version": {"build_version": 1251},
                "dirty": {"source_dirty": True}, "platform": {"platform": "darwin"}}.get(kind)
    extras = {"duplicate": [("bin/gptadmin-node", b"conflict")],
              "extra": [("untracked.txt", b"extra")], "traversal": [("../outside", b"extra")]}.get(kind, ())
    package, checksum = archive(tmp_path, manifest=manifest, extras=extras,
                                claimed_hash="3" * 64 if kind == "payload" else None)
    destination = tmp_path / "untouched"
    with pytest.raises(gate.PackageError):
        gate.verify_archive(package, "4" * 64 if kind == "archive_sha" else checksum, SOURCE, 1260, destination)
    assert not destination.exists()


def test_identical_archive_only_available_when_both_transition_cases_pass(tmp_path, monkeypatch):
    nodes = (tmp_path / "old", tmp_path / "new")
    calls = []

    def fixture(argv, **kwargs):
        calls.append((argv, kwargs))
        if argv[-1] == "--exercise-rollback":
            raise subprocess.CalledProcessError(1, argv)

    monkeypatch.setattr(gate.subprocess, "run", fixture)
    with pytest.raises(subprocess.CalledProcessError):
        gate.verify_transition(*nodes, SOURCE)
    assert len(calls) == 2
    for args, kwargs in calls:
        assert args[1].endswith("planned_replacement_controller.py")
        assert args[:1] == [sys.executable]
        assert args[2:9] == [str(nodes[0]), str(nodes[1]), SOURCE, "--previous-version", "1251", "--candidate-version", "1260"]
        assert kwargs["timeout"] == 120 and kwargs["check"] is True


def test_workflow_is_manual_read_only_and_retains_original_package_after_test():
    source = (ROOT / ".github/workflows/exact-node-package-acceptance.yml").read_text()
    assert "\n  workflow_dispatch:" in source
    assert "\n  push:" not in source and "pull_request" not in source and "workflow_call" not in source
    assert "contents: read" in source and "contents: write" not in source
    assert "persist-credentials: false" in source
    assert "timeout-minutes: 30" in source
    assert "include-hidden-files: true" in source
    assert source.index("tools/build_node.py") < source.index("exact_node_package_acceptance.py") < source.index("actions/upload-artifact")
    assert "gh release" not in source and "git push" not in source


def test_sidecar_is_pinned_to_canonical_archive_name(tmp_path):
    package, checksum = archive(tmp_path)
    sidecar = package.with_name(package.name + ".sha256")
    sidecar.write_text(f"{checksum}  wrong.tar.gz\n")
    with pytest.raises(gate.PackageError):
        gate.sidecar_digest(package)
    sidecar.write_text(f"{checksum}  {package.name}\n")
    assert gate.sidecar_digest(package) == checksum


@pytest.mark.parametrize("outcome", ["passed", "rollback_failed", "archive_changed"])
def test_acceptance_receipt_absent_unless_both_cases_finish_on_same_bytes(tmp_path, monkeypatch, outcome):
    candidate, checksum = archive(tmp_path)
    previous = tmp_path / "previous"
    receipt = tmp_path / "receipt.json"
    sidecar = candidate.with_name(candidate.name + ".sha256")
    sidecar.write_text(f"{checksum}  {candidate.name}\n")
    monkeypatch.setattr(sys, "argv", [str(SCRIPT), "--previous", str(previous), "--candidate", str(candidate),
                                      "--candidate-source", SOURCE, "--receipt", str(receipt)])
    monkeypatch.setattr(gate.subprocess, "check_output", lambda *_, **__: SOURCE)
    verify = gate.verify_archive

    def verifier(path, digest, source, version, destination):
        if path == previous:
            return {"archive_sha256": gate.PREVIOUS_SHA256, "git_commit": gate.PREVIOUS_SOURCE, "build_version": 1251}
        return verify(path, digest, source, version, destination)

    def transition(*_):
        if outcome == "rollback_failed":
            raise subprocess.CalledProcessError(1, ["fixture", "--exercise-rollback"])
        if outcome == "archive_changed":
            with candidate.open("ab") as stream:
                stream.write(b"unexpected change")

    monkeypatch.setattr(gate, "verify_archive", verifier)
    monkeypatch.setattr(gate, "verify_transition", transition)
    if outcome == "passed":
        gate.main()
        proof = json.loads(receipt.read_bytes())
        assert proof["cases"] == ["verified-cutover", "rejected-public-route-rollback"]
        assert proof["candidate"]["archive_sha256"] == checksum
        assert proof["candidate"]["git_commit"] == SOURCE
        assert proof["candidate"]["build_version"] == 1260
    else:
        with pytest.raises((gate.PackageError, subprocess.CalledProcessError)):
            gate.main()
        assert not receipt.exists()
