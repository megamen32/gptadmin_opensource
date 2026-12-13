#!/bin/sh
set -eu

# This mount and network namespace is created by the test before this script.
mount --make-rprivate /
mount -t tmpfs -o mode=755,nodev,nosuid,noexec tmpfs /run/netns
server_pid=
cleanup() {
    code=$?
    trap - EXIT INT TERM
    if [ -n "$server_pid" ]; then
        kill "$server_pid" 2>/dev/null || :
        wait "$server_pid" 2>/dev/null || :
    fi
    for ns in peer-a peer-b; do
        pids=$(ip netns pids "$ns" 2>/dev/null || :)
        if [ -n "$pids" ]; then
            printf 'unexpected namespace processes during cleanup: %s\n' "$pids" >&2
            code=1
        fi
        if [ -e "/run/netns/$ns" ]; then
            ip netns del "$ns" || code=1
        fi
    done
    if [ -n "$(ls -A /run/netns)" ]; then
        printf 'namespace handles remain\n' >&2
        code=1
    fi
    umount /run/netns || code=1
    if [ "$code" -eq 0 ]; then printf 'namespace cleanup: PASS\n'; fi
    exit "$code"
}
trap cleanup EXIT
trap 'exit 1' INT TERM

ip netns add peer-a
ip netns add peer-b
ip link add mesh-a type veth peer name mesh-b
ip link set mesh-a netns peer-a
ip link set mesh-b netns peer-b
for ns in peer-a peer-b; do ip -n "$ns" link set lo up; done
ip -n peer-a addr add 203.0.113.10/30 dev mesh-a
ip -n peer-b addr add 203.0.113.10/30 dev mesh-b
ip -n peer-b addr add 203.0.113.10/32 dev lo
ip -n peer-a link set mesh-a up
ip -n peer-b link set mesh-b up
ip -n peer-a link add cli0 type dummy
ip -n peer-a link set cli0 up
ip -n peer-a route add 203.0.113.10/24 dev cli0 proto static
ip -n peer-a route add 203.0.113.10/24 via 203.0.113.10 dev mesh-a proto static
cli_before=$(ip -n peer-a -4 route show exact 203.0.113.10/24)
[ -n "$cli_before" ]
route_before=$(ip -n peer-a -4 route get 203.0.113.10)
case "$route_before" in *'via 203.0.113.10 dev mesh-a'*) ;; *) printf 'unexpected route: %s\n' "$route_before" >&2; exit 1 ;; esac
printf 'kernel route: %s\n' "$route_before"

# The server is a fixed fixture: it never invokes a shell or forwards commands.
ip netns exec peer-b python3 -c '
import http.server
class Handler(http.server.BaseHTTPRequestHandler):
 def do_GET(self):
  body = b"peer-b via kernel"
  self.send_response(200)
  self.send_header("Content-Length", str(len(body)))
  self.end_headers()
  self.wfile.write(body)
 def log_message(self, *args): pass
http.server.HTTPServer(("203.0.113.10", 18080), Handler).serve_forever()
' &
server_pid=$!
http() {
    ip netns exec peer-a curl --noproxy '*' --silent --show-error --connect-timeout 1 --max-time 2 http://203.0.113.10:18080/
}
attempt=0
until body=$(http 2>/dev/null); do
    attempt=$((attempt + 1))
    if [ "$attempt" -ge 30 ]; then printf 'HTTP server did not start\n' >&2; exit 1; fi
    sleep 0.1
done
[ "$body" = 'peer-b via kernel' ]
printf 'HTTP before stop: PASS\n'

# A more specific route would override the CLI route, so any CIDR overlap is
# denied before mutation; input is the kernel route snapshot, not a mock.
overlaps() {
    ip -n peer-a -4 -o route show | python3 -c '
import ipaddress, sys
requested = ipaddress.ip_network(sys.argv[1])
for line in sys.stdin:
    first = line.split()[0]
    try: existing = ipaddress.ip_network(first, strict=False)
    except ValueError: continue
    if existing.overlaps(requested): sys.exit(0)
sys.exit(1)
' "$1"
}
snapshot=$(ip -n peer-a -4 route show)
for candidate in 203.0.113.10/24 203.0.113.10/25 203.0.113.10/23; do
    if ! overlaps "$candidate"; then printf 'overlap was not refused: %s\n' "$candidate" >&2; exit 1; fi
done
[ "$(ip -n peer-a -4 route show)" = "$snapshot" ]
printf 'overlap refused: PASS\n'

# Simulate a route inserted by another owner while the mesh route is absent.
ip -n peer-a route del 203.0.113.10/24 via 203.0.113.10 dev mesh-a proto static
ip -n peer-a route add 203.0.113.10/25 dev cli0 proto static
conflict_before=$(ip -n peer-a -4 route show)
if ! overlaps 203.0.113.10/24; then printf 'heal conflict was not refused\n' >&2; exit 1; fi
[ "$(ip -n peer-a -4 route show)" = "$conflict_before" ]
[ "$(ip -n peer-a -4 route show exact 203.0.113.10/24)" = "$cli_before" ]
ip -n peer-a route del 203.0.113.10/25 dev cli0 proto static
ip -n peer-a route add 203.0.113.10/24 via 203.0.113.10 dev mesh-a proto static
printf 'heal conflict refused: PASS\n'

ip -n peer-a route del 203.0.113.10/24 via 203.0.113.10 dev mesh-a proto static
ip -n peer-a link set mesh-a down
[ "$(ip -n peer-a -4 route show exact 203.0.113.10/24)" = "$cli_before" ]
if http >/dev/null 2>&1; then printf 'HTTP unexpectedly succeeded after stop\n' >&2; exit 1; fi
printf 'mesh stopped, CLI route preserved: PASS\n'

ip -n peer-a link set mesh-a up
if overlaps 203.0.113.10/24; then printf 'unexpected route conflict during heal\n' >&2; exit 1; fi
ip -n peer-a route add 203.0.113.10/24 via 203.0.113.10 dev mesh-a proto static
[ "$(ip -n peer-a -4 route show exact 203.0.113.10/24)" = "$cli_before" ]
[ "$(http)" = 'peer-b via kernel' ]
printf 'HTTP after heal: PASS\n'
