# Configuration

Full environment-variable reference, auth model, and OAuth setup.

## Server env vars (`go-hub/`)

### Auth

| Var | Required | Default | Purpose |
|-----|----------|---------|---------|
| `ADMIN_PASSWORD` | **yes** | — | Password for the `/oauth/authorize` HTML form and admin session. |
| `CTL_TOKEN` | existing installations only | — | Deprecated compatibility bearer; do not create or copy it. It remains valid until its owner explicitly rotates or removes it. |
| `OAUTH_CLIENT_SECRET` | for `/mcp` | — | Signs OAuth bearer tokens. Generate with `openssl rand -hex 32`. |
| `PUBLIC_ORIGIN` | recommended | — | Public base URL. For the official deployment use `https://mcp.bezrabotnyi.com`; it is used in OAuth + OpenAPI. |
| `MCP_RESOURCE` | recommended | `$PUBLIC_ORIGIN` | The MCP resource identifier. |
| `GPTADMIN_RELAX_AUTH_CHECKS` | emergency only | `0` | Set to `1` only during a bounded ingress/auth-state recovery. Keeps signature/key matching but temporarily skips token claim/expiry and OAuth PKCE checks; return to `0` after recovery. |
| `DEBUG_VERIFY_WORK_LOW_SECURITY_MODE` | bounded developer recovery | `0` | Set to `1` only for a temporary, explicitly authorized developer canary. Enables the tested relaxed OAuth path and automatically completes a correctly signed Client enrollment after the `ADMIN_PASSWORD` step. It keeps bearer signature/key matching and enrollment signatures, never exposes credentials in the browser, and must be returned to `0` immediately after the canary. |
| `GPTADMIN_AUTH_RATE_LIMIT` | optional | `60` per client per minute | Maximum failed admin/control/MCP authentication attempts from one client before a temporary `429` response. Successful authentication does not consume the budget. |
| `SHELLMCP_CONNECTION_RIGHTS_KEY` | optional | — | Public key that makes a separate executor check [signed connection decisions](./CONNECTION_RIGHTS.md) itself. A node checks without it and ignores it. Empty keeps the previous admission. |

### Network

| Var | Default | Purpose |
|-----|---------|---------|
| `HUB_PORT` | 25900 | Listen port |
| `HUB_HOST` | `127.0.0.1` | Listen host; public deployments must set an explicit boundary host at the Tunnel/HAOS layer. `HUB_BIND` remains an installer compatibility alias. |
| `CORS_ORIGINS` | `*` | Allowed CORS origins (comma-separated) |

### Behavior

| Var | Default | Purpose |
|-----|---------|---------|
| `EXEC_TIMEOUT` | 120 | Max command execution time (seconds) |
| `LOG_LIMIT_B` | 65536 | Per-Client inline stdout/stderr tail budget. Larger command output is spooled to disk; Server and Client response budgets are configured separately. |
| `MCP_CHILD_RESPONSE_LIMIT_B` | 67108864 | Maximum response bytes per child MCP frame or event (stdio, SSE, streamable HTTP). Oversized responses fail rather than returning partial JSON. Restart the executor to apply. |
| `SHELLMCP_CHILD_TASK_WAIT_S` | 25 | How long one call waits for a child MCP Task before it answers "still working". |
| `SHELLMCP_CHILD_INTERACTION_TTL_S` | 86400 | How long an unfinished child MCP call (a question or a Task) can be continued. |
| `SHELLMCP_CHILD_INTERACTIONS_MAX` | 512 | Unfinished child MCP calls kept by one node. Finished ones are dropped first. |
| `SHELLMCP_PARTIAL_INTERVAL_MS` | 500 | Shortest pause between two reports of partial answers of a running child MCP call. |
| `SHELLMCP_PARTIAL_BYTES` | 65536 | Partial answers one call collects between two reports. The newest ones stay. |
| `GPTADMIN_PARTIAL_BYTES` | 65536 | Partial answers of one running call that the Hub keeps in memory (at most 8 MiB for all calls). |
| `HEARTBEAT_TIMEOUT` | 60 | Seconds before an agent is marked offline |
| `BACKGROUND_TASK_TTL` | 3600 | How long completed background jobs are kept (seconds) |
| `GPTADMIN_STARTUP_INSTRUCTIONS_FILE` | `$GPTADMIN_CONFIG_DIR/startup_instructions.md` | Optional local Markdown startup instructions for MCP clients. |
| `GPTADMIN_STARTUP_INSTRUCTIONS` | — | Optional environment override for startup instructions; takes precedence over the file. |
| `GPTADMIN_INSTRUCTION_SETS_STATE_FILE` | `$GPTADMIN_CONFIG_DIR/instruction_sets_state.json` | Restrictive state file for named profile instruction sets. |
| `GPTADMIN_VIRTUAL_MCP_STATE_FILE` | `$GPTADMIN_CONFIG_DIR/virtual_mcps_state.json` | Persisted on/off state for `network-proxy` and `webhooks`; if the file is absent, both stay off. |
| `GPTADMIN_WEBHOOK_CONFIG_FILE` | `$GPTADMIN_CONFIG_DIR/webhooks.json` | Operator-owned universal webhook route definitions. |
| `GPTADMIN_WEBHOOK_STATE_FILE` | `$GPTADMIN_CONFIG_DIR/webhook_state.json` | Durable webhook jobs and replay keys; written with mode `0600`. |

Output controls are independent: an explicit `LOG_LIMIT_B` is the executor's
per-stream tail limit and is never raised by a Server request. The Server's
`settings_get` and `settings_schema` expose `exec_output_default_bytes`,
`exec_output_max_bytes`, `job_output_default_bytes` (one compact `job` answer,
8192 bytes by default; a longer result shows its beginning and a ready
`next_call`), the `content_*` quotas and TTL, and the legacy
`receipt_*` projection budgets. Use `settings_set` to change them; an exec
request's `max_output_bytes` overrides its default but cannot exceed the Server
maximum. Receipt preview ≤ receipt string ≤ receipt result, and content
source ≤ content total. Content quotas take effect when the store is opened;
`settings_get.effective_output_limits` reports the currently opened values,
which may differ from pending settings until restart. The fixed safety
ceilings in the schema protect the Server's memory budget. Neither setting
causes a completed command to rerun.

### Tool list for one connection

Some models stop calling tools when a server offers many of them.
`connection_tool_lists` shortens `tools/list` for one connection. It changes
presentation only: permissions stay the same, and the hidden tools still answer
direct calls and remain reachable through `exec`.

1. Find the id with `access_clients` `list`. For an app that signed in, such as
   ChatGPT, use the `id` of the row with `token_kind` `oauth`: the list then
   covers every sign-in of that app. For a named token use the `id` of its own
   row, not its `client_id`. To cover one sign-in only, use the `connection_id`
   that the execution journal shows; that list wins, and a new sign-in gets a
   new id. An id that no connection uses is refused.
2. Read `revision` with `settings_get`.
3. Call `settings_set`:

```json
{"settings": {"connection_tool_lists": {"<connection id>": ["discover", "schema", "exec", "job"]}},
 "expected_revision": 4}
```

The value holds every connection, so include the lists you want to keep; a
stale `expected_revision` is refused. Each list must keep `exec` or `ro`. The
change applies to the next `tools/list` without a restart, and other connections
keep the full list. Send `{}`, or use `settings_rollback`, to undo it.

Server settings belong to one Node. Apply the same change on every Node that
answers the public address. A client that caches its tool list, such as ChatGPT,
shows the new list only after it refreshes the app's tools.

A build older than 1277 does not know this setting and drops it, so set it again
after you roll back to such a build and return.

### MCP startup instructions

Bez Hands supplies generic system-administration guidance in the MCP `initialize`
result. To customize it persistently, create
`$GPTADMIN_CONFIG_DIR/startup_instructions.md` (normally
`$GPTADMIN_ROOT/config/startup_instructions.md`). The file must be a regular file
of at most 16 KiB; unreadable, empty, or oversized files safely fall back to the
built-in generic guidance. `GPTADMIN_STARTUP_INSTRUCTIONS` overrides the file
when it is non-empty and at most 16 KiB.

The same content is available to clients that ignore `initialize.instructions`
via MCP `resources/read` at `gptadmin://startup-instructions`. Startup
instructions are operational guidance, **not** a security boundary: configured
permissions and approvals still control access and execution.

Named profile instruction sets are managed through the authenticated Server
endpoints `GET /admin/api/instruction-sets` and
`GET|PUT|DELETE /admin/api/instruction-sets/{id}`. `PUT` requires `If-Match`
(`*` for create); a set cannot be deleted while an access profile references
it. The selected profile set is returned on the next MCP `initialize` and
startup-resource read without restarting Server.

Manage the file without exposing its contents accidentally:

```bash
bezhands instructions path
bezhands instructions set-file /secure/path/sysadmin_startup.md
bezhands server restart
bezhands instructions show  # explicitly prints the potentially sensitive content
```

`set-file` accepts UTF-8 files up to 16 KiB, installs atomically with mode `0600`,
and prints only the destination path plus the restart hint. The CLI uses the
selected installation scope: `~/.config/gptadmin` for `--user` installs and
`/etc/gptadmin` for `--system` installs, unless `GPTADMIN_CONFIG_DIR` overrides it.

## Client env vars

See [Client → Environment variables](./SHELLMCP.md#environment-variables).

## Auth model

Bez Hands has **three** auth mechanisms — they're different, don't mix them up.

### 1. Legacy `CTL_TOKEN` (temporary compatibility only)

- Used for: `/admin`, `/admin/api/*`, `/servers`, `/tasks/*`, artifact endpoints
- Header: `Authorization: Bearer <CTL_TOKEN>` (accepted only for an existing
  compatibility credential until its owner explicitly rotates or removes it)
- This is the "admin" token. The web panel and Custom GPT actions use it.

### 2. OAuth bearer (for `/mcp`)

- Used for: `/mcp` (MCP remote SSE)
- `/mcp` normally uses an OAuth bearer token that the hub signs via
  `OAUTH_CLIENT_SECRET`. The deprecated existing compatibility bearer remains
  accepted only until its owner explicitly rotates or removes it.
- MCP clients (Claude Desktop, Codex) obtain this token via the OAuth flow.

### 3. `ADMIN_PASSWORD` (form)

- Used for: the HTML form at `/oauth/authorize` inside the OAuth flow
- This is what a human types to authorize an OAuth client.

### 4. `SHELLMCP_TOKEN` (agent → hub)

- Used for: `POST /heartbeat` (agent registration)
- Each agent has its own `SHELLMCP_TOKEN` — the hub validates it on heartbeat.
- It is also the credential for authenticated queue polling. A client that
  cannot authenticate to the Server must not be auto-approved: queued work can
  contain sensitive command arguments and results, so an impersonating client
  must be rejected before it receives tasks.
- In-place updates preserve this credential and the service always uses the
  canonical `gptadmin.env`. Explicit token rotation is a separate operation;
  installing a new binary or restarting a service must not rotate it.
- A new device identity is reported as `awaiting_approval`, not `offline`.
  Review it with the Server MCP `pending` tool and approve exactly one returned
  `server_id` with `approve_pending_server`; approval is not repeated for each
  poll or after a normal binary update.
- `pending` and approval show the device's `identity`: `hostname`, `os`,
  `arch`, `cores`, `mem_mb`, `build_version`, `git_commit`, `identity_unknown`
  and `missing_reason`. If fields are missing and an authenticated Client
  poll supports identity refresh, the Server requests those details on that
  connection without leasing a job. A device without a connected refresh
  poll can still be approved immediately. `diagnose` reports the saved
  identity under `shell_identity`, including any missing fields and reason.

## Legacy bearer migration

`CTL_TOKEN` is a deprecated compatibility credential, not a supported setup
path. New setup and updates never create or print it. An existing credential
remains valid until its owner explicitly rotates or removes it; normal clients
should use the AdminPassword OAuth authorization flow or a scoped MCP JWT.
Client agent credentials are separate and are not affected by this rule.

## OAuth

The hub implements OAuth endpoints compatible with the OpenAI SDK OAuth flow.

### Endpoints

| Endpoint | Method | Purpose |
|----------|--------|---------|
| `/oauth/authorize` | GET/POST | Authorization endpoint (shows the `ADMIN_PASSWORD` form) |
| `/oauth/token` | POST | Token endpoint (client credentials / authorization code) |
| `/.well-known/oauth-authorization-server` | GET | OAuth server metadata |

### Setup

1. Set `OAUTH_CLIENT_SECRET` on the hub (generate with `openssl rand -hex 32`)
2. Set `ADMIN_PASSWORD` (this is what users type at the authorize form)
3. Set `PUBLIC_ORIGIN` to your public hub URL
4. MCP clients will discover the OAuth endpoints via `/.well-known/...`

For the official public deployment, the client identity is
`https://mcp.bezrabotnyi.com` and the MCP endpoint is
`https://mcp.bezrabotnyi.com/mcp`. A generated FRP `u-*` hostname is only a
tunnel transport address; do not register it as the official ChatGPT/Codex
identity.

Request the scopes `gptadmin.read gptadmin.exec offline_access` for a normal
full connection. Use only `gptadmin.read offline_access` for a deliberately
read-only connection.

### Connection lifecycle

The Server issues the OAuth protocol responses, while a given MCP client or its
connector may own persisted browser/session and refresh state. An authorized
client must remain able to refresh or restore its session across its supported
restart boundary. Do not work around a client-side refresh failure by exposing
or copying internal credentials. Changes to this boundary require the
authorization-durability regression and live-client acceptance defined in
[Integration Control Contract](./INTEGRATION_CONTROL_CONTRACT.md#authorization-durability).
OAuth access JWTs remain short lived; the Server-issued opaque refresh credential
has a five-calendar-year lifetime and rotates on use. New managed MCP bearers
without an explicit `ttl_days` default to five years. Existing signed JWTs
retain their original expiry and are not silently replaced by setup or update.

If OAuth discovery metadata changes, or ChatGPT has frozen the old app
configuration, recreate the ChatGPT app and authorize it again. Refreshing the
Actions/tools view does not necessarily replace saved OAuth metadata. For Codex,
disconnect and recreate the MCP connection when its saved metadata is stale.

### Where to find the admin password

There is no default admin password. Bez Hands setup generates `ADMIN_PASSWORD`
unless the installer or operator supplied one. On Linux/macOS, the installer
saves it in the protected `gptadmin.env` configuration file: by default this is
`/etc/gptadmin/gptadmin.env` for a system install or
`~/.config/gptadmin/gptadmin.env` for a user install. Windows setup displays
the generated password when installation finishes. If someone else installed
Bez Hands, ask that administrator for access to the password. Do not share the
configuration file contents; it also contains other secrets.

To change the password, an operator can set `ADMIN_PASSWORD` in the Server's
environment and restart the Server.

## Example `.env`

```bash
# Generate strong values:
# Do not generate CTL_TOKEN on new installations; configure AdminPassword/OAuth instead.
# OAUTH_CLIENT_SECRET=$(openssl rand -hex 32)

ADMIN_PASSWORD=choose-a-password
OAUTH_CLIENT_SECRET=internal-signing-secret
ADMIN_PASSWORD=choose-a-strong-password
OAUTH_CLIENT_SECRET=$(openssl rand -hex 32)
PUBLIC_ORIGIN=https://your-server.example.com
MCP_RESOURCE=https://your-server.example.com
```

## See also

- [Server](./HUB.md) — what these vars configure
- [Security](./SECURITY_DOCS.md) — hardening for production
- [API Reference](./API_REFERENCE.md) — which auth each endpoint needs
