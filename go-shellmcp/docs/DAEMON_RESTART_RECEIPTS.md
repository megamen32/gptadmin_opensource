# Native executor restart: 1260 acceptance and transport boundary

The standalone Linux experiment is disabled by default. Enable only in an
unprivileged Linux user service with a working systemd user manager and
an inline/retained stream limit no larger than 8 KiB, using
`SHELLMCP_DURABLE_LINUX_WORKER=1`. The shipped root service, embedded Node,
alternate users, SSH executors, unsealed output and unsupported output
policies stay on the existing path. No privilege, service, or configuration
change is needed or implied by this flag. The current bounded journal admits
up to 128 distinct worker operation directories; until compaction is designed
with the retry-identity track, exhaustion fails closed instead of removing an
old one-shot claim.

## Verified baseline and host capability

- The shipped systemd unit has the default `KillMode=control-group`, and the
  shell reads output through daemon-owned pipes. Putting the child in its own
  process group is not an escape from that service's cgroup.
- The opt-in native red test dispatches through the real operation journal in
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
   do not require new privileges. Keep the path opt-in and limited initially
   to authenticated, claimed, local jobs with an implementation that preserves
   the existing run-as and authorization checks. Do not use shell-built
   system-manager arguments, and do not send command arguments or environment
   through transient unit display properties or journal output.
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

Five paired runs used the same already-built Linux x86-64 package from `fedd939a` with equivalent finite protected commands, first in default mode and then with the worker opt-in. The measurement did not restart or replace the daemon in its timed portion. RSS is sampled from the actual daemon and active worker, not from the test driver.

| Median over five runs per mode | Default | Worker opt-in |
| --- | ---: | ---: |
| Daemon RSS | 21.61 MiB | 21.86 MiB |
| Separate active worker RSS | not applicable | 14.22 MiB |
| Offer to observed readiness | 131.5 ms | 149.3 ms |
| Release of fixture work to receipt | 34.4 ms | 72.2 ms |

RSS is not unique memory and should not be summed as PSS. Observed readiness includes fixture polling. These are isolated samples on a shared Linux host, not effect timing over the network, traffic, a router/Pi benchmark, or fleet capacity. The 208–209 byte sealed output is not HTTP traffic; this fixture did not measure wire bytes.

## Worker storage rollover remains disabled

The 128-directory limit is intentional and fails closed. Sequence retirement
preserves the stream and sequence rejection state, not the exact acknowledged
job, terminal classification or original worker invocation. In particular,
an acknowledged unknown outcome can leave a retirement marker as well.
A `TOO_OLD` lookup by itself is not evidence that a worker directory is safe
to delete. The presence of a terminal file also does not prove that the
original worker has exited.

A future reclamation path must durably bind the exact authenticated owner,
operation and job to its confirmed terminal receipt, acknowledgement, and
committed sequence retirement while all of that evidence is still available.
It must prove the original worker is gone by matching the original invocation
and boot, prevent concurrent recovery or launch from reopening the record,
and remain safe across interruption between retirement and storage removal.
Absent that proof, retain the directory. Legacy, unacknowledged, unknown and
ambiguous records are not reclamation candidates. Never free quota by replaying
an operation or by dropping its retirement state.

### Acceptance cases for a future retirement witness

Apply these cases only to evidence verified by the authorized owner. They
are not an authentication format or a source of authority. Eligibility
would permit evaluation by a separate storage transaction, not deletion
by itself.

| Evidence | Eligible |
| --- | --- |
| Exact authorized sequenced operation/job and boot/unit/invocation; acknowledged non-unknown terminal receipt; positive proof that the original invocation is no longer live; committed tombstone for its sequence | Yes |
| Missing, unverifiable or mismatched owner, operation, job, boot, unit or invocation | No |
| Legacy operation, unknown outcome, no terminal receipt, or no acknowledgement | No |
| Running or possibly running invocation, inaccessible supervisor, or just a missing PID | No |
| Missing, uncommitted or mismatched sequence tombstone | No |

Do not treat matching caller-supplied values as authentication. The current
journal lacks a durable verified witness joining these facts, so no
eligibility predicate is wired into the worker or its quota.

An opt-in fixture also counted request and response bodies for the one offered
job, acceptance and result, excluding all headers, TLS, startup and idle polls.
Three paired runs returned 957 bytes each in default mode; the opt-in worker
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
