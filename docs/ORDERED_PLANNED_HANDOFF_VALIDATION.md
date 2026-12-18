# Acceptance for planned ordered handoff

Status: test plan, not a released capability. Do not treat it as a migration
procedure or a replacement for the current publisher gate.

## Separate failure domains

A DNS answer can discover multiple addresses; the ingress or client supplies
the actual parallel delivery. Test the live ingress path rather than assuming
that an enabled local proxy file describes the public route. Two machines
behind one router exercise host failover, not loss of the home network.

The ordered mesh carries authority observations and control data. A green
observer does not prove command or receipt delivery. Always compare three
conditions with the real client and original ID: normal; direct peer HTTPS
unavailable with outbound WebSocket connected; direct HTTPS and WebSocket
unavailable while the mesh remains active. A typed pre-dispatch refusal can
prove safety, but it does not prove availability on that transport.

## Planned transfer contract

1. Prepare the replacement with distinct process, sockets and state. Verify
   the authenticated route, current signed membership and auth generation.
   Read back the known receipt through the intended route. A process, TCP
   listener or generic health result is not sufficient.
2. Change the epoch using an authority that can prove the old epoch is fenced
   and only one writer can admit new work. Candidate priority, local liveness,
   a live socket, DNS and process replacement do not confer authority.
3. Bind every repeat of an already accepted logical operation to its original
   executor reservation. The executor remains the durable owner of operation
   state and its receipt. A different epoch does not make the same operation
   new. If an outcome is unknown, never manufacture another operation key.
4. Prove through the public origin that the same TaskID returns its original
   receipt at the first attempt and that one fresh operation executes exactly
   once. Only then stop the retiring process. If readiness fails before an
   authority change, stop the upgrade and keep the original service running.
   After an authority change, recovery may advance authority again; never
   restore an obsolete epoch.
5. On the old release, first prove the compatibility bridge without changing
   production. The inherited listener can retain connections across a same-host
   process replacement, but that is not proof of a different active writer.
   Do not assume the deployed writer already uses a managed listener.

## Evidence required before rollout

- Requests to two discovered ingress addresses for the same operation use the
  same logical identity. Delayed input from the old epoch is rejected before
  dispatch. The executor records exactly one execution.
- A lost initial response cannot cause either a duplicate or a false receipt.
  The known route returns the same TaskID, owner and result; another principal
  cannot use that TaskID to read or change the operation.
- Keep existing first-attempt reads and fresh writes active during cutover.
  Record no timeout or 502. Tests must distinguish writer transfer, ingress
  route selection, and reconnect to the holder of a retained receipt.
- Check candidate, real preceding package, upgrade and rollback separately.
  Protect the original data and access rules. Independently validate each
  external TLS endpoint before proposing a DNS change.

See [operation ownership](adr/0005-client-operation-records.md),
[ordered ingress](ORDERED_MESH.md), and the native
`tests/e2e/node/ordered_transport_isolation.py` fixture.
