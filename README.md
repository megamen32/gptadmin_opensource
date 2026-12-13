# GPT‑Админ

[![License: AGPL-3.0](https://img.shields.io/badge/License-AGPL--3.0-blue.svg)](LICENSE)
[![Python 3.10+](https://img.shields.io/badge/Python-3.10%2B-blue.svg)](https://www.python.org/)
[![Self-hosted](https://img.shields.io/badge/Self--hosted-yes-green.svg)](#)
[![MCP](https://img.shields.io/badge/MCP-compatible-violet.svg)](#how-it-works)

**One MCP hub — any AI controls any infrastructure.**

GPT‑Админ is a self-hosted MCP hub that sits between your AI assistant and your
servers. Plug servers and any MCP tools into the hub, then connect your AI via
one of three adapters. Manage everything from server admin to running subagents
— from ChatGPT, Claude, Codex, DeepSeek, Qwen, even Yandex Alice or Sber
GigaChat.

> 🌐 Website & live docs: **https://became.bezrabotnyi.com**
> 📚 Full docs: **[docs/](./docs/Home.md)** — architecture, adapters, hub, install, config, API, security, FAQ
> 🧭 [Ecosystem and component boundaries](./docs/ECOSYSTEM.md)
> 📦 Install: `curl -s https://raw.githubusercontent.com/megamen32/gptadmin_opensource/main/deploy/install.sh | bash`

---

## Why

Most "AI server admin" tools are either cloud-only, tied to one AI, or require
a paid API. GPT‑Админ is different:

- **Self-hosted** — your servers, your hub, your tokens. Nothing leaves your
  infra.
- **Any AI** — ChatGPT, Claude, Codex, OpenCode, DeepSeek, Qwen, Alice,
  GigaChat. Even free web chats work via a browser extension.
- **MCP-native** — the hub speaks MCP remote SSE, so any MCP client connects.
  Plug in chrome-devtools, openmemory, or any other MCP too.
- **Real execution** — not "here's the command, copy it". The agent reads
  state, runs commands, validates, and reports actual output.
- **Optional relay and webhook capabilities** — when you need them, GPTAdmin
  can expose a single MCP server or route webhook events through dedicated
  documented surfaces. Start from the quick path below; see the linked docs
  only if you need those extra capabilities.

## How it works

```
   MCP tools plug IN            AIs connect OUT (3 adapters)
  ┌─────────────────┐          ┌──────────────────────┐
  │ shellmcp        │          │ Claude · Codex       │ (MCP client)
  │ chrome-devtools │  ──►  ┌──┴──────────────┐       │
  │ openmemory      │       │   GPT‑Админ     │  ──►  │ DeepSeek · Qwen  │ (browser ext)
  │ any MCP         │  ◄──  │   MCP hub       │       │ Alice · GigaChat │
  └─────────────────┘       └──┬──────────────┘  ──►  │ ChatGPT · OpenUI │ (OpenAI Action)
                              │                │       └──────────────────────┘
                              ▼
                        your servers
                     (Linux · macOS · Windows)
```

The hub is one process. Tools plug into it. AIs connect to it via one of three
adapters. Capabilities (admin, code, logs, search, subagents) come from the hub
— independent of which AI you use.

## Quickstart

```bash
# 1. Install (Linux / macOS — auto-detects user/system mode)
curl -s https://raw.githubusercontent.com/megamen32/gptadmin_opensource/main/deploy/install.sh | bash

# Windows (PowerShell, no Administrator needed)
iwr -UseBasicParsing https://became.bezrabotnyi.com/install_win.ps1 | iex
```

The installer prints one **Hub URL**. Open that URL, then pick the shortest
path for the client you want:

```text
ChatGPT Custom GPT → import https://your-hub.example/actions/openapi.yaml
```

That Actions file is generated from the Hub's current MCP tool list. It is the
schema the GPT should import; you do not hand-write it.

For authentication, choose one of these two paths:

```text
Bearer → paste only a scoped token value issued by the Hub
OAuth → use the Hub authorize/token flow from the Hub URL
```

### Canonical MCP/OAuth connector identity

For the shared ChatGPT/Codex/native-MCP connector, the canonical public origin
is `https://mcp.bezrabotnyi.com` and the MCP endpoint is:

```text
https://mcp.bezrabotnyi.com/mcp
```

Use that same origin when following OAuth discovery and reconnecting a client.
The per-tunnel `u-f<ID>.t.became.bezrabotnyi.com` hostname is a legacy FRP
transport/recovery fallback, not the connector identity for new ChatGPT or
Codex setup. Do not replace the canonical origin with a loopback Hub URL or a
transient tunnel name.

If an existing connector still points at an `u-f<ID>` URL, update it to the
canonical endpoint above and complete OAuth again. Verify the live metadata at
`https://mcp.bezrabotnyi.com/.well-known/oauth-authorization-server` before
retrying the connector.

An existing legacy compatibility token remains valid until its owner explicitly rotates or removes it.

Never paste an internal service secret into a GPT or client. If you need a
different adapter, use the dedicated docs below.

```bash
# 2. Connect your AI — pick one adapter:
#    - OpenAI Action (ChatGPT Custom GPT / Open WebUI) → see docs
#    - MCP remote SSE (Claude / Codex / OpenCode)      → see docs
#    - Browser extension (free web AIs)                → see docs

# 3. Use it:
#    "поставь nginx", "почини сайт", "покажи логи", "запусти codex для фикса бага"
```

Full per-adapter instructions: **https://became.bezrabotnyi.com/#/docs**

### Администрирование и CloudOS

Основная веб-консоль — `https://your-hub.example/admin/`. Она защищена
настроенным паролем администратора и включает настройки, серверы, доступ и
операции Hub. Корневой адрес Hub направляет туда же.

CloudOS не входит в обычный hub-пакет: это отдельный аддон примерно на 56 MiB.
Если desktop-интерфейс нужен, соберите `tools/build_cloudos_ui.sh`, распакуйте
`build/gptadmin-cloudos-addon.tar.gz` рядом с Hub и запустите `./install.sh`.
После установки он доступен авторизованному администратору по `/cloudos/`.

## What you can do through the hub

| Capability | Example |
|------------|---------|
| **Server administration** | restart systemd services, manage firewall/nginx/fail2ban/sshd, install packages |
| **Write & run code** | edit files, run type-check/lint/build, launch subagents ("run codex to fix this bug") |
| **[Code Mode](docs/CODE_MODE.md)** | chain authorized MCP calls in a short JavaScript script and return only the selected JSON result |
| **[Profile context](docs/INSTRUCTION_CONTEXT.md)** | deliver current instructions before execution; reuse context with compact results |
| **Fix & clean PRs** | find fork in memory, keep one feature commit, force-push via SSH |
| **Check logs** | parse journalctl/nginx/postgres, find anomalies, suggest & apply fixes |
| **Web search** | via chrome-devtools MCP — agent opens pages, reads docs, searches |
| **Diagnose incidents** | find downed service, read logs, understand cause (ECONNREFUSED, 503, OOM), fix it |

## Three adapters

| Adapter | For | How |
|---------|-----|-----|
| **OpenAI Action** | ChatGPT, Open WebUI | Import the generated OpenAPI schema, then choose Bearer or OAuth. No Codex limits. |
| **MCP remote SSE** | Claude Desktop, Codex, OpenCode | Hub is an MCP server (Streamable HTTP). Add to `claude_desktop_config.json`. |
| **Browser extension** | DeepSeek, Qwen, Alice, GigaChat, ChatGPT (free) | Userscript (Tampermonkey/Firefox) adds MCP buttons to web chat UIs. No paid API. |

All three connect to the **same hub**. Same capabilities. Pick what fits your AI.

## Install paths

The default installation is one unified GPTAdmin Node with the control plane,
routing and embedded executor. To install an executor-only machine, set
`GPTADMIN_INSTALL_ROLE=executor` or run
`gptadmin setup --role executor --hub-url URL`. Standalone ShellMCP is managed
by a Node and contains no Hub or control-plane code.

| OS | user-mode (default) | system-mode (`sudo`) |
|----|---------------------|----------------------|
| Linux / macOS | `~/.local/share/gptadmin` | `/opt/gptadmin` |
| Windows | `%LOCALAPPDATA%\gptadmin` | `C:\Program Files\gptadmin` |

The installer auto-detects the mode: no `sudo` → user-mode (home dir, user
service); `sudo` → system-mode. No domain needed — auto-tunnel via FRP or
Cloudflare gives a public URL.

## macOS local approval

[GPTAdmin Approval](extras/os/macos/approval/README.md) is an optional Rust menu-bar companion for displaying the exact arguments of a privileged operation and asking the active console user for Touch ID. Build and install it on macOS with `cd extras/os/macos/approval && ./install.sh`. It does not change sudo policy, install a root daemon, or automatically intercept Node/ShellMCP commands.

## Project layout

```
go-hub/                  # the Go MCP hub — proxies commands to agents
server_for_installer.py # serves install scripts + OpenAPI
gptadmin_security.py    # auth, OAuth, token validation
cli.py                  # `gptadmin` CLI (setup, tunnel, status, logs)
telegram_logs_bot.py    # optional Telegram alerts
go-shellmcp/            # primary shell agent (Go) — runs on target machines
extras/os/macos/approval/        # optional local Touch ID approval companion (Rust + AppKit)
public/                 # OpenAPI schema, install scripts, mcp-bridge.user.js
deploy/                 # install scripts, systemd, nginx configs
tests/                  # test_hub.py, test_rootd.py
docs/                   # OPEN_CORE_PLAN.md
```

> Structure is being cleaned up — see `docs/OPEN_CORE_PLAN.md` for the target
> layout and the open-core launch plan.

## Running from source

```bash
python3 -m venv .venv && source .venv/bin/activate
pip install fastapi uvicorn requests

# hub (terminal 1)
python3 cli.py setup --hub --tunnel none --user

# agent on a target machine (terminal 2)
python3 cli.py setup --no-hub --shellmcp --hub-url http://127.0.0.1:9001 --user

# smoke test (terminal 3)
python tests/test_hub.py
```

## Contributing

PRs welcome. See [CONTRIBUTING.md](CONTRIBUTING.md) for dev setup, code style,
and the PR process. For security issues see [SECURITY.md](SECURITY.md).

## License

**GNU AGPL-3.0** — see [LICENSE](LICENSE).

The hub, shellmcp, all three adapters, and the basic web panel are **free
forever**. Future paid offerings (hosted cloud, enterprise SSO/audit/RBAC,
advanced panel, support) will live in a separate repo — the core stays open.

## Links

- 🌐 Website & docs: https://became.bezrabotnyi.com
- 💬 Telegram: [@careviolan](https://t.me/careviolan)
- 📦 Other projects: https://bezrabotnyi.com

## Running commands during a node outage

In a three-voter installation, any two servers can elect a leader and authorize new commands. Clients reconnect at the same MCP URL and can use reachable executors, including Android. Each task's accepting Hub stores its history and output locally. When that Hub is offline, a read returns `owner_unavailable`. The same task ID works again if its owner returns with the result.

The quorum replicates access policy, routes, and short records for keyed retries. Phones and other executors receive only their own work. See the [quorum architecture and acceptance tests](./docs/QUORUM_FAILOVER.md). For installations using a standby Hub, see the [standby recovery guide](./docs/FAILOVER.md).

## Show current public URLs

Use the CLI to print the active hub URL, tunnel mode, MCP endpoints and per-server OpenAPI Action schema URLs:

```bash
sudo gptadmin urls
sudo gptadmin urls --all
sudo gptadmin urls --json
```

The default output focuses on the hub and ShellMCP endpoints. `--all` also includes every registered MCP server such as OpenMemory, FileShare and Chrome DevTools.

## Optional capabilities

- [MCP Proxy Relay](./docs/MCP_PROXY_RELAY.md)
- [Webhooks](./docs/WEBHOOKS.md)
- [Self-hosted DNS and ingress adapters](./docs/INGRESS_ADAPTERS.md) and [the AI skill for adding your provider](./plugins/gptadmin/skills/gptadmin-dns-adapter/SKILL.md)

For HTTPS upload and download from a local shell, see [File sharing](docs/FILE_SHARE.md).
