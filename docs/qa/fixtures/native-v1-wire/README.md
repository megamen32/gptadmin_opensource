# Finite native v1 signed-wire fixture

Private QA only. The nested module is not a runtime dependency. It
registers no action, creates no credential or trust configuration,
performs no shell execution, and changes no HTTP ingress, queue, Rights,
coordinator admission or rollout default. The Python harness creates
fresh disposable fixture signers in memory and supplies the trusted
fixture subject public key separately from the received record.

Candidate isolated wire labels: `bza/native-op-v1` and
`bza/native-command-v1`. The inner restricted JSON argv profile
`native-shell-argv/jcs-1` is separate from outer signing and custody.
The Ed25519 signature covers the exact RFC 8785 serialized operation
record, including profile, domain, physical executor, subject key,
tool, registered action name, nonzero 128-bit hex operation ID,
positive uint64 sequence as canonical decimal text, canonical argument
object and command digest. The separate existing BLAKE3 implementation
hashes the labeled JCS command frame binding profile, domain, executor,
subject, tool, action and args. No draft operation label is accepted;
fixture labels do not imply approval of a public signed envelope format.

The Go side uses the already pinned ZIP-215 Ed25519 verifier; Python's
installed cryptography 49.0.0 does independent Ed25519 for this
ordinary valid vector. Both signers and canonicalizers agree byte for
byte for the selected vector; Python invokes the existing Go BLAKE3
implementation to obtain the digest. The Python harness compares the
literal native argv including UTF-8 and a newline, and requires denials
when exact bindings differ despite a valid signature. Authorization,
Rights installation, coordinator/writer state, custody and invocation
stay independently required and are not evidenced here.

Run from a disposable copy of this directory: resolve the pinned Go
module versions using the checksums in go.sum, make the hash-checked
Python requirements wheel and the reviewed Python Ed25519 dependency
available, run `go build -mod=readonly -o wire-fixture ./cmd/wire-fixture`, then run
`python3 check.py`. Do not install unreviewed sources. The code used
Go and Python RFC 8785 implementations, not stock JSON serializers as
canonicalizers. The Python wheel pin is verified independently of the
already installed cryptography library; no independent Python BLAKE3
pass is claimed.

## Joined sender control, not Hub admission

`public-native-v1.json` is a frozen synthetic signed vector. It contains
the public signer only, original bytes, their public operation ID and an
addressed fixture URL path. The signing key was generated for this
fixture in memory and was not serialized or saved. Never put this
fixture in a live enrollment or treat its public key as an identity.

The finite loopback outer wrapper is JCS
`{"operation_b64":"…","signature_b64":"…"}`, both values using standard
padded base64. This is now the agreed tagged Hub/ShellMCP QA contract,
not production admission. The endpoint remains the existing addressed
native tool route with `arguments: {}`. Metadata
`com.gptadmin/sealedLocalOriginalV1` holds only the nonzero 32-lowercase-hex
`request_id` and padded `original_b64` (maximum 16384 decoded bytes); the
request ID must match the signed operation ID. The frozen vector's
decoded outer bytes are 723 bytes, SHA-256
`1e125b90ca171bbd85fc64b6b75babd03f9a07a00284cf7e9c672d6015d32b09`.
There is no owner Rights grant, routing capability or credential in
this wrapper. Keep the original bytes intact; refresh only existing
authorized transport credentials, not the operation record.

With the test-only Go program built in a disposable directory as above,
run `python3 carrier_check.py /absolute/path/to/wire-fixture`.
The actual bootstrap sender submits the exact wrapper once through
an ordinary native `tools/call`, with explicit empty legacy arguments
and versioned transport metadata. The test-local endpoint authenticates
one synthetic principal before using the independently pinned subject,
verifies the record/signature, and returns test-only success and
compares exact argv rematerialization. It does not enqueue, run a tool,
grant permissions, or prove that the real Hub can ingest the wrapper.

## Reusable QA-only reader

In a disposable workspace only, import
`github.com/megamen32/gptadmin/qatests/nativev1wire` from this nested
module in tagged QA fixtures. Do not add a product module dependency or
expose the fixture through a default binary. `VerifySignedRecord`
accepts the exact signed bytes and detached signature plus separately
provisioned expectations. `VerifiedNativeV1` returns copied argv and
argument bytes; it contains no authorization bit. In particular,
`SubjectKey` is the command signer, **not** the Rights issuer. The
owner Rights record and effect ordering, ACL, admission/custody and
registered action restrictions are independent steps and must not be
inferred from successful verification.

The separate transport refresh control drops the initial response,
explicitly recreates the client with an authorized replacement fixture
bearer and confirms the same signed envelope and operation ID on the
same route. The JSON-RPC IDs change per call. Revoked and untrusted
bearers get 403; the client makes no unsolicited repeat or downgrade.
This observes requests only. Durable receipt/effect deduplication
requires the joined Hub/executor fixture, not this transport control.

Use shared QA `VerifyOuterEnvelope(raw, expected)` for that outer wrapper:
it rejects noncanonical JSON or base64, unknown/duplicate fields,
wrong length, wrong signature and any mismatch in the independently
pinned expected signed record. Never derive `expected` from the incoming
record. The Hub must compare its transport operation ID to that pinned
expectation. The result is not a Rights or custody grant, and real
native argv is not put into plain arguments on the transport.
