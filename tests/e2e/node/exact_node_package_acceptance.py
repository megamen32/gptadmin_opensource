"""Non-publishing 1251 to 1260 transition gate for unchanged Linux amd64 archives."""
import argparse
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import subprocess
import sys
import tarfile
import tempfile

PREVIOUS_SOURCE = "f489f75df67ab80c908f25a814288407271e474b"
PREVIOUS_SHA256 = "f1c25d745a283041045f545aa5ed5ae14736733838b2de6fdbcbd835df2e08c5"
PREVIOUS_VERSION = 1251
CANDIDATE_VERSION = 1260
NODE = "bin/gptadmin-node"
REQUIRED_PAYLOAD = {NODE, "bin/gptadmin-mcp-bridge", "public/admin/index.html"}
MAX_ARCHIVE = 256 * 1024**2
MAX_EXPANDED = 512 * 1024**2
MAX_MANIFEST = 512 * 1024
MAX_FILES = 4096


class PackageError(RuntimeError):
    """A package cannot be identified as the expected clean artifact."""


def must(condition, reason):
    if not condition:
        raise PackageError(reason)


def digest(stream):
    result = hashlib.sha256()
    for block in iter(lambda: stream.read(1024 * 1024), b""):
        result.update(block)
    return result.hexdigest()


def file_digest(path):
    with path.open("rb") as stream:
        return digest(stream)


def sidecar_digest(path):
    companion = path.with_name(path.name + ".sha256")
    must(not companion.is_symlink() and companion.is_file(), "missing regular checksum sidecar")
    with companion.open("rb") as stream:
        value = stream.read(512)
    expected = re.fullmatch(rb"([0-9a-f]{64})  " + re.escape(os.fsencode(path.name)) + rb"\n?", value)
    must(expected is not None, "malformed package checksum sidecar")
    return expected[1].decode("ascii")


def json_object(pairs):
    value = dict(pairs)
    must(len(value) == len(pairs), "duplicate manifest field")
    return value


def verify_archive(path, checksum, revision, version, destination):
    must(re.fullmatch(r"[0-9a-f]{40}", revision) is not None, "expected exact source SHA")
    must(re.fullmatch(r"[0-9a-f]{64}", checksum) is not None, "expected exact archive SHA-256")
    must(not path.is_symlink() and path.is_file() and path.stat().st_size <= MAX_ARCHIVE,
         "unexpected archive file")
    try:
        with path.open("rb") as raw:
            must(digest(raw) == checksum, "archive checksum mismatch")
            raw.seek(0)
            with tarfile.open(fileobj=raw, mode="r:gz") as pkg:
                members = {}
                expanded = 0
                for item in pkg:
                    name = PurePosixPath(item.name)
                    must(name.as_posix() == item.name and not name.is_absolute() and ".." not in name.parts
                         and item.type in (tarfile.REGTYPE, tarfile.AREGTYPE)
                         and item.name not in members and 0 <= item.size <= MAX_ARCHIVE,
                         "invalid or duplicate archive member")
                    expanded += item.size
                    must(expanded <= MAX_EXPANDED and len(members) < MAX_FILES, "package expansion limit exceeded")
                    members[item.name] = item
                manifest_member = members.pop("manifest.json")
                must(manifest_member.size <= MAX_MANIFEST, "package manifest too large")
                manifest = json.load(pkg.extractfile(manifest_member), object_pairs_hook=json_object)
                must(manifest["schema"] == "gptadmin.node-package/v1"
                     and manifest["git_commit"] == revision and manifest["source_dirty"] is False
                     and type(manifest["build_version"]) is int and manifest["build_version"] == version
                     and (manifest["platform"], manifest["arch"]) == ("linux", "amd64"),
                     "package source, build or platform mismatch")
                files = manifest["files"]
                must(isinstance(files, dict) and REQUIRED_PAYLOAD <= files.keys()
                     and files.keys() == members.keys(), "package inventory mismatch")
                binary = None
                for name, item in members.items():
                    metadata = files[name]
                    must(type(metadata["size"]) is int and metadata["size"] == item.size,
                         "package member size mismatch")
                    with pkg.extractfile(item) as payload:
                        if name == NODE:
                            binary = payload.read()
                            actual = hashlib.sha256(binary).hexdigest()
                        else:
                            actual = digest(payload)
                    must(actual == metadata["sha256"], "package member checksum mismatch")
            raw.seek(0)
            must(digest(raw) == checksum, "archive changed during verification")
    except (OSError, EOFError, KeyError, TypeError, UnicodeError, ValueError, tarfile.TarError) as error:
        raise PackageError("invalid or unreadable package") from error
    with destination.open("xb") as node_file:
        os.chmod(destination, 0o700)
        node_file.write(binary)
    return {"archive_sha256": checksum, "node_sha256": files[NODE]["sha256"],
            "git_commit": revision, "build_version": version}


def verify_transition(previous_node, candidate_node, candidate_source):
    controller = Path(__file__).with_name("planned_replacement_controller.py")
    base = [sys.executable, str(controller), str(previous_node), str(candidate_node), candidate_source,
            "--previous-version", str(PREVIOUS_VERSION), "--candidate-version", str(CANDIDATE_VERSION)]
    subprocess.run(base, timeout=120, check=True)
    subprocess.run([*base, "--exercise-rollback"], timeout=120, check=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--previous", required=True, type=Path)
    parser.add_argument("--candidate", required=True, type=Path)
    parser.add_argument("--candidate-source", required=True)
    parser.add_argument("--receipt", required=True, type=Path)
    args = parser.parse_args()
    checked_source = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    must(checked_source == args.candidate_source, "fixture checkout is not the expected candidate source")
    must(args.candidate_source != PREVIOUS_SOURCE, "candidate source must follow the predecessor")
    checksum = sidecar_digest(args.candidate)
    with tempfile.TemporaryDirectory(prefix="exact-node-acceptance-") as directory:
        old, new = (Path(directory) / name for name in ("previous", "candidate"))
        previous = verify_archive(args.previous, PREVIOUS_SHA256, PREVIOUS_SOURCE, PREVIOUS_VERSION, old)
        candidate = verify_archive(args.candidate, checksum, args.candidate_source, CANDIDATE_VERSION, new)
        verify_transition(old, new, args.candidate_source)
    must(file_digest(args.candidate) == checksum and sidecar_digest(args.candidate) == checksum,
         "candidate artifact changed after acceptance")
    with args.receipt.open("x", encoding="utf-8") as receipt:
        json.dump({"accepted": True, "previous": previous, "candidate": candidate,
                   "modes": ["socket-activated", "process-owned"],
                   "cases": ["verified-cutover", "rejected-public-route-rollback"]}, receipt, sort_keys=True)
        receipt.write("\n")


if __name__ == "__main__":
    main()
