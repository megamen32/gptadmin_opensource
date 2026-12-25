# Tunnel Backends

GPTAdmin hub can be exposed to the internet using various tunnel backends. This allows LLM clients (Qwen, ChatGPT, etc.) to connect to your local hub without requiring a public IP address or domain.

## Public identity versus tunnel transport

For the shared ChatGPT/Codex/native-MCP connector, the canonical public origin
is `https://mcp.bezrabotnyi.com` and the endpoint is
`https://mcp.bezrabotnyi.com/mcp`. OAuth issuer/resource discovery must use
that origin.

For this managed deployment, FRP `u-f<ID>.t.became.bezrabotnyi.com`
hostnames and Cloudflare Quick Tunnel URLs are transport or recovery fallbacks,
not the shared connector identity. A separate installation may deliberately use
its own stable tunnel URL as `PUBLIC_ORIGIN`; setup must not overwrite an
explicitly configured origin with a generated fallback. If a managed client
still uses a legacy `u-f` URL, move it to the canonical endpoint and repeat
OAuth discovery/authorization.

## Quick Start

### Cloudflare Quick Tunnel (Recommended for Testing)

No account required! Just install `cloudflared` and run:

```bash
TUNNEL_TYPE=cloudflare uv run python -m gptadmin.hub
```

This will create a temporary tunnel and print the public URL:
```
======================================================================
Temporary Hub transport URL: https://random-words-123.trycloudflare.com/mcp
Use only for short-lived transport tests unless that separate installation
deliberately selects the URL as its public OAuth origin.
======================================================================
```

**Install cloudflared:**
- **Linux:** `curl -L https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-amd64 -o /usr/local/bin/cloudflared && chmod +x /usr/local/bin/cloudflared`
- **macOS:** `brew install cloudflared`
- **Windows:** `winget install cloudflare.cloudflared`

**Limitations:**
- URL changes on every restart
- Tunnel only lives while the process is running
- No custom domain support

### ngrok

Alternative tunnel service with a free tier:

```bash
TUNNEL_TYPE=ngrok uv run python -m gptadmin.hub
```

**Install ngrok:**
- **Linux:** See https://ngrok.com/download
- **macOS:** `brew install ngrok`
- **Windows:** `winget install ngrok`

**Optional:** Sign up at https://ngrok.com for a free auth token to remove limitations (longer sessions, custom subdomains).

### FRP (Self-Hosted)

If you have your own VPS with `frps` running, you can use FRP:

```bash
TUNNEL_TYPE=frp \
FRP_SERVER_ADDR=frp.example.com \
FRP_SERVER_PORT=7000 \
FRP_TOKEN=your-secret-token \
FRP_SUBDOMAIN=myhub \
FRP_DOMAIN=example.com \
uv run python -m gptadmin.hub
```

This will expose your hub at `https://myhub.example.com/mcp`.

### No Tunnel (Local Only)

If you don't need external access or have your own reverse proxy:

```bash
uv run python -m gptadmin.hub
```

Or explicitly:

```bash
TUNNEL_TYPE=none uv run python -m gptadmin.hub
```

## Architecture

```
LLM Client (Qwen, ChatGPT)
    ↓ HTTPS
Tunnel Service (Cloudflare/ngrok/FRP)
    ↓ encrypted tunnel
GPTAdmin Hub (local, port 9001)
    ↓ forwards to
GPTAdmin shellmcp (multiple machines)
```

**Hub** is your control plane:
- Manages authentication tokens
- Routes requests to the correct shellmcp
- Scrubs sensitive data from logs
- Maintains registry of connected servers

**Tunnels** just expose hub to the internet. Hub doesn't care which tunnel you use.

## Security Considerations

### TLS termination and ownership

The public browser/MCP client must authenticate the intended GPT Admin
ingress over TLS. For an ingress that requires the tunnel operator to see
no cleartext MCP data, use a separately verified TCP/TLS passthrough route:
the tunnel forwards TLS records without handling HTTP, and the certificate
and private key stay on the owner-operated GPT Admin node. Confirm that
there is no fallback to a TLS-terminating proxy.

The Cloudflare and ngrok HTTP workflows documented here terminate public
HTTPS at the provider edge; HTTPS to the edge does not make the MCP payload
opaque to that edge. An HTTP reverse proxy and the ordinary FRP HTTP route
are not substitutes for the TCP passthrough requirement. A TLS-passthrough
route does not hide hostname or traffic metadata, and the GPT Admin ingress
still sees requests from ordinary public MCP clients.

#### FRP that cannot read the traffic

The Hub can end public TLS itself, so that your own FRP server forwards
ciphertext. Set in the installation environment and restart:

```ini
GPTADMIN_ORIGIN_TLS_HOSTS=home.relay.example
# Either your certificate files ...
GPTADMIN_ORIGIN_TLS_CERT=/path/fullchain.pem
GPTADMIN_ORIGIN_TLS_KEY=/path/key.pem
# ... or, after reading Let's Encrypt's terms, a certificate requested
# through the same tunnel (TLS-ALPN-01):
# GPTADMIN_ORIGIN_TLS_ACME_TERMS=accepted
FRP_ORIGIN_TLS=1
```

TLS and plain HTTP share the Hub's one listener, so an update or a rollback
keeps public connections waiting for the new process instead of refusing them.

The FRP server needs `vhostHTTPSPort`. If nginx already owns port 443 there,
let it choose by server name without opening the connection:

```nginx
stream {
  map $ssl_preread_server_name $backend {
    home.relay.example 127.0.0.1:8443;  # frps vhostHTTPSPort
    default            127.0.0.1:4443;  # the former HTTPS server
  }
  server { listen 443; ssl_preread on; proxy_pass $backend; }
}
```

There is no fallback to the HTTP route: a wrong setting closes the public
address. To go back, remove `FRP_ORIGIN_TLS` and restart the tunnel.
`tests/e2e/tlsownership/frp_passthrough.py` records the relay's traffic in both
modes and fails if the passthrough one contains readable text.

#### Who still sees the text

| Path | Tunnel or relay | The Hub that receives the call | The executing Node |
|---|---|---|---|
| ChatGPT or claude.ai over ordinary FRP, Cloudflare or ngrok | reads | reads | reads |
| ChatGPT or claude.ai with TLS ended on the Hub | ciphertext | reads | reads |
| Hub to another Node over meshd | ciphertext | reads | reads |
| Your own client with keys, `bezhands connect --private-key-file` over MeshD | ciphertext | not involved | reads |

ChatGPT and claude.ai hold no key of their own, and for them the Hub is the MCP
server: it has to read the question to check rights and run the command, and has
to produce the answer. Encrypting that answer for them is not possible. Use the
last row for work that no Hub may read.

1. **Hub holds all the keys** — whoever controls hub controls all connected shellmcp instances (with root access). This is why hub should run locally on a machine you trust.

2. **Tunnel services see your traffic** — when using Cloudflare or ngrok, your traffic passes through their servers. However:
   - All traffic is HTTPS (encrypted in transit)
   - Hub scrubs sensitive tokens from logs
   - You can use your own VPS with FRP for full control

3. **Quick tunnels are temporary** — Cloudflare Quick Tunnels generate random URLs that change on restart. This is actually good for security: even if someone discovers your URL, it's useless after you restart.

4. **Production use** — for production, consider:
   - Using FRP with your own VPS (full control)
   - Or Cloudflare with a custom domain (stable URL, but still through CF)
   - Or running hub on a VPS with a public IP (no tunnel needed)

## Implementation Details

Tunnel backends are implemented as pluggable modules in `src/gptadmin/tunnels/`:

- `base.py` — Abstract `TunnelBackend` class and `TunnelInfo` dataclass
- `cloudflare.py` — Cloudflare Quick Tunnel implementation
- `ngrok.py` — ngrok implementation (uses local API at `localhost:4040`)
- `frp.py` — FRP implementation (requires frps server)

Each backend:
1. Checks if the required binary is installed (`is_available()`)
2. Starts the tunnel process (`start()`)
3. Parses the output to get the public URL
4. Returns `TunnelInfo` with the URL and process handle

Hub automatically stops the tunnel on shutdown.

## Adding Custom Tunnel Backends

To add a new tunnel backend:

1. Create `src/gptadmin/tunnels/mytunnel.py`
2. Implement `TunnelBackend` abstract class:
   ```python
   from .base import TunnelBackend, TunnelInfo
   
   class MyTunnel(TunnelBackend):
       @property
       def name(self) -> str:
           return "My Custom Tunnel"
       
       def is_available(self) -> bool:
           # Check if binary exists
           return shutil.which("mytunnel") is not None
       
       def start(self, local_port: int) -> TunnelInfo:
           # Start tunnel process
           # Parse output to get public URL
           return TunnelInfo(
               public_url="https://...",
               backend="mytunnel",
               process=process
           )
   ```
3. Add to `__init__.py` exports
4. Add to hub's `main()` function

## bezhook — туннель любой локальной службы одной командой (2026-09)

`bezhook` — standalone-клиент над нашим FRP-флотом (frp v0.64.0 как библиотека),
для случаев «мне нужен публичный URL на мой локальный порт прямо сейчас», без
полной установки хаба. Репозиторий: `bezhook/`, зеркало и установка:

```sh
curl -fsSL https://dl.t.became.bezrabotnyi.com/bezhook/install.sh | sh   # Linux/macOS
iwr -useb https://dl.t.became.bezrabotnyi.com/bezhook/install.ps1 | iex  # Windows
```

```sh
bezhook 3000 --sub myapp     # -> https://myapp.t.became.bezrabotnyi.com (TTL 72h)
```

Fanout на все три frps (node-100 best-effort, relay02/relay01 always-on), один
стабильный URL, субдомен освобождается при остановке клиента. Детали,
ограничения и разработка: `bezhook/README.md`. Это НЕ замена hub-туннелю
`gptadmin-tunnel-frpc` — тот остаётся основным для хаба.

### bezhook v0.2: провайдеры cloudflared/ngrok под капотом

`bezhook 3000 --also cloudflared` (или `--backend cloudflared|ngrok`) зовёт
установленные бинарники cloudflared/ngrok как субпроцессы и печатает их URL
рядом с frp-URL. Бесплатные quick-туннели Cloudflare из домашней сети сейчас
стабильно отдают 530 (известная беда CF free tier); ngrok требует
`NGROK_AUTHTOKEN`. Детали: `bezhook/README.md`.
