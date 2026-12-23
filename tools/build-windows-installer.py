#!/usr/bin/env python3
"""Build the native Windows GUI bootstrapper, using the reviewed PowerShell installer."""
from __future__ import annotations

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile


def package_pins(directory, version, source):
    matrix = json.loads((directory / 'bezhands-release-matrix.json').read_bytes())
    if (matrix.get('schema') != 'gptadmin.release-matrix/v2' or matrix.get('build_version') != version
            or matrix.get('git_commit') != source or matrix.get('build_platform') != 'windows_amd64'):
        raise ValueError('Windows packages do not match this source and version')
    pins = {}
    for edition in ('full', 'client'):
        name = f'bezhands-windows-x64-{edition}.zip'
        entry, = [item for item in matrix['artifacts'] if item['file'] == name]
        data = (directory / name).read_bytes()
        digest = hashlib.sha256(data).hexdigest()
        if not data or len(data) != entry['size'] or digest != entry['sha256']:
            raise ValueError(f'Invalid Windows package: {name}')
        pins[name] = {'Size': len(data), 'Sha256': digest, 'Tag': f'v{version}'}
    return json.dumps(pins, separators=(',', ':'))


def maintenance_script(bootstrap: str, maintenance: str) -> str:
    # Share the reviewed bootstrap functions without executing its setup entry point.
    helpers = []
    for name in ('Test-SystemPrincipal', 'Get-OwnedProcess', 'Stop-OwnedRuntime', 'Get-WindowsPackageArch',
                 'Get-WindowsReleaseText', 'Get-FullReleaseFiles', 'Get-WindowsReleaseCandidates', 'Resolve-WindowsReleasePackage',
                 'Assert-WindowsPackage', 'Install-PackagedBezHook', 'Install-UserStartup',
                 'Install-Task', 'Wait-HubHealth'):
        match = re.search(rf'^function {name}\b.*?^}}$', bootstrap, re.M | re.S)
        if not match:
            raise ValueError(f'Missing Windows bootstrap helper: {name}')
        helpers.append(match.group())
    launchers = bootstrap.index('    @"\n@echo off', bootstrap.index('function Write-Config {'))
    end = bootstrap.index('\n}', bootstrap.index('Set-Content -Path $RunScript -Encoding UTF8', launchers))
    helpers.append('function Restore-Launchers {\n' + bootstrap[launchers:end] + '\n}')
    reader = bootstrap.index('if ($LocalHub -and $saved.BEZHANDS_MANAGED_READER_IDENTITY_DIR) {')
    helpers.append('function Assert-Reader {\n' + bootstrap[reader:bootstrap.index('\n$priorTaskXml', reader)] + '\n}')
    return '\n\n'.join([*helpers, maintenance])


def find_makensis(explicit: str | None) -> str:
    if explicit:
        return explicit
    found = shutil.which("makensis")
    if found:
        return found
    for name in ("ProgramFiles(x86)", "ProgramFiles"):
        base = os.environ.get(name)
        if base:
            candidate = Path(base) / "NSIS" / "makensis.exe"
            if candidate.is_file():
                return str(candidate)
    raise SystemExit("NSIS is required: install nsis on Linux or NSIS on Windows.")


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, default=Path("build/native/bezhands-setup.exe"))
    parser.add_argument("--version", default="1.0.0.0")
    parser.add_argument("--makensis")
    parser.add_argument('--packages', type=Path)
    args = parser.parse_args()
    if not re.fullmatch(r"\d+\.\d+\.\d+\.\d+", args.version) or any(int(x) > 65535 for x in args.version.split(".")):
        parser.error("--version must contain four integers in 0..65535")
    root = Path(__file__).resolve().parents[1]
    build_version_text = (root / "VERSION").read_text(encoding="ascii").strip()
    if not re.fullmatch(r"0|[1-9][0-9]*", build_version_text):
        parser.error("VERSION must contain one nonnegative decimal integer")
    build_version = int(build_version_text)
    output = args.output.resolve()
    output.parent.mkdir(parents=True, exist_ok=True)
    sources = [root / "deploy/install_win.ps1", root / "deploy/windows-gui/bridge.ps1", root / "deploy/windows-gui/setup.nsi"]
    sources.append(root / 'deploy/windows-gui/maintenance.ps1')
    status = root / 'desktop-status'
    sources.extend(sorted(status.glob('*.go')) + [status / 'go.mod', status / 'go.sum'])
    if (root / "public/install_win.ps1").read_bytes() != sources[0].read_bytes():
        raise SystemExit("deploy/install_win.ps1 and public/install_win.ps1 differ; review the bootstrap before packaging.")
    license_path = next((root / name for name in ("LICENSE", "LICENSE.md", "LICENSE.txt") if (root / name).is_file()), None)
    if license_path is None:
        raise SystemExit("Repository license is missing.")
    prefix = "/" if os.name == "nt" else "-"
    with tempfile.TemporaryDirectory(prefix="gptadmin-nsis-") as temp:
        staging = Path(temp)
        for arch in ('amd64', 'arm64'):
            subprocess.run(['go', 'build', '-mod=readonly', '-trimpath', '-ldflags=-s -w -H=windowsgui',
                            '-o', str(staging / f'status-{arch}.exe'), '.'], cwd=status, check=True,
                           env=dict(os.environ, GOOS='windows', GOARCH=arch, CGO_ENABLED='0'))
        for source in sources[:2]:
            # Windows PowerShell 5.1 needs a BOM for non-ASCII UI messages.
            (staging / source.name).write_text(source.read_text(encoding="utf-8-sig"), encoding="utf-8-sig")
        bootstrap = staging / 'install_win.ps1'
        if args.packages:
            source = subprocess.check_output(['git', 'rev-parse', 'HEAD'], cwd=root, text=True).strip()
            pins = package_pins(args.packages, build_version, source)
            text = bootstrap.read_text(encoding='utf-8-sig')
            if text.count("$offlinePins = '{}'") != 1:
                raise ValueError('Missing offline digest placeholder')
            bootstrap.write_text(text.replace("$offlinePins = '{}'", f"$offlinePins = '{pins}'"), encoding='utf-8-sig')
        (staging / 'maintenance.ps1').write_text(maintenance_script(
            bootstrap.read_text(encoding='utf-8-sig'), sources[3].read_text(encoding='utf-8-sig')),
            encoding='utf-8-sig')
        shutil.copyfile(license_path, staging / "LICENSE")
        command = [find_makensis(args.makensis), prefix + "V3", prefix + "WX",
                   prefix + "INPUTCHARSET", "UTF8",
                   prefix + "DPRODUCT_VERSION=" + args.version,
                   prefix + "DOUTPUT_FILE=" + str(output),
                   prefix + "DSTATUS_DIR=" + str(staging),
                   prefix + "DINSTALL_SCRIPT=" + str(staging / "install_win.ps1"),
                   prefix + "DBRIDGE_SCRIPT=" + str(staging / "bridge.ps1"),
                   prefix + "DMAINTENANCE_SCRIPT=" + str(staging / "maintenance.ps1"),
                   prefix + "DLICENSE_FILE=" + str(staging / "LICENSE"), str(sources[2])]
        subprocess.run(command, check=True)
    data = output.read_bytes()
    if data[:2] != b"MZ":
        raise SystemExit("Compiler did not produce a Windows executable.")
    digest = hashlib.sha256(data).hexdigest()
    output.with_name(output.name + ".sha256").write_text(f"{digest}  {output.name}\n", encoding="ascii")
    revision = subprocess.run(["git", "rev-parse", "HEAD"], cwd=root, capture_output=True, text=True, check=False)
    manifest = {"format": "gptadmin.native-installer/v1", "platform": "windows", "version": args.version,
                "build_version": build_version,
                "source_commit": revision.stdout.strip(), "bytes": len(data), "sha256": digest,
                "sources": {str(path.relative_to(root)): hashlib.sha256(path.read_bytes()).hexdigest() for path in sources},
                "runtime_source": "Official numeric public release selected and verified by install_win.ps1"}
    output.with_name(output.name + ".build.json").write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    print(json.dumps({"output": str(output), "bytes": len(data), "sha256": digest}))


if __name__ == "__main__":
    main()
