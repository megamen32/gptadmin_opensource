# Preferred providers — v1

Use typed APIs when possible and follow the user's explicit instructions first.
Preferences guide tool choice; they neither authorize calls nor revoke existing grants.

| Slot | Default | Before use |
|---|---|---|
| `browser_use` | BezBrowser 0.4.5 | Websites and tabs. Check `browser_status` for a connected extension and the intended browser. |
| `computer_use` | [agent-desktop 1.4.1](../../computer-use-adapter/README.md) | Native application UI. Check `desktop_status` in the intended desktop session. |
| `memory` | Disabled until selected | One replaceable registered MCP provider, for example GrepMesh. Its selection grants no access and never adds filesystem roots. Check its schema, availability and the connection's permissions before use. |
| `secrets` | Built-in | Authorized `secret_request` can reuse a saved value by reference or offer a private input form. Never request a password in chat. |

## Setup

Fresh, unprivileged Linux/macOS `setup --user` installations for both `--role executor`
and `--role node` offer each preference independently (yes by default). Unattended
`--silent` uses `inherit`. For example, `setup --user --silent --role node --tunnel none
--no-computer-use` opts out of desktop preparation. `--no-browser-use` and `--no-secrets`
are independent; `--browser-use`, `--computer-use` and `--secrets` accept a provider
or `inherit`. With the official Bash bootstrap, set `GPTADMIN_SLOT_BROWSER_USE`,
`GPTADMIN_SLOT_COMPUTER_USE` or `GPTADMIN_SLOT_SECRETS` to `disabled` to opt out.
Choices persist in the installation's private environment file. An ordinary update
does not provision companions, even when a legacy installation has no choices.

BezBrowser requires Git, Node.js 22.13+, npm, access to GitHub and the npm registry,
and a working user service manager. Setup fetches the pinned upstream revision,
uses its installer, and registers the resulting stdio child. The user must load the
printed extension path into the intended browser. Desktop preparation verifies the
platform archive. Polling Client installs with new children enable catalog heartbeats
(`HB_INTERVAL_S`, initially 30 seconds). The desktop adapter
registers `agent-desktop mcp`. Desktop permissions belong to
the OS user. No browser profile or permission is modified by setup. A missing
prerequisite leaves that provider unavailable. Existing registries are preserved;
use the existing MCP manager for manual registration. System installs do not launch
desktop companions as root. The Windows wizard records preferences on its own
page; unattended wizard switches are `/NOBROWSERUSE`, `/NOCOMPUTERUSE`,
`/NOSECRETS`. PowerShell accepts `-NoBrowserUse`, `-NoComputerUse` and
`-NoSecrets`. Only a fresh, non-elevated Windows user installation can prepare
the desktop adapter. Windows requires an existing browser integration; the
upstream automatic user-service installer supports Linux and macOS.
`--stage-only` is for isolated fresh user package inspection; it does not start services.

## Hub settings and discovery

Read `settings_get` and use the existing authorized `settings_set` writer with the
current revision. Preserve other entries when replacing `preferred_slots`. Example:

```json
{"preferred_slots":{"defaults":{"browser_use":"bezbrowser","computer_use":"disabled","secrets":"builtin"},"shell:workstation":{"browser_use":"inherit","computer_use":"agent-desktop","secrets":"windows-hello"}}}
```

A local installer opt-out wins. Next come the explicit machine override, local
provider choice, global default and finally the built-in defaults. `inherit` skips
that level. Disabling a preference does not uninstall software or change grants.
On Windows, `edge-autofill` means a human selects a saved login in Edge;
`windows-credential-manager` means the human manages OS credentials;
`windows-hello` means human verification or a passkey prompt. None is a
programmatic vault or a way to retrieve stored passwords.

Use `discover({query:"slots"})` or `await mcp.discover("slots")` for online,
visible machines. `disabled`, `unavailable`, `permission_required` and
`human_required` are not callable. `not_probed` identifies a registered lazy
stdio child: use the returned schema lookup to discover its actual tools.
`protocol_ready` confirms the status tool
was listed, not that the desktop or browser is usable. Read the returned schema,
then use authorized `exec` with the returned target, for example
`return await mcp.call(target,"browser_status",{})`. Stop if the required
session or permission is missing. Never infer access from the provider name.
