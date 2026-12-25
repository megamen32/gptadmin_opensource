# Public Node release and automatic update

Only megamen32/gptadmin_opensource is the binary origin. Standard public GitHub
runners build Linux amd64 and arm64; publication runs after the full product gate.
The job uses only the ephemeral built-in github.token with contents:write. No
private checkout, PAT, SSH key, fleet credential or custom GitHub secret is read.
The sanitized source publisher excludes private/planning/task data and scans the
committed public closure before pushing. Node tags do not replace legacy latest.

The channel is node-v<build>-<source-prefix>. Both architectures must bind the
same clean full source SHA. Exact archive closure, internal payload hashes,
external checksum and GitHub asset size/digest are checked. The lightweight tag
is created and verified before draft assets are uploaded; drafts are inspected by
release ID, not the published-only tag endpoint. Existing tags/assets are never
overwritten. A interrupted draft is resumed only with identical verified inputs.

## One-time transition from a pinned private CLI

An old installation may have `/usr/local/bin/gptadmin` pointing into a fixed
private version slot. Its old manager can reject public packages before an
automatic update starts. Do not modify its validator or overwrite the slot.
For the one-time transition, obtain an independently verified public CLI and
its matching bundled manager, and the public Node archive. Verify the release
tag, full source revision, archive checksum and manifest closure before use.
Run that public CLI's `node update --name NAME --package ARCHIVE
--expected-revision INSTALLED_REVISION --require-drain` with the normal service
privileges. It retains the previous version for rollback and refreshes the
installed manager. Review the result before proceeding; do not retry an unknown
outcome.

Replace a pinned CLI entry atomically with the CLI from a verified public
release containing the installed-helper selection fix. Create the temporary
file in the entry's directory and use `os.replace`; never write through the old
symlink. For example, after verifying `PUBLIC_CLI` against its release:

```sh
sudo python3 - "$PUBLIC_CLI" /usr/local/bin/gptadmin <<'PY'
import os, shutil, sys, tempfile
src, dst = sys.argv[1:]
fd, tmp = tempfile.mkstemp(prefix='.gptadmin-', dir=os.path.dirname(dst))
try:
    with os.fdopen(fd, 'wb') as out, open(src, 'rb') as inp:
        shutil.copyfileobj(inp, out)
    os.chmod(tmp, 0o755)
    os.replace(tmp, dst)
finally:
    if os.path.exists(tmp):
        os.unlink(tmp)
PY
```

The corrected installed CLI selects
`/usr/local/lib/gptadmin/gptadmin_node_manage.py`, while an explicitly invoked
portable CLI keeps its bundled manager for bootstrap. The Node timer invokes
the managed updater, which uses the same installed manager. The public bootstrap
installer also atomically replaces an existing file or link. The legacy pinned
CLI itself cannot acquire this fix until its entry is replaced.

The named-instance KVM transition was verified with an independently checked
public 1145 CLI/manager and public 1147 archive, followed by rollback and another
update using the refreshed helper. This does not establish socket-primary or a
network timer migration; verify the relevant installed entry and timer locally.

## Managed Linux Node updater

The updater and its manager are part of each public Node package. It is an explicit
per-host opt-in: run `gptadmin node autoupdate enable`; inspect with
`gptadmin node autoupdate status`, run a one-shot with `gptadmin node autoupdate run`,
or disable with `gptadmin node autoupdate disable`. Enable enrolls every active
Node instance on that host in `/etc/gptadmin-node/autoupdate.json`; the updater
refuses to run if the live instance set differs from enrollment. The config is
root-owned and explicitly stores `enabled: true` only after opt-in.
On Linux, status also reports `last_observed_admission` when the latest
service-origin journal record from this boot is an explicit native admission
deferral. A protected hold on either voter can cause this result on both
hosts. A null value means no such deferral was observed, not that an update
was installed. Systemd service success is not an installation receipt;
check the live revision with `gptadmin node status --name NAME`.
`gptadmin node status --name NAME` reports `drain.draining` as true or false
when the existing local administrative transport can read it; null means unknown.

The primary server's `gptadmin-hub.service` is also a unified Node process, despite
its historical unit name. Opt-in recognizes only the live `gptadmin-node` binary
with its protected `/etc/gptadmin/nodes/primary.env`, seeds the existing binary as
the rollback version, and changes the service's next start to the shared verified
version pointer. It does not restart the service while enabling. A package change
uses the same native drain, ready-to-stop, switch, restart, health and rollback path
as ordinary `gptadmin-node@` instances.

### Publish the admin UI from the same Node package

`tools/build.sh node` builds `admin-ui/dist` from the same source SHA and includes
every static file under `public/admin/` in the Node package manifest. The updated
manager publishes these manifest-verified files to `GPTADMIN_PUBLIC_DIR` as part
of an ordinary primary `node update`, after the new Hub passes health checks. If
the currently installed manager predates this hook, first install the package,
then run its new bounded publisher once:

```sh
sudo /usr/bin/python3 /opt/gptadmin-node/current/cli.py node ui-publish --name primary
```

Both paths require a clean source build and check every UI file against its
manifest digest before changing the served tree. They atomically swap the static
directory and retain the previous UI beside it for rollback. A first-time
`ui-publish` does not edit environment files, change the unit, or restart the Hub.
Verify the exact `index.html` and asset files through the real `/admin/` browser
after publication.

The updater uses the GitHub Releases API when available. On an explicit API rate
limit response it uses the public Releases Atom feed for ordering, verifies the
immutable lightweight tag through unauthenticated `git ls-remote`, downloads only
the fixed release asset URLs, checks the published SHA-256 sidecar, and validates
the package's internal manifest and source binding. It never falls back to an
unverified binary. A refused read-only site-upgrade plan emits and saves a retryable receipt in
`last-deferred.json` without creating a recovery hold, because no update started.
The next scheduled run checks the plan again.
A confirmed busy drain with confirmed cancellation is deferred
to the next timer run.

Any other failed or interrupted update is settled from the running process
(`settle_release` in the manager): one installed slot, its own `/version` answer,
healthy, not draining, listener handoff idle. The old release means a rollback:
the build is retried after 10 and 20 minutes, then once a day; a newer build is
tried at once. The new release means the update succeeded without its receipt.
While nothing is proven, `hold.json` stops mutation, and every timer run checks
again. Nothing is started, stopped or replayed to obtain that proof. A hold
without `"schema": 2` was written by an older updater and still needs its owner.

Automatic update requires supported drain and ready_to_stop, then uses the native
manager's switch/restart/health/rollback path. SIGALRM is a catchable 50s operation
deadline followed by 80s cleanup reserve. The parent allows 145s and starts no
slice without that reserve in its overall 165s run. A lost drain-begin response
is cancelled in the cleanup reserve. Unsupported drain, failed cancel, update,
rollback or unknown parent timeout creates a protected hold.json: later timer
runs refuse mutation until the running release is proven, as described above. Healthy completed
instances are recorded separately; a later refusal never claims whole success.
An atomic600 fsynced hold is persisted BEFORE the manager call and cleared only
after live verification and a fsynced partial receipt. Crash/power loss retains
the hold. No action or request is replayed to resolve an UNKNOWN outcome.

A drain waits only for receipts that can still deliver. A receipt the Hub finally
refuses (400, 404, 409) five times in a row moves byte for byte to the dead-letter
directory beside the outbox (`<outbox>.dead`; an `.undeliverable` record beside it
names the Hub's status) and is not retried again; put its `.json` file back into the
outbox under the receipt's own name, `<job id>.json`, to resume delivery. A later
copy is kept aside under a name with a timestamp and has to be renamed first. A
refused credential (401, 403) or an unavailable Hub keeps its retry, and such a
receipt stops holding the drain after five failed deliveries or 150 s since it was
stored, while it stays in the outbox with its schedule. A file in the outbox that
is not one of this executor's receipts never holds a drain; one that could not be
read at a look is looked at again and is not taken for such a file.

Finite proposed service budget: RAM256/384MiB, swap0, CPU1/GOMAXPROCS1,
Tasks64, IOWeight10, systemd wall180s, downloader128MiB/archive payload256MiB,
temporary disk384MiB plus 512MiB available disk reserve. Downloads accept only
fixed HTTPS public GitHub hosts, no credentials/cookies, bounded redirects,
20s socket timeout, bounded bytes and remaining wall. Native Node service budgets
are separate and preserved. Measure host/UID reserve before runtime installation.
Timer6h plus up to30min jitter, first boot10min. The primary plus each active
managed Node instance must be explicitly enrolled; the fleet audit receipt records
which hosts are enabled. Offline or non-Node roles are never reported as updated.

This channel covers the unified Linux Node runtime. It does not update HAOS add-on
images or retired VPN-only hosts. Public channel publication is not fleet update
acceptance; record installed source and genuine MCP execution for every active
Node host.

## Managed macOS Node updater

The standard macOS install enables automatic updates when the user has no saved
preference. An explicit disable remains in effect across installs. The launchd
job checks GitHub at login and every ten minutes using the updater from the
active version. Network or package validation errors leave the running Node
available and are retried at the next scheduled check.

Publication runs the previous released macOS installer against the new Darwin
package to catch incompatible changes to the archive before users receive it.
The check uses the actual archive and the previous installer's validation code.

## Validation

Fast units: archive/auth/URL/tag and lifecycle failure logic; expected3/max25s,
192MiB/CPU15s/temp16MiB. Real SIGALRM unit proves catchable control flow, not
native service rollback. Real controller/package/service acceptance remains a
separate gate. The first cloud run passed all9 product checks but publication
failed draft-tag lookup404; preserve that failed receipt. No secrets printed.


## Native lifecycle reconciliation

The root-managed Linux Node can reconcile its own native timer, but only from
its exact systemd service cgroup and with a root-owned, protected opt-in and
installed helper. It invokes the existing updater in `--reconcile-only` mode;
it never downloads a package, restarts the Node, or starts an updater process
inside an MCP task. The native timer remains the sole update scheduler.
An enabled but inactive timer is restored only after verifying exact enrolled
instances and their running versions. Disabled/masked units and unknown holds
are not overridden. An operator pause uses the existing `autoupdate disable`
command. Logs expose fixed `native_lifecycle_reconcile code=...` categories.

After a successful manager run the updater stores a terminal receipt before
post-update readback. A subsequent native run reconciles that receipt only
after matching the exact source, slot, physical executable, service readiness,
and cleared drain (or inherited idle socket). An older in-progress hold can
use the protected, newer exact successful manager receipt from its existing
private log. The recovery writes a durable receipt before clearing the hold;
unknown outcomes and failed rollbacks remain held. No command is replayed.

The existing socket-primary controller is selected only for the verified
inherited listener. An ordinary voting member uses native quorum-aware rolling
updates; do not install a second competing listener or scheduler. A legacy
primary without an inherited socket still requires its supported socket
migration, not an implicit stop/start by the reconciler.

### Channel-head discovery proposal (not wired)

Release availability and package selection are separate decisions. The
discovery adapter accepts one verified observation for the exact configured
channel. An equal version skips history; a newer one invokes the complete
history selector once, which still chooses the immediate published successor.
Unknown or out-of-date evidence never means "current" and never authorizes
installation. In production the existing complete-history path remains
unchanged until a canonical publication signal exists.

The existing release matrix binds artifacts to one specific tag and source.
It does not establish that the tag heads a channel. Neither the generic GitHub
latest response, the Atom fallback, nor an ETag for just the first page of
the release listing can establish that fact. A verified matrix for an older
release also cannot prove that a newer release was not published.

Before wiring discovery to the installed updater, add a publication and
consumer contract test with these properties:

- The approved publisher owns one canonical head per exact channel and
  repository. It binds the channel policy, repository, version, tag, public
  source revision, and freshness to the existing publication authority. The
  transport must let the reader verify source and channel with assurance
  comparable to the existing GitHub release index. Do not treat a bare
  checksum, a consumer-injected assertion, or freshness alone as provenance.
- Publish a new confirmed head only after the stable release and its required
  assets have been verified as published. Serialize against concurrent and
  out-of-order publishers. A failure between publishing a release and
  advancing the pointer cannot leave an older pointer authoritative: if the
  two updates cannot be atomic, put the pointer in a discoverable pending
  state first, and treat pending as unknown. Manual bypasses of that
  publication contract invalidate negative evidence; they must be reconciled
  before enabling a no-update fast path.
- A deployed consumer makes one scoped conditional read per ordinary timer
  tick. Only a verified current response or a matching authoritative 304
  for previously verified channel state can support the negative answer.
  A cache used without revalidation is at most an as-of observation, not
  proof no release appeared meanwhile. Unknown, stale, invalid, wrong
  channel and rate limits neither install nor masquerade as current.
- Count requests through the actual updater: equal head yields one discovery
  request and no history or asset lookup; newer head yields one discovery
  request plus one selector invocation (which may paginate). Test a newer
  release between publish and pointer advancement, a missing intermediate
  package, an out-of-order publisher, and wrong-channel or stale evidence.

For the second phase an ordered provider can stop earlier than complete
history. It must attest that its immutable channel snapshot is complete and
strictly sorted by numeric build version, with verifiable page boundaries.
Read the entire page that reaches the installed version, validate its exact
installed source, then choose the smallest greater version observed. A
lower number alone is not proof of the installed anchor. On a missing or
inconsistent anchor, fail closed. Existing GitHub ordering does not carry
this contract, so its current complete-index path remains unchanged.

The internal shadow entry point accepts only injected read adapters and
verified installed identity. An authoritative equal head needs no history.
On a positive result, compare the exact immediate tag, source, and platform
asset against the existing complete selector before calling it a match.
No state, download or install path is available in shadow. Its receipt
contains only decision, reason and invocation counts. The reference selector
may itself issue multiple HTTP requests; these are not counted as one HTTP
request. The service and CLI still use the existing selector by default.

The internal HTTP shadow rehearsal accepts one explicitly supplied publisher
origin. New fetches never follow redirects or use ambient proxy settings.
A confirmed head is a bounded JSON record for the exact repository and
channel; all ordered page requests carry the immutable generation returned
by that head. Moving the channel pointer later does not change those pages.
This adapter is not selected by the installed timer or command line. The
disposable loopback proof is not a deployed publisher authority.

#### Local publisher repository and TLS rehearsal

The official Node plus Full publisher is the public GitHub Actions
`publish-node-release.yml` workflow on `ubuntu-latest`, triggered by an
exact verified Public Product CI attempt. The manual
`publish-full-release.yml` uses that same repository, artifact evidence,
and `gptadmin-public-full-release` concurrency group. Both use repository
scoped `contents: write` and `actions: read`, and publish release assets
to `megamen32/gptadmin_opensource`. The self-hosted HAOS workflow is a
separate publisher. This arrangement does not provide a persistent
publisher checkout, pointer storage, or a read-only pointer origin.

The optional local repository adapter opens one existing bare directory
under an explicitly trusted state root, with the exact repository and
bounded page size in configuration. It updates only the selected channel
ref with Git compare-and-swap. Read-only TLS exposes a confirmed head and
only immutable confirmed snapshots in that channel's committed ancestry.
A pending head is unavailable; TLS uses certificate and hostname
verification. The integration test exercises a disposable loopback
certificate and bare repository, neither of which is deployed.

Before a live rollout, choose and authorize both the persistent writer and
the HTTPS origin. Keeping dedicated protected refs in the existing public
release repository would reuse the publisher's repository scope, but still
requires a remote CAS adapter, exclusive writer policy, bootstrap of the
verified history and publication reconciliation. A public raw or Pages
URL is not sufficient proof of a fresh negative answer: an older cached
head may outlive the pending transition. A controlled origin that checks
the current authoritative ref can preserve that property, but requires
an approved host, credentials for its precisely scoped state access, and
an explicit outage/freshness policy. A co-located persistent writer and
reader on an approved release host avoids that split, but moves state and
authority out of the present GitHub-hosted workflow. Do not select either
layout implicitly or enable the fast path before stale/pending equivalence
is verified at the deployed transport boundary.

The remote-ref rehearsal also uses two independent Git publisher clones
of the same confirmed state and an ordinary file-protocol bare remote
with non-fast-forwards and deletes denied. Each contender commits a
direct child of the exact state it fetched. An ordinary explicit ref push
admits one pending writer; the other cannot overwrite it and never gets
permission to publish. The winner confirms only with stable publication
and exact asset evidence. An old pending or losing sibling cannot
overwrite the confirmed tip; pushing the exact confirmed commit again is
a no-op. No force or force-with-lease is required. This only proves
cooperating publishers and normal Git fast-forward behavior, not GitHub
actor permissions, a durable hosted service, or correctness for jobs
that bypass the publisher state machine.

Before enabling a real destination, the repository owner must choose
who can create and advance the two channel refs. Restrict updates to the
approved publisher identity, deny deletion and non-fast-forwards, and
verify the existing workflow token can advance those rules on a protected
test ref. The current workflow's `contents: write` alone does not establish
that authorization; if the rules do not recognize that identity, choose an
explicit least-privilege publisher rather than widen the existing token.
Independently choose the service owner for the controlled TLS reader. The
read path needs only current exact-ref and immutable-object access, never
a publishing token. An exact-ref lookup can bound the observer's ref
listing, but it does not itself fetch the head object or establish
freshness under an intermediary cache. Validate negative and pending
reads at the eventual TLS origin before enabling the shortcut.

#### Protected-ref publisher preflight and activation plan

Run without deployment:
`PYTHONPATH=.:scripts:tests:tools python3 -m pytest -q tests/test_release_channel_dry_run.py`.
This captures the repository, exact commit and successful CI attempt,
publication lane, Node policy and artifact gate. It builds a pending
direct child in a disposable clone, runs an ordinary
`git push --dry-run` against a local bare remote, and verifies the remote
ref did not move. The verified loopback TLS reader sends
`Cache-Control: no-store` and retests the same installed version across
confirmed, pending and confirmed. No hosted rules or caching are proven.

After approval, reserve protected `refs/heads/channel-stable` and
`refs/heads/channel-fleet` in the same public release repository. Initialize
each from verified published history. Restrict create/fast-forward rights
to the approved publisher and deny force/deletion/other writers. Keep
the existing `gptadmin-public-full-release` group and
`cancel-in-progress: false` on both official workflows.

In the automatic workflow insert a stable pending fence before the Node
publisher only when the policy publishes separate Node artifacts; insert
a fleet fence before Full. In the manual Full workflow fence only fleet.
Keep exact attempt, sanitized source, artifact and current-main guards.
After each stable publication the existing tag and complete asset checks
must succeed before confirming its pointer. A rejected or unknown pending
push prevents starting that publication; unknown publication or confirmation
requires read-only reconciliation and must not restore the older head.

Recommended decision: keep writer refs in the existing release repository
and approve one controlled read-only HTTPS operator. Its reader resolves
the exact authoritative ref on each head request, even with a mirror.
Missing or mismatched objects defer; immutable pages use generation-specific
paths. Raw GitHub/Pages cannot substitute for synchronized pending visibility.
This retains CI release provenance but needs verified ruleset grants and a
separately owned serving path. Keep the installed updater unchanged until
both channels match the complete selector in shadow and the deployed origin
proves one current request, stale/pending deferral, and bounded anchor reads.

For the local publication rehearsal, the two real publisher commands
accept an explicit `--channel-store /absolute/authority/channel.git`.
It must name an existing bare repository with already reconciled
confirmed history for the selected lane, owned by the publisher and
not writable by other users. A Node publish advances only `stable`;
a Full publish advances only `fleet`. Pending is written before the
first GitHub mutation. Only a verified tag with the exact asset set
confirms the generation. An unknown result keeps the head pending and
requires read-only reconciliation rather than retrying the publish.
The optional local confirmation expires after 900 seconds, and without
the option neither command writes a channel pointer.

This is not a hosted setup for the standard CI workflows. Those workflows
have no persistent shared store configured; activation still requires a
protected writer, an owner-managed HTTPS reader, and bounded freshness
maintenance. Static Pages/raw caching does not demonstrate pending visibility.
