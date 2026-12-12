# Ordered coordinator idle queue recovery (1236)

The elected ordered coordinator can retain `GPTADMIN_AUTH_MODE=reader` and an
enrollment writer URL. Queue ownership must follow the fresh ordered role.
Previously, a pending local command could run successfully, but the next empty
poll used the saved writer URL and failed on the former coordinator.

The fallback now excludes the current ordered coordinator. Both idle forwarding
branches recheck the role immediately before proxying, including a promotion
that happens while the local polling window is in progress. Existing executor
credentials, physical identity checks, dispatch fences, TLS verification,
ordinary reader forwarding, and mutation retry rules are unchanged.

## Regression evidence and release gate

`TestOrderedIdlePollUsesCurrentCoordinator` failed before the patch in both the
already-promoted and promotion-during-poll cases: HTTP 503 and one unexpected
forward, where local HTTP 200 and zero forwards were required. The focused
post-patch race run passed (16.838s test time), including the saved hub-list
case, demoted reader forwarding, invalid executor credential, ordinary fallback,
ordered member recovery and coordinator queue tests.

The real two-Node fixture `tests/e2e/node/ordered_mesh.py --member-recovery
--ws-recovery --client-access` now observes the actual embedded executor through
a full 60-second idle window after promotion. The 55-second production queue
budget remains in effect. Nginx request duration and completion time distinguish
an old in-flight poll from a new request to the former writer. A real command
after the idle window verifies that polling and execution remain alive.

An initial manual native probe using SHELL_TOKEN was rejected with HTTP 401
because the embedded executor correctly uses a separate random per-process
credential. That probe was replaced; this fixture error is not counted as a
product regression.

Release acceptance requires this updated native fixture against the exact
clean candidate artifact, followed by public CI and the canonical updater with
drain and revision CAS. Native results, package hash and deployed revisions are
recorded in the PR/release receipts. No production authorization is relaxed.
