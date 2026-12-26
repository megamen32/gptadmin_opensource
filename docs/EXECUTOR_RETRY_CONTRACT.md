# Executor operation retry contract

Native `shell_exec` callers may generate an opaque ID before the first
delivery and pass it in `params._meta["com.gptadmin/operationID"]`. It
is a client transport field, never an extra tool argument or a source of
rights. Reuse it only for another delivery of the exact same invocation.
During mixed deployments also send the same ID as
`params._meta["com.gptadmin/idempotencyKey"]`; older hubs ignore the new
metadata field. New hubs reject disagreeing values and require a verified
OAuth connection ID for the new field. Separate grant lineages stay isolated.
This ingress does not establish client rollout or retention beyond the
existing journal.

The same field on the Hub tool `exec` numbers the whole script. The Hub derives
one operation per write call from the number, the target, tool and arguments,
and the order of equal calls. A repeated script therefore returns the results of
the writes that already happened and starts only the missing ones.

Use a UUIDv7 created right before the first delivery. The Hub refuses one older
than 10 minutes with `operation_too_old`, because the journal may no longer know
its first run. Nothing starts then; read the job or check the effect. Other
forms carry no time and are protected only for the replay window.

## Commands without a number

The Hub issues the number itself. The same command, with the same target, tool
and arguments, from the same connection and the same chat counts as a repeat only
while the client has not received the answer to the first one. ChatGPT and Claude
name the chat in the call metadata; without it the whole connection is one chat.

- the client's connection closed before the Hub answered, or the Hub died: for
  5 minutes the next equal command gets the first one's result, marked
  `repeated_call`, or joins it while it runs. A command that started more than
  10 minutes ago is never a repeat: the executor may have forgotten its key. The
  Hub keeps at most 4096 such notes; past that a repeat is not recognized;
- the first one was answered: an equal command runs again;
- both wait at once: both run.

So a second run that a person asks for happens. After a lost answer it takes one
more call, also when the person stopped waiting and sent the command again on
purpose: `repeated_call` says that this is the earlier call, whether it is still
running, and that the next equal call starts a new run. A new `idempotency_key`
starts one at once. The Hub keeps this as small notes with hashes and random keys in
`unanswered-operations` of its configuration directory, and removes a note once
the answer is sent. An answer that was sent but lost on the way cannot be seen.
Direct calls to child MCP tools outside `exec` are not covered.

An answer that cannot say whether a command ran has the code
`task_outcome_unknown`, says not to send the command again, and carries
`next_call`: a ready `ro` call that reads the saved record, or the list of the
caller's latest tasks when the delivery itself was not confirmed. It never runs
the command. The unknown answer counts as delivered, so an equal call after it
runs again. A `tools/call` whose delivery to the leading Hub was not confirmed is
answered with HTTP 200 and a tool result, because MCP clients hide the body of an
HTTP error; other requests keep 502. An unknown outcome never carries
`executed: false`. `mcp.tasks.wait` that ends before the task does carries the next
wait in the same `next_call`. A 502 or 503 page of a proxy in front of the Hub
cannot carry any of this.

For a keyed target operation, a Hub derives an opaque identifier from the verified subject, client, stable authorization grant, target, tool and client key. Bearer bytes, token rotation, profile/display names and launcher attribution are not the identity. Each retry still passes the current access and receipt checks. OAuth refresh and managed-token rotation carry forward the original grant identifier; separately issued grants remain distinct. Legacy OAuth access tokens without a grant identifier must refresh before submitting a keyed operation; the Hub refuses them before execution rather than conflating siblings.

The executor claims the operation in durable target-local storage before claiming the delivery job or starting an effect. Different Hubs may supply different job IDs. Matching live retries wait for the original execution; conflicting payloads are refused. On completion a durable outbox receipt and bounded replay record are written before delivery. The original PID and start time belong to that receipt. A missing result after a crash is **unknown**, not permission to repeat a command.

`SHELLMCP_REPLAY_WINDOW_SECS` sets the completed-key replay window in seconds (default 900). The journal has 256 shards of 32 exact slots and bounds cached receipt bytes per slot to 16 KiB. Acknowledged completed keys are collected incrementally after the window. Unacknowledged original receipts keep their slot and retry in the background, including across restart; full shards stop admitting new distinct operations rather than deleting pending receipts. An orphan is checked against its per-operation live lease and durable outbox; absent evidence of completion is marked unknown. Unknown operation identities are compacted to a fixed-size fail-closed filter, which can eventually refuse an unrelated key on a false positive. This is a safety tradeoff, not a proof of exactly-once shell effects.

The executor ledger does not make checkpoint restore atomic, reconcile external effects, or add cross-target transactions. A reply lost after a side effect may remain unknown. Progress reports are best effort, not completion receipts; the spawn hook is called only by the operation that actually executes. Queue envelopes and direct executor callbacks carry the opaque field additively; caller-origin and process-placement metadata are separate. A different Hub can deduplicate only when its independently authenticated grant has the same stable identifier; separate reauthorizations are deliberately separate grants.

Legacy refresh records recover identity from their own durable record, not from callback, time or label. Reauthorization creates a different grant unless explicitly linked by consent.

The Hub leaves keyed work queued until authenticated acceptance. A non-leasing capability probe and poll use the same ingress; old executors cannot lease keyed work. The executor stages encrypted offers and retries acceptance after restart. Handoff and replay share 128 slots. An encrypted offer holds the command with all its input, up to 8 MiB. A larger one fails before execution with `durable_offer_too_large`; send such data with `file_share`. Executors before 1278 refuse any offer over 16 KiB with the same code. Direct keyed callbacks require a reservation. Internal unstaged duplicates can pack multiple receipts for one operation into an existing 16 KiB slot; this finite fallback does not replace admission. Storage statistics traverse legacy directories in batches.

`TestPublicHubRestart301` submits 301 distinct keys via authenticated `/mcp-relay/call`, interrupts result delivery, closes both services and reopens them from disk in the same test process. Each retry must retain its job ID, every `/mcp-relay/job/` readback must complete and every marker must occur once. A separate oversized request must fail without execution. `TestRealHubQueueSaturationRestartReadback` separately seeds 301 jobs for one operation to exercise saturation, independent traffic and ACK cleanup. Neither simulates power loss.
