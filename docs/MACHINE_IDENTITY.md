# Machine grouping without changing access

The Machines API exposes the hostname as a reported observation, separately
from the existing display name and enrollment-derived identity. An older
installation that cannot report a hostname still works. Some ShellMCP
versions report the configured display hostname; this field does not attest
the operating system hostname. Equal hostnames are
never evidence that registrations belong to one physical machine.

## Next step: explicit machine binding

The current stable access target combines the enrolled executor ID and
fingerprint. An executor rename keeps that identity: see
`go-hub/internal/node/stable_identity_integration_test.go`. The Machines
projection uses the same identity today, so separate installations on one
physical machine cannot be automatically linked. Membership's executor entry
is not sufficient to classify a standalone ShellMCP, client, Full, or Hub;
roles must come from the installed component, not a name or route convention.

Recommended migration order:

1. Generate a random durable ID in machine-scope state independent of any
   installation directory. Each installation keeps its existing separate
   enrollment, tokens and target identity. Keep machine state out of app
   backups and machine images; provision it after cloning. A disk image
   containing all local identity state is indistinguishable from the original
   without independent hardware or enrollment evidence; quarantine
   conflicting bindings rather than assuming a match.
2. Enroll each authenticated installation into an explicit machine binding
   with the installation ID and component role. Existing unbound
   installations remain separate until independently verified or explicitly
   linked by the owner. Never infer a binding from matching names, IP, ports,
   or credentials. A move or merge requires owner confirmation and audit.
3. Switch only the inventory projection to the machine binding. Store a
   user-editable machine alias separately; connection aliases remain separate.
   Do not migrate existing authorization targets, grant keys, Jobs history
   or tokens. Revoke and stop by exact installation ID, not machine ID.
4. Before rollout, exercise ShellMCP and Full, plus a standalone client or
   Hub, in separate runtime directories. Verify hostname change, restart,
   independent stop and revocation, tampered binding denial, and a cloned
   test machine with the same hostname that remains separate. Compare
   original target IDs and access receipts before and after the migration.
