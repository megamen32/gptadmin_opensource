#!/usr/bin/env bash
set -euo pipefail

# This tests the compiled app and its real AppKit view, without installing a
# service or changing a host installation on the Mac used for validation.
app="${1:?Usage: macos_gui_smoke.sh /path/to/GPT\ Admin.app output-directory}"
output="${2:?Output directory required}"
mkdir -p "$output"
/usr/bin/codesign --verify --deep --strict "$app"
/usr/bin/lipo "$app/Contents/MacOS/GPTAdminInstaller" -verify_arch arm64 x86_64
/usr/bin/lipo "$app/Contents/MacOS/gptadmin-status" -verify_arch arm64 x86_64
(
  export HOME="$output/status home"
  mkdir -p "$HOME/setup"
  helper="$HOME/setup/gptadmin-status"
  cp "$app/Contents/MacOS/gptadmin-status" "$helper"
  echo '{"role":"node","install_id":"desktop","hub_url":"http://127.0.0.1:1"}' > "$HOME/setup/install-result.json"
  [[ "$("$helper" status)" == 'Server + Client disconnected' ]]
  "$helper" show & pid=$!
  trap 'kill "$pid" 2>/dev/null || true' EXIT
  sleep 3
  kill -0 "$pid"
  /usr/bin/plutil -lint "$HOME/Library/LaunchAgents/com.gptadmin.status.plist"
  "$helper" show
  "$helper" hide
  wait "$pid"
  trap - EXIT
  [[ ! -e "$HOME/Library/LaunchAgents/com.gptadmin.status.plist" ]]
  "$helper" run
  echo 'PASS: macOS indicator, single instance, hide, disabled login'
)
"$app/Contents/MacOS/GPTAdminInstaller" --self-test
launcher_home="$output/launcher home with ' and \$ characters"
"$app/Contents/MacOS/GPTAdminInstaller" --command-smoke "$launcher_home"
"$launcher_home/.local/bin/bezhands" --user --help > "$output/command-help.txt"
grep -F 'usage: bezhands' "$output/command-help.txt"
native_arch="$(/usr/bin/uname -m)"
runtime_release="$(/usr/bin/plutil -extract release raw -o - "$app/Contents/Resources/python-runtime.json")"
relocated_python="$output/launcher home with ' and \$ characters/Library/Application Support/GPTAdmin/InstallerRuntime/$runtime_release/$native_arch/python/bin/python3"
"$relocated_python" -I -B "$(dirname "$0")/macos_gui_command_smoke.py" --app "$app" --workspace "$output/updater home with ' and \$ characters"
"$app/Contents/MacOS/GPTAdminInstaller" --ui-smoke "$output/installer.png"
/usr/bin/sips -g pixelWidth -g pixelHeight "$output/installer.png"
/usr/bin/codesign --verify --deep --strict "$app"
