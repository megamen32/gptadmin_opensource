# Getting Started

Install Bez Hands, connect your AI, run your first command — in a few minutes.

## 1. Install the hub

On the machine that will run the hub (your PC, a VPS, or a server):

```bash
# Linux / macOS — auto-detects user/system mode
curl -s https://became.bezrabotnyi.com/install.sh | bash
```

```powershell
# Windows (PowerShell, no Administrator needed)
iwr -UseBasicParsing https://became.bezrabotnyi.com/install_win.ps1 | iex
```

The installer creates the Server, starts a tunnel when needed, and prints one
**Server URL**. Keep that URL: it is the place you will connect from. The managed
Bez Hands plugin uses the canonical identity `https://mcp.bezrabotnyi.com` and
endpoint `https://mcp.bezrabotnyi.com/mcp`; a separate installation uses its
own stable public Server URL.

> No domain needed: choose the auto-tunnel option (FRP or Cloudflare) and you
> get a public URL. See [Tunnels](./TUNNELS_DOCS.md).

## 2. Install an agent on a target machine

For a fresh Linux or macOS executor, replace `https://hub.example` with your managing Server's HTTPS URL:

```bash
curl -fsSL https://raw.githubusercontent.com/megamen32/gptadmin_opensource/main/deploy/install.sh | GPTADMIN_INSTALL_SILENT=1 GPTADMIN_INSTALL_MODE=user GPTADMIN_INSTALL_ROLE=client GPTADMIN_SETUP_HUB_URL=https://hub.example bash
```

The bare interactive command installs Full. For a [managed executor](./SHELLMCP.md#install-a-managed-executor), compare the printed fingerprint with the pending device on your Server before approving it. Ask the connected client to run `pwd` on that device and check the returned directory.

## 3. Connect your AI

For ChatGPT custom MCP apps or Claude custom connectors, add your public HTTPS Server URL ending in `/mcp`, sign in and review the tools. Workspace policy may require an administrator. A ChatGPT Custom GPT Action instead imports `https://<your-server>/actions/openapi.yaml`. See [OpenAI](https://help.openai.com/en/articles/12584461-connecting-custom-mcp-servers-in-chatgpt) and [Anthropic](https://support.claude.com/en/articles/11175166-get-started-with-custom-connectors-using-remote-mcp).

For locally supported MCP clients, register the Server once:

```bash
bezhands connect-mcp
```

For other clients, pick an adapter:

- **Claude Desktop / other MCP clients** → [MCP client setup](./ADAPTERS.md#1-mcp-client)
- **DeepSeek / Z.ai / Qwen / Alice** (free web chats) → [Browser extension](./ADAPTERS.md#2-browser-extension)
- **ChatGPT Custom GPT / Open WebUI** → [OpenAI Action](./ADAPTERS.md#3-openai-action)

## 4. Run your first command

Ask your AI in plain language:

- «покажи статус nginx на node-01»
- «поставь docker на vps-prod»
- "Why is OpenChamber returning 503? Check the logs."
- «запусти codex чтобы пофиксить баг в этом репо»

The AI calls the hub, the hub routes to the agent, the agent runs the command
and returns real output. The AI reads it and reports back.

If you are wiring a Custom GPT, import the generated schema URL from the
Actions section in [Adapters](./ADAPTERS.md#3-openai-action), then choose
Bearer or OAuth there. Never paste internal service secrets into the GPT.

## Show connection URLs

After setup, print the current public hub URL, tunnel mode, MCP endpoints and Custom GPT Action schemas:

```bash
sudo bezhands urls
```

Useful variants:

```bash
sudo bezhands urls --all   # include every registered MCP server
sudo bezhands urls --json  # machine-readable output
```

## Next steps

- [Architecture](./ARCHITECTURE.md) — understand how it fits together
- [Configuration](./CONFIGURATION.md) — tune env vars, auth, OAuth
- [Security](./SECURITY_DOCS.md) — production hardening
- [Web panel](./HUB.md#web-panel-admin) — manage from the browser

Optional extras:

- [MCP Proxy Relay](./MCP_PROXY_RELAY.md)
- [Webhooks](./WEBHOOKS.md)

## Troubleshooting

**The agent doesn't show up in `/admin`**
- Check `HUB_URL` is set and reachable from the agent
- Re-run the agent connection step from the Server connection page
- Look at the agent logs: `journalctl --user -u shellmcp -n 50`

**`/mcp` returns 401**
- Complete the OAuth connection from the Server URL; `/mcp` accepts scoped MCP
  connections, not copied service credentials. For the managed deployment that
  URL is `https://mcp.bezrabotnyi.com`. See [Configuration → OAuth](./CONFIGURATION.md#oauth).
- If this connection predates Server refresh support, reconnect once to obtain an
  `offline_access` refresh credential. Existing sessions cannot receive one
  retroactively.

**ChatGPT/Codex still uses old OAuth metadata after a Server change**
- Refreshing Actions or tools does not necessarily replace saved OAuth metadata
  in the client app.
- Remove/recreate the ChatGPT app (or disconnect and recreate the Codex MCP
  connection), then authorize the canonical endpoint again with
  `gptadmin.read gptadmin.exec offline_access`.

**Browser extension buttons don't appear**
- Refresh the page
- Make sure Tampermonkey/Userscripts has the script enabled
- On some sites, auto-insert fails — the prompt is in your clipboard, paste manually

**Custom GPT action test fails**
- Verify the Server URL in `servers.url` matches your hub
- Re-open the Server connection page and complete the OAuth authorization for the
  Custom GPT client. If OAuth metadata changed, recreate the app/connection; an
  Actions refresh alone may keep the old metadata.
