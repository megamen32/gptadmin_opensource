#!/usr/bin/env python3
"""Verify native installer artifacts without publishing or changing runtime matrices."""
from __future__ import annotations

import argparse
import hashlib
import json
from pathlib import Path
import re

MIN_DESKTOP_VERSION = 1181
SCHEMA = "gptadmin.desktop-installers/v1"
WINDOWS_EXE = "gptadmin-setup.exe"
MACOS_DMG = "bezhands-macos-notarized.dmg"
MACOS_CANDIDATE = "bezhands-macos.dmg"
DESKTOP_JOB_NAMES = (
    "Desktop installers / Windows native installer",
    "Desktop installers / macOS native installer",
)
MAX_MANIFEST_BYTES = 1024 * 1024


def digest(path: Path) -> str:
    value = hashlib.sha256()
    with path.open("rb") as stream:
        for block in iter(lambda: stream.read(1024 * 1024), b""):
            value.update(block)
    return value.hexdigest()


def _object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate desktop manifest field: " + key)
        result[key] = value
    return result


def parse_json(data: bytes) -> dict:
    if len(data) > MAX_MANIFEST_BYTES:
        raise ValueError("desktop manifest exceeds its size bound")
    value = json.loads(data, object_pairs_hook=_object)
    if not isinstance(value, dict):
        raise ValueError("desktop manifest must be an object")
    return value


def _identity(source: str, version: int) -> None:
    if not isinstance(source, str) or not re.fullmatch(r"[0-9a-f]{40}", source):
        raise ValueError("desktop source must be an exact commit SHA")
    if type(version) is not int or not MIN_DESKTOP_VERSION <= version <= 65535:
        raise ValueError("desktop build version must be in 1181..65535")


def _hash_and_size(value: dict) -> None:
    if (not isinstance(value.get("sha256"), str)
            or not re.fullmatch(r"[0-9a-f]{64}", value["sha256"])
            or type(value.get("bytes")) is not int or value["bytes"] <= 0):
        raise ValueError("desktop artifact has no valid SHA256 and byte count")


def _metadata(value: dict, platform: str, source: str, version: int) -> tuple[str, bool]:
    if not isinstance(value, dict):
        raise ValueError("desktop build metadata must be an object")
    if value.get("source_commit") != source or type(value.get("build_version")) is not int or value["build_version"] != version:
        raise ValueError("desktop build metadata differs from the exact source or VERSION")
    _hash_and_size(value)
    if platform == "windows":
        if (value.get("format") != "gptadmin.native-installer/v1"
                or value.get("platform") != "windows"
                or value.get("version") != f"1.0.{version}.0"):
            raise ValueError("Windows installer format or product version differs from VERSION")
        return WINDOWS_EXE, True
    if (value.get("schema") != "gptadmin.macos-installer/v1"
            or value.get("version") != f"1.0.{version}"
            or value.get("architectures") != ["arm64", "x86_64"]
            or type(value.get("release_ready")) is not bool
            or value.get("signing") not in {"developer-id", "ad-hoc-candidate"}):
        raise ValueError("macOS installer format, architecture or product version is invalid")
    ready = value["release_ready"]
    name = MACOS_DMG if ready else MACOS_CANDIDATE
    if version < 1275:
        name = 'GPTAdmin-macOS.dmg' if ready else 'GPTAdmin-macOS-candidate.dmg'
    elif not ready and (value['signing'] != 'ad-hoc-candidate' or value.get('stapled') is not False
                        or value.get('notarization') != {'status': 'not-submitted'}):
        raise ValueError('unnotarized DMG requires an explicit ad hoc build')
    if value.get("artifact") != name:
        raise ValueError("macOS candidate/release artifact name disagrees with its gate")
    if ready and (value["signing"] != "developer-id"
                  or not isinstance(value.get("notarization"), dict)
                  or value["notarization"].get("status") != "Accepted"
                  or value.get("stapled") is not True):
        raise ValueError("macOS release requires Developer ID, accepted notarization and stapling")
    return name, ready


def _filenames(platform: str, artifact: str) -> set[str]:
    metadata = WINDOWS_EXE + ".build.json" if platform == "windows" else "build-result.json"
    return {artifact, artifact + ".sha256", metadata}


def validate_manifest(manifest: dict, source: str, version: int,
                      *, attempt: int | None = None) -> list[dict]:
    """Preserve historical pending manifests and distinguish ad hoc from notarized builds."""
    _identity(source, version)
    if (set(manifest) != {"schema", "source_commit", "build_version", "ci_attempt", "installers"}
            or manifest.get("schema") != SCHEMA
            or manifest.get("source_commit") != source
            or type(manifest.get("build_version")) is not int or manifest["build_version"] != version):
        raise ValueError("desktop release manifest differs from the exact source or VERSION")
    observed_attempt = manifest.get("ci_attempt")
    if type(observed_attempt) is not int or observed_attempt < 1 or (attempt is not None and observed_attempt != attempt):
        raise ValueError("desktop artifacts do not belong to the required CI attempt")
    records = manifest.get("installers")
    if not isinstance(records, dict) or set(records) != {"windows", "macos"}:
        raise ValueError("desktop manifest must account for Windows and macOS")
    published = []
    for platform, record in records.items():
        if not isinstance(record, dict):
            raise ValueError("desktop platform record must be an object")
        artifact, ready = _metadata(record.get("build"), platform, source, version)
        status = 'ready' if ready else 'ad-hoc' if version >= 1275 else 'pending'
        keys = {"status", "version", "ci_artifact", "files", "build"} | ({"artifact"} if status != 'pending' else {"reason"})
        if (set(record) != keys or record.get("status") != status
                or record.get("version") != record["build"]["version"]
                or record.get("ci_artifact") != f"native-{platform}-{source}-attempt-{observed_attempt}"):
            raise ValueError("desktop platform state or CI artifact identity is invalid")
        if status != 'pending':
            if record.get("artifact") != artifact:
                raise ValueError("public installer filename is invalid")
        elif record.get("reason") != "apple-signing-pending":
            raise ValueError("pending macOS installer must have an explicit signing gate")
        files = record.get("files")
        expected = _filenames(platform, artifact)
        if (not isinstance(files, list) or len(files) != len(expected)
                or any(not isinstance(item, dict) or set(item) != {"file", "sha256", "bytes"} for item in files)
                or {item["file"] for item in files} != expected):
            raise ValueError("desktop manifest has missing, duplicated or unexpected files")
        for item in files:
            _hash_and_size(item)
        binary = next(item for item in files if item["file"] == artifact)
        if any(binary[key] != record["build"][key] for key in ("sha256", "bytes")):
            raise ValueError("desktop binary digest differs from build metadata")
        if ready:
            published.extend(files)
        elif status == 'ad-hoc':
            published.extend(item for item in files if item['file'] != 'build-result.json')
    return published


def verify_desktop_installers(directory: Path, source: str, version: int,
                              *, attempt: int | None = None) -> tuple[dict, list[Path]]:
    _identity(source, version)
    directory = Path(directory)
    if directory.is_symlink() or not directory.is_dir():
        raise ValueError("desktop directory must be a regular directory")
    children = list(directory.iterdir())
    if len(children) != 2:
        raise ValueError("exactly two native CI artifact directories are required")
    directories, observed_attempts = {}, set()
    for child in children:
        match = re.fullmatch(r"native-(windows|macos)-" + re.escape(source) + r"-attempt-([1-9][0-9]*)", child.name)
        if child.is_symlink() or not child.is_dir() or match is None:
            raise ValueError("unexpected desktop CI artifact directory or source")
        platform = match.group(1)
        if platform in directories:
            raise ValueError("duplicate native platform artifact")
        directories[platform] = child
        observed_attempts.add(int(match.group(2)))
    if set(directories) != {"windows", "macos"} or len(observed_attempts) != 1:
        raise ValueError("desktop artifacts must share one exact CI attempt")
    observed_attempt = observed_attempts.pop()
    if attempt is not None and (type(attempt) is not int or attempt != observed_attempt):
        raise ValueError("desktop artifacts differ from the required CI attempt")
    records, paths = {}, {}
    for platform in ("windows", "macos"):
        folder = directories[platform]
        metadata_name = WINDOWS_EXE + ".build.json" if platform == "windows" else "build-result.json"
        metadata_file = folder / metadata_name
        if metadata_file.is_symlink() or not metadata_file.is_file():
            raise ValueError("native build metadata is missing or unsafe")
        if metadata_file.stat().st_size > MAX_MANIFEST_BYTES:
            raise ValueError("native build metadata exceeds its size bound")
        metadata = parse_json(metadata_file.read_bytes())
        artifact, ready = _metadata(metadata, platform, source, version)
        expected = _filenames(platform, artifact)
        actual = list(folder.iterdir())
        if ({path.name for path in actual} != expected
                or any(path.is_symlink() or not path.is_file() for path in actual)):
            raise ValueError("native CI payload has missing or unexpected files")
        checksum = (folder / (artifact + ".sha256")).read_text(encoding="ascii").strip()
        if checksum != metadata["sha256"] + "  " + artifact:
            raise ValueError("native checksum sidecar differs from build metadata")
        files = [{"file": path.name, "sha256": digest(path), "bytes": path.stat().st_size}
                 for path in sorted(actual)]
        binary = next(item for item in files if item["file"] == artifact)
        if any(binary[key] != metadata[key] for key in ("sha256", "bytes")):
            raise ValueError("native installer bytes differ from its build metadata")
        record = {"status": "ready" if ready else "ad-hoc" if version >= 1275 else "pending", "version": metadata["version"],
                  "ci_artifact": folder.name, "files": files, "build": metadata}
        if record['status'] != 'pending':
            record["artifact"] = artifact
            paths.update({path.name: path for path in actual})
        else:
            record["reason"] = "apple-signing-pending"
        records[platform] = record
    manifest = {"schema": SCHEMA, "source_commit": source, "build_version": version,
                "ci_attempt": observed_attempt, "installers": records}
    public_files = validate_manifest(manifest, source, version, attempt=attempt)
    return manifest, [paths[item["file"]] for item in sorted(public_files, key=lambda item: item["file"])]


def write_manifest(path: Path, manifest: dict) -> None:
    if path.is_symlink():
        raise ValueError("refusing to overwrite a desktop manifest symlink")
    path.write_text(json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--directory", type=Path, required=True)
    parser.add_argument("--source", required=True)
    parser.add_argument("--version", type=int, required=True)
    parser.add_argument("--attempt", type=int)
    args = parser.parse_args()
    manifest, _ = verify_desktop_installers(args.directory, args.source, args.version, attempt=args.attempt)
    print(json.dumps(manifest, indent=2, sort_keys=True))


if __name__ == "__main__":
    main()
