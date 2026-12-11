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

The remaining integration step is the reviewed PR and its sanitized public CI result; live hotfix acceptance does not substitute for that result.
