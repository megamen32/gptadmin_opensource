#!/usr/bin/env bash
set -euo pipefail

# This tests the compiled app and its real AppKit view, without installing a
# service or changing a host installation on the Mac used for validation.
app="${1:?Usage: macos_gui_smoke.sh /path/to/GPT\ Admin.app output-directory}"
output="${2:?Output directory required}"
mkdir -p "$output"
/usr/bin/codesign --verify --deep --strict "$app"
/usr/bin/lipo "$app/Contents/MacOS/GPTAdminInstaller" -verify_arch arm64 x86_64
"$app/Contents/MacOS/GPTAdminInstaller" --self-test
"$app/Contents/MacOS/GPTAdminInstaller" --command-smoke "$output/launcher home with ' and \$ characters"
native_arch="$(/usr/bin/uname -m)"
runtime_release="$(/usr/bin/plutil -extract release raw -o - "$app/Contents/Resources/python-runtime.json")"
relocated_python="$output/launcher home with ' and \$ characters/Library/Application Support/GPTAdmin/InstallerRuntime/$runtime_release/$native_arch/python/bin/python3"
"$relocated_python" -I -B "$(dirname "$0")/macos_gui_command_smoke.py" --app "$app" --workspace "$output/updater home with ' and \$ characters"
"$app/Contents/MacOS/GPTAdminInstaller" --ui-smoke "$output/installer.png"
/usr/bin/sips -g pixelWidth -g pixelHeight "$output/installer.png"
/usr/bin/codesign --verify --deep --strict "$app"
