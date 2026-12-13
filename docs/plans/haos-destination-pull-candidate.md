# HAOS pull migration — local acceptance, 2026-12-13

Candidate only. Release staging stays at `4240fd9acb770bfe7f73f1e94359e19c62072062`.
Destination `megamen32/gptadmin-haos-addons` local candidate
`1457c9cd9eb198d362f93c35c10afa5a5492248c` is based on
`eb290e85784fbf064e0f6938ae0b8b4cdc10789f`. Its `.github` tree matched the
canonical app export byte-for-byte. The destination owns those files; normal
sync commits only the app, README, repository.yaml, SOURCE.json and IMAGE.json.
Review future verifier/workflow changes as a pair. The public source path is
`deploy/server01/gptadmin_hub_standby` after mirror sanitization.

## Cutover requires owner approval

1. Stop releases. Disable public source workflow `350593334` **before**
   replacing its definition. Fence any old runner's write path to the app
   repository, including saved Git credentials and re-runs. With authorization,
   cancel remaining legacy jobs, verify terminal state, and drain old image
   jobs. A new YAML file does not change a queued revision. Do not start a
   runner to drain it. [Run 49020578370](https://github.com/megamen32/gptadmin_opensource/actions/runs/49020578370)
   was queued, no steps, no runner. No missing-secret skip exists.
2. With the destination writer still absent, install the source overlay
   (manual read-only export only). Verify the sanitized revision, same disabled
   workflow ID and zero outstanding jobs. Keep it disabled. Confirm the
   destination branch and package allow only the intended writer; registry
   tag creation has no compare-and-set. Recheck both repositories for older
   pending runs and any unrecognized changes before enabling the destination.
3. Install the destination commit only after approving job-scoped `contents:
   write` for its own main and existing `packages: write` for
   `ghcr.io/megamen32/gptadmin-haos-addons`. No cross-repository write secret.
   Verify GitHub-hosted capacity, read-only public Actions and release API
   access from that token, branch rules and GHCR login. The last successful
   [destination run](https://github.com/megamen32/gptadmin-haos-addons/actions/runs/48196099292)
   used a GitHub-hosted runner; neither repository listed a self-hosted runner.
   Historical availability is not a reservation. The hourly trigger can run
   immediately after installation; choose installation time accordingly.
4. Run on main. Before enabling subsequent releases, verify both registry
   tags equal the committed index digest, exported artifact, build metadata,
   source and CI attempts. Stop on missing evidence. Disable the pull workflow
   and drain it before rollback. Never reactivate an old writer or move an
   immutable tag. If source advanced during partial publication, artifacts
   expired, or a run attempt changed, hold for manual reconciliation.

## Local evidence

- `actionlint` 1.7.9 accepted both workflows. The source checks, distribution
  tests, CI verifier and negative cases covered failed jobs, fork, stale head,
  wrong attempt, missing artifacts, mismatched tags, active/queued legacy jobs,
  different Git roots, unknown registry result and conflicting image digest.
- Official GitHub GETs for `85c7d95d027a83c1bdd858e8a119da3bcd3a1490`:
  [product CI](https://github.com/megamen32/gptadmin_opensource/actions/runs/49019068892)
  (40 jobs), [publisher](https://github.com/megamen32/gptadmin_opensource/actions/runs/49019071808),
  both attempt 1. Checked the full release body against the source trailer
  `f806050b13a0d59f37b4d057aaff7b87ac3f18f1` and CI run, exact commit refs
  `v1243` and `node-v1243-85c7d95d027a`, complete asset metadata and downloaded
  desktop manifest digest. No claim that every binary was downloaded or that
  GitHub enforces tag immutability. Version 1244 is not published.
- Built real Linux ARM64 Hub and Node from the public revision, verified FRP
  0.64.0 checksum and ran Buildx with `--sbom=true --provenance=mode=max`
  to local OCI output. Index `sha256:515e999d6b620c4a7ac370fea8d7de76955c797c7ea7f4982e87a022b774b0de`;
  ARM64 manifest `sha256:78cf1a1f1211793e494a1a0efdc54766456e06fc32be8171a3fdc6b5cc589896`;
  attestation `sha256:47db7250480e07a6383641088d1ae8de83c5660a3f0a8cb312c80e5bb8b7a102`
  contained SPDX and SLSA v1. Public base read used an empty local Docker
  config after the host's default credentials were denied.
- Isolated bare Git destination and loopback go-containerregistry 0.20.2.
  Simulated only the disabled/empty legacy queue for the positive case.
  Public HTTPS checkout and authenticated API validation produced local commit
  `549b36c820de075ae6fb0c83132b899efc52c8b0`. Injected a lost response after
  Buildx assigned `1.0.1243`; retry assigned `latest` to the same digest.
  The next API read timed out in TLS. A separate restart from that exact
  persisted commit proved no duplicate write and stale-destination rejection;
  a separate real registry test verified both digest readbacks and zero retags.
  After TLS recovered, the combined run completed **83 passed, no skips**
  in 66.90 s (`test_haos_pull_provenance`, `test_haos_public_distribution`,
  `test_wait_ci_release`). Its isolated commit `e51843aa027b04e77fe34d8964579999fa078999`
  retained the same index and run IDs through real registry recovery, repeated
  no-op and stale-head rejection. The public overlay contract passed separately.
  No live job, public registry push, cancellation, installation or permission change.

To reproduce, use the public main release while its CI artifacts are live.
Build the workflow's context with the public export, substituting only OCI
output for registry output. Set `HAOS_QA_OCI` to the archive and
`HAOS_QA_REGISTRY` to the local `registry` executable. Set `HAOS_QA_SOURCE`
and `HAOS_QA_DEST` to the public source and locally fetched destination commits.
Run `python3 -m pytest -q tests/test_haos_pull_provenance.py` with an isolated
base temp directory. For restart-only QA, set `HAOS_QA_RECEIPT` to a local
bare repository containing the committed receipt. Do not supply live write
credentials; this test uses GitHub only for reads.
