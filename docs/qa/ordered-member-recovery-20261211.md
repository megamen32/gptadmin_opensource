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


## Follow-up: persistent connections and stale bearer admission

Observed after the coordinator restart: a member dial reached the failover ingress while it routed to that same member. The member accepted its own persistent connection and kept it after the coordinator returned. The original heartbeat fix does not close such a connection.

- Reject ordered-reader and ownerless-view WebSocket admission; reject a node's own enrollment even while coordinator.
- Close established writer-side connections when ordered coordinator ownership is lost.
- Preserve the existing unknown-delivery receipt; no written operation is retried through another transport.
- The native ordered fixture now enrolls through the failover ingress and verifies reader-side WebSocket refusal with its real node credential.
- RED: public Node 1223 (3097e35004587283a8305a2a73811cd5358002ec) accepted the native reader probe with HTTP 101 after membership replication. The new reader-ownership assertion fails. Component tests separately reproduce reader, ownerless, and self-connection admission before the fix.
- GREEN component: real WebSocket tests, including coordinator demotion and unknown-delivery behavior, pass under the Go race detector.

A second race occurred when writer metadata changed before the reader's next control snapshot. A proof could contain the changed authority digest with an older published generation.

- Only a proof matching the original bearer and pinned writer may trigger refresh.
- Release admission capacity and the request generation guard, coalesce concurrent refreshes, fetch the existing authenticated control snapshot, reacquire the guard, and verify the original bearer once more before dispatch.
- The generation guard is shared across request clones. Authorization denial, foreign-token/source proofs, unchanged snapshots and cancellation remain closed; accepted commands are never resubmitted.
- RED: real HTTP allow/revoke requests failed with stale authority; a cloned-request regression exposed a retained generation lock.
- GREEN component: allow executes once, revoked access executes zero times, four concurrent callers share one refresh, conflicting/foreign proofs remain denied, cancellation releases work and capacity. These tests pass under the race detector.

Final clean-package native acceptance and public CI are pending at this source checkpoint.

## Native acceptance completed before the 2026-12-12 integration

Clean binary/package source: f99c35def32baf652ea68f48392b309db0107795, build 1225.
Tar SHA-256: 793bf5ca16ceb0bb310cdb358cf940b3cba80fa7919be91eb20963eab5e94b7f.
Every one of the 16 manifest file hashes was checked. The binary was built before
the OAuth fixture changes in this commit; the fixture revision is separate evidence.

- Native ordered mesh with shared ingress, real enrollment, reader WebSocket refusal,
  before/during/after outage shell calls and same-generation recovery: PASS.
- Native OAuth token issuance, idempotency, immutable readonly scope and stale profile
  version refusal: PASS.
- Full browser OAuth/PKCE: default consent, owner controls, forged consent/PKCE refusal,
  scoped file read/edit and outside denial, commands on/off, pending/new machines,
  delegation ceiling/reload/revocation, and preserved existing profile/role on reauth: PASS.
- Packaged admin APIs: exact embedded instruction bytes, declared root capability,
  inherited versus explicitly empty root tools, explicitly partial audit, unavailable
  journal outside systemd, and served frontend assets: PASS.

The OAuth fixture now follows the owner-confirmed binding contract using the current
profile version and binding revision. A delegated caller remains unable to rebind an
existing connection; the owner performs the authorized update. Reconnect selects the
actual keep-access button. No security assertion was removed.

The 1225 candidate was not deployed. Production advanced independently to 1229 while
this session's ChatGPT connection was unavailable. Integrate the current main and repeat
the changed native OAuth path before opening the PR; public CI and final deployment
remain pending.

## Current-main native acceptance (2026-12-12, candidate 1230)

Integrated base: 73fc0ebd7620a135874dc6c05deb0ac23bbe8482 (production 1229).
Clean binary source: 0b6b7a5a5f24508c4f971804d8b147f2e91a4954.
Package SHA-256: 371129de5f2586718ac347a7bd56ff3c93cc37750b1662f8a3e0f4a3110e1787.
All 16 manifest file hashes and sizes were verified.

- Native ordered mesh: PASS (reader WebSocket ownership, authenticated enrollment,
  one ingress route, exact commands before/during/after coordinator failure, and
  same-generation recovery using the original MCP caller).
- Full native browser OAuth: PASS (two-screen password/rights flow, default rights,
  preserved reconnect profile/role, forged consent/PKCE refusal, file/command scope,
  pending and future machines, delegation, reload, refresh and revocation).
- Native delegated issuance: PASS (owner issuance, HTTP and MCP delegation,
  one commit for concurrent duplicate ID, persisted readonly profile revision,
  stale revision denial and privilege/credential isolation).
- Focused Go race run passed the authentication, connection ownership, OAuth,
  polling, console, audit and root-catalog tests; its sole failure was an older
  instructions test still expecting 404. After updating that assertion to the
  embedded document contract, both instruction regressions passed under -race.
- The package build includes the current frontend. The unchanged delivery-A
  native API checks were already accepted on 1225 as recorded above.

The browser fixture was updated for the integrated Russian UI and password-first
consent. It continues to assert every access boundary; hidden reconnect controls
are checked under the selected keep-access choice. Its SHA-256 is 3d26744dff0f482e8f8337587d5daa609b8b77dd6b78d0eaf54635f3defa559e.
Public Product CI now runs both browser consent and delegated issuance on the
exact Linux amd64 package, as a non-root user in separate private network
namespaces. Chromium installation occurs before network isolation. YAML parsing
and shell syntax validation pass. No private Actions or LLM agents were started.

Public CI, merge and final installed-product acceptance are the next delivery gates.

## Sticky heartbeat connection follow-up (2026-12-12)

The 1230 live acceptance exposed a remaining recovery failure after demotion:
the member kept a writable local snapshot while its periodic heartbeat repeatedly
received the ordered-writer fence. Fresh connections to the enrolled writer worked.
A real HTTP keep-alive regression reproduces a TCP ingress retaining the demoted
backend: RED observed one connection and zero accepted writer heartbeats over two
maintenance ticks.

The fix retires idle HTTP connections after a heartbeat 409. It does not replay the
rejected POST, interrupt an active request, alter the enrolled source, or broaden
caller rights. The following tick reconnects and reapplies the authenticated snapshot
at the same generation. GREEN under the race detector covers the original caller,
retained target restrictions, demotion, membership maintenance and heartbeat cases.

Public Product CI run 48928056474 includes PRs 243 and 244. All product gate groups
except the public Python group passed. Ten failures came from fixture packages
missing the newly required embedded instruction document. The fixture now includes
both exact source documents; the builder validation is unchanged. The focused
Python suite passed 98 tests and 75 subtests.

Candidate version: 1231. Packaged native acceptance, installation and live original
consumer verification remain separate gates and are not claimed by these unit results.
