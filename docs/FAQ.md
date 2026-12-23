# FAQ

## Is Bez Hands free?

Yes. The core (hub, shellmcp, all three adapters, basic web panel) is free
forever under AGPL-3.0. Future paid offerings (hosted cloud, enterprise SSO,
advanced panel) will be additive — we won't paywall existing functionality.
See [Roadmap](./ROADMAP.md).

## Do I need a paid AI subscription?

No. The browser extension works with **free web chats** — DeepSeek, Qwen,
Yandex Alice, Sber GigaChat, even free-tier ChatGPT. See
[Adapters → Browser extension](./ADAPTERS.md#2-browser-extension).

## Is it safe to give an AI access to my servers?

Bez Hands is designed for this. Key safety features:

- **User-mode by default** — no root/sudo needed
- **Command allowlist** — restrict what the AI can run
- **Approve mode** — human confirmation for critical operations
- **Audit log** — every command is logged with caller + result
- **Secrets masked** in logs
- **Managed backups** before file edits

See [Security](./SECURITY_DOCS.md).

## Will the AI run commands without my knowledge?

No. Commands only run when you ask in the chat. For critical operations
(deletions, network changes), approve mode requires human confirmation.

## What's the difference between the three adapters?

Same hub, same capabilities — they're just different ways for the AI to
connect:

- **MCP client** — for Claude/Codex/OpenCode (native MCP support)
- **Browser extension** — for free web chats (no API needed)
- **OpenAI Action** — for ChatGPT Custom GPT / Open WebUI

See [Adapters](./ADAPTERS.md).

## How are credentials handled?

You remember only the `AdminPassword`. The Server creates short-lived scoped
OAuth connections for MCP clients and manages agent device credentials in the
service configuration. Normal setup never asks you to copy an internal key.

## `/mcp` returns 401 — why?

`/mcp` requires a scoped OAuth connection. Re-open the Server connection page and
complete the OAuth flow; MCP clients handle the connection automatically. The
managed deployment uses `https://mcp.bezrabotnyi.com`; a separate installation
uses its own stable public origin. For local development, the Server may relax auth
on localhost. See [Configuration → OAuth](./CONFIGURATION.md#oauth).

If ChatGPT or Codex continues using old OAuth metadata after a Server change,
recreate the frozen ChatGPT app or disconnect/recreate the Codex MCP connection.
Refreshing Actions does not necessarily update saved metadata. Reauthorize with
`gptadmin.read gptadmin.exec offline_access`.

## Do I need my own domain?

No. The installer offers an auto-tunnel via FRP, which can be the stable public
origin of that separate installation. The managed shared ChatGPT/Codex connector
instead uses `https://mcp.bezrabotnyi.com`; do not let a fallback tunnel replace
an explicitly configured origin. For your own domain, use Cloudflare Tunnel or
nginx + Certbot. See [Tunnels](./TUNNELS_DOCS.md).

## Does it work on Windows?

Yes. The agent runs on Windows (user-mode, no Administrator needed) via a
Scheduled Task. Install with:

```powershell
iwr -UseBasicParsing https://became.bezrabotnyi.com/install_win.ps1 | iex
```

See [Install Paths](./INSTALL_PATHS.md).

## Can I use it without the browser extension / Custom GPT?

Yes — use the **MCP client** adapter with Claude Desktop, Codex, or OpenCode.
These connect natively via MCP remote SSE, no browser needed. See
[Adapters → MCP client](./ADAPTERS.md#1-mcp-client).

## How does output truncation work?

Long stdout/stderr is chunked (default: 1MB). The AI sees the head + tail +
a "read more" pointer. This saves tokens — the AI only reads what it needs
to answer. See [API Reference → Output truncation](./API_REFERENCE.md#output-truncation).

## Can I plug in other MCPs?

Yes! The hub can consume other MCP servers (chrome-devtools for web search,
openmemory for project memory, etc.) and expose them as tools to every
connected AI. See [Architecture](./ARCHITECTURE.md).

## How do I rotate tokens?

See [Security → Token rotation](./SECURITY_DOCS.md#token-rotation). Short version:
generate new values with `openssl rand -hex 32`, update the hub env, restart,
update clients.

## Something broke. Where are the logs?

- Server: `journalctl -u gptadmin_hub -n 100` (or `--user` for user-mode)
- Agent: `journalctl -u shellmcp -n 100` (or `--user`)
- Or read them in the web panel: `/admin` → Logs

## How do I uninstall?

```bash
bezhands uninstall
```

Removes binaries, configs, and service units. File backups are preserved.

## Still stuck?

- [Open a GitHub issue](https://github.com/megamen32/gptadmin/issues)
- Telegram: [@careviolan](https://t.me/careviolan)
- Website: https://became.bezrabotnyi.com
