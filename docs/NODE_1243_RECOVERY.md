# Server-100: manual recovery approval boundary

Private, incident-specific library, not an unattended updater or a deployment.
`tests/e2e/node/manual_recovery.py` uses the installed read-only guard, isolated
slot copies, release ledger and systemd units, and two disposable enrolled Nodes.
The original identity checks read protected files; the test never boots a Node
with production identity or storage. The candidate manifest is pinned to the
independently verified node-v1243-85c7d95d027a Linux amd64 archive.

## Only after separate operator approval

1. Verify both effective updater routes still use the same signed-off admission
   helper (SHA-256 `8517ff4f0488ea079228f1a2f723ffa837b981babefe8e60077a223074c27308`).
   On 100 as admin hold its `native_serialization` context on
   `~/.local/state/gptadmin-native-admission/update.lock` across preflight,
   activation, acceptance and containment. Abort if busy, if either updater is
   running, or if 44 is not the sole fresh writable writer. Neither timer needs
   editing. A timer firing under lock receives `native_update_busy`. After
   release the unchanged 100 manager hold must still defer both update paths
   (`protected_recovery_hold`). Never clear it as part of recovery. Verify that
   disposition before considering any migration of 44, which needs separate approval.
2. Inside that lock enter `recovery_canonical_scope.recovery_window(LIVE,
   PROJECT, TARGET, session)` with the actual local OpenCode session. Pass the
   yielded window to `recover_node_1243.recover` using the installed boot guard,
   default layout, `node-100` and mandatory live acceptance callback. The
   caller owns the admission lock and live probe. Hold the window across any
   interrupted worker re-entry. Only exit normally after verified acceptance
   or independently confirmed containment. Exceptions retain UNKNOWN occupancy;
   never report `finished` after lost guard or unknown effects. If the supervisor
   dies, resolve the authoritative occupancy before attempting another operation.
3. Mutations on 100: lifecycle lock and separate durable
   `/var/lib/gptadmin-node/primary/recovery-1243.json`, atomic `/opt/gptadmin-node/current`
   from the receipt's 1239 slot to its 1243 slot, and the standard per-instance
   `gptadmin-node@node-100.service.d/zzzzzz-node-cpu.conf` plus daemon reload.
   This changes aggregate capacity: one shared CPU becomes two separately
   capped one-CPU leaves, Hub memory 1 GiB. Do not proceed under a shared-cap
   requirement. Reset failed states only, start that socket and service. Normal
   Node startup can write local state and replicate from the writer.
4. Require the new MainPID/executable, inherited socket, exact version, actual
   leaf limits, authenticated read through the consumer, and fresh agreement
   (100 reader, 44 sole writer, same identities, no competing update). On
   failure stop socket then service, prove PID zero and empty cgroup, remove the
   known override and restore the old link **without starting 1239**. Re-entry
   after interruption with matching ownership and valid fence is containment
   only. If lease, identity, files or stop proof are lost, do not force pointer
   restoration; retain holds and inspect actual process state. No data rewind,
   automatic crash watchdog or working old fallback is claimed. Original receipt
   and hold remain even after success; normal automatic reconciliation stays blocked.

## v2 scope decision and proposed authority change (not applied)

Herder's `docs/canonical-release-cutover.md` permits a project-only route **without**
`deploymentTarget`. GPTAdmin self-maintenance requires project serialization;
the existing incident recovery additionally requires authority-bound target
continuity (see `GPTADMIN_SOCKET_BOOTSTRAP.md`, Release lease). A local unit
allowlist restricts the effect but cannot make a project-only proof pass that
contract. The official bridge returns `proof_mismatch` for explicit target on a
project-only mapping. Conversely, with two routes a target claim alone permits
a separate default claim. Hold project then target; finish in reverse order.
Do not substitute advisory queue status for either execution lock.

Minimal registration proposal, subject to the authority owner's decision:

1. On the existing node-100 authority register **one** global deployment
   descriptor via the official resource registry, proposed reference
   `gptadmin-node-node-100`, external identity
   `admin-node-100:gptadmin-node@node-100.service`. Use existing storage,
   administrator and principal policy. Confirm descriptor revision and historical
   fence floor from authority readback; abort on conflicts. No node-44 resource.
2. Prepare a private successor copy of the entire sealed v2 config. Keep the
   existing `/home/admin/gptadmin/.git` resource unchanged, target null,
   setting `default_for_project: true`. Append a mapping for the same project,
   new resource, confirmed revision/floor and exactly
   `{"fleetDir":"/opt/gptadmin-node","unit":"gptadmin-node@node-100.service"}`.
   No other route, seal ID, executable, principal or storage change. Stage and
   show both status readbacks, including rejection of an incorrect unit.
3. Under separate approval, when owners and execution locks are idle, use Herder
   `deploy/fleet/rotate_canonical_bridge.py` with current `--ledger`, `--config`,
   `--bridge`, fresh `--expected-ledger-sha256`, canonical `--project`, a new
   protected `--archive` and reviewed `--successor-config`. Verify default and
   explicit routes and that other projects are unchanged. No hand edits.
4. To undo, once both claims are released and no effect is unresolved, verify
   no intervening mapping changes, then use the same supported rotation with
   the **current** digest and config, new archive and archived original config as
   successor. Verify original default and explicit target refusal. Preserve the
   now-unmapped descriptor, fence history and receipts. Never restore a stale
   ledger snapshot. Rotation rollback does not roll back Node data or binaries.

The isolated `manual_recovery.py ARCHIVE BRIDGE` run uses its own store, settings,
owner, ledger, descriptors and namespaces. It exercises the official rotation
in both directions, not live registration. Independent systemd pre-start and
post-stop hooks attempt shared flock on both actual execution locks. A separate
lost-channel case requires unresolved occupancy. The interrupted process is the
activation worker, not the persistent guard supervisor.
