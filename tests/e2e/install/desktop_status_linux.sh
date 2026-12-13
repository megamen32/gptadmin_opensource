#!/usr/bin/env bash
# Run inside an isolated dbus-run-session with a disposable HOME and live test Node.
set -euo pipefail
helper=${1:?path to installed status helper}
[[ "$("$helper" status)" == 'Node running' ]]
"$helper" show & pid=$!
trap 'kill "$pid" 2>/dev/null || true' EXIT
sleep 2
read_title() {
  gdbus call --session --dest "org.kde.StatusNotifierItem-$pid-1" --object-path /StatusNotifierItem \
    --method org.freedesktop.DBus.Properties.Get org.kde.StatusNotifierItem ToolTip
}
read_title | grep -F 'Node running'
"$helper" show
test -f "$HOME/.config/autostart/gptadmin-status.desktop"
"$helper" hide
wait "$pid"
trap - EXIT
test ! -f "$HOME/.config/autostart/gptadmin-status.desktop"
"$helper" run
[[ "$("$helper" status)" == 'Node running' ]]
