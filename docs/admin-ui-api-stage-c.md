# Admin machines and tasks API

This stage gives Overview, Machines, Connections, and Jobs one canonical machine
projection. The existing approved physical identity determines machine_id.
Human-readable routes remain aliases. Unverified registrations remain separate;
old task records with no recorded identity remain explicitly unknown.

## Contracts

- GET /admin/api/machines returns cached enrolled membership and registered
  targets, actual observations, alias provenance, and separate configured,
  enabled, registered, ready, failed and authentication-required MCP counts.
  Missing or stale catalog coverage is not shown as a confirmed zero.
- GET /admin/api/jobs?view=compact reads metadata from the durable task ledger.
  Filters and opaque keyset cursors run on the server. Counts cover the matching
  ledger independently of the visible page. This is the current node's ledger,
  not a claim of complete fleet-wide execution history.
- GET /admin/api/tasks/{id} reads the original authorized MCP Task receipt.
  Opening a result never repeats the command. Refresh reloads the selected
  receipt as well as its metadata.
- POST /admin/api/tasks/{id}/cancel requires confirm and expected_revision.
  The existing task transaction and executor control channel own cancellation.
  A conflict returns 412; uncertain results are recovered by reading the
  original task. Running cancellation is pending until executor acknowledgement.
  The persisted completion time is that acknowledgement, including after restart.
- POST /admin/api/tasks/{id}/output accepts only stdout/stderr and the existing
  download_begin, download_chunk and download_abort transfer actions. The server
  derives the file path from the original shell result. Requests cannot supply
  arbitrary paths or targets. Reads follow the original verified machine across
  a rename and are checked again at admission and queue delivery. An unverifiable
  original machine returns 409. Old inline receipts remain readable.

The browser reads file output in 32 KiB chunks and validates available chunk
hashes. Full downloads up to 64 MiB validate the snapshot SHA-256; larger files
remain paged. Transfers use the existing executor protocol, authorization,
auditing and task readback. A pending transfer is polled by its original ID, not
resubmitted. Raw receipt JSON appears only after an explicit click.

## Verification

Pure decisions cover identity grouping, exact target ownership, output request
bounds and physical transfer binding. HTTP/SQLite tests cover compact filters,
keyset boundaries, independent counts, scoped access refusal, cancellation CAS
across separate store connections and acknowledged completion across restart.
UI tests exercise real components with small API fixtures; they are not evidence
of deployed transport health.

tests/e2e/node/admin_machines_jobs_run.py runs the packaged Node, packaged
executor, real OS commands and shipped browser UI in a loopback-only network
namespace. It creates a cancellable process, waits for its executor
acknowledgement and verifies process death, records 52 actual commands, reopens
a historical result outside the first page after Hub restart and executor
rename, downloads a large output and checks its exact digest, and checks 390px
layouts. client_access_run.py includes this acceptance in the existing public CI
native browser gate. It launches no LLM agents and no mocked executor.

These endpoints do not replace OAuth authorization, expand any profile, add
an execution queue, or change failover admission. Authenticated owner access
and same-origin browser mutations retain the normal admin boundary.
