#!/usr/bin/env python3
"""Use only a temporary CI keychain for optional Developer ID signing."""
from __future__ import annotations
import argparse
import base64
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import sys
import tempfile

FIELDS = (
    "MACOS_CERTIFICATE_P12_BASE64", "MACOS_CERTIFICATE_PASSWORD",
    "MACOS_SIGNING_IDENTITY", "APPLE_ID", "APPLE_TEAM_ID", "APPLE_NOTARY_PASSWORD",
)

def run(stage: str, argv: list[str]) -> None:
    result = subprocess.run(argv, stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=False)
    if result.returncode:
        raise RuntimeError(f"{stage} failed with exit code {result.returncode}; credentials were not logged.")

def output(values: dict[str, str]) -> None:
    target = Path(os.environ["GITHUB_OUTPUT"])
    with target.open("a", encoding="utf-8") as stream:
        for key, value in values.items():
            if "\n" in value or "\r" in value:
                raise ValueError("Invalid multiline action output")
            stream.write(f"{key}={value}\n")

def cleanup(directory: Path) -> None:
    root = Path(os.environ["RUNNER_TEMP"]).resolve()
    directory = directory.resolve()
    if directory.parent != root or not directory.name.startswith("gptadmin-signing-"):
        raise ValueError("Cleanup is restricted to this job's temporary signing directory")
    keychain = directory / "signing.keychain-db"
    if keychain.exists():
        run("Temporary keychain deletion", ["/usr/bin/security", "delete-keychain", str(keychain)])
    if directory.exists():
        shutil.rmtree(directory)

def prepare() -> None:
    present = [bool(os.environ.get(name)) for name in FIELDS]
    if not any(present):
        output({"ready": "false"})
        print("Apple signing is not configured; the macOS build will remain a candidate.")
        return
    if not all(present):
        missing = ', '.join(name for name, yes in zip(FIELDS, present) if not yes)
        raise ValueError("Incomplete Apple signing configuration; missing: " + missing)
    identity = os.environ["MACOS_SIGNING_IDENTITY"]
    if not identity.startswith("Developer ID Application:"):
        raise ValueError("MACOS_SIGNING_IDENTITY must be a Developer ID Application identity")
    root = Path(os.environ["RUNNER_TEMP"]).resolve()
    directory = Path(tempfile.mkdtemp(prefix="gptadmin-signing-", dir=root))
    os.chmod(directory, 0o700)
    keychain = directory / "signing.keychain-db"
    certificate = directory / "certificate.p12"
    password = secrets.token_urlsafe(32)
    try:
        certificate.write_bytes(base64.b64decode(os.environ["MACOS_CERTIFICATE_P12_BASE64"], validate=True))
        os.chmod(certificate, 0o600)
        run("Temporary keychain creation", ["/usr/bin/security", "create-keychain", "-p", password, str(keychain)])
        run("Temporary keychain configuration", ["/usr/bin/security", "set-keychain-settings", "-lut", "3600", str(keychain)])
        run("Temporary keychain unlock", ["/usr/bin/security", "unlock-keychain", "-p", password, str(keychain)])
        run("Developer ID certificate import", ["/usr/bin/security", "import", str(certificate), "-k", str(keychain), "-P", os.environ["MACOS_CERTIFICATE_PASSWORD"], "-T", "/usr/bin/codesign"])
        certificate.unlink()
        run("Signing process access", ["/usr/bin/security", "set-key-partition-list", "-S", "apple-tool:,apple:,codesign:", "-k", password, str(keychain)])
        profile = "gptadmin-native-installer"
        run("Apple notarization credential validation", ["xcrun", "notarytool", "store-credentials", profile, "--apple-id", os.environ["APPLE_ID"], "--team-id", os.environ["APPLE_TEAM_ID"], "--password", os.environ["APPLE_NOTARY_PASSWORD"], "--keychain", str(keychain)])
        output({"ready": "true", "directory": str(directory), "keychain": str(keychain), "profile": profile})
        print("Temporary signing keychain is ready.")
    except Exception:
        cleanup(directory)
        raise

def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("prepare", "cleanup"))
    parser.add_argument("--directory", type=Path)
    args = parser.parse_args()
    try:
        if args.action == "prepare":
            prepare()
        else:
            if args.directory is None:
                parser.error("cleanup requires --directory")
            cleanup(args.directory)
    except Exception as error:
        print(f"macOS signing: {error}", file=sys.stderr)
        return 1
    return 0

if __name__ == "__main__":
    raise SystemExit(main())
