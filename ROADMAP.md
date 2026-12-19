# Roadmap
- [ ] 1228→current rolling-upgrade path (deferred: owner deferred old-installation upgrades).
- [ ] relay02 naming incompatibility.

## CI split follow-ups (16 Dec 2026)

- [ ] Public CI contract test `test_oauth_browser_contract_blocks_node_publication`: also assert `timeout-minutes` 10 on "Install ordered recovery browser dependencies" and 8 on the ordered recovery step (review remark on #326).
- [ ] The pre-push hook runs `scripts/check_changelog_entry.py` and `tools/publish_public_source.py` from the pushed working copy, so a topic merged locally that changes them runs on the operator machine. Run both from the installed hook copy or from the remote tip of the branch (review remark on #320, round 3).

## #305 follow-ups (16 Dec 2026)

- [ ] Upgrade installations that still have an old active standby; legacy standby upgrade is not implemented (`frp39` acceptance remains RED). This is a separate follow-up, not a blocker to merging #305.
- [ ] Prove rollback on a real systemd installation when the late issuer check fails, then verify retry and restored installed state. The existing real-systemd `frp41` run covers normal install/failure-retry cases but not this issuer-boundary failure; do not publish that candidate to readers until this proof passes.
- [x] Review-thread follow-up: all 43 #305 threads are resolved. The last-round comment requested real service/HTTP and installed BezHook checks ([thread](https://github.com/megamen32/gptadmin/pull/305#discussion_r4942585683)); `frp41` supplied those checks. No unresolved review remarks remain.

Priority order: top first.

## Optional status indicator — 2026-12-13

- [x] Windows installer checkbox, Start Menu controls, upgrade and removal; verify Windows Shell registration and unchanged Node PID.
- [x] Linux desktop: read the status item and menu over D-Bus and verify notification fallback with a real Node.
- [x] Android: verify Termux:API notification on Android 15, with the executor and mandatory foreground notification intact.
- [x] macOS: [native acceptance](https://github.com/megamen32/gptadmin_opensource/actions/runs/49146519549) verified the universal helper, singleton, hide and disabled login. Full service installation was outside this smoke test.
- [ ] Android Quick Settings: requires a tile provider. The Termux and Termux:API apps tested do not declare a tile service.

See [status controls](docs/DESKTOP_INSTALLERS.md#optional-status-indicator).

## Deployment roles and topology

[Unified installation, managed executors, organizational hierarchy and acceptance criteria](docs/TOPOLOGY_ROADMAP.md)

## Unified Node and independent failover — selected 2026-09-09

Status: active; architecture and limits in `docs/UNIFIED_NODE_ARCHITECTURE.md`.

- [x] Review and push the pre-existing complete working tree.
- [x] One Node process routes and executes locally; primary migrated and public MCP command verified.
- [x] Explicit peer routing with physical target ownership; real two-node execution proof.
- [x] Restore public ingress TLS and prove VUSA execution with the existing credential and canonical hostname.
- [x] Bounded authorization snapshot, reader restrictions and restart continuity; live writer generation 2 applied on VUSA.
- [x] Periodic authorization synchronization with observable freshness; deployed beside the VUSA reader and restart-proven.
- [x] Stable per-node origins and live cross-node routing; both public directions execute and repeatedly read receipts through the same entrypoint.
- [x] Controlled automatic ingress failover: isolated public hostname outage and ordinary-DNS consumer canary passed; production watcher enabled and healthy. Production hostname/whole-machine fault not exercised.
- [ ] Portable installation/update path and optional transport providers.
- [x] Protect saved receipts/spill under disk pressure and reject undersized reader snapshot applies before changing authorization; real filesystem/network faults and both production nodes verified on8736611.
- [ ] Capacity-aware replication policy and explicit authority recovery during prolonged outages.

An unavailable physical machine cannot execute elsewhere implicitly. Command
history and execution replay are not included in the small authorization replica.

## P0 — Restore public GPTAdmin OAuth and Apps SDK widget

Status: complete; v140 receipt and live UI acceptance deployed

- [x] P0.1 Update the public primary and HAOS standby to tested build 140; prove public OAuth metadata and authorization routing without 502.
- [x] P0.2 Live authenticated GPTADMIN plugin proved a node-side canonical resource-read receipt for `ui://widget/admin-v3.html`, plus a separate live UI render. This is not a captured literal ChatGPT protocol transcript.

## M1 — AI-first administration and restart recovery

Status: incremental implementation; see docs/ACCESS_OPERATIONS.md

- [x] Owner API tools for profiles, named connections and durable access history.
- [x] Preserve profile fields in the UI; effective read-only permission; retire the unserved duplicate dashboard.
- [x] Paired production upgrade to acb80d0 / build 193; independent systemd supervisor, compatible fallback 835b240, live connector and both process versions verified.
- [ ] Activate the explicitly selected AI connection's admin role: the platform rejected the owner role-assignment call before execution; owner UI action remains pending.
- [x] Explicit delegated admin roles, shared token/OAuth state and owner retrieval of stored token values (source and isolated-process/browser proof).
- [ ] Persist queued execution inputs and define executor delivery acknowledgements.
- [ ] Measure and narrow remaining coarse locks and other snapshot stores.

## Proposed

- Executor outbox must not retry forever what the Hub intentionally rejects (2026-12-19). On node-100 five receipts from 9-17 Dec (member-44 and an old local job) got 503 "original redaction key unavailable; retain executor receipt" every ~10 minutes for days and were mistaken for lost live results. Give such rejections a terminal status in the Hub reply and let the executor archive the receipt (beside the outbox, reversible) instead of retrying; keep the dead-letter path and an audit line. The five were parked by hand in `spool/outbox-parked-20261219`. The same pattern exists on mac-mini-2012.lan.

<!-- Add new requests here before work starts. Name priority tradeoff. -->

- [ ] Health Incident Autopilot: monitor current hosts, failed services, and
  selected error/keyword log signals; route one deduplicated incident through
  NoticePlace → GPTAdmin → Agent Herder → OpenCode/Hermes/OmniRoute, require
  explicit plan choice, supervise progress, and prove a resolved Telegram/
  NoticePlace trace. Research and three implementation plans are recorded in
  `docs/health-incident-autopilot-current-state-2026-08-09.md` and
  `docs/health-incident-autopilot-plans-2026-08-09.md`; implementation awaits
  plan selection and technical-preview approval.

- [ ] Windows/Android ShellMCP autostart everywhere: Windows is reboot-proven;
  the S21 exact-serial maintainer is installed and safely waiting for physical
  reconnect before its authorized reboot/Hub/relay acceptance.
- [ ] Agent-resume reliability: add a per-session exclusive resume lease and
  validate duration/job creation before creating state directories, preventing
  duplicate Codex writers and orphaned failed-job directories.

- [x] S21 Android debug/remote-control phone: completed after P0.
  Add private authenticated Android Remote Control MCP access without a public
  tunnel through the phone's existing outbound ShellMCP long-poll connection;
  Android MCP is a localhost child on S21 and USB is bootstrap/diagnostics only,
  never runtime transport. Preserve full debug privileges and add real E2E
  canaries. Keep this separate from Notify Center cellular-call fallback.
- [ ] Fleet MCP registry cleanup and local PostgresMCP: retire explicitly obsolete
  ChromeDevTools/OpenMemory/AgentMonitor targets, migrate Mac Chrome to BrowserOS,
  and materialize PostgresMCP for OpenCode/ZCode/Codex/Claude. Normal plan is
  selected and remains queued after the newly prioritized S21 goal.
- [ ] Notify-controlled agent jobs: Normal architecture selected by the user.
  Agent Herder `create_session`/`new_or_resume` and the node-100 runtime slice
  are complete for OpenCode and Codex. Next is the allowlisted
  Notify→GPTAdmin→ShellMCP:100 routing slice; Mac follows afterward. This stays
  separate from the S21 debug/remote-control goal and its cellular-call fallback.
- [x] Make the S21 Android 4G proxy the canonical egress path: installed a
  boot-persistent, cellular-bound Android bridge with node-100-only LAN
  ingress; verified 4G egress plus boot recovery.
