# expose_service

Bez Hands embeds BezHook in Server and Full (Server + Client). An authorized caller can publish a loopback HTTP service on a connected host. The top-level `expose_service` tool needs no child-server lookup, separate install, gateway credentials or token. Installation alone does not publish a service.

The tool is on by default. To turn it off, set `GPTADMIN_BEZHOOK_ENABLED=false` in the Server environment and restart the Server. Catalog, discovery, schema and Code Mode no longer offer it, and direct calls fail. This is not a revoke command: revoke existing grants before disabling the tool if their URLs must stop working.

### Turn it off for one connection

An owner can take the tool away from a single connection and leave every other one, and the shared access profiles, as they are:

    access_clients({action:'list'})                                                          // take id
    access_clients({action:'set_tool', id:ID, tool:'expose_service', enabled:false})

From the next call that connection no longer sees the tool in `tools/list`, `search`, `schema`, `discover` or Code Mode, and direct calls are refused. The id of a named token covers that token and its rotations. The id of an app registration covers every sign-in of that app; the id of one sign-in covers only that sign-in. The choice is stored with the connection as `disabled_tools`, so it follows access state to other Nodes and survives restarts. Links that are already open keep working until they expire: revoke them first if they must stop. `enabled:true` brings the tool back. This is a convenience switch, not a security boundary against an owner: an owner connection may turn its own tool on again. To forbid the tool for good, use an access profile.

A Server older than 1277 does not know `disabled_tools`. It offers the tool again and drops the choice when it next saves access state. It keeps accepting access snapshots, revocations included, from a newer Server where the choice is set. The manual auth-snapshot export leaves the choice out.

## Examples

    expose_service({action:'create', target:'node-100', port:3000})      // private (default)
    expose_service({action:'create', target:'node-44', port:8080, private:false, ttl_seconds:600})
    expose_service({action:'list'})
    expose_service({action:'revoke', id:ID})

## How it works
- Each exposure gets its own origin `<port>-<host>-<id>.<GPTADMIN_EXPOSE_BASE_DOMAIN>`, separate from the Server.
- Airlock (`private:true`, the default): the first visit redirects to the Server's `/admin/expose-auth` endpoint. A signed administrator session is required. The exposure origin trades a one-time 60-second code for an HttpOnly, Secure, SameSite=Lax cookie valid until expiry. Neither the Server nor the exposure cookie goes to the application. Only `private:false` permits anonymous visitors.
- BezHook connects directly to a local service. For another host the Server supplies an authenticated outbound member connection. The member dials the service and bridges the stream. HTTP, streaming responses and WebSockets need no additional inbound port on the member.
- Destination: `host` is a loopback address of the target (`127.0.0.0/8`, `::1`, `localhost`; default `127.0.0.1`). Any other address is refused with 403: a permission on one host never reaches into that host's network.
- No port allowlist: the owner's own authorization is the policy. Tool access is still gated by access profiles (allowed_tools / tool rules), approvals and audit events (expose_service.create, expose_service.revoke).
- TTL default 3600 s, max 86400 s; expired URLs answer 410, revoked or unknown 404.
- Revoke is owner-only: another caller's id answers 404 and leaves the grant and its open streams alone. Every new stream re-reads the grant first, so a revoke or expiry that lands after a request passed its check opens no stream.

## Another provider instead of the built-in gateway

The `publish` [slot](components/PREFERRED_SLOTS.md) of a machine chooses who carries its links: `bezhook` (default, the wildcard domain below), `cloudflared` or `ngrok`. The tool and its arguments do not change; the receipt adds `adapter`.

    settings_set({settings:{preferred_slots:{'shell:node-100':{publish:'cloudflared'}}}, expected_revision:N})

| | `bezhook` | `cloudflared` | `ngrok` |
|---|---|---|---|
| Needs | wildcard DNS and TLS | the `cloudflared` program, no account | the `ngrok` program and `NGROK_AUTHTOKEN` |
| Address | yours, fixed for the life of the link | random, new after the provider restarts | assigned by ngrok |
| Sign-in, `ttl_seconds`, `revoke` | BezHook | BezHook | BezHook |
| Server restart | the link survives | the link ends; create it again | the link ends; create it again |

The provider runs on the Server machine and forwards to a loopback listener that serves this one link, so a private link asks for the same sign-in and never becomes public because a provider cannot protect it. The Server never installs a provider or opens an account. With `cloudflared`, `create` returns once the tunnel is connected and its name is in public DNS (asked from `1.1.1.1`; `BEZHOOK_DNS=host:port` or `off` changes that), usually within ten seconds. If the chosen provider is missing or fails, `create` fails with the reason; it does not fall back to another one. ngrok's free plan shows browsers a warning page first. `publish: disabled` refuses new links for a machine.

Sign-in still happens at `HUB_PUBLIC_URL`, so that address must be reachable for visitors of private links. Slot settings belong to one Node: set them on every Node that answers the public address.

## Operator setup
For a self-hosted wildcard, route DNS and TLS for `*.<domain>` to the Server. Set `GPTADMIN_EXPOSE_BASE_DOMAIN` or supply `base_domain` on the first successful create. Set `HUB_PUBLIC_URL` to the Server's HTTPS origin. `GPTADMIN_EXPOSE_SCHEME=http` is for local tests only. Ordered deployments replicate grant and signing state; standalone installations use `exposures.json` in the configuration directory. Keep that state during upgrades.

## Check on one Node
`tests/e2e/node/expose_adapters_run.py` starts one real Node and checks the per-connection switch, both kinds of links, revoke and expiry. With `cloudflared` beside the Node binary and as the last argument it repeats the link checks over the internet:

    python3 -B tests/e2e/node/expose_adapters_run.py "$D/bin" cloudflared

## Check on a two-Node stand
`tests/e2e/node/ordered_mesh.py` runs two real Nodes behind nginx in a fresh network namespace and proves public and private exposures for a service on the writer and on a member, with the origin-down recovery. Build the Node into `$D/bin/gptadmin-node`, put `meshd`, `mesh-node` and `mesh-roster` (the verified release archive named in `tools/build_node.py`) and `ingress` (built from `tests/e2e/node/ingress.go`) into `$D/bin`, and link `$D/public` to the checkout's `public/`: the Nodes serve the admin UI from the directory beside `bin/`. Then from the checkout root:

    sudo -n env TMPDIR="$D/tmp" unshare -n python3 -B tests/e2e/node/ordered_mesh.py "$D/bin/gptadmin-node" "$D/bin" --member-recovery --ws-recovery --expose-recovery

## Later SSO
Airlock uses the Server administrator login. It does not imply an external OIDC provider is configured, and the standalone [BezHook CLI](../bezhook/README.md) reader identity is not a visitor credential.
