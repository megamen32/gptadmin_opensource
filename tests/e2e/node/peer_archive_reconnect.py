"""Synthetic archive round-trip and scoped sender restart (no browser input)."""
from __future__ import annotations

import gzip
import hashlib
import io
import json
import subprocess
import tarfile
import urllib.parse
import warnings
import zipfile


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def expected_members():
    files = {f"download-{index:02}.bin": bytes([index]) * (1024 + index)
             for index in range(13)}
    manifest = [{"tab": f"tab-{index:02}", "file": name, "size": len(data),
                 "sha256": sha256(data)} for index, (name, data) in enumerate(files.items())]
    return {**files, "manifest.json": json.dumps(manifest, sort_keys=True).encode()}


def archive_bytes(kind, members):
    stream = io.BytesIO()
    if kind == "tar.gz":
        with tarfile.open(fileobj=stream, mode="w") as archive:
            for name, data in members:
                info = tarfile.TarInfo(name)
                info.size = len(data)
                archive.addfile(info, io.BytesIO(data))
        return gzip.compress(stream.getvalue(), mtime=0)
    if kind == "zip":
        with zipfile.ZipFile(stream, "w") as archive:
            # Tests deliberately construct duplicate names as a negative.
            with warnings.catch_warnings():
                warnings.filterwarnings("ignore", message="Duplicate name:")
                for name, data in members:
                    archive.writestr(zipfile.ZipInfo(name), data)
        return stream.getvalue()
    raise ValueError("unsupported synthetic archive type")


def verify_archive(kind, raw):
    expected = expected_members()
    if len(raw) > 65536:
        raise ValueError("synthetic archive exceeds bound")
    if kind == "tar.gz":
        with tarfile.open(fileobj=io.BytesIO(raw), mode="r:gz") as archive:
            entries = archive.getmembers()
            names = [entry.name for entry in entries]
            if len(names) != len(expected) or set(names) != set(expected):
                raise ValueError("wrong or duplicate archive member")
            if any(not entry.isfile() or entry.size != len(expected[entry.name]) for entry in entries):
                raise ValueError("wrong archive member size or type")
            actual = {entry.name: archive.extractfile(entry).read() for entry in entries}
    elif kind == "zip":
        with zipfile.ZipFile(io.BytesIO(raw)) as archive:
            entries = archive.infolist()
            names = [entry.filename for entry in entries]
            if len(names) != len(expected) or set(names) != set(expected):
                raise ValueError("wrong or duplicate archive member")
            if any(entry.is_dir() or entry.file_size != len(expected[entry.filename]) for entry in entries):
                raise ValueError("wrong archive member size or type")
            actual = {entry.filename: archive.read(entry) for entry in entries}
    else:
        raise ValueError("unsupported synthetic archive type")
    if actual != expected:
        raise ValueError("archive bytes or manifest differ")
    return len(expected) - 1


def exercise(directory, sandbox, curl, call, stop_sender, restart_sender,
             ingress_origin, check_missing):
    archives = {}
    for kind in ("tar.gz", "zip"):
        raw = archive_bytes(kind, list(expected_members().items()))
        path = directory / f"synthetic-13.{kind}"
        path.write_bytes(raw)
        archives[kind] = (path, sha256(raw))

    def download(kind):
        path, checksum = archives[kind]
        grant = call({"action": "download_url", "target": "file:nodeB",
                      "path": str(path), "hash": True})
        assert grant.get("id") and grant.get("url") and grant.get("sha256") == checksum, "invalid scoped grant"
        url = urllib.parse.urlsplit(grant["url"])
        assert f"{url.scheme}://{url.netloc}" == ingress_origin, "wrong ingress origin"
        received = sandbox / f"received.{kind}"
        try:
            subprocess.run(curl + ["--fail", "--output", str(received), grant["url"]],
                           capture_output=True, timeout=30, check=True)
            data = received.read_bytes()
            assert sha256(data) == checksum, "receiver archive digest differs"
            assert verify_archive(kind, data) == 13
        finally:
            call({"action": "revoke", "id": grant["id"]})
        check_missing(grant["url"])
        return grant["id"], grant["url"]

    prior = {kind: download(kind) for kind in archives}
    print("Before restart: scoped TAR/ZIP exact SHA256 and all 13 manifest entries verified; grants revoked", flush=True)
    outside = sandbox / "received.zip"
    denied = call({"action": "download_url", "target": "file:nodeB",
                   "path": str(outside)}, expect_error=True)
    assert denied.get("error") and not denied.get("url"), "outside roots unexpectedly admitted"

    stop_sender()
    for path, _ in archives.values():
        reply = call({"action": "download_url", "target": "file:nodeB",
                      "path": str(path), "hash": True}, expect_error=True)
        assert reply.get("error") and not reply.get("url"), "offline sender issued a capability"
    print("Sender stopped: no archive capability issued", flush=True)

    restart_sender()
    for kind in archives:
        check_missing(prior[kind][1])
        grant_id, _ = download(kind)
        assert grant_id != prior[kind][0], "reconnect reused a revoked grant identity"
    print("Same sender identity restarted: scoped TAR/ZIP exact SHA256 and all 13 manifest entries verified before/after; grants revoked", flush=True)
