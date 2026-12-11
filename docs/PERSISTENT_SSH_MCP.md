# Persistent SSH devices through ShellMCP

A managed stdio ShellMCP can represent an SSH device in the existing child MCP
catalogue. The native Node owns the child process. Nothing is installed on the
SSH device.

## Durable credentials

Use `mcp_manage upsert` with `config.protected_env`. Values are literal and
write-only: the registry stores an opaque `env_credential` reference, while the
existing OAuth/protected-credential state file stores the values with mode 0600.
This is filesystem-protected storage, not a claim of encryption at rest.

The credential is bound to the ref, owner profile, absolute executable, args,
working directory, OS user, protocol, connection mode, tool allowlist and public
environment. Changing an execution destination requires explicitly replacing or
clearing the credential. Display-name and enablement changes retain it.
Empty collections have the same binding before and after a JSON reload.

Omitting `protected_env` retains the saved credential. To rotate it, submit a
nonempty replacement map. To remove it, submit `clear_protected_env:true`.
Null and empty maps are rejected; an individual empty value is permitted.
A clear and a change to an HTTP transport require two updates: first clear the
valid old stdio definition, then change its transport.

Through GPTAdmin's authenticated facade, an existing secret can be supplied as
`protected_env:{SSH_PASSWORD:{$secret:secretRef}}`; the Hub resolves it for the
authorized owner and redacts the value from task previews and receipts. Do not
put passwords in chat, argv, ordinary `env`, or a checked-in config.

## SSH definition

The installed ShellMCP executable must use `SHELLMCP_TRANSPORT=stdio`.
Configure `SSH_HOST`, `SSH_PORT`, `SSH_USER`, and an existing verified
`SSH_KNOWN_HOSTS_FILE` as literal public environment values. Put `SSH_PASSWORD`
in `protected_env`, or use an existing protected SSH key path.

Give each child its own identity, audit, spool/outbox, backup/checkpoint and MCP
registry paths. Set `HUB_URL` to an empty string, disable queue/heartbeat and
self-repair, and use `SHELLMCP_MODE=webhook` for the local stdio process.
Set the OS `user` explicitly and `SHELL_DEFAULT_USER` to the remote SSH account.
For a command-only SSH device expose `tool_allowlist:["shell_exec"]`; the child
must not advertise the connector host's local file operations as remote files.

Use the native control target's `mcp_tools`, `mcp_call` and
`mcp_manage restart/status/config`. The process is reused between calls.
After a Node restart the stored definition and credential are resolved again,
without resubmitting the password. Missing storage or a changed binding prevents
launch; an SSH initialization error never falls back to local command execution.
The pre-existing gate on separate per-client scoped stdio connections remains
unchanged; this feature uses the ordinary managed child/control path.

Configuration and status expose `has_protected_env`, never the credential ID or
values. Protected child outputs are redacted; startup/protocol failures use
generic errors so child diagnostics cannot disclose credentials.

## Validation

Focused Go tests cover durable reload, mode 0600, literal values, configuration
binding, omitted/rotated/cleared credentials, revision conflicts, staged-record
rollback, close-before-retirement, process reuse and fail-closed startup.

`tests/e2e/persistent_ssh_environment_real.py` is a test driver, not a runtime
dependency. With an explicitly supplied candidate hash and a saved OpenWrt
credential, it executes only `ubus call system board`, checks same-process reuse,
a child restart, a parent restart without resubmitting credentials, redacted
readback, protected-file permissions and credential removal. It uses a fresh
private state directory and never enrolls a host or changes the live Node.
