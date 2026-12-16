# Isolated reader FRP gate

This is a separate FRPS instance, not the fleet server. From `bezhook/`, build
the reader-only relay from the pinned FRP 0.64.0 Go module and start the gate first:

```sh
go build -o reader-gate ./cmd/reader-gate
python3 build_reader_frps.py ./reader-frps
./reader-gate -port 26472 -bandwidth-mb 1
# In a separate process, with a file-descriptor ceiling appropriate to the host:
ulimit -n 4096
./reader-frps -c reader-frps.toml
```

The build script disables both pre-opening and replenishing idle work sockets
on this relay. The control connection stays open; each new work connection is
requested only when needed. Otherwise the edge can expire an unused socket
before the first request, even with a nominal pool size of zero. Keep the stock
client, fleet server and Go module cache unchanged. The initial transport check
runs inside each connection's handler, so a new reader joining does not hold up
another reader. Recheck `server/control.go` and `server/service.go` and rerun
the on-demand and concurrent startup tests before updating FRP.

The gate, FRPS WebSocket listener and HTTP vhost listen only on loopback,
respectively ports 26472, 26470 and 26471. `transport.tcpMux = false` is
mandatory on the server and all clients. The ingress operator must terminate
verified TLS at `became.bezrabotnyi.com:443`, forward the FRP WebSocket path
`/~!frp` to 26470, and forward reader HTTP hosts to 26471. Never expose these
loopback ports directly; loopback processes are trusted to call the plugin.

**Required for public use:** apply [the ingress limits](reader-ingress.conf)
before accepting connections. Merge the zones into nginx's `http` block and the
location into the existing TLS server. All control and work sockets from a source
share 64 connections and 20 starts/s (burst 40), independent of reader keys.
Only the edge sees the peer address; FRPS sees loopback. Use the actual peer IP,
not a client-supplied header. Also cap the wildcard HTTP site by `$host` (32
connections per host on the hosted service). Size these limits below the relay
capacity. Users behind one NAT share a budget. This is not a per-person quota
or a guarantee against aggregate load from many networks.

Each login gets a new random 256-bit RunID; reconnects receive a new one even
if the client supplies an old one. It is a bearer capability. Suppress FRPS and
FRPC output, including error output, because stock FRP logs RunIDs; the sample
discards FRPS logs. Disable dashboards and do not collect plugin bodies or
capabilities in ingress logs, traces or metrics. FRPC must verify the ingress
certificate. This sample does not configure ingress, TLS or client log sinks.

Only one named HTTP proxy per reader control is admissible. The server enforces
the configured per-proxy bandwidth (default 1 MiB/s, configurable from 1 to
100). The reader relay uses no spare work connections and caps ports. The process file
descriptor ceiling above bounds the instance; set an appropriate service-manager
limit in deployment. Individual new logins and registrations fail closed if the
gate is down; existing tunnels are not forcibly disconnected.

## Updating an existing Reader installation

An update requires the client-facing URL to work. If the relay is already
unreachable, the public OpenAPI check stops the update before services stop.
If the route fails during the switch or returns the wrong OAuth issuer, the
updater restores the previous local runtime. A rollback cannot repair the
relay. This can delay updates, including security fixes: restore the route,
check `gptadmin tunnel logs`, then retry the update and verify the installed
version. Do not treat local health alone as a successful public update.

## Existing installations

`tunnel enable` can assign an automatic Reader address to a local-only
installation. If you already use a custom public HTTPS address and have no
FRP profile, it stops without changing the OAuth issuer or publishing a second
route. Keep your existing HTTPS route, or explicitly configure your own FRP
profile before enabling it. Do not clear a working issuer to enable Reader.
When switching a managed local server with FRP off, a failed public check
stops the new tunnel and restores the previous server settings and issuer.
The installation keeps its Reader key so a retry uses the same address.

During `gptadmin update` or `gptadmin auto-update run`, `tunnel disable`
waits for the update or rollback to finish. This does not cover the separate
primary-node manager (`gptadmin node update`).
If the installation was removed while waiting, check the current installation
before retrying. On Linux and macOS, `update --auto` also waits for the current change
and rechecks the installation before proceeding. On Linux, removing the
timer during this wait cancels the pending job. A later manual request from
the server still works without a timer if automatic updates remain enabled
in the configuration. Enabling the schedule does
not confirm an update was installed. Other changes, including token rotation,
report that the installation is busy; retry after the update finishes.

## Verification

Run isolated tests with the reader build and a stock client (no production ports):

```sh
export QA_READER_GATE="$PWD/reader-gate" QA_FRPS="$PWD/reader-frps" QA_FRPC=/path/to/frpc
QA_READER_ON_DEMAND=1 READER_TEST_FRPS="$QA_FRPS" READER_TEST_FRPC="$QA_FRPC" \
  go test -count=1 -v ./internal/readergate ./internal/bezhook
# From the repository root on Linux with nginx on PATH. Require a pass, not a skip:
cd ..
python3 -m pytest tests/test_reader_ingress.py
```
