# BezHands 1.2.6.0: acceptance plan for BezAuthority v0.6

Status: preparation only. No release, live enrollment, credential migration, or change to the 1.2.5.1 authority policy. Use the approved v0.6 plan, not the historical research drafts. The release base must include the exact previous published source. Until 1.2.5.1 is published, test against exact reviewed 1251 candidates and refresh the baseline before release. A 1250 check remains a compatibility control, not the 1260 release gate.

## Work and release gates

1. **Stable logical operation identity.** BezHarness stamps an opaque ID and a scoped monotonic sequence before sending; the model need not emit new fields. Preserve the ID under transport retry, coordinator or Hub change, and a verified renewal of the same access lineage. Reauthorize each retry and preserve isolation across independent grants, users and clients. Same ID plus different canonical command is a conflict. Persist the stale-sequence watermark: old evicted requests return TOO_OLD instead of executing. For clients without IDs, evaluate a bounded hint only for unknown-effect tools; never represent heuristic detection as exact deduplication. Explicit intentional repeats require a new logical request. Measure model tokens without counting transport metadata.
2. **Linux runner survival.** Use a separately managed worker only when existing user authority and service setup support it. Persist the worker identity, bounded redacted output and atomic exit receipt. After daemon loss, return the existing receipt, wait for the exact live worker, or return UNKNOWN; never auto-dispatch a second operation. Prove kill, restart and binary replacement around a one-effect real fixture. Retain the old route by default during mixed-version rollout. Do not equate setsid with systemd isolation. OpenWrt and macOS need native proof; Windows worker survival is out of this phase.
3. **Outcome checks.** An optional read-only, scoped check can establish completed/not-completed/unknown. It must not cause another execution. For repository-owned file operations use expected-value checks, with the write fence applied at commit.
4. **Owner-signed rights.** One full monotonic record per executor and subject, verified with established libraries and existing trust anchors; newer empty rights revoke. Conflicting same-version records fail closed. Verify admission and revocation atomically; document that disconnected executors can apply only revocations they have received. No silent grant migration, no custom crypto primitive, no change to deployed trust without approval.
5. **Effect classification.** Tool schema declares idempotent, transactional or unknown, and whether an ordered coordinator is required. Unknown stays the safe default. Externally supplied hints cannot raise trust or authorize replay.
6. **Coordinator fencing.** A durable executor-side record binds the current number to the approved coordinator. Reject new admissions from the previous number. A previously admitted shell operation can still finish; only transactional effects get an effect-time fence. This new behavior must be disabled until verified and explicitly chosen for deployment. No global exclusive ownership under partitions without an arbiter.
7. **Native acceptance.** Start synthetic router/Pi and 5+2 partition tests with two relays, then real hardware when available. Measure RAM, bytes per operation, latency and prior version behavior; compare equivalent settings. Check old/new executor and Hub interoperability, duplicate/unknown semantics, token counts, successful rollback and absence of access expansion.
8. **Envelope confidentiality.** First verify what the existing Iroh transport encrypts end to end using a benign isolated fixture and official transport documentation. Add another envelope only if required; use established secure libraries and do not expose credentials or service ports to public relays. Keep this track separate from coordinator adoption.

## Existing isolated evidence

- [Bounded TLA+ model of U3–U5](qa/authority/README.md): two executors, two coordinator keys, policy changes, operation replay and watermark retirement.

In the 1262 candidate, `tools/list` with `detail: "full"` and full Hub `schema` return `_meta["io.gptadmin/effect"]` with `class` and `requires_ordered_coordinator`. Native file transfers retain per-action declarations. Mixed or external operations default to `unknown`; metadata never authorizes replay. The compact catalog stays unchanged. Verified by both `test_full_catalog_effects` process contracts; coordinator enforcement is a separate gate.

- **1. Identity:** Native operation ID survives OAuth renewal on the same connection and rejects changed content and unrelated grants. BezHarness stamps the stable logical ID in its separate repository. The integrated native opt-in sequence preserves the original receipt across restart and rejects a retired sequence after eviction. The separate BezHarness SQLite/HTTP prototype passed the reconnect and fail-closed tests, but a production-verified expected executor binding is still required. No sequenced operation falls back to legacy.
- **2. Worker:** An opt-in non-root Linux/systemd ShellMCP worker returned the same authorized receipt, stdout and exit status after clean daemon stop and SIGKILL. A cancellation after restart produced no effect. Actual non-root Linux packages passed replacement and rollback in both legacy and sequence-v1 with a live worker and unchanged original receipt. The Hub was a local fixture for this package check; installed-defaults migration gaps, bounded store rollover and non-systemd acceptance remain open.
- **3 and 5. Outcomes and effects:** The native file operations declare conservative effects; an opt-in authorized read retrieves an existing outcome, including a checked file replacement, without running it again. Unknown shell effects stay unknown.
- **4 and 6. Rights and fencing:** The signed local helper verifies complete owner policy and fencing against a pinned key, intersects with existing authorization, and durably denies conflicts and stale records. The narrow opt-in standalone loopback signed /exec path also passed one real command plus replay, revoke and stale coordinator denial. Distributed delivery and enrolled queue admission are still separate gates.
- **7. Topology:** Synthetic 5+2 through two local HTTP relays passed on the integrated branch: the original write occurred once and stale or foreign authority did not admit another command. This does not prove seven real voters, router/Pi performance, or actual partition recovery on the fleet.
- **8. Relay:** The isolated Iroh 1.5.0 relay-only named-service fixture passed authenticated peer delivery, one callback for a duplicate and rejection of changed content under the same ID. This is not proof that GPT Admin application payloads stay end-to-end encrypted on every HTTP/WS path. No new transport envelope has been adopted.

## Native worker acceptance on a disposable Linux host

Use a verified test host with an unprivileged user systemd instance. Record
the checked source commit, host architecture and both tested package digests.
Do not use a production executor. The worker fixtures launch disposable
transient services; a skipped fixture means no result.

With Bash and `set -o pipefail`, check the real process restart:

```bash
GPTADMIN_TEST_NATIVE_EXECUTOR_RESTART=1 go -C go-shellmcp test -count=1 -json \
  ./internal/server -run '^TestNativeDetachedAuditedWorkerPersistsReceipt$' \
  | python3 tools/check_worker_native_results.py runtime
```

For installation, replacement and rollback, supply the two verified
disposable fixture executables using `GPTADMIN_TEST_WORKER_PACKAGE_A` and
`GPTADMIN_TEST_WORKER_PACKAGE_B`. Select both
`TestNativePackagedShellMCPWorker` and
`TestNativePackagedSequencedShellMCPWorker`, keeping the same Go JSON
format and piping to `check_worker_native_results.py package`. Verify
the fixture artifact digests independently. The report checker only confirms
that the selected cases ran and passed; it does not attest platform,
authority, source, artifact provenance or production readiness.

The checker was exercised against actual native Go JSON from an unprivileged,
isolated x86-64 systemd user fixture. It rejected a skipped runtime test
despite package-level success and accepted the subsequently executed restart
test. Both package fixtures passed upgrade and injected-failure rollback in
legacy and sequenced mode. Those two distinct fixture binaries used the same
reviewed source (`43c6033a`) and different test build versions (12601 and 12602);
they are not published update artifacts. These results do not cover ARM
hardware or a mixed-version fleet.

## Release admission checkpoint

- **Released baseline:** the current candidate contains the exact private
  source of stable 1.2.5.1 (`e733ec2e14b3e012fc036566b9b9acb9c3529826`,
  public tag `f489f75df67ab80c908f25a814288407271e474b`). A prior Linux
  candidate built from `b403c883` switched and rolled back from the official
  stable 1.2.5.1 package through both tested listener paths. The original
  receipt returned on the first attempt and the effect ran once. Rebuild and
  repeat this acceptance on the final 1.2.6.0 candidate; the earlier canary
  does not establish final-artifact or wider platform acceptance.
- **Tagged sealed queue:** the current test-only rehearsal keeps the author's
  original sealed request through the Hub and ShellMCP journals, applies only
  locally stored owner rights, observes one execution and no new outbound IP
  connections, and returns the original terminal receipt after an ACK loss.
  It does not enable the normal public queue route. Keep first terminal
  commit after restart, independent Hub transfer, and production authority
  separate; never claim coverage by redelivery to the same process alone.
- **Update discovery:** the integrated isolated Git/HTTP/TLS rehearsal has
  one retrieval and no history scan when current, stops at the installed
  anchor in an immutable ordered snapshot when newer, and defers on source,
  freshness, certificate, or provenance failure. The old timer behavior is
  unchanged. Choose and validate the approved publisher-owned channel ref and
  HTTPS reader, then compare the real shadow against the existing selector
  without installation before making it the default.

- Keep the exact published previous release and verify the upgrade from it. The private candidate merge `513f1cc9` is a rehearsal only. It preserved the reader drain and the sequenced admission checks during combined queue publication; it is not the eventual published 1.2.5.1 source. A refresh
  (`f8413a64`) combined reviewed 1.2.5.1 candidate `7003ab3b` and 1.2.6.0
  candidate `3816203c` while retaining the two previously reconciled Hub
  files byte-for-byte. Seven Python tests and the selected Go Hub queue and
  ShellMCP authority suites passed. This proves neither a stock-reader
  upgrade nor the final released 1.2.5.1-to-1.2.6.0 transition.
- The end-to-end loopback now also checks the entire workflow-visible normalized JSON, across a dropped reply and a new process, for both exit 0 and exit 7. The actual command ran once; the re-pinned route was refused. It uses a test-only trust fixture, not a production binding provider. The canonical legacy and recovered fixture outputs also matched in an offline tokenizer: 72 tokens with `cl100k_base` and 71 with `o200k_base` for both exit codes. No actual model call or full prompt was measured.
- The installed non-root Linux rollback and upgrade, sequenced and legacy, preserve the original worker and protected result. Embedded or unsupported worker paths cannot acquire the experimental worker through the opt-in. The bounded worker quota still fails closed, not by deleting an uncertain record.
- Signed policy enforcement for standalone loopback is not proof of enforcement for the ordinary native queue. The original authorization witness across durable replay is still missing there. The complete compatible owner/restore inventory is likewise required before production can enable bound admission.
- The ShellMCP server test binary cross-compiled for Linux ARM64, macOS ARM64 and Windows AMD64 with CGO disabled. Linux ARM64 was also tried under QEMU user-mode on x86-64: the single protected effect and the embedded worker admission check passed. The host refused a child re-exec of the ARM binary, and cancellation and timing tests did not pass under emulation. This is not a hardware, native systemd, OpenWrt, Pi, or Windows worker acceptance result.
- Small Linux loopback measurements and the synthetic 5+2 routing scenario are not fleet, OpenWrt or Pi acceptance. The actual hardware, mixed-replica restoration and production capability remain unverified. Default behavior and live services stay unchanged.
