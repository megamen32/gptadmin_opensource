#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
[ "$(uname -s)" = Darwin ] || { echo 'macOS required' >&2; exit 1; }
export PATH="$HOME/.cargo/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"
cargo test --locked --offline
cargo build --release --locked --offline
stage="$(mktemp -d)"
trap 'rm -rf "$stage"' EXIT
app="$stage/GPTAdmin Approval.app"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
# Use the native macOS lock icon in Finder; the menu bar uses an SF Symbol.
install -m 644 /System/Library/CoreServices/CoreTypes.bundle/Contents/Resources/LockedIcon.icns "$app/Contents/Resources/AppIcon.icns"
install -m 755 target/release/gptadmin-approve "$app/Contents/MacOS/gptadmin-approve"
cat > "$app/Contents/Info.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleExecutable</key><string>gptadmin-approve</string>
<key>CFBundleIdentifier</key><string>com.bezrabotnyi.gptadmin-approval</string>
<key>CFBundleName</key><string>GPTAdmin Approval</string>
<key>CFBundleDisplayName</key><string>GPTAdmin Approval</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleVersion</key><string>2</string>
<key>CFBundleShortVersionString</key><string>0.1.1</string>
<key>CFBundleIconFile</key><string>AppIcon.icns</string>
<key>LSUIElement</key><true/>
<key>NSHighResolutionCapable</key><true/>
</dict></plist>
PLIST
/usr/bin/codesign --force --sign - --options runtime "$app"
/usr/bin/codesign --verify --strict "$app"
mkdir -p "$HOME/Applications" "$HOME/.local/bin"
dest="$HOME/Applications/GPTAdmin Approval.app"
if [ -e "$dest" ]; then mv "$dest" "$dest.backup.$(date +%s)"; fi
/usr/bin/ditto "$app" "$dest"
ln -sfn "$dest/Contents/MacOS/gptadmin-approve" "$HOME/.local/bin/gptadmin-approve"
"$HOME/.local/bin/gptadmin-approve" --version
printf '\nInstalled %s\n' "$dest"
