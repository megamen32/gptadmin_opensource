# Native ShellMCP argument compatibility, v0.6 review fixture

Not a production protocol, a signature test, or a request to enable the
sealed-original path. This fixture uses the existing native `shell_exec`
literal `argv` action. It is restricted to this benign, fixed POSIX
`printf` vector and does not add a dispatcher for signed commands.

```json
{"argv":["printf","%s","v06 <& café"]}
```

This document and its two tests pin exact UTF-8 bytes (no newline) for the
single vector. The actual native dispatcher runs this unchanged as a
literal argument and still rejects the same decoded map in a
filesystem-bound callback. ShellMCP's schema also supports legacy `cmd`,
`stdin`, `cwd`, `timeout`, `env`, `background` and `run_as_user`;
none are in this vector or implicitly added to its argument bytes.

The verified original-envelope fixture uses different draft signing
labels and typed Go JSON. It is not a production or cross-language
wire-format precedent. The existing HTTP signature binds the HTTP
request, not the native operation across routes. Neither is silently
accepted as the other.

A separately reviewed production spec must explicitly version its
codec, decide supported argument profiles before signing, and select an
established compatible implementation, e.g. [RFC 8785](https://www.rfc-editor.org/rfc/rfc8785)
for an agreed JSON profile. Go and Python's stock encoders agree on this
vector, but agreement here is **not** JSON canonicalizer conformance.
Any wider profile needs vectors for optional/default fields, duplicate
or unknown fields, Unicode, numeric limits and exact schemas; integral
and string-only claims must be checked before processing. The signed
record must bind exact canonical arguments, tool, action, domain,
executor, subject, operation ID and sequence; route and subject come
from existing trusted bindings. Existing executor ACLs, rights and
ordered-effect gates remain independently required. No fallback to
legacy execution or implicit command reconstruction.

## Isolated production-profile candidate evidence

Candidate wire profile name: `native-shell-argv/jcs-1` (not an approved
signing label). Require an I-JSON object containing only `argv`, an
array of 1..256 UTF-8 strings without NUL. No Unicode normalization,
numeric/string coercion, extra tool properties, implicit signed defaults
or alternate command representation. Check the original object for
duplicate members and reject wrong types before decoding to a runtime map;
require byte equality against the RFC 8785 rendering. The carrier's 16 KiB
sealed payload ceiling remains independent; ordinary ShellMCP validation
and authorization still run. Bound filesystem callbacks deny this action.

A private disposable comparator, not a release dependency, verified the
RFC 8785 section 3.2.2.3 numeric example alongside twelve restricted argv
vectors. Both implementations preserved UTF-8 and a literal newline in an
argument, and rejected duplicate member names, null/number substitution,
unpaired surrogate, invalid UTF-8, NUL, alternative text spelling,
whitespace, empty argv, extra controls and a fallback cmd.

* Go: the [Appendix G reference implementation](https://www.rfc-editor.org/rfc/rfc8785.html#appendix-G),
  `github.com/cyberphone/json-canonicalization v0.0.0-20241213102144-19d51d7fe467`.
  Verified via Go SumDB: module sum
  `h1:uX1JmpONuD549D73r6cgnxyUu18Zb7yHAy5AYU0Pm4Q=`,
  go.mod sum `h1:uzvlm1mxhHkdfqitSA92i7Se+S9ksOn3a3qmv/kyOCw=`.
* Independent Python API: [Trail of Bits rfc8785 0.1.4](https://pypi.org/project/rfc8785/0.1.4/),
  universal wheel SHA-256
  `520d690b448ecf0703691c76e1a34a24ddcd4fc5bc41d589cb7c58ec651bcd48`,
  checked against the public registry before importing from an isolated
  path, without running a package setup hook.

These vectors neither establish generic JCS conformance nor verify any
signed envelope. A new approved signed codec must bind the codec version,
the registered action and canonical argument bytes while preserving the
owner/executor/subject/ID/sequence checks. No rehearsal signing labels,
fallback or credential changes are approved by this note.
