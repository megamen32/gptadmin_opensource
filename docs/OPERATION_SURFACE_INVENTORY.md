# Operation surface inventory and migration

## Checked operation matrix

[Operation rows](operation-surfaces.tsv) are the review surface for the topic
integrated with OAuth registration status and native slot choices. The three
provider choices and their negative flags are inputs to `setup`, not separate
Node operations. From a clean Linux checkout with Go, Python, pytest and
user/mount namespaces, run:

```sh
python3 -m pytest -q tests/test_operation_inventory.py tests/test_live_acceptance.py::test_instruction_get_registry_and_three_real_consumers
```

To propose a new snapshot, run `RECORD_OPERATION_INVENTORY=1 python3 -m pytest -q tests/test_operation_inventory.py::test_operation_inventory`,
review the TSV diff and rerun the ordinary command **without** the variable.
Recording is not acceptance. Tests build local binaries, use a disposable
loopback Hub and synthetic profiles; no installed Node or production child is
queried. Do not mix a snapshot from another revision with these results.

Read a row by **surface + scope + operation**. The last column joins related
rows across transports. `related` identifies a comparison family only; `partial`
has known semantic differences. `no verified counterpart` records an evidence
gap, not a proof of absence. A handler, a shell command, a disabled writer or
an unavailable stub does not establish parity. `pair` marks a shared business
path established in source; `verified` requires a three-consumer test.

### Semantic joins (independent of surface counts)

The unit here is a caller's intent, object scope and result, not a row. At
`1fb95236` named read was a tested triple; list was an HTTP/MCP pair with a
missing Linux CLI adapter. The follow-up closes that gap. Both reads use
`instruction_tools.go` → authenticated `named_instruction_sets.go` →
`operation_registry.go`. The Node CLI uses its local owner token on loopback.

| Verified intent | Linux `node instruction-set` | HTTP GET under `/admin/api/instruction-sets` | Hub `instruction_sets` | Result |
|---|---|---|---|---|
| Read one named set | `show --name INSTANCE --set-id ID` | `/{id}` | `get` with non-default ID | Same fields and exact revision (HTTP ETag) |
| Enumerate all sets | `list --name INSTANCE` | collection, no trailing slash | `list` | Same ordered full records including default; no per-item ETag promise |

The same isolated fixture first returned identical lists over HTTP and MCP
while the real CLI rejected `list` as an invalid choice. After migration all
three returned the same list and rejected invalid credentials. `get` alone
does not grant `list`; `show` and `append` still require a non-default ID.
The macOS parser has none of these commands.

**Source-matched pairs, not three-consumer acceptance.** Paths below are
relative to `/admin/api/`. Each mapping preserves its existing role and
action gates; the MCP adapter can add a receipt or project an ETag.

| Intent | HTTP | Other consumer | Evidence and scope |
|---|---|---|---|
| Read default | GET `instruction-sets/default` | MCP `instruction_sets get`, default ID | `instruction_tools.go`; not named CLI show |
| Replace default or named content | PUT `instruction-sets/{id}` | MCP `instruction_sets update` | Same handler per ID, exact ETag; CLI append is read/modify/verify, not replacement |
| List / read one profile | GET `access-profiles` / `access-profiles/{id}` | MCP `access_profiles list` / `get` | `access_tools.go`; `tool_tree` separately selects `?tool_tree=1` |
| Create / update profile | PUT `access-profiles/{id}` | MCP `access_profiles create` / `update` | Same writer, distinct preconditions (`*` vs supplied revision) |
| Plan / apply tree | POST / PUT `access-profile-trees/{id}` | MCP `access_profiles plan_tree` / `apply_tree` | Plan is not permission to apply |
| Bind / unbind | PUT / DELETE `client-bindings/{id}` | MCP `access_clients bind` / `unbind` | `access_client_tools.go`; confirmation and revision checks |
| Read operation history | GET `operations` | MCP `operations` | Same pagination (`limit`, `offset`) and owner handler |
| Read access or recover receipt | GET `client-access/{id}` | CLI `node client-access show` | `cmd_client_access`; `--request-key` selects receipt, not current state |

**Gaps:** no MCP named-set DELETE, no Node updater API/tool, no equivalent
MCP revisioned connection undo. **Uncertain:** local `status` vs Hub overview,
`doctor` vs `diagnose`, local child configuration vs caller-filtered discovery,
and control settings vs Hub settings need same-target result tests. Alias
spellings, optional mounts and tool visibility do not resolve these questions.

| Denominator in this snapshot | Rows | Without a recorded comparison or publication link |
|---|---:|---:|
| CLI: legacy including guided add / Linux Node / macOS Node | 65 + 24 + 7 | 53 |
| HTTP: Hub / Cloud OS / Node Unix diagnostics / executor / exit selector / relay | 233 + 13 + 6 + 17 + 3 + 4 | 194 |
| MCP: root / Hub / control / executor / ACL / optional proxy / optional webhooks / child observations | 14 + 54 + 7 + 48 + 19 + 10 + 5 + 3 | 86 |

The 568 distinct keys include 19 published OpenAPI operations, 7 catalog
sections, 8 child-search limits and 2 registry entries in addition to those
rows. Of the 276 HTTP rows, 39 have no explicit handler verb guard (`*`).
Do not add rows across surfaces to estimate unique business operations.
The Hub package timeout left a zero-byte log: the external 600-second cutoff
sent SIGTERM before any Go timeout report. No individual test can be blamed
from this evidence. The focused gate uses verbose names and an internal Go
timeout before the outer deadline; it does not certify the full suite.

* CLI: `|` folds aliases or choices, `!` is parser-required, `?` optional,
  `...` remainder. `config-shell` and `config-shellmcp` are whole-command
  aliases. Guided URL/stdio add precedes the native named form. Parser
  construction stops before command dispatch; macOS is parser-only. The
  local operator selects the installation; flags selecting a host or Hub do
  not transfer local rights. Service lifecycle, package installation, backups,
  launchd/systemd and local configuration have no proven remote substitute.
* HTTP: source registrations include constants, verb-qualified patterns and
  Cloud OS's separate router. A trailing slash denotes a subtree, not a
  runnable example. `*` means no explicit verb guard found at this handler,
  **not** unrestricted access; delegated services, upgrades and static files
  can impose further limits. OPTIONS/HEAD are transport rows. Registration
  wrappers identify control, executor, artifact or browser gates. Bare handlers
  require inspection of the named function and enclosing middleware; they
  are not automatically public. Identical handlers can branch on the URL.
  OpenAPI rows must resolve to a Hub registration, including path parameters.
  Body fingerprints detect edits to the selected handler, not all transitive
  callees. This is a source contract check, not an HTTP mutation sweep.
* MCP: root is `tools/list`; after `discover`, Hub and control are independent
  `schema(detail=full)` calls, and catalog sections come from Code Mode.
  The executor rows compare its native definitions with filesystem ACL mode.
  Optional virtual catalogs are definitions, disabled by default. Rows expand
  action enums, record required fields and declared bounds, and fingerprint
  full input schemas. Runtime policy, revision, owner, transport budgets and
  filesystem checks can further restrict a call. An advertised tool is not an
  execution grant. `ro` and `exec` compose calls; retired `execute` is not a
  second grant. `job` and `expand` recover authorized results.

### Dynamic denominator

Count observations per target and profile, never all possible third-party
tools. The same completed child schema yields `inspect` for the reader and
`inspect` plus `edit` for the editor. The discovery gate also requires actual
PASS records for the named Go scenarios in `tests/test_operation_inventory.py`:

* `child_schema_direct_test.go`: peer `mcp:shell:peer:sample` advertises
  `hello`; cold/warm search observes `read_sapphire`; embedded execution
  observes `local_tool`. A denied target is not queried. Cold failure is
  incomplete, not an empty catalog (`search_catalog_stale_test.go`).
* `generic_root_tools_test.go`: selected `mcp:shell:dom:dombrowser/browser_plain`
  appears via `root_` plus the first 16 SHA-256 bytes of target, NUL and tool
  in hex. Wrong target, tool or read-only profile hides it. Action `read`
  routes to the source; `delete` is denied even through the alias.
* `child_schema_test.go`, `access_tool_rules_test.go`, `control_catalog_test.go`
  and `code_mode_test.go`: a parent grant alone cannot read a child's receipt;
  owner data, actions and business calls remain filtered behind facades.

## Historical baseline

Baseline: commit `78b256973124f5e345a09a7498e1904ce765446d`. The primary
checkout has subsequently advanced, so do not mix its counts with this snapshot.
These counts are **not parity percentages**: parser leaves, route patterns and
tools have different cardinalities, and a tool can contain many actions.

## Reproducible inventory

* `python3 cli.py --help` and `python3 cli.py node --help` print the actual
  commands. Run `python3 cli.py <path> --help` for flags, choices and inherited
  arguments; aliases and dispatch logic are in `cli.py:8920` and `:8945`.
  Traversing the constructed argparse trees, deduplicating aliases and replacing
  the Node placeholder with its tree, yields **75 leaf parser paths**, including
  **17 Node paths**, and **199 leaf flag spellings** excluding inherited and
  help flags. A leaf with positional action choices is not one operation.
* `rg -n 'mux.Handle(Func)?\(' go-hub/internal/hub/server.go` enumerates the
  registrations. On this baseline **157 literal patterns** are present: 77
  `/admin...`, 19 `/mcp...`, 61 other. This count excludes variable patterns,
  nested routers and downstream child services. **89** registrations use
  `requireCtl`, **2** use `requireShell`; the other 66 are not necessarily
  public, because many authenticate inside the handler. Determine methods from
  each handler, not from the registration.
* The embedded/external ShellMCP server has another **15 literal HTTP route
  registrations** in `go-shellmcp/internal/server/server.go:580–594`:
  `/version`, `/system/info`, `/system/health`, `/metrics`, `/capabilities`,
  `/mcp`, `/mcp/oauth/callback`, `/exec`, `/exec/live`, `/exec/stream`,
  `/exec/callback`, `/jobs`, `/jobs/`, `/file`, `/capabilities/mcp/`. All
  except version and the OAuth callback use the server's `authed` wrapper.
  The separate proxy relay registers **four** paths in
  `go-proxyrelay/internal/relay/server.go:122–125`: two stream roles,
  `/v1/control/revoke`, and `/metrics`. These are additional service surfaces,
  not 19 more Hub API operations; their own handlers define methods and auth.
* `public/openapi.yaml` describes **19 method/path operations**, not the whole
  157-pattern server surface. It is the compact relay/Actions contract, not a
  complete admin or OAuth specification.
* An isolated Hub built from primary checkout `7a0791d4` with an administrator credential returned **10 MCP root
  facade tools**, **33 `hub` tools** and **7 `control:hub` tools** using
  `tools/list` and `schema`. These counts are conditional on the authenticated
  profile, runtime, target and registered children; this is a runtime cross-check,
  not a count guaranteed for the pinned commit. `search`, `schema`, `ro`
  and `exec` discover/compose calls; they do not confer the child operation's
  authorization. No finite static count represents dynamic child MCP tools.
* `go test ./internal/hub -run '^(TestControlCatalogRestrictedProfileDoesNotExposeHubOrOtherOwnerValues|TestAccessProfileToolRulesDenyUnnamedBusinessCallsButKeepFacades|TestCodeModeDeniedByAccessProfile|TestInstructionSetToolAuthorization|TestOAuthConsentFlowPasswordRightsRedirect|TestOAuthReconnectRefreshAuthorization)$' -count=1`
  exercises existing authorization and consent boundaries in isolated fixtures.

### CLI leaf paths

Each item below is prefixed with `gptadmin`; braces denote individual leaf
paths, not interchangeable operations. Positional choices and flags require
the corresponding `--help`. These names alone do not establish cross-surface
equivalence.

* `version`, `doctor`, `backup {create,verify,restore}`, `setup`, `update`,
  `security {profile,bearer}`, `auto-update`, `config shellmcp`, `urls`.
* `status`, `start`, `stop`, `restart`, `instructions {show,path,set-file}`,
  `hub {status,start,stop,restart}`, `shell status`, `shellmcp status`, `enable`,
  `disable`, `logs`, `tokens`, `issue-token`, `auth-diagnose`, `connect-mcp`.
* `notice-place {status,install}`, `rotate`, `port`, `set-url`, `indicator`,
  `tunnel {status,logs,enable,disable}`, `uninstall`.
* `mcp {list,token,connect,catalog,extension-validate,add,remove,edit,cat,import,export,sync,render,install,status}`.
* `node {install,status,client-access,instruction-set,ui-publish,socket-prepare,update,rollback,uninstall,join,autoupdate}`,
  `node shellmcp {status,update,rollback}`,
  `node proxy-route {status,install}`, `node grant issue`.

Known aliases include `autoupdate` for legacy `auto-update`, `token` for
`issue-token`, `mcp-connect` for `connect-mcp`, and legacy hidden
`config-shell`/`config-shellmcp`. These do not make legacy and Node update
operations equivalent.

### Runtime MCP schema cross-check

A second isolated administrator fixture built from the later primary checkout
`ff583b11` reported the following **33 Hub tool definitions**. This list is a
snapshot, not a guarantee about another identity, Node, child or revision:

* `publish_port`, `discover`, `search`, `schema`, `resource_receipt`, `pending`,
  `approve_pending_server`, `fleetExec`, `fleet_transfer`, `status`, `diagnose`.
* `file_share` actions `create`, `download_url`, `upload_url`, `list`, `revoke`;
  `expose_service` actions `create`, `list`, `revoke`.
* `settings_schema`, `settings_get`, `settings_set`, `settings_history`,
  `settings_rollback`, `stale_cleanup_preview`, `stale_cleanup_run`,
  `agent_policy_get`, `agent_policy_set`, `agent_tombstones`.
* `access_profiles` actions `list`, `get`, `create`, `update`, `plan_tree`,
  `apply_tree`, `tool_tree`; `instruction_sets` actions `list`, `get`, `update`;
  `access_clients` actions `list`, `issue`, `bind`, `unbind`, `revoke`, `token`,
  `set_role`, `whoami`; plus `operations`, `secret_request`, `secret_status`.
* `ro`, `exec`, `job`, `expand`. These are composition or result facades,
  not blanket grants to the operations reachable through them.

The seven `control:hub` tools in that fixture were `settings_schema`,
`settings_get`, `settings_set`, `settings_history`, `settings_rollback`,
`diagnose` and `control_catalog`. Their schemas and actions must be fetched
again for each actual caller and target. An absent child or denied tool cannot
be counted as a product-wide missing capability without checking its owner.

ShellMCP also defines local tools in `go-shellmcp/internal/server/mcp.go`,
including `mcp_manage`, `mcp_tools`, `mcp_call`, `mcp_request`,
`mcp_connection_close`, `system_inspect`, `file_editor`, `shell_exec`,
`file_checkpoint`, `file_backup`, `tasks`, `system_info`, and
`system_resource_summary`. These are executor tools and child routing, not
Hub operation aliases; actual availability and child tools vary with the node,
profile, configuration and connection.

### Published OpenAPI method/path pairs

* `GET /connect.json`, `GET /mcp-relay/servers`, `POST /mcp-relay/expand`,
  `POST /mcp-relay/tools`, `POST /mcp-relay/call`, `GET /mcp-relay/job/{job_id}`.
* `POST /webhooks/v1/{route}`, `GET /webhook-jobs/{job_id}`,
  `GET /admin/api/webhook-jobs/{job_id}`, `GET /webhook-routes`,
  `POST /webhook-routes`, `PUT /webhook-routes/{route}`,
  `DELETE /webhook-routes/{route}`.
* `POST /proxy-control/v1/request`, `POST /proxy-control/v1/approve`,
  `POST /proxy-control/v1/issue`, `POST /proxy-control/v1/open`,
  `GET /proxy-control/v1/status`, `POST /proxy-control/v1/revoke`.

Registered aliases include `/mcp-relay/list_mcp_servers` for `/servers`,
`/mcp-relay/list_mcp_tools` for `/tools`, and `/mcp-relay/call_mcp_tool`
for `/call`; see the actual registrations and handlers for method validation.

## Operation-level evidence and gaps

| Operation | CLI | HTTP | MCP | Scope and semantic differences |
|---|---|---|---|---|
| Read named instruction set | `node instruction-set show --name ... --set-id ...` | `GET /admin/api/instruction-sets/{id}` | `instruction_sets(action=get,id=...)` | CLI is local-root and uses an installed owner credential over loopback. MCP calls the same HTTP handler; read returns identity, content and ETag. CLI excludes the default set. |
| Append named instruction | `node instruction-set append ... --text ... --yes` | `PUT /admin/api/instruction-sets/{id}` | `instruction_sets(action=update,etag=...,content=...)` | Partial: CLI appends and verifies; API/MCP replace the whole content and require exact ETag. They are not the same operation. |
| Inspect/change OAuth connection access | `node client-access show/assign/undo` | `GET/PUT /admin/api/client-access/{id}` | `access_clients` list/bind/unbind and `access_profiles` | Partial: atomic access revisions, request keys, receipts and undo are not equivalent to ordinary MCP bind/unbind. OAuth consent remains a separate explicit, password-verified flow. |
| OAuth consent/token | browser, `/authorize` / `/token` aliases | `/oauth/authorize`, `/oauth/token`, discovery under `/.well-known/` | uses resulting authorized MCP connection | Not a CLI or MCP alias for consent: user choice, PKCE, scopes, delegation and profile revision remain mandatory. |
| Node autoupdate status/enable/disable/run | `node autoupdate {status,enable,disable,run}` | no equivalent Node API in baseline | no equivalent Node tool in baseline | Local root operator; fixed systemd schedule. Internal helper `--check` and `--reconcile-only` are not public operations. An unavailable stub is **not** parity. |
| Legacy manual update | `update`, `auto-update` | `POST /admin/api/update` | no matching Node updater operation | Separate legacy launcher and state; do not equate it with Node autoupdate. |
| Hub settings | no matching generic operation established | `/admin/api/settings`, `/history`, `/rollback` | `settings_schema/get/set/history/rollback`; `control_catalog` | Dynamic typed registry and revisioned state; read versus mutation and profile permissions differ. |
| MCP target/tool discovery | `mcp list`, `mcp catalog`, `mcp status` | `/mcp-relay/servers`, `/tools`, `/call`, `/job/{id}` | root `discover`, `search`, `schema`, `exec`, `ro`, `job`, `expand` | Partial: local CLI inventory, target schema and caller-filtered dynamic child discovery have different scopes and outputs. |

The table explains key joins in the generated matrix. Raw shell access is not
an operation mapping or an authority grant.

## Approved architecture and migration

Use **CLI / Web API / MCP → typed operation registry → existing authorization →
pure decision → effect executor → typed result**. An entry identifies the
business operation, input/result schemas, effect, scope and existing surface
adapters. Reuse existing tool schemas, settings definitions, ACL checks and
handlers; do not create a second writer or promote local root authority to a
remote credential. Catalog visibility is filtered per target and caller.

The first vertical is named-instruction read: existing CLI and MCP both reach
the authenticated HTTP handler, which uses the registered executor and existing
snapshot. Its real-process parity test creates an isolated fixture, compares
Web, MCP and the real CLI result and ETag, and runs the CLI in an isolated
user/mount namespace. Existing denial tests remain mandatory. The test belongs
to the ordinary `tests/` suite; missing namespace support fails rather than
silently certifying parity.

Migrate next by independently mapping operation IDs and actual behavior for
OAuth connection access, Node maintenance/update, settings, discovery and the
remaining CLI and HTTP actions. For each entry require black-box consumer tests,
unauthorized/other-machine denial, equivalent effects and typed errors, and a
drift check against CLI help, registered routes and caller-filtered MCP schema.
Unsupported surfaces remain explicitly marked unsupported, never successful.
Existing aliases and consent, revision, receipt, data-retention and operator
boundaries must survive migration.
