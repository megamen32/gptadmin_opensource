#!/usr/bin/env python3
"""Build a universal native GUI installer with pinned, relocatable Python runtimes.

Candidate builds are ad-hoc signed only so their structure can be exercised locally.
--release requires a Developer ID identity and a notarytool keychain profile; it
never disables Gatekeeper, removes quarantine or labels an unsigned build public.
"""
import argparse
import concurrent.futures
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import plistlib
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import time
import urllib.parse
import urllib.request

ROOT = Path(__file__).resolve().parents[1]
SOURCE = ROOT / "deploy/macos-gui"


def run(argv, **kwargs):
    return subprocess.run([str(v) for v in argv], check=True, **kwargs)


def sha(path):
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def fetch_verified(arch, spec, cache):
    name = urllib.parse.unquote(spec["url"].rsplit("/", 1)[1])
    path = cache / name
    if not path.exists() or path.stat().st_size != spec["size"] or sha(path) != spec["sha256"]:
        partial = path.with_suffix(path.suffix + ".partial")
        run(["/usr/bin/curl", "--fail", "--silent", "--show-error", "--location", "--retry", "2", "--connect-timeout", "15", "--max-time", "240", "--output", partial, spec["url"]])
        if partial.stat().st_size != spec["size"] or sha(partial) != spec["sha256"]:
            partial.unlink(missing_ok=True)
            raise RuntimeError(f"Python runtime digest/size mismatch: {arch}")
        os.replace(partial, path)
    return arch, path


def safe_unpack(archive, target):
    target.mkdir(parents=True, exist_ok=True)
    with tarfile.open(archive, "r:gz") as tar:
        for item in tar.getmembers():
            name = PurePosixPath(item.name)
            if name.is_absolute() or ".." in name.parts or not name.parts or name.parts[0] != "python":
                raise RuntimeError(f"Unsafe runtime archive path: {item.name}")
            if item.issym() or item.islnk():
                link = PurePosixPath(item.linkname)
                if link.is_absolute():
                    raise RuntimeError(f"Absolute runtime link: {item.name}")
                parent = name.parent if item.issym() else PurePosixPath()
                parts = []
                for value in (parent / link).parts:
                    if value == "..":
                        if not parts:
                            raise RuntimeError(f"Escaping runtime link: {item.name}")
                        parts.pop()
                    elif value != ".":
                        parts.append(value)
                if not parts or parts[0] != "python":
                    raise RuntimeError(f"Escaping runtime link: {item.name}")
            if item.isdev() or item.isfifo():
                raise RuntimeError(f"Unexpected runtime file type: {item.name}")
        # Archive bytes have been pinned and verified before extraction.
        tar.extractall(target)


def macho_files(folder):
    magic = {b"\xfe\xed\xfa\xce", b"\xce\xfa\xed\xfe", b"\xfe\xed\xfa\xcf", b"\xcf\xfa\xed\xfe", b"\xca\xfe\xba\xbe", b"\xbe\xba\xfe\xca"}
    for path in sorted(folder.rglob("*")):
        if path.is_file() and not path.is_symlink():
            with path.open("rb") as stream:
                if stream.read(4) in magic:
                    yield path


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, default=ROOT / ".tmp/native-installers/macos")
    parser.add_argument("--cache", type=Path)
    parser.add_argument("--version", help="Numeric CFBundleShortVersionString; defaults to 1.0.<VERSION>")
    parser.add_argument("--build", help="CFBundleVersion; defaults to VERSION")
    parser.add_argument("--source-commit", default=os.environ.get("GPTADMIN_SOURCE_COMMIT", ""), help="Reviewed export's exact git HEAD when building outside a checkout")
    parser.add_argument("--signing-identity", default=os.environ.get("GPTADMIN_MAC_SIGNING_IDENTITY", ""))
    parser.add_argument("--notary-profile", default=os.environ.get("GPTADMIN_MAC_NOTARY_PROFILE", ""))
    parser.add_argument("--keychain", default=os.environ.get("GPTADMIN_MAC_KEYCHAIN", ""), help="Explicit temporary keychain for codesign and notarytool credentials")
    parser.add_argument("--release", action="store_true")
    args = parser.parse_args()
    if sys.platform != "darwin":
        parser.error("Build on macOS with Xcode Command Line Tools.")
    if args.release and (not args.signing_identity.startswith("Developer ID Application:") or not args.notary_profile):
        parser.error("Public release requires Developer ID Application signing and a notarytool keychain profile.")
    version_text = (ROOT / "VERSION").read_text().strip()
    if not version_text.isdecimal():
        parser.error("VERSION must contain an integer release number.")
    build_version = int(version_text)
    args.version = args.version or f"1.0.{build_version}"
    args.build = args.build or str(build_version)
    if not re.fullmatch(r"[0-9]+(?:\.[0-9]+){2}", args.version) or not re.fullmatch(r"[0-9]+(?:\.[0-9]+){0,2}", args.build):
        parser.error("Apple bundle version/build fields must be numeric.")
    source_commit = args.source_commit
    if not source_commit:
        git = subprocess.run(["git", "-C", ROOT, "rev-parse", "HEAD"], text=True, capture_output=True)
        source_commit = git.stdout.strip() if git.returncode == 0 else ""
    if not re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", source_commit):
        parser.error("Build from a git checkout or pass the reviewed source export's exact --source-commit.")
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    cache = (args.cache or output / "download-cache").resolve()
    cache.mkdir(parents=True, exist_ok=True)
    manifest = json.loads((SOURCE / "python-runtime.json").read_text())
    with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
        runtimes = list(pool.map(lambda value: fetch_verified(value[0], value[1], cache), manifest["architectures"].items()))
    with tempfile.TemporaryDirectory(prefix="gptadmin-macos-build-", dir=output) as temp:
        staging = Path(temp)
        app = staging / "Bez Hands.app"
        contents = app / "Contents"
        resources = contents / "Resources"
        executable = contents / "MacOS/GPTAdminInstaller"
        resources.mkdir(parents=True)
        executable.parent.mkdir()
        info = plistlib.loads((SOURCE / "Info.plist").read_bytes())
        info["CFBundleShortVersionString"] = args.version
        info["CFBundleVersion"] = args.build
        (contents / "Info.plist").write_bytes(plistlib.dumps(info))
        for source, name in [(ROOT / "deploy/install.sh", "install.sh"), (ROOT / "cli.py", "cli.py"), (SOURCE / "python-runtime.json", "python-runtime.json")]:
            shutil.copy2(source, resources / name)
        for license_name in ["LICENSE", "LICENSE.txt", "COPYING"]:
            if (ROOT / license_name).exists():
                shutil.copy2(ROOT / license_name, resources / license_name)
        for arch, archive in runtimes:
            safe_unpack(archive, resources / "python" / arch)
        # Both GUI binaries are universal; each slice selects its native runtime.
        compiled = []
        helpers = []
        for arch in ["arm64", "x86_64"]:
            helper = staging / ('status-' + arch)
            run(['go', 'build', '-mod=readonly', '-trimpath', '-o', helper, '.'], cwd=ROOT / 'desktop-status',
                env=dict(os.environ, CGO_ENABLED='1', GOARCH='amd64' if arch == 'x86_64' else arch,
                         CC='clang', CGO_CFLAGS='-arch ' + arch, CGO_LDFLAGS='-arch ' + arch))
            helpers.append(helper)
            binary = staging / ("installer-" + arch)
            run(["xcrun", "swiftc", "-swift-version", "5", "-O", "-target", arch + "-apple-macos13.0", "-framework", "AppKit", SOURCE / "GPTAdminInstaller.swift", "-o", binary])
            compiled.append(binary)
        run(["xcrun", "lipo", "-create", *compiled, "-output", executable])
        run(['xcrun', 'lipo', '-create', *helpers, '-output', executable.parent / 'gptadmin-status'])
        identity = args.signing_identity or "-"
        flags = ["--force", "--sign", identity]
        if args.keychain:
            flags += ["--keychain", args.keychain]
        if identity != "-":
            flags += ["--timestamp", "--options", "runtime"]
        # Sign nested runtime code before the enclosing app. No --deep signing.
        for binary in macho_files(contents):
            if binary == executable:
                continue  # codesign treats the main executable as the enclosing app.
            run(["/usr/bin/codesign", *flags, binary], stdout=subprocess.DEVNULL)
        metadata = {
            "schema": "gptadmin.macos-installer/v1", "version": args.version,
            "source_commit": source_commit, "build_version": build_version,
            "architectures": ["arm64", "x86_64"],
            "release_ready": False,
            "notarization": {"status": "not-submitted"}, "stapled": False,
            "signing": "developer-id" if identity != "-" else "ad-hoc-candidate",
            "source_sha256": {name: sha(resources / name) for name in ["install.sh", "cli.py", "python-runtime.json"]},
            "installer_source_sha256": sha(SOURCE / "GPTAdminInstaller.swift"),
            "python_release": manifest["release"],
        }
        (resources / "BUILD_INFO.json").write_text(json.dumps(metadata, indent=2) + "\n")
        run(["/usr/bin/codesign", *flags, app])
        run(["/usr/bin/codesign", "--verify", "--deep", "--strict", app])
        run([executable, "--self-test"])
        # Real embedded interpreter, including TLS libraries, not system Python.
        native = "arm64" if os.uname().machine == "arm64" else "x86_64"
        python = resources / "python" / native / "python/bin/python3"
        run([python, "-I", "-B", "-c", "import ssl, sqlite3, hashlib, sys; assert sys.version_info[:2] == (3,12); print('BUNDLED_PYTHON_OK', sys.version.split()[0], ssl.OPENSSL_VERSION)"])
        image_root = staging / "image"
        image_root.mkdir()
        final_app = image_root / app.name
        shutil.move(app, final_app)
        (image_root / "Applications").symlink_to("/Applications")
        (image_root / "Прочитайте перед установкой.txt").write_text(
            "Bez Hands\n\nПеретащите приложение в «Программы» и откройте его.\n"
            "Выберите, хотите ли вы начать пользоваться своим Bez Hands или подключить этот Mac к существующему.\n"
            "Установка выполняется для вашего пользователя; программа запускается при входе в macOS.\n"
            + ("\nApple не проверяла эту сборку. После проверки SHA-256 откройте приложение и подтвердите запуск в разделе «Конфиденциальность и безопасность» системных настроек macOS.\n" if not args.release else ""), encoding="utf-8")
        dmg = output / ("bezhands-macos-notarized.dmg" if args.release else "bezhands-macos.dmg")
        if dmg.exists():
            raise RuntimeError(f"Refusing to overwrite an existing artifact: {dmg}")
        for attempt in range(3):
            try:
                run(["hdiutil", "create", "-volname", "Bez Hands", "-srcfolder", image_root, "-format", "UDZO", "-ov", dmg], stderr=subprocess.PIPE, text=True)
                break
            except subprocess.CalledProcessError as error:
                print(error.stderr, file=sys.stderr)
                if 'Resource busy' not in error.stderr or attempt == 2:
                    raise
                time.sleep(2 ** attempt)
        if identity != "-":
            run(["/usr/bin/codesign", *flags, dmg])
        if args.release:
            receipt = output / "notarization.json"
            notary_command = ["xcrun", "notarytool", "submit", dmg, "--keychain-profile", args.notary_profile, "--wait", "--output-format", "json"]
            if args.keychain:
                notary_command += ["--keychain", args.keychain]
            with receipt.open("wb") as stream:
                run(notary_command, stdout=stream)
            outcome = json.loads(receipt.read_text())
            if outcome.get("status") != "Accepted":
                raise RuntimeError("Apple notarization did not accept the artifact; it must not be published.")
            run(["xcrun", "stapler", "staple", dmg])
            run(["xcrun", "stapler", "validate", dmg])
            metadata["notarization"] = {"status": "Accepted", "id": outcome.get("id", "")}
            metadata["stapled"] = True
            metadata["release_ready"] = True
        metadata["artifact"] = dmg.name
        metadata["sha256"] = sha(dmg)
        metadata["bytes"] = dmg.stat().st_size
        (output / (dmg.name + ".sha256")).write_text(metadata["sha256"] + "  " + dmg.name + "\n")
        (output / "build-result.json").write_text(json.dumps(metadata, indent=2) + "\n")
        shutil.copytree(final_app, output / "Bez Hands.app", symlinks=True)
        print(json.dumps(metadata, indent=2))


if __name__ == "__main__":
    main()
