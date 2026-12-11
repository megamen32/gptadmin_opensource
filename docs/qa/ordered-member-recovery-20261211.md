# Ordered member recovery — 2026-12-11

## Failure and repair

An ordered node has a replicated membership store as well as a local enrolled identity. Treating the store as evidence that the node is only a writer suppressed its heartbeat and outbound connection. Its writer-side lease expired. Promotion also changed the local auth writer/read-only fields without changing the generation; the snapshot idempotency check then skipped the repair after demotion. An explicitly empty authenticated quorum_hubs advertisement could not remove old Raft queue routing.

The fix keeps membership and connection loops alive across ordered role changes, stops them from contacting the former writer while coordinator, reapplies a same-generation snapshot when local authority metadata differs, and withdraws obsolete quorum routes only after an explicit authenticated empty advertisement. Omitted or malformed advertisements retain the accepted route. Existing bearer and target-scope checks remain enforced.

## TDD evidence

The new component regressions failed on the original implementation for promotion/return, writable-bit repair, replica heartbeat, coordinator routing, and quorum route withdrawal. The focused run including existing bearer-admission, instruction replication and ordered queue tests passes with the fix.

The native regression uses real packaged Node binaries, meshd, a signed roster, owner enrollment, TLS nginx, private network namespaces, and the same original caller. It executes shell commands before failure, during alternate ownership, and after return; then it requires same-generation reader recovery without restarting that reader and initializes MCP directly on it.

- Original installed binary: fbf0160f2a527401770e6dfccc15e452e10c85d0 (1220). The native regression fails because the enrolled ordered reader does not maintain its own snapshot.
- Hotfix binary: fd922575f7f00b72fa5484b7f16337fe61cc3589 (1221), clean manifest. The same native scenario passes.
- The separate packaged OAuth/PKCE MCP release gate passes.
- Public Product CI runs all Go regressions and gates the Linux amd64 package on this native scenario. Private Actions remain disabled.

## Live hotfix acceptance

The supported manager installed the exact hotfix on node-100, preserving its node ID and key. The public GPTAdmin shell target returned hostname admin-node-100. Its auth state is reader, not pending, generation 2569; the obsolete quorum_hubs route is absent. The process reports the exact hotfix revision.

The initially installed public-distribution manager rejected the internal package's fixed proxy-unit name before making changes. The matching manager shipped in the verified internal package validated its exact closure and completed the same revision-checked, drained update. No permission or validation check was removed.

PR #228 was merged into main as 640e398ded99934688e0d84e1f20c1fefd164f1b. Its sanitized public snapshot fdc44a9460eb67674488d79e50cbfd588fff8d57 passed the Linux packaged ordered outage/return gate in Public Product CI run 48805148665.

## CI follow-up

The same public run found a separate stdio cancellation defect on Intel macOS: cancellation during initialization closed the process pipe, but the caller received EOF rather than its context error. A deterministic subprocess regression now waits for the selected request to arrive before cancellation. It fails on the previous implementation in the initialize phase and passes after the fix; the whole mcpclient package passes locally. The small error-selection decision has a pure table test, including deadline expiry and preservation of unrelated EOF.

Build number 1221 already belongs to public source 633ec92117c5. The first candidate used 1222. Concurrent PR #229 also reserved 1222 and added approved filesystem roots plus reader poll-origin recovery; the integrated follow-up preserves those changes and reserves 1223. Existing released artifacts and tags remain unchanged. The full public CI and final integrated deployment are separate release steps.

The integrated native regression also accepts an asynchronous shell receipt: it follows the same task through authenticated MCP Tasks and checks its exact fresh stdout. The accepted command is never resubmitted. This path and the separate packaged OAuth/PKCE gate both passed on the clean 1223 candidate 1c7191d8c963833a3b4e789c9ef14f3195c2aad4. The binary/package revision was 1c7191d8; the updated scenario source was 65163abd (Task polling was not present in the earlier fixture).

## Follow-up review and asynchronous CI callers

The cancellation follow-up now captures the context error immediately after failed I/O, before process cleanup. A deterministic local lifecycle unit test cancels only from cleanup: both encode and decode cases failed before the change (the original transport/protocol cause became context.Canceled) and pass after it. The entire mcpclient package passes. This unit test is not a native integration claim.

The ordinary member-outage SDK scenario also follows an accepted owner-qualified native Task with its original MCP client and bearer. It retains the existing exact stdout, executor identity and one-on-disk-invocation assertions, and never resubmits an accepted command. This addresses the second asynchronous-receipt assumption exposed by the concurrent reader-poll change. Native reruns are recorded separately.

## Final integrated candidate validation

Binary and test-source revision: 8940c9e9d5d8affd093f6dce37bb6a90185f3c54. Package build_version 1223, source_dirty=false; tar SHA-256 6dd6949a41af580071477ac63b051c347199d74a362aae48944d6eb6d47f2e29. Every packaged file hash was checked against its manifest.

- Isolated native ordered mesh: authenticated enrollment, command before/during/after primary outage, one public route, same-generation reader recovery without restart: PASS.
- Isolated ordinary member-outage SDK scenario: all four executors before outage, surviving executors after the 90-second lease expiry, original and fresh clients after recovery, retained writer Task and exactly one invocation: PASS.
- Isolated OAuth/PKCE + MCP initialize/list/ro/exec gate run as the native non-root build user: PASS. Initial wrapper attempts failed because runpy omitted the sibling import path, then because the root wrapper did not match the non-root fixture execution user; both were corrected without changing the product or weakening assertions.
- Go mcpclient suite and integrated membership/filesystem-root suites: PASS. Public mirror CI remains the release-wide gate.
