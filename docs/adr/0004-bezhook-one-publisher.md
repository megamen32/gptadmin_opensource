# BezHook is the MCP server that owns `expose_service` in Bez Hands

2026-12-16 · Accepted design. This records the decision, not a rollout in 1.2.4.8.

**Touches:** `bezhook/cmd/`, `bezhook/internal/`, `bezhook/install/`, `bezhook/README.md`, `cli.py`, `go-hub/internal/hub/server.go`, `go-hub/internal/hub/child_app_mounts.go`, `go-hub/internal/hub/generic_root_tools.go`, `go-hub/internal/hub/expose*.go`, `go-hub/internal/hub/exposure_cookies.go`, `go-hub/internal/hub/node_conn.go`, `deploy/ordered-ingress/`, `scripts/gptadmin_exposure_ingress.py`, `tests/test_reader_tunnel_cli.py`, `tests/e2e/expose_service_ingress.py`, `tests/e2e/node/expose_recovery.py`, `docs/EXPOSE_SERVICE.md`, `docs/ORDERED_MESH.md`. External routing dependencies: the nginx t.became.bezrabotnyi.com vhost and the HAOS HAProxy home entry.

## Context

Two publishers share `*.t.became.bezrabotnyi.com`, but do not agree on who owns a link.

- The BezHook CLI publishes a port over FRP. The named fleet command `bezhook 3000 --sub myapp` requests `myapp.t.became.bezrabotnyi.com` through three gateways. On a clean install, `bezhook 3000` instead uses an individual reader key and an assigned name. Supplying `--sub` currently leaves that reader path; the README example alone does not prove a fresh install can claim a name.
- The Server's `expose.go` creates a grant for `<port>-<host>-<id>`, checks visitor access and proxies to loopback locally or over the target member's outbound connection. It supports login, expiry, revocation and recovery. The member-stream routing fix (#339, `3a32ac8e`) was on main, not yet deployed at the time of this decision.

On 16 December only relay01 answered the three gateway checks; relay02 and the main gateway did not. The home HAProxy rule had to be narrowed so names outside the Server exposure pattern reached `frps` again. A wildcard certificate and a hostname pattern cannot decide who may serve a link.

## Decision

**Bez Hands embeds BezHook as an MCP server during installation.** Users install nothing else and configure no separate token or gateway. BezHook supplies `expose_service` **at the root of the Bez Hands tool catalog**, alongside the Server's own tools, without a prefix or a child-server lookup. This is a decision about tool placement, not about source layout.

**Setting:** `GPTADMIN_BEZHOOK_ENABLED` defaults to `true` when unset. Set `GPTADMIN_BEZHOOK_ENABLED=false` on the Server to turn off the embedded tool. Omit it from `tools/list`, discovery, schema lookup and Code Mode, and reject direct calls without dispatch. When enabled, offer it once to authorized callers only. Enabling the tool neither grants permission nor publishes a port.

**BezHook is the single source of truth for public links.** Move the better parts of the Server's Expose Service implementation into BezHook, rather than wrapping two implementations. The standalone CLI calls the same publishing operations.

This extends [ADR 0002](0002-executor-first.md#bezhook-standalone-publishing-and-optional-sign-in): standalone use and independent visitor authentication remain requirements. FRP was a verified baseline, not a requirement to keep a second publisher.

1. BezHook owns name allocation, the grant lifecycle (create, list, expire, revoke), route selection, stream forwarding and teardown. A name resolves to one live grant with an owner, target, visitor policy and lifetime. A collision is an error, never a takeover. Gateways serve that decision; they do not issue competing grants.
2. The Server exposes BezHook's `expose_service` under the existing name and schema. It checks caller, profile, approvals and target, delegates under that authority and audits the result. In Full (Server + Client), compose the same component in process. The Server supplies authenticated member connections and access to the existing [ordered state](../ORDERED_MESH.md). No exposure implementation, second grant store or tunnel fallback remains in the Server. Preserve grant IDs, names, expiry, revocations and signing state across upgrades and failover.
3. Use the existing outbound member stream for fleet targets and a direct connection for the local target. A standalone publisher supplies its own outbound connection to a gateway. These are connection adapters beneath one grant and forwarding contract. MCP controls links; HTTP bodies, streaming responses and WebSockets stay on the data path. Standalone use must not require joining a fleet or installing a Server.

## Consequences

- **Article and installers.** Keep `bezhook <port> --sub myapp` and its HTTPS name for an available, authorized label. Keep plain `bezhook <port>` account-free with an assigned name and individual limits. Do not silently substitute a random name, require a shared fleet secret or publish a port during installation. Ship the CLI on PATH. Update the [README](../../bezhook/README.md) with the actual naming conditions, lifetime, stop behavior and any migration before changing the reader path.
- **Private links (Airlock).** Server links remain private by default; only explicit `private:false` permits anonymous access. Keep the Server admin login, short-lived one-time code and secure per-exposure cookie. Neither Server nor exposure cookies reach the app. A publisher key never signs in a visitor. Check the grant before opening a stream; deny access when verification fails, and close streams on expiry or revocation. No fallback to a public tunnel. This does not claim that external OIDC is installed.
- **Gateways and home entry.** Restore and verify node-100, relay02 and relay01 individually. Move nginx, ordered ingress and home HAProxy to the same route ownership. During migration keep the narrow match for old Server URLs and the existing routes for FRP clients, reader installs and unrelated wildcard hosts. Retire legacy forwarding only after those clients have a verified route. Switch one name once; roll back to its prior owner, never serve it from two writers.
- **Acceptance.** On the candidate carrying the change, repeat Linux with and without a terminal, macOS and Windows installs. On a fresh install, list and call the top-level tool without extra setup, then verify absence and refusal with the setting off. From home and the Internet, read unique app content on node-100 and node-44 through public and signed-in links. Prove anonymous denial for private links, expiry, revoke and recovery. Time the article command to first successful HTTPS content, not to printing a URL: under one minute.

## Update, 2026-12-24 (1.2.7.7)

- The standalone program is an MCP server too: `bezhook mcp` offers the same `expose_service` on stdio. The command line and the MCP server call `publisher.Dispatch`, as the Server does, and share one catalog of open links.
- The transport is a replaceable adapter below that contract: the own gateway, `cloudflared` or `ngrok`. In Bez Hands the machine's `publish` slot selects it, standalone it is a setting. An adapter carries bytes only. It never decides who may open a link, and a private link is refused where nobody can sign visitors in.
- An owner may turn the tool off for one connection. The default stays on.
- Still open from this decision: visitor sign-in for the standalone program, and one owner of names across both gateways.

## Rejected alternatives

- Keep both publishers and refine the hostname regex: each new label shape can break routing again, and the two lifecycles still disagree.
- Put the existing FRP client behind the Server tool unchanged: a tunnel credential cannot enforce visitor login, owner-only revocation or member recovery.
- Make the CLI a remote Server client only: readers would need a Bez Hands account and a running Server to publish a local port.
