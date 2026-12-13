#!/usr/bin/env bash
# Run inside an isolated dbus-run-session with a disposable HOME and live test Node.
set -euo pipefail
helper=${1:?path to installed status helper}
[[ "$("$helper" status)" == 'Server + Client running' ]]
"$helper" show & pid=$!
trap 'kill "$pid" 2>/dev/null || true' EXIT
sleep 2
read_title() {
  gdbus call --session --dest "org.kde.StatusNotifierItem-$pid-1" --object-path /StatusNotifierItem \
    --method org.freedesktop.DBus.Properties.Get org.kde.StatusNotifierItem ToolTip
}
for _ in {1..20}; do
  title=$(read_title || true)
  [[ "$title" == *'Server + Client running'* ]] && break
  sleep 0.2
done
grep -F 'Server + Client running' <<< "$title"
gdbus call --session --dest "org.kde.StatusNotifierItem-$pid-1" --object-path /StatusNotifierItem/menu \
  --method com.canonical.dbusmenu.GetLayout 0 1 '[]' | grep -F 'Hide indicator'
"$helper" show
test -f "$HOME/.config/autostart/gptadmin-status.desktop"
"$helper" hide
wait "$pid"
trap - EXIT
test ! -f "$HOME/.config/autostart/gptadmin-status.desktop"
"$helper" run
[[ "$("$helper" status)" == 'Server + Client running' ]]
