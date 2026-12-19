# Full Node replacement and rollback — isolated, 2026-12-13

Extends [ADR 0002](../adr/0002-staged-ordered-commit.md) and #266. Two
`stagedcommit` builds of the **same source** have different build labels.
The whole Hub + embedded executor process changes A → B → A. Each successor
must have a new PID, the expected executable, the inherited listener, local
executor online and exclusive auth-state ownership. The original signed mesh
coordinator stays selected. Both auth snapshots must name the same original
writer; the enrolled reader must remain read-only. The supervisor acquires
the released runtime lock, advances the worker epoch and verifies refusal of
a stale write with the correct base digest and unchanged on-disk image.

## Measured result

Final rehearsal: **149/149** traffic calls returned exact results. No denials,
transport failures, duplicate effects or client retries. The slowest response
took **9,546 ms**. Counts exclude separate setup and retained-task checks.

| Route | Original receipt reads | Writes | Nonce effects |
| --- | ---: | ---: | ---: |
| Shared TLS | 27 | 12 | 12 |
| Fixed writer TLS | 28 | 12 | 12 |
| Staged TLS → reader nginx | 48 | 22 | 22 |
| Total | 103 | 46 | 46 |

| Transition | Close request to reopen request | Exit to launch | Calls spanning gap | Fresh calls during gap | Slowest fresh call |
| --- | ---: | ---: | ---: | ---: | ---: |
| A → B | 4,005 ms | 256 ms | 12 | 6 | 3,607 ms |
| B → A | 6,021 ms | 245 ms | 12 | 6 | 4,020 ms |

Times are monotonic supervisor observations; exit-to-launch excludes successor
startup. Both stale commits were rejected without changing the image. All
three writer task receipts and the pre-existing reader receipt were recovered
on rollback. Build SHA-256 values:

* A: `3aa1ef55afb11466883adc0cf848365a95e49a9c424dea705ec601e4902f65e7`
* B: `4c9a9621460f4118327caa02a458eb0da81168baa5ddf98691dbb45e23348919`

## What the clients see

Six independent loops submit authenticated native MCP `tasks/get` and
`tools/call` over the shared TLS endpoint, fixed writer TLS endpoint and TLS
front of the reader-side nginx route. Each waits 100 ms between responses
and the next call. The original bearer is reused. Each write has a new nonce
and idempotency key. A reply must contain exact stdout and exit code zero;
readback must include the original task ID and successful output. Each
route's ledger must equal the multiset of acknowledged effects with no
duplicates. A denial, timeout, late result (>12 s) or missing sample fails.

The QA proxies stop admitting work and finish active HTTP requests before
Node handoff. A writer-owned task has already written a nonce and is waiting
for release. After the Node pauses its listener, release it and wait for its
terminal reservation before sending SIGTERM. Verify its original ID, key,
witness, terminal expiry, stdout and single invocation after replacement.
Repeat on rollback and recheck earlier receipts, including the reader's.

Each proxy counts MCP POSTs blocked at its gate. Six calls must be waiting
before stopping the writer. After exit, submit six additional independent
calls and require twelve waiting **before** launching the successor. Each
stream must produce a successful response for both cohorts after reopening.
There is no client resubmission. Execution pauses and callers wait; the test
does not claim uninterrupted execution, bounded latency outside this sample,
direct-reader dispatch, persistent client connections, a long-lived command
migrating between processes or abrupt Node death recovery.

## Negative controls and prerequisites

* Without socket activation, the handoff endpoint returned 412. With only
  socket activation an attempted stop exited nonzero and a fixed write got
  502. Timeouts while that failed rehearsal unwound are not a successful
  replacement sample.
* Gating only **after** reader-side nginx resolution failed: a new read and
  write got 503 with the peer absent. The staged TLS front now waits **before**
  nginx asks the reader to resolve authority. It uses the original resolution
  check when reopened; no cached grant or forced promotion.
* Unchanged 1238 can bypass the commit protocol. Its [actual crash control](native-routing-staging-20261213.md)
  remains negative. This requires cooperative binaries, retirement of unfenced
  writers, local durable state, a stable admission proxy for every tested
  path, and a task that can finish before stop. No deployment inference.

## Reproduce

Use the Linux prerequisites and worker builds in ADR 0002 (`$D` absolute,
private, with `tmp/`, `bin/`, mesh tools and both committer slots). From the
checkout root:

```sh
set -e
PYTHONPATH=scripts python3 -B tests/e2e/node/ordered_node_replacement.py
go build -o "$D/bin/ingress" tests/e2e/node/ingress.go
for slot in A B; do
  go -C go-hub build -tags stagedcommit \
    -ldflags "-X github.com/megamen32/gptadmin/go-hub/internal/hub.BuildVersion=stage-$slot" \
    -o "$D/node-$slot" ./cmd/gptadmin-node
done
sudo -n env TMPDIR="$D/tmp" unshare -n python3 -B tests/e2e/node/ordered_mesh.py \
  "$D/node-B" "$D/bin" --member-recovery --ws-recovery \
  --upgrade-from "$D/node-A" --node-replacement
```

### Optional preparation boundary (1.2.5.1)

The experimental Node startup gate is opt-in via `GPTADMIN_NODE_STANDBY=1`.
It requires a loopback listener and existing private parent stdin/stdout pipes;
it is incompatible with provisional Reader onboarding. A single JSON
`prepared` message returns PID and listener address only. The process does not
open the production state or serve the listener before the controller sends
`ACTIVATE\n`. The wait is limited to 30 seconds; EOF, malformed input or
cancellation exits without activating. On activation the same process enters
the unchanged Node runtime: the real state lock and ordinary admission checks
still apply. `prepared` does **not** mean the candidate owns authority or that
the public ingress may cut over.

Run `python3 -B tests/e2e/node/planned_replacement_startup.py CANDIDATE [PREVIOUS]`
to check the process boundary. With a previous Node binary, the test also
proves an old runtime keeps its real state lock and serves MCP during the
candidate's preparation; after old exit, the same candidate PID takes that
lock and serves MCP alone. This is a local process test, not a proof of live
task continuity, routing through a public ingress, or stopping the old
process after that path has cut over. No updater calls this gate yet.

### Local controller and actual MCP route rehearsal

The controller in `scripts/gptadmin_planned_handoff.py` runs one prepared
process and requires a confirmed ingress hold before retiring the old runtime.
It leaves the state and authority checks in the normal Node startup. It does
not release the gate until the new process owns the runtime lock and passes
authenticated MCP; after release, it requires MCP again via the unchanged
ingress address. If that path fails, it re-establishes the hold before stopping
the candidate. An unconfirmed hold forbids further changes. Recovery opens
the gate only after the old route is proven, and is never reported as a
successful update.

Use `python3 -B tests/e2e/node/planned_replacement_controller.py PREVIOUS CANDIDATE REVISION --candidate-version BUILD`
with the unpacked previous 1250 package binary and the 1251 candidate.
REVISION is the full Git SHA embedded in CANDIDATE. The Linux fixture always
runs both socket-activated compatibility and process-owned modes. For the
former it asserts the previous PID adopted its parent's exact listening
socket inode. For the latter the previous Node binds its own loopback port;
it has no activation environment or inherited listener, and the fixture
asserts that the actual PID owns the listening kernel socket. This mode
does not call the socket-activation-only handoff endpoint.

The fixture runs nginx and the real Bridge on disposable loopback listeners.
It starts a task once, fills the three test queue slots with independent MCP
first reads, and requires their original completed receipts with only the
responder version changed. An overflow MCP request is refused before dispatch
while all three slots remain held. An incompatible candidate can be checked
with `--expect-refusal`; the active path and effect must remain unchanged.
An exact installed 1249 binary can be exercised as an independent control
with `--previous-version 1249`; the default expected previous version is 1250.

This is not a production updater entry point. Production still requires
durably supervised slots, an independently managed ingress route and a
supported transfer seam on the actual installed authority mode. This
rehearsal stops the old process while the queue is held, before lock transfer;
it does not assert that the old process can keep proxying after the new
instance activates.

### Supervised local rehearsal and the installed update gate

On Linux with an existing user systemd instance, add `--supervised-fixture`
to the native controller rehearsal. The successor belongs to a disposable
transient service under the current user, not the launcher command. The
fixture verifies its exact MainPID, invocation, executable and loopback
listener before activation, then kills the launcher and still reads the
original authenticated MCP receipt from that same Node. It exercises both
listener modes without editing installed units or routing.

Add `--exercise-rollback` to refuse the active candidate's route proof while
the Bridge holds requests. The fixture stops the candidate, restores and
proves the previous Node on the unchanged ingress, and returns each held
original receipt with one executor effect. The short unit TTL and request
queue apply only to the fixture.

This does not turn the installed updater into a two-slot supervisor. In
`managed_planned_replacement.py`, public 1250 and a local 1251 candidate
reach the actual manager's first retirement decision. The guard refuses to
execute any stop and confirms that the only canary has already exited.
Until that test is green on the real lifecycle, do not claim installed
handoff. An installed solution needs authority-neutral durable slot ownership,
a recoverable ingress target after controller or Bridge restart, and a
managed rollback that restores both the service identity and ingress.

### Opt-in installed process-owned transaction

The Linux manager now accepts a private explicitly provisioned profile and
the ID of an existing completed receipt on `node update` and `node rollback`.
The profile has schema `gptadmin.managed-planned-profile/v1`, one protected
local Bridge control socket (`bridge_control`) and an independently served
loopback MCP ingress (`public_origin`). Its Bridge must run with a protected
`--route-state` file. No default installation or existing socket-activated
lifecycle is migrated automatically. The process owner and runtime identity
must match the existing approved writer.

The old read route remains open while the old executor drains. Existing 1250
queue polls count as active callbacks; the manager does not guess whether a
callback is idle or stop behind an outstanding callback. Normal new
submissions may be refused by the existing drain fence during this stage.
Only after readiness does the manager start the short-lived standby and
then hold ingress. The client hold stays at three seconds in native
acceptance, independent of the earlier drain. It verifies the old receipt
through ordinary authenticated MCP after activation and via the original
public route; it never invokes the underlying operation again. A candidate
proof failure after retirement restores the old writer and its original
receipts before reopening ingress. If recovery evidence is ambiguous, the
manager preserves the journal and forbids an implicit second switch.

The installed process-owned CI fixture invokes the manager's actual
`update` dispatch with the verified previous artifact and exact candidate
artifact, using its own transient user-systemd units and private Bridge.
It covers two cohorts of three independent MCP receipt reads around the
actual retirement and a post-activation refusal with the same workload.
A missing user systemd instance is not green. The separate multi-peer
compatibility test remains mandatory: this single-writer installed proof
cannot establish that different reader/peer routes survive replacement.
A host reboot or provisioning the persistent ingress on an existing live
machine is outside the accepted topology.

### Ordered reader, release evidence and refusal

The installed planned updater currently refuses an ordered reader before
extracting a package, holding an ingress, draining a runtime or changing a
slot. The refusal is exit 3 with UTF-8 JSON code
`planned_reader_history_fence_unverified` on stderr. A locally protected
ingress profile names one ingress, not a proof of all independently
reachable input permissions or receipt availability. The package's internal
digest manifest verifies closure, not signed capabilities.

The forward native QA scenario exercises two builds that include the new
read lane. The original owner serves exact completed history while writes
are fenced, using the existing request authorization, durable records and
retention rules. The reader cutover and injected rollback use the original
task and first attempts, not a resubmitted command. This is not evidence
that the published 1.2.5.0 reader can be updated seamlessly: its history
reader stops polling when drain reaches zero. A writer-only fence also does
not fence independently authenticated direct reader ingress.

To admit installed reader updates later, require the actual signed package
and live enrolled owner to prove the same bounded exact-receipt capability,
and prove that one write fence covers every input path to that owner. Keep
the previous package eligible for rollback only if it can meet that same
contract. Then run the installed CLI in both directions in the full native
two-node fixture. Do not treat either a successful refusal or a successful
forward-capability demonstration as the missing published-package gate.

### What still prevents automatic reader replacement

An authenticated member record identifies the enrolled node and its executor, not the exact live Hub process. The local CTL proof identifies a live PID, invocation, build and authority generation, but the writer's existing member connection does not attest that exact CTL instance. A recent stable member row marked draining is therefore insufficient. An ingress-terminated TLS connection is not an end-to-end channel proof between the Hub processes.

The controller consumes two separately issued fresh proofs, before staging and immediately before retirement. Without them it undoes only its local drain, leaves the current process running and does not change the active slot. The native refusal check kept both PIDs and all three original MCP receipt routes unchanged. This protects the unsupported path; it does not make the older published package upgradeable without interruption or enable the installed reader transaction. Keep the published 1.2.5.0 compatibility gate separate from successful forward-only candidate tests.

### Exact-package compatibility evidence

- Previous published 1.2.5.0 Linux amd64 package SHA256: `4462ee8894961e7cafa75f40257530ab52a7e46a17cca8fa8f896a702ca01c5b`. Candidate 1.2.5.1 package from `fb065f5c95ce99e40dc72936ac9be7284e9d0eb8`: `d1914090384372d0863e7f94d4098a89e92158f5f9728e8ca92873017ddfa623`.
- Supported single-writer installed CLI through native systemd, nginx and the ordered ingress bridge: the warmed process retained its PID, six first-attempt original receipts returned in 521–541 ms, and the original command had one effect. An injected post-activation refusal restored the previous revision and returned six first-attempt original receipts in 1015–1026 ms with one effect.
- Separate ordered-reader test with the same exact packages: the old reader was refused with a typed result before changing drain, slot, bridge or PID. Three original receipts returned on their first attempts, one effect. This is safe refusal only; it is not ordered-reader upgrade support or fresh fleet evidence.

### Public CI: exact previous reader does not fit the hold window

The full staging run 50460872955 used the official 1.2.5.0 Linux Node with
the expected digest. Before shutdown, its three first reads returned the
original receipt in 6, 7 and 11 ms. The 3 s ingress hold expired before the
old reader exited at 3.223 s. The next reader was not started. The log shows
that both ingress hold queues were already empty when the old reader exited.
It does not attribute the full shutdown time to an individual component.
The rollout gate remains red; the earlier writer-only pass does not cover
this route.

### Manual ordered-reader maintenance: no runtime result

The stock updater refused the non-installed user fixture before any
mutation because the ordinary systemd ownership checks were not satisfied.
A separate rootless KVM experiment with a signed Linux guest and the exact
same packages reached an isolated systemd test unit, but did not produce a
terminal record that the updater started. The guest was stopped and its
disposable disks removed. This is a fixture failure, neither success nor
product failure for manual maintenance. A follow-up dependency-only guest
used a validated diagnostic watchdog: it booted without a NIC, mounted the
read-only input, verified 36 package digests and started the dependency
installer with 10 selected packages. The host stopped it at the outer
deadline without receiving installer output or a child/guest exit code.
This does not establish a dependency error or success. No application
installer, updater or rollback ran.

A future test must prove serial checkpoint and exit reporting with a trivial
guest unit before adding the updater. Then run the stock supported
require-drain path and ordinary rollback without bypasses, verify healthy
writer traffic throughout, and report reader unavailability separately
from the first authorized original receipt, effect count and rollback
identity. This alternative never replaces the seamless release gate.

The separate serial-only sentinel subsequently proved that a networkless
disposable guest can report a systemd unit's start and terminal status
before shutdown. The single follow-up maintenance guest reported the old
archive verified, then exited with status 1 before reporting the candidate
verification or invoking the stock updater. On the host, both archives
extracted from that same boot ISO matched their pinned digests. The guest
did not capture the precise candidate-stage error. This is still a fixture
failure with no upgrade, rollback or availability receipt. Before starting
another guest, the candidate verification step must emit complete bounded
diagnostics and a terminal outcome on serial.

The separate checksum-only guest later read both exact archives from
read-only fixture media and checked each against its pinned SHA-256 digest.
It emitted both check statuses and `SHA_TERMINAL status=0` on serial.
This rules out an inherent integrity failure in those verified test bytes
or media format. It does not identify the earlier interruption and did
not install either package or run an updater.
