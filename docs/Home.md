# BezHands documentation (formerly GPTAdmin / GPT‑Админ)

BezHands Server is the Hub; BezHands Client is Shell MCP; a Node combines Server
and Client. The AI's MCP client is distinct from the BezHands Client executor.
Existing commands, paths and endpoints can still use their technical GPTAdmin names.
BezHarness is the new product name for Agent Herder; existing technical names and
links remain unchanged until their corresponding migration.

Start with the [Product philosophy](./PHILOSOPHY.md) for the decisions that
govern setup, resilience, MCP context cost and progressive configuration.

**Website:** https://became.bezrabotnyi.com
**Install:** `curl -s https://raw.githubusercontent.com/megamen32/gptadmin_opensource/main/deploy/install.sh | bash`

## Table of contents

| Page | What's inside |
|------|---------------|
| [Product philosophy](./PHILOSOPHY.md) | Easy setup, flexible configuration, resilience and low-context MCP defaults |
| [Read-only clients](./READONLY_MODE.md) | Cross-platform inspection without raw shell access, with automatic secret redaction |
| [Architecture](./ARCHITECTURE.md) | How the hub, shellmcp, and 3 adapters fit together |
| [Getting Started](./GETTING_STARTED.md) | Install + first command in 5 minutes |
| [Adapters](./ADAPTERS.md) | The 3 ways to connect your AI (MCP / extension / Custom GPT) |
| [Server (Hub)](./HUB.md) | gptadmin_hub: config, env vars, endpoints, web panel |
| [Client (Shell MCP)](./SHELLMCP.md) | The executor that runs on target machines |
| [Install Paths](./INSTALL_PATHS.md) | Where GPT‑Админ lives on Linux/macOS/Windows |
| [Configuration](./CONFIGURATION.md) | Full env-var reference, auth model, OAuth |
| [API Reference](./API_REFERENCE.md) | REST + MCP endpoints |
| [MCP Proxy Relay](./MCP_PROXY_RELAY.md) | Use GPTAdmin as a secure per-server MCP and OpenAPI Action proxy |
| [Security](./SECURITY_DOCS.md) | Auth, tokens, OAuth, responsible disclosure |
| [Tunnels](./TUNNELS_DOCS.md) | FRP and Cloudflare tunnels to expose the hub |
| [Failover](./FAILOVER.md) | How fallback nodes keep GPTAdmin alive in degraded mode and how to recover |
| [Roadmap](./ROADMAP.md) | What's built, what's coming, open-core split |
| [FAQ](./FAQ.md) | Common questions |

## Quick links

- **New here?** Start with [Getting Started](./GETTING_STARTED.md).
- **Want to understand the design?** Read [Architecture](./ARCHITECTURE.md).
- **Connecting a specific AI?** Jump to [Adapters](./ADAPTERS.md).
- **Going to production?** See [Security](./SECURITY_DOCS.md) and [Tunnels](./TUNNELS_DOCS.md).
- **Planning resilience?** Read [Failover](./FAILOVER.md) after [Tunnels](./TUNNELS_DOCS.md).
