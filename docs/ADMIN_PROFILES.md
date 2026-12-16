# Admin Profiles

An admin profile is the user-facing unit that connects instructions, access
policy, MCP capabilities and clients. It must remain easy to start with while
keeping each part independently configurable.

## Profile contract

A persisted profile will contain:

- a stable profile ID and display name;
- a versioned instruction-set reference;
- an access mode and allowed MCP targets/tools;
- an approval mode (`read_only`, `ask_before_write` or
  `bounded_autonomous`);
- client bindings;
- zero or more external workspace references.

The Hub provides a versioned `default` instruction set plus named instruction
sets through the authenticated `/admin/api/instruction-sets` CRUD surface.
Profiles may reference an existing named set; unknown references are rejected
and an instruction set cannot be deleted while a profile uses it. Updates to a
selected set affect subsequent MCP initialization and the startup resource
without restarting Hub. Instruction text remains guidance only: permissions,
approvals and authentication are authoritative.

## Stable target bindings and existing profiles

On a profile write, Hub records a `target_identities` binding for each eligible
target referenced by `allowed_targets`, `tool_rules[].target`, or
`workspace_refs[].shell_target`. The target must resolve unambiguously to an
approved executor with both a persisted `server_id` and key fingerprint. The
binding is a domain-prefixed **full SHA-256 digest**, not the shortened public
alias. Existing bindings for retained target labels are preserved. Wildcards and
targets without a resolvable approved identity are not identity-bound.

For an authenticated request, Hub resolves bound labels to the unique current
canonical target for the same approved identity. The saved labels, client
bindings and policy fields remain unchanged; the request copy is resolved before
policy checks. A renamed executor with the same identity can therefore retain
its grants. A missing or ambiguous match is removed from the request's resolved
`allowed_targets`; a replacement key does not inherit the old binding. Legacy labels without a
binding keep their existing name-based behavior; they have not gained identity
protection merely because the Hub was upgraded.

To upgrade an existing profile without changing its policy:

1. While each intended legacy target still resolves to its approved executor,
   read `GET /admin/api/access-profiles/<profile-id>` and retain its `ETag`.
2. Send `PUT` to the same path with that exact `ETag` in `If-Match` and all
   writable profile fields from the GET unchanged: `id`, `name`,
   `instruction_set_id`, `access_mode`, `approval_mode`, `allowed_targets`,
   `allowed_tools`, `tool_rules`, `read_roots`, `write_roots`, and
   `workspace_refs` as present. PUT replaces the profile representation; do not
   omit existing policy fields. `target_identities`, `version`, and `updated_at`
   are node-managed response fields, not writable policy inputs.
3. Read the profile back and inspect its `target_identities` and policy. The
   version and ETag advance even for an otherwise unchanged PUT. A `412` means
   the profile changed: GET the current version and reassess before retrying;
   a missing `If-Match` returns `428`. `If-Match: *` is for creation, not an
   unconditional update of an existing profile.

Do not guess a vanished legacy hostname or assign it to a newly discovered
device. If the old name no longer resolves to the approved identity, the write
cannot infer the intended binding; leave it unresolved and investigate through
the normal administration process. Do not directly edit the registry,
auth-continuity state, or generated identity bindings to perform this upgrade.

## Full-profile typed inspection

An authenticated owner with full execution and no explicit filesystem restrictions
receives typed inspection automatically, including after OAuth reconnect without
a profile. The Hub checks the live owner record again at execution. A full
execution scope alone is not an owner role. Explicit folders and read-only
limits take precedence. File transfers retain their separate executor policy.

An authenticated owner can set `inspect_all_files: true` via the profile PUT
API or `access_profiles` MCP tool for non-owner connections. Use a dedicated `full` profile without
`read_roots` or `write_roots`, then bind the exact intended connections from
the owner session. An omitted flag preserves the current setting on update;
set `false` with the current ETag to roll back to executor inspection roots.
Delegated MCP administrators can use an authorized grant and still manage
ordinary profiles; granting this opt-in requires the owner browser or CTL
control session.

The grant applies only to `system_inspect` on admitted shell/file targets of
approved, identity-pinned executors that advertise `filesystem_acl_version: 2`
and have an executor-bound queue credential. The executor continues to apply
its file type checks, credential-directory denial, symlink checks, output
bounds and redaction. Its own OS permissions still apply. The grant neither
adds write roots nor changes the access rules for shell, file editing,
transfers or MCP management. Read-only credentials keep the node's ordinary
inspection behavior, even when bound to the same profile. Linux and macOS
executors advertise version 2; Windows and legacy shared-key queues do not
support this grant. A wildcard target list includes newly approved, compatible
hosts and cannot pre-queue a full inspection on a pending host.

## Fine-grained tool rules

A profile may narrow its `allowed_targets` and `allowed_tools` further with
`tool_rules`. Rules only narrow: a rule never grants a target or a tool that
the profile does not already allow.

```json
{
  "target": "file:admin-node-100",
  "tool": "file_editor",
  "actions": ["view"],
  "read_only": true
}
```

- `target` and `tool` name one canonical target/tool pair. `*` is accepted as a
  wildcard for either field, and a wildcard pair may not claim `read_only`.
- `actions` restricts the tool to the listed `action` values. A missing action,
  a non-string action and an action outside the list are all refused. A rule
  without `actions` does not restrict the action.
- `read_only` marks the operation as a read. It may only be claimed for
  operations that really are reads: a known write operation (`shell_exec`,
  `mcp_call`, `mcp_request`, `fleetExec`) and a write action of a mixed tool
  (`file_editor` `create`, `file_checkpoint` `restore`, `mcp_manage` `restart`)
  are rejected when a rule claims them safe. The check happens when the profile
  is written, not only when it is used.

When a profile declares rules, a business call that is not named by a rule is
denied. The routing facades `ro`, `exec`, `search`, `schema`, `discover`, `job`
and `expand` keep their own facade permission, and every target/tool resolved
behind them is checked against the rules in turn — so a fine-grained profile
stays usable without becoming unrestricted. The direct `execute` facade is no
longer published to any caller; the checks it used to carry live on the
facades above and on the internal dispatcher.

The same args-aware check applies to every execution path: the JS bridge, the
code-mode facades (`exec`, `ro`), the per-agent MCP endpoint, the
Actions/relay route and the virtual MCP route. A rule is always evaluated
against the canonical target and tool, after aliases and `ref` resolution.

Approval and the bounded-autonomous budget follow the real operation, not the
tool name. Reading `file_editor` with `action=view` does not consume write
budget, and a script container (`exec`, `ro`) never consumes a write approval
for the whole script — every nested operation is checked on its own target,
tool and action.

Search and schema listings publish the restriction with the tool
(`allowed_actions`, `read_only_rule`) instead of hiding a mixed tool, and the
restriction is enforced strictly at call time.

Rules are persisted with the profile, deep-copied on every copy path, and the
profile version is incremented on every update that changes them.

## Network Tunnel capability boundary

The future Network Tunnel is an opt-in capability, not a consequence of
selecting a ShellMCP target. A profile that does not explicitly allow it grants
no network access. When policy enforcement is implemented, a Network Tunnel
allowance must identify the selected `agent_id`, exactly one mode (`lan` or
`internet_egress`), finite target CIDRs and TCP ports, the fixed v1 protocol
set, a finite lease, and finite stream limits. It must require the normal
approval policy before activation.

Profile policy must not expose raw proxy credentials, a generic
`connect(host, port)` permission, or an unrestricted network scope to MCP
clients. `lan` and `internet_egress` have separate approval and audit
boundaries; neither is a fallback for the other. Revoking an applicable
profile permission must revoke the capability and reset its streams when the
Network Tunnel exists. The Hub controller and isolated data-plane vertical
slice now implement the core contract; profile persistence and the semantic
`network-access` MCP facade remain integration work. The normative protocol is
documented in
[`NETWORK_PROXY.md`](./NETWORK_PROXY.md).

## External workspace reference

An infrastructure workspace remains an independent source of truth. GPTAdmin
stores only the information required to select it at execution time:

```json
{
  "machine_id": "<registered-machine>",
  "workspace_path": "<absolute-path-on-that-machine>",
  "startup_document": "AGENTS.md",
  "shell_target": "shell:<registered-machine>"
}
```

When a profile is selected, Hub resolves the registered machine and ShellMCP
target. The MCP client reads the referenced startup document before workspace
actions. The repository itself, its Git credentials and its configuration are
not copied, vendored or added as a submodule to GPTAdmin.

Instance-specific machine IDs and paths are private configuration. Examples in
the public repository stay generic; the public mirror must never receive a
private workspace checkout or its contents.

## Cloud boundary

GPTAdmin Cloud may store device identity, route and health metadata needed to
reach a registered Hub. It does not store external workspace repositories,
their credentials or their instruction files.

## Runtime requirements

- `read_only` profiles reject write-capable tools. `ask_before_write` profiles
  return a short-lived opaque approval request for each write; an operator
  approves or rejects it through the admin API, and an approved request is
  bound to the profile, actor, target, tool and argument digest and consumed
  once. Raw arguments are never stored in or returned by approval metadata.
- Approval requests are intentionally in-memory and expire after five minutes;
  a restart invalidates outstanding requests.
- `bounded_autonomous` is still profile-scoped and allowlist-scoped, and its
  write-capable calls are limited to 32 calls per actor/profile in a five-minute
  window. The response exposes only a retry time and limit, never arguments.
- Profile and workspace-reference updates use version checks to prevent stale
  writes.
- Instruction updates affect subsequent MCP initialization without restarting
  Hub.
- Tool discovery filters capabilities using the selected profile.
- Execution rejects a target or tool that the selected profile does not allow,
  even if a client constructs the call manually.
- Failover Hubs observe the same committed profile version before accepting a
  write.

## Full owner / admin false / access profile denies — выдать полный доступ (runbook)

Symptoms: `whoami` reports `admin false`, a call answers `access profile denies
this facade / this target or tool`, `secret_request` is missing (`unknown tool:
secret_request`), and the Hub tool list shrinks to `discover`, `schema`, `ro`, `exec`,
`job`, `access_clients`. Work top to bottom; the last step is the fix when the admin
API refuses the record.

### Права читаются из хранилища при каждом запросе / rights resolve live, not from the token

- The Hub resolves rights on every request from its live store, not from the
  token issued earlier: `accessProfileBinding` (go-hub/internal/hub/access_profiles.go:1346-1383)
  binds the profile, `requestHasAdminRole` (go-hub/internal/hub/access_admin_roles.go:23-45)
  decides admin. Fixing the store fixes every client without re-issuing tokens.

### Форма записи полного доступа / full-owner record shape

- Connection record (oauth_reconnect.go:612-614): `"role": "owner"`, no
  `profile_id`, no `delegate`, `"onboarded": false`, no `consent_profile_id`.
- Token record: `"role": "owner"` with `profile_id` `"owner-superuser"`.

### Почему admin false после повышения / why admin false after an admin raise

`requestHasAdminRole` returns false whenever the record it reads is `onboarded`
or revoked. So `admin false` after a raise means one of:

- the raise touched a different record than the one the request reads — a
  registration entry instead of the `oauth-connection-…` record (or the reverse);
- the `oauth-connection-…` record itself is still `onboarded` — an onboarded
  connection can never read admin.

### Какие админ-операции есть и что они отклоняют / admin operations and refusals

- `PUT /admin/api/client-access/{id}` — levels `owner | worker | readonly | custom`;
  requires `binding_revision` + `confirm` + `request_key` (go-hub/internal/hub/client_access.go:405-435).
  Refuses an onboarded OAuth connection with `409 reconnect_required`.
- `PUT /admin/api/client-roles/{id}` / `PUT /admin/api/client-bindings/{id}` — role and
  binding changes for records that are not refused. The owner-confirmed reconnect flow is
  the sanctioned path that rewrites an onboarded connection record into the full-owner shape.
- Readback: `GET /admin/api/client-access/{id}` and
  `GET /admin/api/clients?view=connections` (go-hub/internal/hub/server.go:2134-2190).

### Как найти авторитетное хранилище auth-continuity / find the authoritative store

- Read `auth-continuity/state.json`: fields `writer_id`, `read_only`, `generation`, `slot`.
- The live store is the writer's `auth-continuity/slot-N/oauth_clients_state.json` + `mcp_tokens_state.json`.
- A reader replica is overwritten by replication and does not count; the top-level
  `oauth_clients_state.json` next to `state.json` may be a stale projection. Editing a
  replica or the top-level copy loses the change.

### Прямая правка хранилища auth-continuity / direct store change

1. Take a root-only backup of the whole `auth-continuity/` directory (plus top-level auth JSONs) with checksums.
2. Edit only access fields atomically (`role`, `profile_id`, `delegate`, `onboarded`, `consent_profile_id`,
   revoked/status), keeping token digests and non-access fields byte-identical; create no records.
3. Restart the writer Node normally: `systemctl restart gptadmin-node@<instance>`.
4. Check `/healthz` returns 200 and reader replicas advance `generation` on their own.
5. Read back: `whoami` reports `admin true` with empty `profile_id`, and the Hub
   tool list includes `secret_request`.
6. If anything reads wrong, roll back from the backup atomically and restart again.
