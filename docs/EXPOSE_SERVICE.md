# expose_service

Gives an owner an HTTPS URL for any TCP/HTTP service on any fleet host, like port forwarding in code-server.

    expose_service({action:'create', target:'node-100', port:3000})      // private (default)
    expose_service({action:'create', target:'node-44', port:8080, private:false, ttl_seconds:600})
    expose_service({action:'list'})
    expose_service({action:'revoke', id:ID})

## How it works
- Each exposure gets its own origin <port>-<host>-<id>.<GPTADMIN_EXPOSE_BASE_DOMAIN>. The service never shares an origin with the Hub, so it cannot reuse Hub cookies.
- private (default true): the first visit redirects to <hub>/admin/expose-auth, which needs a real admin login (signed cookie; an empty-password UI does not count) and returns a one-time 60 s code. The exposure origin trades it for an HttpOnly, Secure, SameSite=Lax cookie valid until the exposure expires. Hub and exposure cookies are stripped before the request reaches the service. private:false is open to anyone with the URL.
- Traffic: a service on the Hub's own host is dialed directly. For another host the Hub sends an expose_stream frame over the node's existing outbound websocket; the node dials the service and bridges raw TCP, so HTTP, streaming and WebSockets work with no inbound port.
- Destination: `host` is a loopback address of the target (`127.0.0.0/8`, `::1`, `localhost`; default `127.0.0.1`). Any other address is refused with 403: a permission on one host never reaches into that host's network.
- No port allowlist: the owner's own authorization is the policy. Tool access is still gated by access profiles (allowed_tools / tool rules), approvals and audit events (expose_service.create, expose_service.revoke).
- TTL default 3600 s, max 86400 s; expired URLs answer 410, revoked or unknown 404.
- Revoke is owner-only: another caller's id answers 404 and leaves the grant and its open streams alone. Every new stream re-reads the grant first, so a revoke or expiry that lands after a request passed its check opens no stream.

## Operator setup
Set GPTADMIN_EXPOSE_BASE_DOMAIN and route wildcard DNS and TLS (*.<domain>) to the Hub; HUB_PUBLIC_URL must be the Hub's HTTPS origin. GPTADMIN_EXPOSE_SCHEME=http is for local tests only. Exposure state lives on the Hub that issued it (exposures.json in the config dir).

## Check on a two-Node stand
`tests/e2e/node/ordered_mesh.py` runs two real Nodes behind nginx in a fresh network namespace and proves public and private exposures for a service on the writer and on a member, with the origin-down recovery. Build the Node into `$D/bin/gptadmin-node`, put `meshd`, `mesh-node` and `mesh-roster` (the verified release archive named in `tools/build_node.py`) and `ingress` (built from `tests/e2e/node/ingress.go`) into `$D/bin`, and link `$D/public` to the checkout's `public/`: the Nodes serve the admin UI from the directory beside `bin/`. Then from the checkout root:

    sudo -n env TMPDIR="$D/tmp" unshare -n python3 -B tests/e2e/node/ordered_mesh.py "$D/bin/gptadmin-node" "$D/bin" --member-recovery --ws-recovery --expose-recovery

## Later SSO
The viewer decision is one method (exposeViewerAllowed). Connecting the Hub to an external IdP such as auth.bezrabotnyi.com as an OIDC client would replace the cookie test there without touching the proxy; access decisions stay in the Hub.
