# Connect a child MCP server through GPTAdmin Node

Use this onboarding guide to add a local stdio or remote HTTP/SSE MCP server.
A unified Node already contains the native child supervisor; it does not need a
second ShellMCP service. Standalone ShellMCP remains supported for executor-only
installations. Both use the same child-management API.
For connecting the AI client itself to GPTAdmin, see [Integrations](docs/INTEGRATIONS.md).

## Add from a terminal

Run `gptadmin mcp add` for the interactive wizard, or use a complete command:

```sh
gptadmin mcp add https://example.com/mcp
gptadmin mcp add https://example.com/mcp --bearer --owner-profile <existing-profile-id>
gptadmin mcp add https://example.com/mcp --oauth --owner-profile <existing-profile-id>
gptadmin mcp add https://example.com/mcp --header-file /private/headers --owner-profile <existing-profile-id>
gptadmin mcp add -- npx -y package-name arg
gptadmin mcp add --host node-100 -- npx -y package-name arg
sudo gptadmin --system mcp add --url https://example.com/mcp --install my-remote
```

`--bearer` prompts without echo; a pre-provisioned mode `0600` header file is
suitable for unattended use. `--token TOKEN` and `--bearer TOKEN` remain
equivalent, but values supplied in arguments can appear in process listings and
shell history. The `--header-secret Header=REF` and `--bearer-secret REF` forms
accept an existing owner-vault reference instead of a value. Credential-bearing
and OAuth children require an existing `--owner-profile`; the interactive
wizard can ask for its ID. It does not create a profile or widen its access.

Guided setup uses the installed Node owner credential, its verified local
executor identity, and the same conditional native writer as the named form.
The host must be approved and online; `--host` selects another such host.
Use the installation's normal `--system` or `--user` scope. Explicit `--url`
selects the named form, so `mcp add --url URL NAME` remains supported.

On unified Node, HTTP/SSE stays native: bearer input becomes a private child's
HTTP header and does not create an `npx` bridge or a second ShellMCP service.
Only a stdio package needs its corresponding executable/runtime. Local/private
HTTP emits a warning; public HTTP with credentials is rejected. The optional
`--transport streamable-http|sse|stdio` must match the source.

Guided setup reads back the saved definition. A public child reports `ready`
after tools/list; a private child reports `configured` and requires verification
through its actual owner profile's managed connection. OAuth setup returns the
authorization step. These states do not replace a harmless real tool call under
the intended consumer profile.

## What ShellMCP does

```text
AI client → GPTAdmin Hub → selected ShellMCP host → child MCP server
```

ShellMCP is both a host agent and an MCP client: it executes local commands,
persists child-server definitions, starts stdio children, and speaks MCP to
local or remote children. The Hub authenticates the AI, applies its access
profile, and routes calls. Installing a child on one host does not install it
on the Hub or on every host. A remote URL, including `localhost`, is reached
from the selected ShellMCP host; no SSH tunnel is implied.

The normal path is **discover → choose host → inspect schema → install if
needed → register → list child tools → execute a harmless tool → verify with
the intended consumer profile**. Registration and process status alone do not
prove that an integration works.

## 1. Discover and choose the target

Connect to your Hub using its supported OAuth/client connection. The managed
public endpoint is `https://mcp.bezrabotnyi.com/mcp`; another installation uses
its own stable HTTPS origin. Generated `u-f<ID>.t.became.bezrabotnyi.com`
addresses are legacy/fallback transport, not the identity for a new connector.

The following examples use Hub tool-call notation, not shell commands. Replace
all `<...>` placeholders with values from your connection and discovery.

```javascript
discover({})
schema({target: "shell:<host>", tool: "mcp_manage", detail: "full", context: "<context>"})
execute({ref: "<call_ref>", args: {action: "list"}})
```

Read the returned profile `instructions` and retain their `context`. Pick an
explicit online `server_id` such as `shell:<host>` from discovery; never guess
`target: "default"`. `file:<host>` is the filesystem surface, not the
child-MCP manager. If the host is absent, offline or awaiting enrollment
approval, resolve that first using [ShellMCP setup](docs/SHELLMCP.md).
A discovery query filters names/IDs; use unfiltered discovery if it finds none.

An exact schema returns a `call_ref` that binds the selected target/tool and
instruction context. Use `execute({ref, args})`, or pass the same `context`
with explicit `target`, `tool`, and `args`. Obtain the exact schema before
using each additional tool. Retain the instruction text as well as its receipt;
a receipt alone is not a substitute after losing the text.

## 2. Choose transport and authentication

Read the server publisher's installation and MCP endpoint instructions first.

| Server | ShellMCP definition | Preparation on the selected host |
|---|---|---|
| Local executable/package | `transport: "stdio"`, `command`, `args`, optional `cwd` and `env` | Install the approved binary/package and required runtime using `shell_exec`; use the host's package manager and preferably a pinned version. |
| Remote Streamable HTTP | `transport: "streamable-http"`, `url`, optional `headers` | Verify the MCP URL, network reachability and upstream credentials from this host. No local package is needed for native HTTP. |
| Legacy SSE | `transport: "sse"`, `url`, optional `headers` | Use the publisher's SSE endpoint, not a web UI URL. |

A REST API or a website is not automatically an MCP endpoint. If the server
requires an OAuth-only login, complete its supported authorization/bridge setup;
adding an Authorization header does not perform login or refresh tokens.
Hub OAuth and upstream authentication are separate: never forward the Hub's
client/service credential as the upstream credential.

Use environment references such as `${UPSTREAM_MCP_TOKEN}` in definitions.
An authorized operator must provision the value through the existing protected
service environment/secret mechanism on the selected host. Expansion uses the
**ShellMCP process environment**, not the AI client's shell. Do not print
secrets, put literal values in `--env` or command arguments, or paste them into
chat. Remove the `headers`/`env` entry when the upstream needs no credential.

## 3. Install if needed, then register

For stdio, installation is a separate operation from registration. Inspect
`shell_exec` first and run the publisher's approved installation command on the
chosen host. Check executable paths and `cwd` there. The native stdio client
launches the executable directly: `command` is one executable and `args` is an
array, not a shell command string. Children inherit the ShellMCP runtime account;
`shell_exec.run_as_user` does not change their account. Arrange a supported
launcher/service identity if the child needs another user.

Example **stdio config** to place in `mcp_manage`'s `config` field (replace the
example executable and arguments with the installed server's actual contract):

```json
{
  "ref": "my-local",
  "transport": "stdio",
  "command": "/absolute/path/to/mcp-server",
  "args": ["--workspace", "/approved/workspace"],
  "cwd": "/approved/workspace",
  "env": {"API_TOKEN": "${UPSTREAM_MCP_TOKEN}"},
  "enabled": true
}
```

For a **remote server**, use the following `execute` arguments after obtaining
`schema` for the selected host's `mcp_manage` tool:

```json
{
  "ref": "<mcp_manage call_ref>",
  "args": {
    "action": "upsert",
    "config": {
      "ref": "my-remote",
      "transport": "streamable-http",
      "url": "https://mcp.example.net/mcp",
      "headers": {"Authorization": "Bearer ${UPSTREAM_MCP_TOKEN}"},
      "enabled": true
    }
  }
}
```

For SSE, change `transport` to `sse` and use the server's SSE URL. For stdio,
substitute the stdio config above. These are templates, not preinstalled services.

Choose a unique child `ref` after inspecting `list`. **`upsert` replaces the
whole definition for that ref; it is not a partial patch.** For an existing
server, inspect `config` and preserve all fields using the authorized protected
source. Returned secret values may be redacted: never save a redaction marker
back as a credential. If the complete configuration cannot be preserved, stop
that update rather than replacing it with an incomplete definition.

`upsert` saves persistent desired state and closes an existing child session when the definition changes. An identical definition preserves that session.
Stdio starts lazily on discovery/call; `enable` alone does not prove it started.
See the [native child-client contract](go-shellmcp/README.md#local-stdio-mcp).

## 4. Verify schema and execute a harmless call

Read the exact `mcp_tools` and `mcp_call` schemas before their first use.
Reuse `context` from step 1; each explicit execution below carries it.

```javascript
execute({target: "shell:<host>", tool: "mcp_manage", context: "<context>",
         args: {action: "status", ref: "my-remote"}})
schema({target: "shell:<host>", tool: "mcp_tools", detail: "full", context: "<context>"})
execute({ref: "<mcp_tools call_ref>", args: {ref: "my-remote"}})
schema({target: "shell:<host>", tool: "mcp_call", detail: "full", context: "<context>"})
execute({ref: "<mcp_call call_ref>",
         args: {ref: "my-remote", name: "<actual read-only tool>", arguments: {}}})
```

`mcp_tools` performs the child's real `tools/list`. Select an actual harmless
read-only operation (for example a metadata lookup), fill `arguments` from its
returned `inputSchema`, and verify the expected data in the final child result.
`{}` is appropriate only when that tool requires no inputs. There is no universal
`ping` tool; do not invent one. Avoid sends, purchases or other writes as probes.
If the server has no harmless operation, report that verification gap.

If a call returns a running `job_id`, poll `job({id: "<job_id>"})` until it
finishes. Use `expand({id: "<operation_id>"})` for saved details/continuations.
Check nested `isError` and tool output as well as Hub status: HTTP 200 or
`completed` can still contain an upstream error. Preserve job/operation IDs;
a timeout or missing response is not permission to replay an accepted call.

For an authorized HTTP/Actions client, the equivalent API routes are
`POST /mcp-relay/tools` (schema), `POST /mcp-relay/call` (execute), and
`GET /mcp-relay/job/<job_id>` (poll). The POST bodies are the same argument
objects used above; send the managed client credential as
`Authorization: Bearer <client-credential>` and retained context as
`X-GPTAdmin-Context: <context>` when not using a context-bearing `call_ref`.
Use the authenticated parent API; direct ShellMCP service credentials are not
needed. See [relay API source](go-hub/internal/hub/server.go).

## 5. Profiles and the consumer connection

The authenticated connection selects the effective profile. It can restrict
targets, tools, read-only access, write budgets and required approvals. Use an
authorized provisioning connection for install/upsert; follow the Hub approval
flow if requested. Missing targets/tools and permission denials are boundaries,
not invitations to switch to admin credentials or a direct upstream URL.

After registration, rediscover. When projected by the host, the child appears
as `mcp:shell:<host>:<ref>`; use the **returned** ID. Bind the intended consumer's
profile to that child and the required tools using the authorized admin flow,
then verify discovery → schema → harmless execution through that consumer's
actual connection. An admin-only success does not prove consumer access.
A scoped consumer need not receive `shell_exec` or `mcp_manage` permission.

A definition's optional `tool_allowlist` limits the exposed child tools. Personal
credentials may also be fenced with `owner_profile_id`; such a child requires
its exact owner profile and a managed child connection. Use its discovered child
target and let the Hub manage connection metadata; do not invent internal
`_connection_*` fields or change ownership to bypass a denial.

## Troubleshooting

| Symptom | Check / next action |
|---|---|
| Parent connects, child absent | Distinguish host enrollment/status, registered child, Hub projection and profile visibility. Re-run discovery after registration; inspect the selected host's `list`/`status` if permitted. |
| `instructions_required`, `executed: false` | This attempt did not start. Read the returned instructions, retain the new context, then retry with it or a fresh exact schema. |
| `schema_reference_unavailable` | Obtain a fresh exact schema/call_ref after reconnect, expiry or Hub restart. For an unknown execution outcome, inspect its job/result first. |
| Write awaiting approval / budget exhausted | Complete the returned approval flow or respect the profile's budget. Do not retry through a broader connection. |
| Child 401/403 | Check upstream auth separately from Hub OAuth: correct endpoint/header, credential scope/expiry and variable availability in ShellMCP's protected environment. Do not dump the environment. |
| Executable not found / child exits | Check installation, absolute path, service PATH, `cwd`, runtime account and bounded/redacted child stderr. A successful interactive-shell install is not proof that the service can launch it. |
| HTTP/SSE handshake fails | Check the selected host's DNS/TLS/network, exact MCP endpoint and transport; an ordinary HTTP health response is not an MCP handshake. |
| No tools / tool rejected | Check `enabled`, actual `tools/list`, `tool_allowlist`, profile tool restrictions and personal-owner binding. Re-read the schema after changes. |
| Need a restart | `mcp_manage` action `restart` is stdio-only. A lifecycle change can close active sessions; inspect ownership and outstanding jobs before changing a shared child. |

## Local CLI alternative (operator on the target host)

The CLI detects the installed topology. On a unified GPTAdmin Node it uses the
same owner-authenticated Hub control API as MCP, bound to the local executor
reported by that Node. It does not create a second ShellMCP service, rewrite a
legacy registry, or restart the Hub.

```bash
sudo gptadmin --system mcp add --url https://mcp.example.net/mcp --install my-remote
sudo gptadmin --system mcp status my-remote
sudo gptadmin --system mcp cat my-remote
sudo gptadmin --system mcp install my-remote
sudo gptadmin --system mcp remove my-remote
```

On unified Node, `--url` registers native Streamable HTTP. A local stdio child
uses `mcp add NAME -- /absolute/server ARG...`. Native framing is negotiated by the child client; the legacy `--stdio-format` option is rejected. Registration saves desired state;
`install NAME` enables an existing native definition, and stdio starts lazily.
`status`, `cat`, and `render` read the native API and do not write configuration.
`edit` refuses to open a separate registry on unified Node.

For an upstream that requires headers, use a protected file already provisioned
by the operator, or a reference from the authenticated owner's secret vault.
Do not place a token value in arguments or shell history.

```bash
sudo gptadmin --system mcp add --url https://mcp.example.net/mcp \
  --header-file "$HOME/.config/private-mcp/headers" \
  --owner-profile <existing-owner-profile-id> --install private-remote
sudo gptadmin --system mcp add --url https://mcp.example.net/mcp \
  --bearer-secret <opaque-secret-ref> \
  --owner-profile <existing-owner-profile-id> --install private-remote
```

The header file uses one `Header: value` line per header. It must be a regular
file, owned by the invoking operator (or the user invoking sudo), mode `0600`,
with no final symlink or additional hard links. Values stay out of CLI output.
`--header-secret Header=REF` supplies the exact secret value; `--bearer-secret REF`
adds the `Bearer ` prefix through the vault's structured secret contract.
The reference must belong to the same authenticated owner as the CLI's Node
credential. A pending, expired, unknown or differently owned reference fails
closed. Do not copy secret values between profiles to work around that failure.

Credential-bearing remote definitions require an explicit existing
`--owner-profile`, or retain the existing child's owner during replacement.
This prevents a new private upstream from becoming a shared child by default.
Definition maintenance does not grant tool execution: verify the child using
its actual owner profile and managed connection as described above.

Native conditional `mcp add` and `mcp remove` require the installed Node's
`mcp_manage` schema to expose `expected_revision` as a string. If the CLI
reports missing conditional-write capability, update the installed Node runtime
and CLI together before changing child definitions. Read-only `status` and
`cat` remain available on older runtimes. The CLI does not fall back to an
unconditional write.

The CLI obtains a child `config_revision` before replacement/removal and sends
`expected_revision` to the canonical writer. Creation uses `absent`, so a
concurrent create cannot overwrite another operator's definition. `--force`
permits an intentional replacement at the observed revision; it does not skip
CAS. Existing settings such as the tool allowlist are preserved, and redacted
literal credentials must be resupplied from a protected source. A child created
through protected-header management exposes only `has_protected_headers`;
same-URL metadata changes preserve its hidden credential. Ordinary CLI header
replacement, URL changes, or a switch to OAuth for that child are refused: use
its protected-header management flow. Moving any existing child to a different
origin cannot inherit old headers or OAuth authorization; use explicit new
authentication or a separately authorized child. An identical definition does
not close the existing child session.

The owner API connection stays on the installed loopback listener. It never
follows redirects or falls back to another credential/registry. A rejected or
unconfirmed operation is reported as a failure; an accepted pending operation
retains its task receipt instead of being resubmitted. Upstream transport and
redirect protections are enforced by the native child client. Prefer HTTPS, or
an explicitly protected private network path, for upstream bearer credentials.

Standalone ShellMCP keeps its existing CLI behavior: the helper writes
`/etc/gptadmin/mcp.json`, generates the aggregate Go ShellMCP supervisor config
at `/etc/gptadmin/mcp-supervisor.json`, and `mcp install` restarts that standalone
supervisor. Its legacy `--url` shortcut still uses the stdio bridge.
Do not mix standalone registry generation with definitions owned by a different
native writer. The new private HTTP flags require unified Node.

Registration and `status` do not prove upstream acceptance. Complete discovery,
tools/list and a harmless real operation under the intended consumer profile.

## Source references

- [ShellMCP tools, lifecycle and redacted config](go-shellmcp/internal/server/mcp.go)
- [Definition fields, replacement and validation](go-shellmcp/internal/supervisor/supervisor.go)
- [Stdio client and environment expansion](go-shellmcp/internal/mcpclient/client.go)
- [Remote HTTP/SSE client and headers](go-shellmcp/internal/mcpclient/remote.go)
- [Hub relay tools and HTTP API](go-hub/internal/hub/server.go)
- [Instruction context contract](go-hub/internal/hub/instruction_context.go)
- [Personal-child ownership checks](go-hub/internal/hub/connection_owner.go)
- [CLI implementation](cli.py) · [per-server MCP/Actions exposure](docs/MCP_PROXY_RELAY.md)
