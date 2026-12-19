#!/usr/bin/env bash
# QA-only: use local installed Go modules and a disposable overlay/workspace.
set -euo pipefail
fixture="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
repo="$(cd "$fixture/../../../.." && pwd -P)"
shellmod="$repo/go-shellmcp"
test "$(uname -s)" = Linux
test "$(id -u)" -ne 0
trace="$(command -v strace)"
tmp="$(mktemp -d)"
trap 'rm -rf -- "$tmp"' EXIT
GOWORK=off GOPROXY=off GOSUMDB=off go -C "$tmp" work init "$shellmod" "$fixture"
python3 - "$tmp/overlay.json" "$shellmod" "$fixture/handoff" <<'PY'
import json
import sys
from pathlib import Path
out, mod, fixture = map(Path, sys.argv[1:])
out.write_text(json.dumps({"Replace": {
    str(mod/"internal/authority/v06_native_rights_qa.go"): str(fixture/"authority.go.in"),
    str(mod/"internal/server/v06_native_consumer_qa_linux.go"): str(fixture/"consumer_linux.go.in"),
    str(mod/"internal/server/v06_native_rights_qa_linux_test.go"): str(fixture/"server_linux_test.go.in"),
}}))
PY
export GOWORK="$tmp/go.work" GOPROXY=off GOSUMDB=off GOMAXPROCS=2
go -C "$shellmod" test -mod=readonly -tags gptadmin_v06_native_v1_qa,gptadmin_v06_rehearsal -p 2 -count=1 -timeout 65s \
  -overlay "$tmp/overlay.json" \
  -run '^(TestNativeV1QARightsGateExactAuthorAndOneProcessReceipt|TestLocalV06RightsAndDurableClaimOrderAcrossRestart)$' \
  -exec "$trace -f -qq -s 0 -e trace=connect,sendto,sendmsg,sendmmsg -o $tmp/syscalls" ./internal/server
count="$(awk '/(connect|sendto|sendmsg|sendmmsg)\(.*sa_family=AF_INET6?[,}]/ {n++} END {print n+0}' "$tmp/syscalls")"
test "$count" = 0
printf 'Native-v1 QA owner Rights handoff: %s observed IP attempts.\n' "$count"
