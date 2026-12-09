#!/usr/bin/env bash
# Live external-endpoint canary for the running GPTAdmin hub.
#
# Checks the real product contract on public URLs:
#   1. /actions/openapi.yaml advertises the host it was fetched from
#   2. /secret-input/ serves the one-time secret page
#   3. bearer-authenticated discovery works
#   4. shell execute round-trip returns output
#
# Reads public origins from the system env file and a dedicated canary bearer
# from the systemd credential directory. Failed checks go through NoticePlace
# (notify.event.v1 via /v1/events); alerting outages never mask the canary
# result. A non-zero exit leaves the systemd unit failed so admin-health-check
# and `systemctl --failed` surface it too.
set -uo pipefail

ENV_FILE="${GPTADMIN_ENV_FILE:-/etc/gptadmin/gptadmin.env}"
NOTIFY_ENV_FILE="${GPTADMIN_NOTIFY_ENV_FILE:-/etc/gptadmin/notify.env}"

env_val() {
	sudo grep -oP "(?<=^$1=).*" "$ENV_FILE" 2>/dev/null | head -1 | tr -d '"'
}

MAIN_ORIGIN="$(env_val PUBLIC_ORIGIN)"
if [ -z "$MAIN_ORIGIN" ]; then
	MAIN_ORIGIN="$(env_val MCP_ORIGIN)"
fi
TENANT_ORIGIN="$(env_val TENANT_ORIGIN)"
if [ -z "$MAIN_ORIGIN" ] && [ -z "$TENANT_ORIGIN" ]; then
	echo "FAIL no public canary origin configured" >&2
	exit 1
fi
BEARER=''
if [[ -n "${CREDENTIALS_DIRECTORY:-}" && -r "$CREDENTIALS_DIRECTORY/canary-bearer" ]]; then
	BEARER="$(head -c 16386 -- "$CREDENTIALS_DIRECTORY/canary-bearer")"
fi
if [[ ! "$BEARER" =~ ^[A-Za-z0-9._~+/-]+=*$ || "${#BEARER}" -gt 16384 ]]; then
	BEARER=''
fi
TARGET="${GPTADMIN_CANARY_TARGET:-shell:admin-node-100}"
NATIVE_HELPER="${GPTADMIN_NATIVE_CANARY_HELPER:-/opt/gptadmin/bin/gptadmin-live-canary-native.py}"

if [ -r "$NOTIFY_ENV_FILE" ]; then
	set -a
	. "$NOTIFY_ENV_FILE"
	set +a
fi

failures=0
failed_names=()
check() {
	local name="$1" want="$2" got="$3"
	if [ "$got" = "$want" ]; then
		echo "PASS $name"
	else
		echo "FAIL $name: want [$want] got [$got]"
		failures=$((failures + 1))
		failed_names+=("$name|$want|$got")
	fi
}

notify_failure() {
	local name="$1" want="$2" got="$3"
	[ -n "${NOTIFY_CENTER_EVENT_URL:-}" ] && [ -n "${NOTIFY_CENTER_TOKEN:-}" ] || return 0
	local slug dedup payload
	slug="$(printf '%s' "$name" | tr -c 'A-Za-z0-9._-' '.')"
	dedup="gptadmin.canary.$slug"
	payload="$(python3 - "$NOTIFY_PROJECT" "$NOTIFY_RECIPIENT" "$dedup" "$name" "$want" "$got" <<'PY'
import json, socket, sys
print(json.dumps({
    "schema": "notify.event.v1",
    "project": sys.argv[1],
    "recipient": sys.argv[2],
    "kind": "incident",
    "severity": "important",
    "title": f"live canary: {sys.argv[4]} failed",
    "body": f"want [{sys.argv[5]}] got [{sys.argv[6]}] on {socket.gethostname()}",
    "dedup_key": sys.argv[3],
}, ensure_ascii=False))
PY
)" || return 0
	curl --noproxy '*' --fail-with-body --silent --max-time 8 \
		-X POST "$NOTIFY_CENTER_EVENT_URL" \
		-H "Authorization: Bearer $NOTIFY_CENTER_TOKEN" \
		-H "Content-Type: application/json" \
		-H "Idempotency-Key: $dedup-$(date +%s)" \
		-d "$payload" > /dev/null 2>&1 || echo "WARN notify delivery failed for $name"
}

spec_servers_url() {
	curl -sS -m 15 "$1/actions/openapi.yaml" 2>/dev/null \
		| grep -m1 -oP '(?<=- url: ")[^"]+'
}

secret_input_status() {
	curl -sS -o /dev/null -w '%{http_code}' -m 15 "$1/secret-input/livecanary" 2>/dev/null
}

discover_status() {
	if [ -z "$BEARER" ]; then
		echo 'canary credential missing or invalid'
		return 1
	fi
	printf 'Authorization: Bearer %s\n' "$BEARER" |
		curl -sS -o /dev/null -w '%{http_code}' -m 20 \
			--header @- "$1/mcp-relay/servers" 2>/dev/null
}

execute_stdout() {
    local origin="$1"
    if [ -z "$BEARER" ]; then
        echo 'canary credential missing or invalid' >&2
        return 1
    fi
    if [ ! -r "$NATIVE_HELPER" ]; then
        echo "native MCP helper missing" >&2
        return 1
    fi
	# The bearer never appears in argv or the request URL.
    printf '%s' "$BEARER" | python3 "$NATIVE_HELPER" "$origin" "$TARGET"
}

for origin in "$MAIN_ORIGIN" "$TENANT_ORIGIN"; do
	[ -n "$origin" ] || continue
	check "spec-domain $origin" "$origin" "$(spec_servers_url "$origin")"
	check "secret-input $origin" "200" "$(secret_input_status "$origin")"
	check "discover $origin" "200" "$(discover_status "$origin")"
    hostname_out=""
    if hostname_out="$(execute_stdout "$origin" 2>&1)" && [[ "$hostname_out" =~ ^gptadmin-native-canary-[0-9a-f]{20}$ ]]; then
        echo "PASS native-execute $origin (fresh marker verified)"
    else
        detail="${hostname_out:0:160}"
        [ -n "$detail" ] || detail="empty or rejected output"
        echo "FAIL native-execute $origin: $detail"
        failures=$((failures + 1))
        failed_names+=("native-execute $origin|verified fresh stdout|$detail")
    fi
done

if [ "$failures" -gt 0 ]; then
	for item in "${failed_names[@]}"; do
		IFS='|' read -r name want got <<< "$item"
		notify_failure "$name" "$want" "$got"
	done
	echo "live canary: $failures failure(s); NoticePlace alerted"
	exit 1
fi
echo "live canary: all checks passed"
