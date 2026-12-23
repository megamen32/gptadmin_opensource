#!/usr/bin/env python3
"""Verify a pinned Full + native Linux pair without installing or extracting it.

The expected matrix digest is supplied by the already trusted release channel.
Neither this verification nor its receipt authorizes a live cutover.
"""
from __future__ import annotations

import argparse
import hashlib
import hmac
import json
from pathlib import Path
import re
import stat
import sys
import tarfile

MATRIX_SCHEMA = "gptadmin.release-matrix/v2"
BLOCK = 1024 * 1024
MATRIX_LIMIT = 4 * BLOCK
ARCHIVE_LIMIT = 512 * BLOCK
ARCHIVE_EXPANDED_LIMIT = 1024 * BLOCK
MAX_ENTRIES = 8192
NODE = "bin/gptadmin-node"
NODE_MANIFEST = "manifest.json"
MANDATORY_FULL = (NODE, "bin/gptadmin-hub", "bin/shellmcp", "cli/gptadmin.py")
MANDATORY_NATIVE = (NODE, NODE_MANIFEST, "scripts/gptadmin_node_manage.py")
ARCH_ROLES = {"amd64": "x64", "arm64": "arm64"}


class Refused(Exception):
    """Stable outward error category."""


def matches_hex(value, length):
    return isinstance(value, str) and re.fullmatch(r"[a-f0-9]{%d}" % length, value) is not None


def digest(stream):
    h = hashlib.sha256()
    for block in iter(lambda: stream.read(BLOCK), b""):
        h.update(block)
    return h.hexdigest()


def exact_json(raw, reason):
    def no_duplicate_keys(pairs):
        data = {}
        for key, value in pairs:
            if key in data:
                raise Refused(reason)
            data[key] = value
        return data

    try:
        value = json.loads(raw, object_pairs_hook=no_duplicate_keys)
    except (ValueError, UnicodeError, RecursionError):
        raise Refused(reason) from None
    if not isinstance(value, dict):
        raise Refused(reason)
    return value


def bounded_regular(file, limit, reason):
    info = file.stat()
    if not stat.S_ISREG(info.st_mode) or not 0 < info.st_size <= limit:
        raise Refused(reason)
    return info


def expected_asset(matrix, kind, expected_file):
    assets = matrix.get(kind)
    if not isinstance(assets, list):
        raise Refused("matrix_asset_invalid")
    exact = [entry for entry in assets
             if isinstance(entry, dict) and entry.get("file") == expected_file]
    if len(exact) != 1:
        raise Refused("matrix_asset_invalid")
    entry = exact[0]
    size = entry.get("size")
    sha = entry.get("sha256")
    if size is None and kind == "node_artifacts" and "size" not in entry:
        # The published native companion format pins SHA-256 but omits size.
        # Always enforce the independent archive bound before hashing.
        pass
    elif type(size) is not int or not 0 < size <= ARCHIVE_LIMIT:
        raise Refused("matrix_asset_invalid")
    if not matches_hex(sha, 64):
        raise Refused("matrix_asset_invalid")
    return size, sha


def read_matrix(path, pin, revision, build):
    bounded_regular(path, MATRIX_LIMIT, "matrix_invalid")
    with path.open("rb") as file:
        raw = file.read(MATRIX_LIMIT + 1)
    if len(raw) > MATRIX_LIMIT:
        raise Refused("matrix_invalid")
    if not hmac.compare_digest(hashlib.sha256(raw).hexdigest(), pin):
        raise Refused("matrix_digest_mismatch")
    matrix = exact_json(raw, "matrix_invalid")
    if (matrix.get("schema") != MATRIX_SCHEMA or matrix.get("git_commit") != revision
            or type(matrix.get("build_version")) is not int or matrix["build_version"] != build):
        raise Refused("release_identity_mismatch")
    return matrix


def member_name(raw):
    name = raw[2:] if raw.startswith("./") else raw
    name = name.rstrip("/")
    if name in ("", "."):
        return ""
    if (len(name) > 1024 or any(ord(char) < 32 for char in name)
            or "\\" in name or any(part in ("", ".", "..") for part in name.split("/"))):
        raise Refused("unsafe_archive_member")
    return name


def required_members(file, required):
    seen = set()
    values = {}
    total = 0
    try:
        with tarfile.open(fileobj=file, mode="r|gz") as archive:
            for index, member in enumerate(archive):
                total += member.size
                if index >= MAX_ENTRIES or member.size < 0 or total > ARCHIVE_EXPANDED_LIMIT:
                    raise Refused("archive_limit")
                name = member_name(member.name)
                if not name and member.isdir():
                    continue
                if not name or name in seen:
                    raise Refused("unsafe_archive_member")
                seen.add(name)
                if not (member.isdir() or member.isfile()):
                    raise Refused("unsafe_archive_member")
                if name not in required:
                    continue
                if not member.isfile() or not member.size:
                    raise Refused("required_member_invalid")
                with archive.extractfile(member) as content:
                    if name == NODE_MANIFEST:
                        if member.size > MATRIX_LIMIT:
                            raise Refused("native_manifest_invalid")
                        values[name] = exact_json(content.read(), "native_manifest_invalid")
                    else:
                        values[name] = digest(content)
    except (tarfile.TarError, EOFError):
        raise Refused("archive_invalid") from None
    if any(name not in values for name in required):
        raise Refused("required_member_missing")
    return values


def archive_values(path, expected, required):
    observed = bounded_regular(path, ARCHIVE_LIMIT, "archive_invalid")
    size, sha = expected
    with path.open("rb") as file:
        if (size is not None and observed.st_size != size) or not hmac.compare_digest(digest(file), sha):
            raise Refused("archive_digest_mismatch")
        file.seek(0)
        return required_members(file, required)


def preflight(args):
    if (not matches_hex(args.matrix_sha256, 64) or not matches_hex(args.revision, 40)
            or args.build < 1):
        raise Refused("pin_invalid")
    matrix = read_matrix(args.matrix, args.matrix_sha256, args.revision, args.build)
    full_name = "bezhands-ubuntu-%s-full.tar.gz" % ARCH_ROLES[args.arch]
    native_name = "bezhands-full-linux-%s.tar.gz" % args.arch
    if args.full.name != full_name or args.native.name != native_name:
        raise Refused("artifact_name_mismatch")
    full_pin = expected_asset(matrix, "artifacts", full_name)
    native_pin = expected_asset(matrix, "node_artifacts", native_name)
    full = archive_values(args.full, full_pin, MANDATORY_FULL)
    native = archive_values(args.native, native_pin, MANDATORY_NATIVE)
    identity = native[NODE_MANIFEST]
    if (identity.get("git_commit") != args.revision or identity.get("build_version") != args.build
            or identity.get("platform") != "linux" or identity.get("arch") != args.arch):
        raise Refused("native_identity_mismatch")
    if not hmac.compare_digest(full[NODE], native[NODE]):
        raise Refused("bundled_node_mismatch")
    return {"status": "verified", "component_mode": "integrated-node",
            "git_commit": args.revision, "build_version": args.build, "arch": args.arch,
            "matrix_sha256": args.matrix_sha256, "full_sha256": full_pin[1],
            "native_sha256": native_pin[1], "node_sha256": full[NODE],
            "native_manager_sha256": native["scripts/gptadmin_node_manage.py"],
            "activation_performed": False}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--full", type=Path, required=True)
    parser.add_argument("--native", type=Path, required=True)
    parser.add_argument("--matrix", type=Path, required=True)
    parser.add_argument("--matrix-sha256", required=True)
    parser.add_argument("--revision", required=True)
    parser.add_argument("--build", type=int, required=True)
    parser.add_argument("--arch", choices=ARCH_ROLES, required=True)
    try:
        result = preflight(parser.parse_args())
    except Refused as error:
        print(json.dumps({"status": "refused", "reason": str(error)}))
        return 2
    except OSError:
        print(json.dumps({"status": "refused", "reason": "input_unavailable"}))
        return 2
    print(json.dumps(result, sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(main())
