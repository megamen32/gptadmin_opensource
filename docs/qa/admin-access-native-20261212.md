# Atomic client access: native acceptance, 2026-12-12

## Product contract

Delivery B implements API-02 and API-03 of the approved admin API follow-up.
A single conditional transaction persists the role, binding, any scoped profile
copy and an actor-bound idempotency receipt. The client supplies a stable
request key, binding revision, profile revision and confirmation. Unknown browser
responses are recovered by reading the original receipt; undo is a new change
conditional on the revision that was applied.

The inventory separates logical connections from refresh credential history,
reports server capabilities and verified last contact, and uses bounded cursor
pages. Modern scoped OAuth cannot be promoted to a legacy owner role; the server
returns reconnect_required without advancing the binding revision. Revocation
rejects subsequent access and refresh use while already admitted work may finish.
The existing bodyless, null and empty-object DELETE contracts remain supported.
An explicitly supplied conditional field never falls back to unconditional revoke.

## Test evidence

The first clean native package was built from
c91e910560ef17dbbc8ebfc0eef9d02b41dfe05b, version 1235,
SHA-256 621e1c1d1388374d0ee74f3f8decf17a9f1c1d060ec9d55f68a103bfac68857c.
It contains the actual React build, Node, executor and verified mesh tools.
The final release package is rebuilt after committing the completed fixtures and
this record; its manifest and public CI identify the final source revision.

- Frontend: 378 tests in 36 suites passed; TypeScript/Vite build and ESLint passed.
- Legacy DELETE regression: the new handler tests first reproduced seven
  compatibility failures; the fix and the three existing cross-process revoke
  regressions then passed under the Go race detector.
- Native browser acceptance: 19.1 seconds, exit 0. Real Chromium, owner session,
  PKCE, local Node and executor; only the browser response is deliberately lost
  after a real commit. The tests cover one role/profile write, conditional undo,
  page reload with the same request key, readback without another mutation,
  an intervening external revision, one scoped profile copy, preserved opaque
  ACLs, executor read inside scope and denied outside read/write.
- The same browser run covers actual scoped OAuth onboarding, rejected legacy
  owner assignment, access/refresh revocation for scoped and legacy OAuth,
  survival of another connection, separate paged credential history, stale
  cursor detection, persisted receipts after restart, and a 390px viewport.
- Native ordered acceptance: 116.6 seconds, exit 0. The receipt and binding
  survived both Node restarts, a sticky TLS ingress route, writer failover and
  primary return. An explicit fixture retry returned the same operation ID
  without advancing the revision. Existing shell/child operations remained
  exactly once and old Tasks receipts remained readable.

Both native fixtures run in private network namespaces with loopback-only test
services and temporary credentials. No production authorization state is used
for these scenarios. No LLM agents are started.

## Release gates

The canonical public workflow runs both the browser contract and ordered
client-access scenario against its exact packaged Node. Private Actions are
not used. A PR, a sanitized publication, successful public CI and native
rolling deployment are separate gates; the component results above do not
claim those steps have already completed.
