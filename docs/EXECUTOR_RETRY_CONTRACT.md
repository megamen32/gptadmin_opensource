# Executor operation retry contract

Native `shell_exec` callers may generate an opaque ID before the first
delivery and pass it in `params._meta["com.gptadmin/operationID"]`. It
is a client transport field, never an extra tool argument or a source of
rights. Reuse it only for another delivery of the exact same invocation.
During mixed deployments also send the same ID as
`params._meta["com.gptadmin/idempotencyKey"]`; older hubs ignore the new
metadata field. New hubs reject disagreeing values and require a verified
OAuth connection ID for the new field. Separate grant lineages stay isolated.
This ingress does not establish client rollout, automatic retries for
unkeyed calls, Code Mode batching, or retention beyond the existing journal.

For a keyed target operation, a Hub derives an opaque identifier from the verified subject, client, stable authorization grant, target, tool and client key. Bearer bytes, token rotation, profile/display names and launcher attribution are not the identity. Each retry still passes the current access and receipt checks. OAuth refresh and managed-token rotation carry forward the original grant identifier; separately issued grants remain distinct. Legacy OAuth access tokens without a grant identifier must refresh before submitting a keyed operation; the Hub refuses them before execution rather than conflating siblings.

The executor claims the operation in durable target-local storage before claiming the delivery job or starting an effect. Different Hubs may supply different job IDs. Matching live retries wait for the original execution; conflicting payloads are refused. On completion a durable outbox receipt and bounded replay record are written before delivery. The original PID and start time belong to that receipt. A missing result after a crash is **unknown**, not permission to repeat a command.

`SHELLMCP_REPLAY_WINDOW_SECS` sets the completed-key replay window in seconds (default 900). The journal has 256 shards of 32 exact slots and bounds cached receipt bytes per slot to 16 KiB. Acknowledged completed keys are collected incrementally after the window. Unacknowledged original receipts keep their slot and retry in the background, including across restart; full shards stop admitting new distinct operations rather than deleting pending receipts. An orphan is checked against its per-operation live lease and durable outbox; absent evidence of completion is marked unknown. Unknown operation identities are compacted to a fixed-size fail-closed filter, which can eventually refuse an unrelated key on a false positive. This is a safety tradeoff, not a proof of exactly-once shell effects.

The executor ledger does not make checkpoint restore atomic, reconcile external effects, or add cross-target transactions. A reply lost after a side effect may remain unknown. Progress reports are best effort, not completion receipts; the spawn hook is called only by the operation that actually executes. Queue envelopes and direct executor callbacks carry the opaque field additively; caller-origin and process-placement metadata are separate. A different Hub can deduplicate only when its independently authenticated grant has the same stable identifier; separate reauthorizations are deliberately separate grants.

Legacy refresh records recover identity from their own durable record, not from callback, time or label. Reauthorization creates a different grant unless explicitly linked by consent.

The Hub leaves keyed work queued until authenticated acceptance. A non-leasing capability probe and poll use the same ingress; old executors cannot lease keyed work. The executor stages encrypted offers and retries acceptance after restart. Handoff and replay share 128 slots. An encrypted offer over 16 KiB fails before execution with `durable_offer_too_large`. Direct keyed callbacks require a reservation. Internal unstaged duplicates can pack multiple receipts for one operation into an existing 16 KiB slot; this finite fallback does not replace admission. Storage statistics traverse legacy directories in batches.

`TestPublicHubRestart301` submits 301 distinct keys via authenticated `/mcp-relay/call`, interrupts result delivery, closes both services and reopens them from disk in the same test process. Each retry must retain its job ID, every `/mcp-relay/job/` readback must complete and every marker must occur once. A separate oversized request must fail without execution. `TestRealHubQueueSaturationRestartReadback` separately seeds 301 jobs for one operation to exercise saturation, independent traffic and ACK cleanup. Neither simulates power loss.
