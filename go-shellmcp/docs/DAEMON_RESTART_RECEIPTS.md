# Native executor restart: 1260 acceptance and transport boundary

Every queued command runs in a process of its own, so that restarting, updating
or killing the executor neither stops it nor loses its answer. There is no
setting for it: `SHELLMCP_DURABLE_WORKER` and `SHELLMCP_DURABLE_LINUX_WORKER`
of 1277 are ignored. A command runs inside the executor only where a separate
process is impossible or did not start, and the program decides that itself.

| Installation | How the command is separated |
| --- | --- |
| Linux service with systemd, run as root | a transient unit. If the service has a CPU, memory or task limit, the units share the same limit in `system-gptadmin\x2dcommands.slice` |
| Linux user service, or a system service with `User=` | a transient unit of that user's own manager. A system service needs that manager running: `loginctl enable-linger USER`. Without it commands take the ordinary path |
| macOS, Linux without systemd, or an executor started by hand | a new session. It survives the death of the executor process. A service manager that kills the whole control group still kills it |
| SSH executor, Windows | not supported; commands take the ordinary path |

The worker keeps the user, groups, resource limits, capabilities,
`NoNewPrivileges`, seccomp and namespaces of the executor. If it would get
different ones, for example under `PrivateTmp=yes`, it refuses before the
command starts, the command takes the ordinary path, and new commands do so for
five minutes.

A program that a command leaves in the background (`nohup`, `setsid`, `&`) goes
on after the command and through a restart of the executor. It keeps the shared
limit of the commands. Cancelling the command or its timeout stops the command's
process group; a program started with `setsid` is outside it. If the worker
itself dies or hangs, everything the command started is stopped with it.

A planned update does not wait for a command in a process of its own: the Node
stops while the command goes on. It still waits for a command inside the
executor, on another machine or in a connected MCP, and for an answer that is
being delivered. After the restart `mcp.tasks.cancel` and the admin page still
cancel the command.

After a restart the executor reads the original answer and publishes it in its
history, where the client finds it under the same job ID. There are three
outcomes and none starts the command again:

- **answer:** the worker finished; output and exit status are the real ones;
- **`not_started`, `executed:false`:** the launch was fenced before the command;
- **`task_outcome_unknown`:** the worker died too, for example with the machine,
  or the command ran inside the executor.

An update from 1278 to a later build keeps the running command and its answer.
Leaving 1277 or 1278-dev.1 cancels the command one last time. Going back to them
during a command lets it finish once, but the old build cannot read the output
and answers `operation_completed_result_unavailable`.

A Hub and an executor of different builds work together. The executor alone
decides whether the answer survives its own restart, the Hub alone recognizes a
repeat without a number.

The answer does not depend on the separate process. The worker of an embedded
Node keeps raw output only in records encrypted with the executor's key; the
Node that reads them applies the same secret mask, tail and spill file as for a
command it ran itself, also after a restart. A remote executor seals output for
the Hub as before, where a stream over 8 MiB keeps only its size.

A command costs one disk flush more than inside the executor. The worker's own
records are not flushed: they serve processes of the same boot, and after a
power cut a missing record means an unknown outcome, never "did not run".

Storage of a finished command is removed as soon as the journal slot holds the
receipt and the worker has released its lock. The sweep repeats every
15 seconds and also finishes an interrupted removal. Unknown outcomes stay for
7 days; `SHELLMCP_UNKNOWN_EVIDENCE_SECS` sets another period in seconds, and a
wrong value is logged and the 7 days stay in force. The command is refused
forever either way. Directories without a slot stay for at least a day. At most 128 commands may
be open at once; finished ones no longer count.

`go test ./cmd/gptadmin-node -run 'Command'` in `go-hub` restarts a real Node
under a running command, with SIGKILL and SIGTERM.

## Verified baseline and host capability

- The shipped systemd unit has the default `KillMode=control-group`, and the
  shell reads output through daemon-owned pipes. Putting the child in its own
  process group is not an escape from that service's cgroup.
- The separately started native red test dispatches through the real operation journal in
  a disposable systemd user unit. It stops that unit after the command reaches
  its ready marker. A new executor tries the same operation and receives
  `task_outcome_unknown`; the planned effect never reached its marker.
- The separately opt-in feasibility test proves that two distinct
  unprivileged transient user units are separate on a real Linux systemd host.
  After the simulated daemon stops, the worker remains active and writes
  stdout, an exactly-once synthetic marker, and an atomically visible exit
  status of 7. It does not prove durability across power loss or any live
  ShellMCP behavior.

```sh
cd go-shellmcp
go test ./internal/server -run '^TestWorkerRecoveryRequiresOriginalInvocation$'
GPTADMIN_TEST_NATIVE_EXECUTOR_RESTART=1 go test -count=1 ./internal/server -run '^TestNativeDetachedOperationFeasibility$'
go build -o /tmp/gptadmin-durable-worker-fixture ./cmd/shellmcp-go
GPTADMIN_TEST_NATIVE_EXECUTOR_RESTART=1 GPTADMIN_TEST_DETACHED_SHELLMCP_BINARY=/tmp/gptadmin-durable-worker-fixture go test -count=1 ./internal/server -run '^TestNativeExecutorRestartReceipt$'
```

The last command uses the actual standalone worker. Without the named
binary, the same native test is the legacy RED control. Set
`GPTADMIN_TEST_DETACHED_KILL=1` for the abrupt daemon kill instead of stop.
The native tests are not
ordinary unit gates, and use only temporary paths and unprivileged fixture
services. No configured daemon, binaries, or production command are touched.

## Native user package update acceptance

Build two distinct standalone binaries with linker variable
server.BuildVersion set to 12601 and 12602. Set GPTADMIN_TEST_WORKER_PACKAGE_A
and GPTADMIN_TEST_WORKER_PACKAGE_B to their absolute paths, and run
TestNativePackagedShellMCPWorker in go-shellmcp/internal/server.

The fixture uses the real CLI package digest/install/update transaction, a
CLI-generated temporary systemd user unit and an isolated loopback Hub.
It verifies the new daemon PID and exact package executable, service cgroup
separation, the unchanged worker PID/invocation, the original Hub receipt
ID with HPKE-decoded stdout and exit status, and a single effect. The rollback
case injects a rejection after candidate start and checks byte-for-byte old
binary restoration. Host auto-update timers, linger and AI configuration
are not exercised. No real release feed, deployed service or user settings
participate.

The green acceptance starts with the account/home/CWD defaults that the
normal user installer persists, and verifies that the package update keeps
them. A handwritten user service with those defaults omitted is outside
this acceptance. In a separate negative exploratory run, the legacy CLI
backfilled the defaults and replay returned an idempotency conflict while
the old worker was still waiting. Do not ignore that execution-context
change or loosen the conflict guard. The documented historical deployment
missing a default user was a root service, which is not eligible for this
unprivileged worker feature.

## Integration gates

1. Probe the manager in the same privilege context as the supported executor;
   do not require new privileges. Do not use shell-built system-manager
   arguments, and do not send command arguments or environment through transient
   unit display properties or journal output.
2. Persist an intent bound to the existing journal before dispatch and then
   attach the original worker identity (unit, boot, invocation). Reconcile a
   lost dispatch acknowledgement without launching twice. The recovery
   decision is terminal receipt first, proven original worker second, and
   unknown otherwise. No recovery branch is permitted to run the operation.
3. Preserve the existing timeout, cancellation, execution accounting,
   redaction, sealed output and audit guarantees. A worker must use a private,
   bounded result location; do not persist protected output as plaintext or
   place job credentials in a globally readable unit property. A terminal
   record needs atomic publication and durability appropriate to the local
   filesystem. Exit status alone is not a trusted full result.
4. Green the real operation test, then repeat against the supported packaged
   ShellMCP restart, binary upgrade, daemon crash, explicit cancellation,
   timeout and output policies. Validate platforms without systemd separately;
   do not assume macOS, OpenWrt or a container shares Linux systemd semantics.

## Small Linux package resource sample

Five paired runs used the same already-built Linux x86-64 package from `fedd939a` with equivalent finite protected commands, first inside the executor and then with the worker, which had a switch at that time. The measurement did not restart or replace the daemon in its timed portion. RSS is sampled from the actual daemon and active worker, not from the test driver.

| Median over five runs per mode | Inside the executor | Worker |
| --- | ---: | ---: |
| Daemon RSS | 21.61 MiB | 21.86 MiB |
| Separate active worker RSS | not applicable | 14.22 MiB |
| Offer to observed readiness | 131.5 ms | 149.3 ms |
| Release of fixture work to receipt | 34.4 ms | 72.2 ms |

RSS is not unique memory and should not be summed as PSS. Observed readiness includes fixture polling. These are isolated samples on a shared Linux host, not effect timing over the network, traffic, a router/Pi benchmark, or fleet capacity. The 208–209 byte sealed output is not HTTP traffic; this fixture did not measure wire bytes.

An opt-in fixture also counted request and response bodies for the one offered
job, acceptance and result, excluding all headers, TLS, startup and idle polls.
Three paired runs returned 957 bytes each inside the executor; the worker
returned 956, 957 and 957. Each case accepted the task once.
Use `GPTADMIN_RESOURCE_BENCH=1 GPTADMIN_BENCH_HTTP_BODIES=1` with the existing
disposable package fixture. This is not a network bandwidth measurement.

## Signed owner policy and the native pending queue

The optional signed owner-policy check proved for standalone loopback is
not wired to native queued work. The queue's current operation identifier,
caller diagnostics and filesystem scope do not establish an independently
verified original command authorization or current coordinator epoch.
Restoring a staged offer does not add that proof.

A native queue integration must verify the exact original authorization,
bound command, owner and current generation before claiming dispatch, both
on fresh work and when reopening original staged work. Prior receipts must
remain readable through their ordinary authorization and must not trigger
redispatch. Acceptance requires an isolated native queue fixture: the
approved operation runs once, recovery returns its existing result, and a
revoked scope or stale generation admits no new execution. Keep the existing
standalone opt-in and legacy defaults unchanged until that proof exists.
