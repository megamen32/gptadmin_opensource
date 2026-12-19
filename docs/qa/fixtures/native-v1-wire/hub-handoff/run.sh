#!/usr/bin/env bash
# Offline, non-root Linux QA: no product source or default module edits.
set -euo pipefail
fixture="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
repo="$(cd "$fixture/../../../../.." && pwd -P)"
hub="$repo/go-hub"
shellmcp="$repo/go-shellmcp"
wire="$fixture/.."
test "$(uname -s)" = Linux
test "$(id -u)" -ne 0
trace="$(command -v strace)"
stage="$(mktemp -d)"
trap 'rm -rf -- "$stage"' EXIT
export GOWORK=off GOPROXY=off GOSUMDB=off GOMAXPROCS=2
mod="$stage/join-native.mod"
cp "$hub/go.mod" "$mod"
sort -u "$hub/go.sum" "$wire/go.sum" > "$stage/join-native.sum"
qa=github.com/megamen32/gptadmin/qatests/nativev1wire
go -C "$hub" mod edit -modfile "$mod" -require "$qa@v0.0.0" -replace "$qa=$wire" \
 -replace "github.com/megamen32/gptadmin/go-shellmcp=$shellmcp" \
 -replace "github.com/megamen32/gptadmin/bezhook=$repo/bezhook" \
 -replace "github.com/fastschema/qjs=$hub/third_party/qjs"
python3 "$fixture/overlay.py" "$repo" "$fixture" "$stage"
gofmt -w "$stage/server.go.in" "$stage/queue.go.in" "$stage/runtime.go.in"
go -C "$hub" test -mod=mod -modfile "$mod" -overlay "$stage/overlay.json" -p=2 \
 -tags 'gptadmin_v06_rehearsal gptadmin_v06_native_v1_qa' -count=1 -timeout=90s -v \
 -run '^(TestQANativeSignedArgvMCPJoinedOriginalReceipt|TestQANativeSignedArgvMCPOriginalCustody|TestNativeMCPCannotFallbackForUnimplementedSealedOriginal)$' \
 -exec "$trace -f -qq -s 0 -e trace=connect,sendto,sendmsg,sendmmsg -o $stage/syscalls" ./internal/hub 2>&1 | tee "$stage/go-test.log"
grep -q '^--- PASS: TestQANativeSignedArgvMCPJoinedOriginalReceipt ' "$stage/go-test.log"
ips="$(awk '/(connect|sendto|sendmsg|sendmmsg)\(.*sa_family=AF_INET6?[,}]/ {n++} END {print n+0}' "$stage/syscalls")"
test "$ips" = 0
printf 'Joined OAuth native QA handler and executor: %s observed IP attempts.\n' "$ips"
