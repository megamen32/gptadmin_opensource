# Executor-local policy and coordinator fence foundation

This is an isolated opt-in foundation for stages 4 and 6 of 1.2.6.0.
No production route, configuration, trust store, worker or election consumes
it. The private adapter accepts an explicit owner Ed25519 public key from
trusted process configuration, not from caller headers or records. It
verifies standard Ed25519 over deterministic JSON, with distinct
gptadmin:owner-policy:v1 and gptadmin:coordinator-fence:v1 domains. The payload
includes the pinned owner, executor, subject, revision and complete canonical
rights for policy, or owner, executor, coordinator and epoch for the fence.
Changing the trust anchor when reopening existing state is refused. No live
key loading, enrollment, alternative authenticated offline transport or HTTP
surface is introduced. Admission intersects the signed policy and coordinator
fence with the existing authorizer for the same request; a grant from this
module alone cannot authorize an operation. Actual product wiring must bind
the claimed transport identities to verified enrollment and use the exact
authorized operation for its durable reservation. These are release gates.

The local store orders full policy records per subject under the pinned owner
and executor. Exact canonical replay is unchanged; stale revisions are
rejected; an authenticated same-version conflict quarantines that subject
until a newer complete record. An empty newer record revokes all rights.
Similar conflicts in the coordinator record quarantine all new admissions
until a higher epoch from the approved owner names an approved coordinator.
The executor does not infer a lease or grant from health, reconnect or timeout.

The same local lock orders persisted revocations, fencing changes and the
admission reservation. Its callback is for the existing executor's bounded
durable reservation only, never launching a process under the policy lock.
An already admitted operation may finish; this does not add effect-time
fencing for shell or transactional effects. Disconnected executors only
apply fencing and revocations they received. Nothing here provides fleet
wide exclusivity under a partition or protection against restoration of
a stale disk snapshot by the operator.

The foundation is locally verified on Linux. It requires a private,
executor-owned POSIX directory and atomic local filesystem operations.
It refuses a missing or invalid record in an already initialized directory
rather than inventing a new policy. A synced dirty marker left by an interrupted
policy/fence commit prevents further admission; it is not automatically
cleared. Recovery must be authenticated and preserve the monotonic history;
do not clear the marker or replace the state with an empty file. No production
recovery command is included. No native Windows or router claim is made.

## Optional standalone executor integration

An isolated Linux fixture uses the existing synchronous ShellMCP HTTP
<code>POST /exec</code> route on a loopback-only listener, with the established
HTTP request signature and nonce verifier. An optional signed file route is described below.
This mode is disabled by default and unavailable with a non-loopback address,
Hub connection, queue, heartbeat, SSH execution, or stdio. Other routes except
the existing version response and explicitly enabled file route are blocked rather than silently
bypassing the signed gate. Existing standalone and fleet defaults are unchanged.

To explicitly select it, <code>SHELLMCP_LOCAL_AUTHORITY_CONFIG</code> identifies an
absolute 0600 local JSON file directly under the existing 0700 service identity
directory. Its fields are <code>owner</code>, <code>executor</code> (the actual
persistent ShellMCP identity ID), <code>subject</code>, <code>owner_public_key</code>
(the separately approved Ed25519 public key, base64url), <code>coordinators</code>
(the approved coordinator IDs), <code>legacy_coordinator</code>, and
<code>signed_state_file</code> (another protected direct child of the identity
directory). That file contains the complete signed <code>policy</code> and
<code>fence</code> records; atomically replace it rather than editing it in place.
The local approval file binds the sole existing legacy HTTP verification key
and the exact subject to the selected coordinator. It does not enroll a
different peer or authorize bearer-only requests. The owner key cannot equal
the old coordinator signing key. Changing the pinned key or subject in place
is refused; there is no automatic trust migration.

The old HTTP signature must cover the entire JSON execution request including
a positive <code>authority_epoch</code> and a normal time-bounded executor
<code>authority_request_id</code>. The adapter combines that verified request
with the owner policy right <code>shell.exec</code> and the selected local fence,
then reserves the request ID in the existing executor journal while holding the
authority lock. Only then can the old synchronous path start the command. A
retry of a previously reserved ID is refused; this mode does not promise result
reattachment or replay a stranded reservation. It does not revoke a command
already admitted. Valid state files are reread on new admissions; replacement of
a local file is not instant revocation of commands already admitted. No native
offline owner distribution, rekeying, new coordinator onboarding, authenticated
peer routing or partition-wide exclusivity is claimed.

## Native durable queue: missing release prerequisite

`POST /file/replace-ordered` also requires `ordered_file_root` in the protected
config, a canonical directory separate from identity storage, existing local
write access, and the signed `file.replace.ordered` right. Sign the exact JSON
body (maximum 1 MiB) as for `/exec`, with `authority_request_id`, `authority_epoch`,
absolute `path`, lowercase `expected_sha256` and `data_base64`. A dispatch ID
is consumed before staging. The executor checks the existing file digest under
the cooperating directory lock, reloads signed state and holds the admission
fence across rename. Success returns the request ID and new `sha256`. Conflict
means duplicate or digest mismatch, not proof of an earlier outcome. Do not
retry an uncertain response with a new ID. External writers ignoring the lock
are outside this guarantee. Addressed file transfers need no coordinator.

Do not enable this gate on the native queue based on the standalone proof.
The first-effect seam is inside the existing operation journal's first-run
callback, around the durable dispatch claim and before detached worker or shell
launch. Queue accept only acknowledges delivery. The same guard must receive
the same evidence when a staged offer is recovered after a restart.

The complete signed policy authorizes a scoped right, and the signed fence
authorizes a coordinator and epoch. Neither signs an operation. The existing
sequenced operation ID is checked by the Hub against enrollment and lineage
but is not an executor-verifiable authorization assertion. Queue caller and
origin diagnostics, optional filesystem-only ACLs, receipt IDs, and a
signature on the executor's outgoing poll are not substitutes.

Before introducing a native gate, demonstrate that the executor can check
the original authenticated command (operation ID, subject, access lineage
and canonical action), its own addressed signed owner policy, and the locally
known coordinator identity and epoch. The executor must retain the existing
independent authorization decision, not infer it from a successful queue
response. The owner's policy, the command's original authentication and the
coordinator's routing role are separate; the writer does not issue a
per-command permit or receive an online check. Recovery must preserve the
same proof using protected local state. Keep native and legacy behavior
unchanged while this integration is unavailable.

Minimal acceptance once such evidence exists: on the real isolated native
queue, run one inert marker with valid original authorization, then recover the
same receipt without another effect. A missing or mismatched binding, altered
canonical action, newer empty owner policy, or stale coordinator must launch
no fresh effect, including on recovery of a staged offer. Work already admitted
may finish; this is not retroactive shell revocation or a partition-wide lease.


## Isolated offline process witness

The Linux test TestOfflineStandaloneExecutorMakesNoOutgoingIPAttempts uses
a separate instance of the real ShellMCP server and its existing signed
synchronous standalone /exec route. It pre-installs signed addressed rights
and a fence, restarts that instance, and sends one pre-signed request with
one receipt and one filesystem effect. No writer or coordinator listens.
External strace follows descendant processes and observes connect and
addressed send attempts, including failed IPv4/IPv6 calls; string decoding is
disabled and no HTTP body or trace content is printed. The positive fixture
requires zero attempts from startup through shutdown. For the negative
control the otherwise identical command attempts one connection to a closed
loopback port, and the same zero-attempt assertion must fail.

Variations are deliberately opt-in: set GPTADMIN_TEST_OFFLINE_IP_OBSERVER=1
to run, and set GPTADMIN_TEST_OFFLINE_FORCE_CONNECT=1 as well only for the
negative control. The fixture is not a native queue test or an offline
authorization claim for a polled or staged offer.

## Opaque command transport rehearsal

The optional queue wire field original_command holds exact original bytes
(base64 as part of JSON serialization, up to 16 KiB decoded). No existing
HTTP/MCP route populates the field, and no existing executor advertises
original_command_v1. A capable durable poll is necessary, not sufficient:
the Hub also requires an immutable byte value already stored with the
original pending Job in its existing sealed payload. Ordinary projections
never include it. Its wire variant does not carry executable legacy command
arguments. Jobs without the field keep their previous representation.

The executor's existing encrypted pending offer can preserve the bytes over
restart. Changing them on an already staged Job is a conflict, including
replacement or removal. It does not interpret the contents, sign them, or
assert who supplied them. Execution and acknowledgement remain unavailable
through both fresh dispatch and restart recovery until verified end-to-end
admission is wired. The transport does not add a per-command writer call.
The existing independent authorization, addressed signature verification,
and native offline process receipt are separate acceptance gates. Cross-Job
replay still belongs to the existing operation journal, not this transport.

## Internal v0.6 original-envelope verifier

This private package is a read-only check, not ingress or executor wiring.
It pins curve25519-voi v0.0.0-20261124131029-91a58be5f96f for its official
ZIP-215 verification preset and zeebo/blake3 v0.2.4 for BLAKE3. Tests use an
ordinary published RFC 8032 positive signature vector and the official
BLAKE3 empty-input vector. These validate the selected library APIs and are
not a cross-language test of this envelope encoding.

The research specifies fields, not complete wire bytes. This internal draft
uses different domain/type labels for Rights, Op and the command digest,
each framed as deterministic Go JSON. As in the separate legacy owner policy
this is typed Go marshaling, but legacy signatures do not qualify. Unlike
the existing HTTP signature, the bytes do not depend on method, path, nonce
or timestamp. The original signed operation binds the exact expected local
domain, executor, subject key, ID, sequence, tool, action and canonical
argument bytes. Go JSON argument canonicality rejects duplicate fields and
alternative formatting; this is not an RFC 8785 profile. The independently
installed full signed Rights determine scope, expiry and allowed effect
classes. Tool effect and ordering are supplied by the existing trusted
registration, never inferred from caller metadata.

The check cannot import grants, mutate installed state, reserve an operation
or authorize ordered tools; it denies ordered tools until their independent
coordinator gate exists. The legacy opaque-subject Rights evaluator is not
silently treated as v0.6. Author issuance, on-disk integration of full
Rights, wire encoding agreement, original command envelope transport,
ordered coordinator admission and execution remain separately reviewed
release prerequisites. No writer per-command interaction is used here.

## Internal v0.6 installed-rights storage

The opt-in local store separates its v0.6 internal draft state from the legacy
opaque-subject policy directory. It pins domain, executor identity and owner
public key before accepting updates. The index is the full subject key under
that exact executor. Records are owner-signed complete Rights; changing the
owner anchor in place is refused. The existing private filesystem's lock,
sync-and-rename commit and interrupted-commit marker protect the file. No
additional cipher or new authorization service is involved.

A higher revision replaces the complete grant, including empty revocations.
An older revision is rejected, and a conflicting equal revision quarantines
the scope until a genuinely higher complete record. An exact replay is a
no-op. Foreign or unsigned updates leave the store unchanged; reopening
reverifies every stored signature and fails closed on tampered contents,
without rewriting them. This is executor-local state, not protection against
operator-controlled full-disk rollback or a partition-wide revocation claim.

The read API is a snapshot for a trusted local caller. These tests do not
prove that Rights delivery and operation reservation share a lock: that
requires integration with the existing executor journal. No runtime default,
writer round trip, production trust configuration or dispatch behavior is
changed.

## Local Rights-to-operation claim rehearsal

A private adapter can now hold the same Rights file lock used by a full
record update while checking the original envelope against the exact
installed grant and creating its existing sequenced operation-journal
claim. The order is Rights lock, operation shard lock, then nonblocking slot
lease. No older journal, queue or result path acquires the Rights lock.
Rights is released before waiting on a slot or invoking an effect.
The existing queue publish guard and runtime defaults are unchanged.

The adapter requires an actual matching local executor identity, an existing
opt-in sequenced journal and no Hub client. The private journal namespace
derives from domain, executor and subject key, never the revision of rights.
The effect is outside the lock and does not become transactional. A claim
or effect may already have happened when persistence becomes uncertain;
the adapter will not report success without a durable recorded result.
Restart and exact authorized retry use the existing journal, not a new
claim or execution path. A changed sequence for a still-retained stable
request ID is rejected; this does not add a separate operation ID index
after ordinary retention.

Focused acceptance covers revoke-before-admission (no journal file/effect),
an actual revocation while an already-admitted test effect is held at a
barrier, restart with the revoked grant, original durable-result replay
after renewed rights, and lost completion after an effect (unverified and
no replay). This is an isolated local claim seam, not native queue wiring,
an execution transaction, carry processing or ordered coordinator admission.

## Native embedded queue offline acceptance (still red)

An enrolled local identity can reach the real embedded Hub handler, but its
ordinary polling request does not declare the original-envelope transport.
A durable sealed pending fixture gets HTTP 503 with `executed:false` and
remains pending. This test uses the same embedded context marker and Hub
middleware as the production Node, but the pending bytes are an inert
transport fixture, not an accepted signed command. It does not show
successful execution or measure zero network attempts.

The ordinary embedded client may change origin and fall back to HTTP. The
Hub may independently forward its capability probe, poll, accept and result
to a member writer, and the outer handler may verify quorum leadership
before reaching its local fallback. Thus setting `LocalQueue` or calling
`Handler().ServeHTTP` is not an offline guarantee. Keep that legacy route
unchanged. A restricted in-process path requires a private non-HTTP
authority marker and no remotely routable transport for *every* step. The
same enrolled identity and sealed local offer must own the poll, acceptance,
recovery and receipt. The executor must verify the original signed action
and current installed addressed Rights, make the existing durable claim,
and refuse generic dispatch on uncertainty. Do not fabricate a new
per-call writer permission or bypass existing authority gates. Restrict any
first positive demonstration to class A and explicitly admitted local
action; it does not demonstrate ordered or fleet operation.

Acceptance remains: pre-delivered rights survive executor restart; one
allowed exact command yields one durable receipt and one effect; old or
ambiguous outcomes never replay an effect; foreign or unsigned requests
create neither claim nor effect. Observe all IP network attempts externally
with a disposable negative control that deliberately attempts one loopback
connection and never prints payloads.
