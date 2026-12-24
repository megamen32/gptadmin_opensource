# Public CI

> From build 1277 development happens directly in this repository. Releases
> follow [the release workflow](RELEASE_WORKFLOW.md). Every step below that
> uses a private checkout, `.gitpublic` or a sanitized snapshot describes builds
> up to 1276 and no longer applies.

## Read-only receipt report

`tools/publication_report.py --receipt RECEIPT --private-repo PRIVATE_CHECKOUT
--public-repo OBJECT_STORE` compares the existing pushed receipt with the
locally fetched private and public remote-tracking refs, the sanitized commit's
actual parent and its single final source trailer. Fetch those refs separately
over HTTPS first; the report never fetches or publishes. A stale or unreadable
input returns nonzero. Release and consumer are `unverified` without independent
evidence. With `--consumer-cli PATH`, the report compares an explicitly
authorized local fixture's bytes against `cli.py` in the sanitized commit; this
proves only byte equality, never installation, release or deployed behavior.
It ignores commands, URLs, release claims and consumer claims in receipts.
Black-box regression: `python3 -m pytest -q --noconftest
tests/test_publication_report_cli.py` exercises stale private/public refs,
untrusted claims, missing consumer evidence, and matching/mismatching fixture
bytes. The #272 pushed receipt was checked read-only after HTTPS ref refresh:
it correctly reported stale publication, unverified release and unverified
consumer. This is not a release or deployment acceptance.


Product checks run in `megamen32/gptadmin_opensource`, using standard public
GitHub-hosted runners. Private `megamen32/gptadmin` Actions are disabled.
There is no private-source checkout, credential input or self-hosted fleet runner
in public workflows. One source push runs product checks once; no auto-tag loop
dispatches a second complete release for every commit. Exact Node artifact
retention is one day. Full-platform GitHub Release publication remains a
separate explicit action; the verified Node package publisher runs
automatically after successful public product CI on `main`.

Private-only mirror-policy and website-source contract tests stay in the
authoritative source because their protected inputs are intentionally excluded
from the public tree. The guarded publisher runs the existing website branding
and image-safety tests against an isolated snapshot of the exact committed
source before export; missing inputs, test failures or stale source refuse
publication. The reviewed receipt binds those results to the source commit and
tree, and push rejects missing or mismatched evidence. The public gate checks
that the website and its private tests are absent while the public installer
role contract remains. Public CI keeps Go, Python/CLI, admin UI, real candidate,
installer/failover and platform checks. It must report failures honestly.

In the private checkout, install the local pre-push hook once:

```sh
python3 .gitpublic/publish_hook.py install
```

After that, `git push origin main` publishes the sanitized public descendant
before the private push completes. The hook ignores other remotes and branches,
checks that the pushed commit is the checked-out private `main`, and blocks the
private push if the public scanner or non-force public push fails.

For manual recovery, publish committed source with the installed privacy policy,
preserving the existing public history:

```sh
python3 tools/publish_public_source.py prepare --receipt /home/admin/gptadmin/.tmp/PUBLICATION/receipt.json
# Inspect source/public parent, excluded paths, scanner and payload receipts.
python3 tools/publish_public_source.py push --receipt /home/admin/gptadmin/.tmp/PUBLICATION/receipt.json --receipt-sha256 REVIEWED_PREPARE_DIGEST
```

A pull request merged on GitHub skips the local pre-push hook. Fast-forward the
canonical checkout to the merged `origin/main` and use the same prepare and push
commands. Verify the public commit's `Source-Commit` trailer against the private
merge. On that public commit, the `failover-e2e` job exercises a fresh MCP client
after the former writer's membership expires and checks its return to service.

Create the private receipt directory first. The publisher reads committed bytes,
uses the existing `.gitpublic` exclusions/replacements/scanner and the installed
authorized Git HTTPS connection. It appends a normal commit and refuses source or
public-parent drift. It never resets or force-pushes either repository. The old
snapshot publisher has `push_force=false`, so it fails closed rather than erasing
this public CI history. The public workflow overlay is versioned under
`.gitpublic/public/` and deliberately contains no secret input.

The candidate contract runs real packaged Hub executables on isolated runner
loopback ports. It imports OpenAPI from one actual instance and validates the
second artifact through Actions and MCP. It does not require a deployed tenant,
a fleet credential or production secret. Test signing keys are ephemeral fixtures.

If a future publication step needs credentials, use GitHub Actions Secrets with
minimum permissions and an explicit protected release environment. Never commit
credentials or transfer owner/fleet credentials into pull-request checks. Current
public product workflows have no `secrets.*` references or credential input.

Public scope excludes obsolete private auto-tag/publication workflow source
contracts and the private installed marketplace index. Public CI has its own
fail-closed gate/pinned-actions/secret-input/build checks. Windows and immutable
workflow tests select the actual active workflow. Golden-path/completion matrix
inventories are validated; their duplicate recursive full-suite wrappers are not
executed because the same checks run directly in the main suite and native jobs.
A private deployed installer's byte comparison cannot match anonymized source;
real source-exact installer and candidate lifecycle jobs remain required.
All Go modules (Hub, ShellMCP, ProxyRelay, bezhook) run their own checks.
These cold platform/Docker/compiler jobs use slow-nightly category, expected600s,
maximum1800s (Go/Python maximum900s). No ordinary180s completion is claimed.

## macOS ShellMCP packages and a full release

The canonical public workflow sources are the committed overlay under
`.gitpublic/public/.github/workflows/`. The pre-push hook publishes their
sanitized snapshot; its public commit has exactly one final `Source-Commit:`
trailer pointing to the private commit. Public Product CI builds both macOS
client packages with `tools/build.sh macos-client` and verifies their Mach-O
architecture, build number, matrix, checksums and public commit. It retains the
two packages as CI artifacts; this alone does not publish a GitHub Release.

**One-time fleet alignment hold:** before changing `VERSION` or pushing a
source change that can publish the next Node package, bring every supported
Node to the currently approved version and independently confirm its installed
version. Do not change `VERSION` or start the next release before that fleet
alignment is complete. This is an operational ordering step, not a recurring
workflow approval. Once alignment is confirmed, bump `VERSION` once and push
the reviewed source. The automatic Node publisher runs after successful
`Public Product CI` for that exact `main` commit, and publishes only if the
version/source scope requires it. The full release workflow separately checks
that the matching Node release already exists for the exact public commit.

After that hold is lifted and the lead integrates the change, the release
operator uses this route:

1. Push the reviewed private `main` through the installed pre-push hook. It
   publishes the scanned public snapshot and reports its public and private
   commits. Check that the public commit's final `Source-Commit:` equals the
   approved private commit. This push must happen only after the one-time Node
   fleet alignment and `VERSION` bump described above.
2. Wait for `Public Product CI` on that exact public `main` push to succeed,
   including `Verify both macOS ShellMCP release packages`. Record its run ID.
   The Node publisher starts automatically from that successful workflow
   completion; verify the matching `node-v<VERSION>-<first 12 characters of
   public commit>` release has completed before proceeding.
3. Dispatch the public `Publish verified full release` workflow on current
   `main`, supplying the successful CI run ID and full approved private source
   commit. For example, with the reviewed values in `CI_RUN_ID` and
   `PRIVATE_SOURCE`:

   ```sh
   gh workflow run publish-full-release.yml --repo megamen32/gptadmin_opensource --ref main \
     -f ci_run_id="$CI_RUN_ID" -f private_source="$PRIVATE_SOURCE"
   ```

4. Check the workflow run through completion, then independently read the
   resulting `v<VERSION>` tag and all 18 assets. Confirm the tag points at the
   tested public commit, the release notes identify its private Source-Commit,
   and both macOS archives match the published matrix and checksum file. Check
   the existing `latest` release separately. A successful workflow dispatch is
   not a publication receipt.

The full-release workflow rejects dispatches from any ref other than current
`main`; workflow-level permissions are read-only and only the publish job gets
`contents: write`. It checks exact public CI and its macOS gate, checks both downloaded
Node packages against the published Node release and its digests, builds the
full matrix from that same public snapshot, then checks the actual release
archives again. Before creating a tag it reads the current stable `latest`
release through GitHub's API. API errors or malformed responses are UNKNOWN and
stop before mutation. It creates a draft, verifies every uploaded GitHub asset
digest, rechecks source and Node provenance, publishes with
`make_latest=false`, and reads `latest` again. A changed or unreadable readback
after publication requires reconciliation: publication may have completed, so
do not retry blindly.
An existing tag, draft, ambiguous result or failed upload must be reconciled;
do not rerun an uncertain mutation. The former `tools/release_all.sh` path is
disabled because it replaced public workflows and promoted `latest`.

The historically published FRP bootstrap credential was also present in old
public history and was confirmed in current server100 client configuration.
New source removes static credential defaults: use protected GPTADMIN_FRP_TOKEN
for CLI or BEZHOOK_TOKEN/the existing private TOML config for bezhook. Public
checks need neither. The existing local export policy scrubs and forbids that
exact legacy credential. This source repair is not revocation: a coordinated
fleet gateway/client rotation is still required; history is preserved, never
silently rewritten. No live gateway/token has been changed by this CI migration.

## Reusing a complete release check

For the exact published source, full Product CI may be the automatic run on main or a manual run on main or on that version's release branch. The approval workflow still requires the exact tested commit to be current public main. Artifacts retain the original branch, run, attempt, source, and platform binding. A fast release push, pull request, changed snapshot, or missing job cannot substitute. Promotion must preserve the tested commit, not rebuild or retag different bytes. Signing remains restricted to its existing trusted main path; a manual candidate cannot supply unsigned desktop assets as a production installer.

For the fast promotion path, publish the reviewed private version branch with
`GPTADMIN_MANUAL_RELEASE_CI=1` and explicitly dispatch full Product CI on its
public release ref. Once it passes, push the **same private commit** to private
main using `GPTADMIN_REUSE_TESTED_CI_RUN=<id>`. The normal source hook still
renders and scans the snapshot, compares its complete Git tree to the tested
public commit, verifies exact release jobs and Source-Commit, requires that
public main is an ancestor, and pushes only a non-forced fast-forward. The
existing public SHA and package manifest stay intact. The tested commit already
contains the skip marker so the promotion does not enqueue a duplicate suite.
The publisher can then consume that exact manual run. No path-based guesses,
cross-commit relabeling, broad changes to trust, or exception for unsigned
installers are allowed. If the private source or rendered tree changes, the
attempt refuses; test the new source instead. The environment flags are
operator inputs to the existing checked hook, not authorization to release.
