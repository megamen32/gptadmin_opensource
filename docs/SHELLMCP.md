# Client

> **Deployment roles (2026-11-26).** Standalone Client is the executor-only installation for a managed machine. A Full embeds the same executor and owns its local lifecycle. A separate local Server service plus a standalone Client service is the historical full layout. See [deployment and update acceptance](TOPOLOGY_ROADMAP.md) and [Full architecture](UNIFIED_NODE_ARCHITECTURE.md).

Client is the agent that runs on each target machine. It registers with the
hub, executes commands locally, and returns real output.

Standalone Client is executor-only by construction. The `go-shellmcp/`
binary contains no Server or control-plane code, so a configuration flag cannot
turn it into a manager. If arbitrary shell access with network access is
allowed, isolation from other machines still depends on execution policy and
the operating system.

## What it does

- **Registers** with the Server via a managed device connection
- **Executes** shell commands, file operations, systemd actions
- **Returns** real stdout/stderr (the hub truncates long output to save tokens)
- **Runs** in user-mode by default (no sudo), system-mode when needed
- **Works** on Linux, macOS, Windows

## Implementations

| Impl | Status | Location | When to use |
|------|--------|----------|-------------|
| Go (`go-shellmcp/`) | **Primary (only)** | `go-shellmcp/` | New deployments — faster, single binary |

> **Note.** Legacy Python implementations (`client/shellmcp*.py`) have been
> removed from the source tree. All installations now use the `shellmcp-go` binary.

## Install a managed executor

Full runs Server and Client together. Choose Client to run only the executor. The Unix installer accepts `GPTADMIN_INSTALL_ROLE=client`; its CLI accepts the same role and the URL of the managing Server. The Windows installer accepts `-Role executor`.

For a new user-mode executor, replace the example with your own HTTPS Server URL:

```sh
curl -fsSL https://raw.githubusercontent.com/megamen32/gptadmin_opensource/main/deploy/install.sh | GPTADMIN_INSTALL_SILENT=1 GPTADMIN_INSTALL_MODE=user GPTADMIN_INSTALL_ROLE=client GPTADMIN_SETUP_HUB_URL=https://hub.example bash
```

The Server owner must approve the device before it can run commands. The installer selects a published full release rather than GitHub's `latest` pointer, which may designate a Full-only release. The macOS binaries are not notarized; the device's security policy may block them.

```sh
bezhands setup --user --silent --role client --hub-url https://hub.example
```

Pair the device through the authorized Server connection. Verify its identity, run a permitted operation on that computer and read the result through the normal client. For a host that also accepts clients or routes requests, use the [Full package](NODE_PUBLIC_AUTOUPDATE.md).

### Stage a Full user Full join without activating it

The owner issues a dedicated single-use grant via `POST /admin/api/nodes/grant-user`
with `name` (`shell:NAME`), `local_id` and `local_fingerprint` from the installed
executor's public identity. The writer checks both pins and the exact build while consuming
it at `/admin/api/nodes/join-user`. Neither an ordinary join grant nor a relay grant
works here. Submit the user grant to the matching-build HTTPS
writer with `bezhands full join --stage-user --name NAME --url HTTPS_ORIGIN
--endpoint HTTPS_ENDPOINT --join-grant-stdin`. Use the intended owner's secure
grant delivery channel rather than an argument, shell history, or chat. The
local running Full and the writer must report the same exact build; this stage
does not authorize mixed-version enrollment.

Acceptance consumes the grant and creates a joining member on the writer. The
CLI reads back the exact identity, endpoint, writer and revision using the new
member credential before recording success. Neither request follows redirects.
The command records a private candidate identity and receipt under the current
user's `~/.local/state/gptadmin/join-staging`, not the live profile. It does not
activate or restart the local service. A missing or ambiguous writer response
retains a private reconciliation record; do not retry an uncertain grant.

As the installed user, run `bezhands full join --activate-user STAGE` with the
absolute `stage` path from the successful response. The CLI checks the build
and writer registration again before draining the local service. It starts
a reader without enrolling the former standalone observer as a voter. The
writer must report the pinned executor ready and the executor must return
the exact verification marker. On verification failure the CLI restores
the local configuration and restarts the previous service. This does not
undo the writer registration or make the consumed grant reusable.

### Rebind the credential of an existing standalone executor

For an approved `long_poll` executor with its original on-disk identity, use
the owner-authenticated `POST /admin/api/registry-maintenance` on the active Server
(standalone or Ordered Mesh). Set `action` to `stage_executor_rebind`, `agent_id`
to the existing `shell:<name>`, and provide its existing `fingerprint` plus
`credential_sha256`, the lowercase SHA-256 of a newly generated, unpadded
base64url encoding of 32 random bytes. Generate and store the raw credential on
the executor in a protected service environment; send only its hash to the API.
Keep the existing executor name, identity directory, and queue-only mode.
Replace the active credential entry in the executor's protected service
environment so an older entry cannot override it, then restart the executor
service so its next poll uses the new credential.

The stage expires after ten minutes or a Server restart. The first poll using the
new credential can only retrieve a challenge. The executor must sign the reply
with its existing device key before the Server replaces the binding. The same queue,
history, and receipts remain in place. Before proof, cancel the stage with
`cancel_executor_rebind` and the same three fields; reinstall the original
service settings if changed and restart the executor service again. After
proof, use another staged credential to
recover, rather than re-enabling the superseded credential. Verify a harmless
command and retrieve its result through the existing client target.

### Safely update Client on macOS (Apple silicon or Intel)

The tagged release pipeline publishes a separate client archive for each Mac
architecture: `bezhands-macos-arm64-client.tar.gz` for M1/M-series and
`bezhands-macos-x64-client.tar.gz` for Intel. These filenames apply from build 1276. The public release workflow verifies both
archives are valid Mach-O executables for their named architecture and checks
the package version, release matrix, and SHA-256 before publication.

These Go executables do not have an Apple Developer ID signature or Apple
notarization. Go may add an ad hoc signature. A checksum establishes that a
download matches the release metadata; it is not an Apple signature or an
independent proof of publisher identity. macOS security policy may block an
unnotarized executable; follow the device owner's policy before installation.

For an existing installation, first select the matching architecture and a
published `vN` release exactly one build newer than the installed version. Download and check the
asset before starting the update:

```bash
read -r -p 'Published v-build (1276 or newer): ' BUILD
[[ "$BUILD" =~ ^[0-9]+$ && "$BUILD" -ge 1276 ]] || { echo 'Build must be numeric and at least 1276' >&2; exit 1; }
ARCH=arm64                         # M1/M-series; use x64 for Intel
BASE="https://github.com/megamen32/gptadmin_opensource/releases/download/v${BUILD}"
ASSET="bezhands-macos-${ARCH}-client.tar.gz"
curl -fSLo "$ASSET" "$BASE/$ASSET"
curl -fSLo bezhands-checksums.txt "$BASE/bezhands-checksums.txt"
curl -fSLo bezhands-release-matrix.json "$BASE/bezhands-release-matrix.json"
python3 - "$BUILD" "$ARCH" "$ASSET" <<'PY'
import hashlib, json, pathlib, sys
build, arch, name = int(sys.argv[1]), sys.argv[2], sys.argv[3]
matrix = json.loads(pathlib.Path('bezhands-release-matrix.json').read_text())
artifact = next((item for item in matrix['artifacts'] if item['file'] == name), None)
package = pathlib.Path(name)
checksum_lines = [line.split() for line in pathlib.Path('bezhands-checksums.txt').read_text().splitlines()]
checksums = [parts[0] for parts in checksum_lines if len(parts) == 2 and parts[1].lstrip('*') in (name, 'build/' + name)]
assert matrix['build_version'] == build and build >= 1276
assert artifact and artifact['platform'] == 'macos' and artifact['arch'] == arch and artifact['edition'] == 'client'
assert checksums == [artifact['sha256']]
assert artifact['sha256'] == hashlib.sha256(package.read_bytes()).hexdigest()
assert artifact['size'] == package.stat().st_size
print(f"verified {name}: build {build}, {artifact['arch']}, SHA-256 and size match")
PY
tar -tzf "$ASSET"
tar -xOf "$ASSET" ./README.txt
```

Proceed only if every download and verification command succeeded. Confirm the
README says the selected build and architecture, then let Bez Hands
perform its transactional Client-only update. It validates the published
release matrix digest and size, keeps the existing installation identity and
credentials, and restarts the existing service:

```bash
bezhands update --user --no-hub --shellmcp --pkg-shellmcp "$BASE/$ASSET"
bezhands status
```

For a system-mode installation, run the same update with `sudo gptadmin` and
`--system` in place of `--user`. Never set `GPTADMIN_UPDATE_SKIP_MANIFEST` for
this update. Use the matching `vN` release and checksum file from the same
release; the changing `latest` URL is not a version pin.

The public build and publication procedure, including the Full alignment hold,
is in [Public CI](./PUBLIC_CI.md). A `node-v...` release is a separate Linux
Full channel and does not supply these `vN` macOS client assets.

## Running manually

For interactive executor setup, run `bezhands setup --user --role client` and
enter the managing Server URL. Do not copy a service
credential into a terminal or chat.

## Environment variables

| Var | Required | Default | Purpose |
|-----|----------|---------|---------|
| `HUB_URL` | yes | — | Server URL to register with |
| `SHELLMCP_NAME` | no | hostname | Agent name shown in the hub |
| `SHELLMCP_LISTEN` | no | 25901 | Local listen port |
| `EXEC_TIMEOUT` | no | 120 | Max command execution time (seconds) |
| `LOG_LIMIT_B` | no | 65536 | Max inline stdout/stderr tail returned by this Client agent before the full stream is spooled to disk (bytes) |

For a Full installation, the installer normalizes the internal `HUB_URL` to `http://127.0.0.1:<HUB_PORT>` and `QUEUE_URL` to the matching local `/queue`. This keeps same-host polling pinned to the primary Server even while public ingress fails over. `HUB_PUBLIC_URL`, `PUBLIC_ORIGIN`, and `MCP_RESOURCE` remain the external identity. Standalone Client installations preserve their remote `HUB_URL`.

`LOG_LIMIT_B` is per Client agent. It controls the local `/exec` result tail and does not replace hub/client response budgets; the hub may still apply different response budgets for ChatGPT Actions, Claude, or other MCP clients.

### Журнал вызовов

Что это и как читать, описано в [справке об исполнителе](components/SHELL_MCP.md).

| Variable | Default | Purpose |
|----------|---------|---------|
| `SHELLMCP_CALL_JOURNAL` | Server setting `call_journal_enabled` (on) | `off` stops recording; existing files stay |
| `SHELLMCP_CALL_JOURNAL_DIR` | `calls` in the identity directory | Folder for the compressed files, for example on a large slow disk |
| `SHELLMCP_CALL_JOURNAL_MAX_MB` | Server setting `call_journal_max_mb` (0 = 250 MB, or 2.5% of a small disk) | Size limit; the oldest files go first |
| `SHELLMCP_CALL_JOURNAL_REQUEST_KB` | 32 | Longest request kept whole; longer ones are shortened and marked |

20 GB on a separate disk: `SHELLMCP_CALL_JOURNAL_DIR=/mnt/hdd/calls` and
`SHELLMCP_CALL_JOURNAL_MAX_MB=20480`. The service user needs write access to
the folder. One call takes about 150 to 500 bytes compressed.

## SSH command backend

A separate standalone Client instance can execute shell commands over SSH.
Configure its SSH settings in the instance's protected service environment.
An authorized one-shot launch can receive credentials through the Server's existing
`secret_env` mechanism. Persistent child `env` fields contain literal values;
they do not resolve SecretStore references at startup. Full always keeps
its embedded executor local and ignores these SSH settings.

| Variable | Requirement |
|----------|-------------|
| `SSH_HOST` | Target hostname or IP address |
| `SSH_PORT` | Target port; defaults to `22` |
| `SSH_USER` | SSH login user |
| `SSH_KEY_PATH` or `SSH_KEY` | Private-key file; `SSH_KEY_PATH` takes precedence |
| `SSH_PASSWORD` | Password authentication, or the configured key's passphrase |
| `SSH_KNOWN_HOSTS_FILE` | Required OpenSSH `known_hosts` file containing the independently verified target key |

Before enabling an SSH instance, obtain the target's host-key fingerprint through
an already trusted administrative channel and verify the corresponding entry in
`known_hosts`. A missing, unreadable or malformed file prevents initialization.
The client negotiates supported host-key algorithms from the trusted entries for
the target, then verifies the actual key with the same `known_hosts` policy.
An unknown target fails initialization; a changed key fails the SSH handshake.
There is no automatic trust or local-command fallback. Existing SSH installations
must configure this file before updating to the hardened backend.

An incomplete SSH configuration also disables command execution; it does not
select the local backend. Setting only `SSH_PORT` does not select SSH, and
commands remain local. Synchronous `cmd` execution and its streaming variants
use SSH and the target's POSIX `/bin/sh`; Bash is not required on the target.
Commands requiring Bash syntax must explicitly invoke it. SSH stdout and stderr
are currently buffered until the remote command
finishes, then emitted as stream events. Native `argv`, `stdin`, local
`background: true` jobs, and callbacks
without a Server job ID are rejected for SSH. Server-owned queued jobs continue through
the existing queue and dispatch their commands to the configured backend.
Configuration errors return an explicit failure before a stream starts; runtime
connection and host-key failures are delivered in the stream's terminal event.

Only shell commands use SSH. File operations, system information and child-MCP
management still refer to the machine running Client. Do not treat this backend
as a complete remote-device filesystem or inventory integration.

### Run one authorized SSH command

`tools/ssh_shellmcp_once.py` starts an installed standalone binary for one MCP
`shell_exec` request, returns its JSON-RPC response, and removes its temporary
runtime state. It requires `SSH_HOST`, `SSH_USER` and `SSH_KNOWN_HOSTS_FILE`, and
never enrolls another executor or retries a command. Pass credentials through
the existing executor's `secret_env`; do not store the password in child `env`
configuration. For example, call the physical executor's `shell_exec` with:

```json
{
  "argv": ["/usr/bin/env", "SSH_HOST=router.lan", "SSH_USER=admin",
    "SSH_KNOWN_HOSTS_FILE=/home/operator/.ssh/known_hosts",
    "python3", "/opt/ssh-shellmcp/tools/ssh_shellmcp_once.py",
    "--binary", "/opt/ssh-shellmcp/bin/shellmcp"],
  "stdin": "{\"cmd\":\"uname -s\",\"cwd\":\"/\",\"run_as_user\":\"admin\",\"timeout\":10}",
  "secret_env": {"SSH_PASSWORD": "<opaque-secret-reference>"},
  "run_as_user": "operator",
  "timeout": 30
}
```

The outer user runs the local helper; the inner user is the SSH account. Exit
status zero requires a successful MCP result and remote command exit status
zero. A transport failure may leave the remote outcome unknown; the helper
reports that possibility and never replays the request.

## Operations exposed

One installed Client transport is projected by the Server as two logical MCP targets when the agent build supports the paired-file contract:

- `shell:<host>` — command execution and child-MCP management (`shell_exec`, `mcp_manage`, `mcp_tools`, `mcp_call`).
- `file:<host>` — typed filesystem operations (`system_inspect`, `file_editor`, `file_checkpoint`, legacy `file_backup`).

`file_editor` performs atomic text edits and returns fresh `N:hhhh` line IDs/context on successful edits and recoverable stale/no-match failures. `file_checkpoint` stores explicit durable restore points in a content-addressed store; restore first creates a safety checkpoint of the live state. A checkpoint is a meaningful rollback boundary, not an automatic pre-edit backup.

On a system installation the Client runtime may run privileged so `file:<host>` can edit root-owned configuration while preserving owner/group/mode. Ordinary `shell_exec` still defaults to the configured `SHELLMCP_DEFAULT_USER`; root shell execution remains explicit.

GrepMesh is provisioned as a companion capability by default when the package contains a native GrepMesh binary. Use `--no-grepmesh` (or `GPTADMIN_SETUP_GREPMESH=0` for unattended bootstrap) to opt out. Existing operator-managed GrepMesh definitions are preserved. On systemd hosts the bundled companion uses its own `gptadmin-grepmesh-mcp.service`; an operator-owned `grepmesh-mcp.service` is not overwritten or managed.

### S21 network device target

The rooted S21 is exposed as the dedicated child target
`mcp:shell:admin-node-100:S21NetworkAgentDevice`. It uses Android Remote
Control MCP on phone loopback behind a persistent SSH forward; it does not use
the ADB-backed Callstack `agent-device` Android provider.

On node-100, install or reconcile the target with:

```bash
sudo ./deploy/android-s21-network-mcp.sh apply
sudo ./deploy/android-s21-network-mcp.sh status
```

The installer reads the existing root-managed bearer environment file, writes
only an environment-file reference into systemd, registers one idempotent child
definition, and preserves the previous Server MCP configuration for rollback.

```bash
sudo ./deploy/android-s21-network-mcp.sh rollback
```

## Security

- The agent accepts only its managed device connection
- User installs run as the installing user. System installs may run the transport as root to provide the paired privileged file boundary; `shell_exec` still drops to `SHELLMCP_DEFAULT_USER` unless root is explicitly requested
- IP allowlist and command allowlist can be configured
- Secrets are masked in logs

See [Security](./SECURITY_DOCS.md).

## See also

- [Server](./HUB.md) — what the agent talks to
- [Install Paths](./INSTALL_PATHS.md) — where it lives on each OS
- [Configuration](./CONFIGURATION.md) — full env-var reference

## Environment of stdio connectors

A connector inherits the ordinary variables of the node, but not the keys the
node itself signs in with. If a connector needs one of those variables, name it
in that connector's `env`: `{"NAME": "${NAME}"}`. The list of names is in
`go-shellmcp/internal/supervisor/own_environment.go`.
