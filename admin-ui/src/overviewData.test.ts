import { describe, expect, it } from "vitest";
import type { AccessAuditEvent, AccessProfile, ClientInventoryItem } from "./api";
import { overviewConnections, overviewDenials, overviewFleet, overviewRunning, unavailableCallMetric, type OverviewAudit } from "./overviewData";

const since = Date.parse("2026-12-10T00:00:00Z");
const until = since + 86_400_000;
const auditEvent = (fields: Record<string, unknown>, time = "2026-12-10T06:00:00Z", name = "tool_policy_decision"): AccessAuditEvent => ({ time, name, fields });
const audit = (events: AccessAuditEvent[], total: number | null = events.length): OverviewAudit => ({ events, total, total_exact: true, since, until });
const client = (id: string, patch: Partial<ClientInventoryItem> = {}): ClientInventoryItem => ({
  id, client_id: id, token_kind: "durable", status: "active", role: "client", access_mode: "full", profile_id: "preset-worker", scope: null,
  redirect_uris: [], issued_at: 1, created_at: 1, expires_at: null, revoked_at: null, ...patch,
});
const profile = (id: string, access_mode: "full" | "readonly" = "full"): AccessProfile => ({ id, name: id, access_mode, allowed_targets: [], allowed_tools: [], external_workspace_refs: [], version: 1, updated_at: null });
const fleet = {
  servers: [
    { server_id: "shell:host-1", name: "Первый", status: "online" },
    { server_id: "shell:host-10", name: "Десятый", status: "offline" },
    { server_id: "file:host-1", name: "Файлы", status: "online", kind: "virtual_file" },
    { server_id: "hub", status: "online" },
    { server_id: "mcp:shell:host-1:files", name: "Files", status: "online" },
    { server_id: "mcp:shell:host-10:browser", name: "Browser", status: "awaiting_approval" },
    { server_id: "mcp:shell:host-1:remote", parent_server_id: "shell:host-10", name: "Remote", status: "online" },
  ],
  jobs: { recent: [] },
};

describe("overview metrics", () => {
  it("never turns permission decisions or a bounded jobs list into an executed-call metric", () => {
    expect(unavailableCallMetric()).toEqual({ count: null, series: null, partial: false });
  });

  it("counts only explicit deny events in the selected window and builds bins only for a complete page", () => {
    const result = overviewDenials(audit([
      auditEvent({ client_id: "chatgpt", policy_decision: "deny", reason: "Папка не разрешена" }),
      auditEvent({ client_id: "chatgpt", policy_decision: "allow", status: 500 }),
      auditEvent({ client_id: "worker", policy_decision: "deny", reason: "Цель не разрешена" }, "2026-12-10T23:59:59Z"),
      auditEvent({ client_id: "old", policy_decision: "deny" }, "2026-12-09T23:59:59Z"),
      auditEvent({ client_id: "future", policy_decision: "deny" }, "2026-12-11T00:00:01Z"),
    ]));
    expect(result).toMatchObject({ count: 2, partial: false, clientId: "chatgpt", reasons: ["Папка не разрешена", "Цель не разрешена"] });
    expect(result.series).toHaveLength(24);
    expect(result.series?.reduce((sum, value) => sum + value, 0)).toBe(2);
    expect(result.series?.[6]).toBe(1);
    expect(result.series?.[23]).toBe(1);
  });

  it("does not mistake audit.total for the number of denials", () => {
    const events = [auditEvent({ policy_decision: "allow" }), auditEvent({ policy_decision: "deny" })];
    expect(overviewDenials(audit(events, 5000))).toMatchObject({ count: 1, partial: true, series: null });
    expect(overviewDenials(audit(events, null))).toMatchObject({ count: 1, partial: true, series: null });
  });

  it("keeps missing, invalid, partial-zero and confirmed-zero audit states distinct", () => {
    expect(overviewDenials(null)).toMatchObject({ count: null, series: null });
    expect(overviewDenials(audit([], null))).toMatchObject({ count: null, series: null, partial: true });
    expect(overviewDenials(audit([auditEvent({ policy_decision: "deny" }, "bad date")]))).toMatchObject({ count: null, series: null, partial: true });
    expect(overviewDenials(audit([auditEvent({ status: 403 }, "2026-12-10T00:00:00Z", "http_error")]))).toMatchObject({ count: null, partial: true });
    expect(overviewDenials(audit([]))).toMatchObject({ count: 0, partial: false, series: Array(24).fill(0) });
    expect(overviewDenials({ ...audit([]), total_exact: false })).toMatchObject({ count: null, partial: true, series: null });
    expect(overviewDenials({ ...audit([auditEvent({ policy_decision: "deny" })]), total_exact: false })).toMatchObject({ count: 1, partial: true, series: null });
    expect(overviewDenials({ ...audit([]), until: since })).toMatchObject({ count: null, partial: true });
  });

  it("requires profile and client data and counts OAuth registrations once", () => {
    const rows = [
      client("oauth-owner", { token_kind: "oauth", role: "owner", profile_id: "owner-superuser" }),
      client("refresh-1", { client_id: "oauth-owner", token_kind: "oauth_refresh" }),
      client("refresh-2", { client_id: "oauth-owner", token_kind: "oauth_refresh" }),
      client("orphan", { token_kind: "oauth_refresh", client_id: "not-registered" }),
      client("worker"),
      client("reader", { profile_id: "preset-readonly", access_mode: "readonly" }),
      client("own", { profile_id: "own-profile" }),
      client("expired", { status: "expired" }),
      client("revoked", { revoked_at: 100 }),
    ];
    const profiles = [profile("owner-superuser"), profile("preset-worker"), profile("preset-readonly", "readonly"), profile("own-profile")];
    const result = overviewConnections(rows, profiles);
    expect(result?.total).toBe(4);
    expect(result?.segments.map(({ id, count }) => ({ id, count }))).toEqual([
      { id: "owner", count: 1 }, { id: "worker", count: 1 }, { id: "readonly", count: 1 }, { id: "custom", count: 1 },
    ]);
    expect(overviewConnections(null, profiles)).toBeNull();
    expect(overviewConnections(rows, null)).toBeNull();
    expect(overviewConnections([], profiles)?.total).toBe(0);
  });

  it("uses the existing access-level detector for inconsistent role/profile modes", () => {
    const result = overviewConnections([client("bad-owner", { role: "owner", profile_id: "owner-superuser" })], [profile("owner-superuser", "readonly")]);
    expect(result?.segments.find((segment) => segment.id === "owner")?.count).toBe(0);
    expect(result?.segments.find((segment) => segment.id === "custom")?.count).toBe(1);
  });
});

describe("overview fleet", () => {
  it("counts physical shell machines and respects exact boundaries and explicit MCP parents", () => {
    const result = overviewFleet(fleet);
    expect(result).toMatchObject({ online: 1, total: 2, unknown: 0, pendingMcpCount: 1, pendingMcpPartial: false });
    expect(result?.machines).toEqual([
      { id: "shell:host-1", name: "Первый", status: "online", cpu: null, mcpCount: 1 },
      { id: "shell:host-10", name: "Десятый", status: "offline", cpu: null, mcpCount: 2 },
    ]);
  });

  it("keeps missing and unknown machine status separate from known offline or an empty fleet", () => {
    expect(overviewFleet(null)).toBeNull();
    expect(overviewFleet({ servers: 42 })).toBeNull();
    expect(overviewFleet({ servers: [] })).toMatchObject({ online: 0, total: 0, unknown: 0, machines: [] });
    expect(overviewFleet({ servers: [{ server_id: "shell:unknown" }, { server_id: "mcp:shell:unknown:child" }] })).toMatchObject({ online: 0, total: 1, unknown: 1, pendingMcpCount: null, pendingMcpPartial: true });
  });

  it("does not use arbitrary metadata as a CPU measurement", () => {
    expect(overviewFleet({ servers: [{ server_id: "shell:alpha", status: "online", meta: { cpu: 82, load: 3 } }] })?.machines[0].cpu).toBeNull();
  });
});

describe("overview running tasks", () => {
  it("uses only started_at for elapsed time and joins clients only by an exact result reference", () => {
    const now = since + 8 * 3_600_000;
    const log = audit([
      auditEvent({ client_id: "real-client", policy_decision: "allow", result_reference: "job-1" }),
      auditEvent({ client_id: "different-job", policy_decision: "allow", result_reference: "job-10" }),
      auditEvent({ client_id: "denied", policy_decision: "deny", result_reference: "job-1" }),
    ]);
    const jobs = { recent: [
      { job_id: "job-1", server_id: "mcp:shell:host-1:remote", status: "running", tool_name: "read", started_at: (now - 65_000) / 1000 },
      { job_id: "job-2", server_id: "file:host-1", status: "running", tool_name: "write", created_at: (now - 1_000_000) / 1000 },
      { job_id: "job-3", server_id: "shell:host-1", status: "queued", tool_name: "queued" },
    ] };
    expect(overviewRunning(jobs, fleet, log, now)).toEqual([
      { id: "job-1", tool: "read", target: "mcp:shell:host-1:remote", who: "real-client", machineId: "shell:host-10", machineName: "Десятый", durationMs: 65_000 },
      { id: "job-2", tool: "write", target: "file:host-1", who: null, machineId: "shell:host-1", machineName: "Первый", durationMs: null },
    ]);
  });

  it("does not guess clients from ambiguous references or future starts", () => {
    const now = since + 8 * 3_600_000;
    const result = overviewRunning({ recent: [
      { job_id: "j", status: "running", server_id: "shell:host-1", started_at: now + 1000, tool_name: "same-tool" },
      { job_id: "other", status: "running", server_id: "shell:host-1", tool_name: "same-tool" },
    ] }, fleet, audit([
      auditEvent({ client_id: "one", policy_decision: "allow", result_reference: "j" }),
      auditEvent({ client_id: "two", policy_decision: "allow", result_reference: "j" }),
    ]), now);
    expect(result?.map((row) => [row.who, row.durationMs])).toEqual([[null, null], [null, null]]);
  });

  it("prefers completed dedicated rows over a stale running overview and de-duplicates jobs", () => {
    const snapshot = { ...fleet, jobs: { recent: [{ job_id: "j", status: "running", server_id: "shell:host-1" }], background: [{ job_id: "j", status: "running", server_id: "shell:host-1" }] } };
    expect(overviewRunning(null, snapshot, null, until)).toHaveLength(1);
    expect(overviewRunning({ recent: [{ job_id: "j", status: "completed", server_id: "shell:host-1" }] }, snapshot, null, until)).toEqual([]);
  });

  it("keeps unknown jobs and machines explicit instead of assigning the first machine", () => {
    expect(overviewRunning(null, null, null, until)).toBeNull();
    expect(overviewRunning({ recent: [] }, null, null, until)).toEqual([]);
    expect(overviewRunning({ recent: [{ job_id: "j", status: "running", server_id: "shell:unlisted" }] }, fleet, null, until)).toEqual([
      { id: "j", tool: "нет данных", target: "shell:unlisted", who: null, machineId: null, machineName: null, durationMs: null },
    ]);
    expect(overviewRunning({ recent: [{ job_id: "child", status: "running", server_id: "mcp:shell:missing:child" }] }, null, null, until)?.[0]).toMatchObject({ target: "mcp:shell:missing:child", machineId: null, machineName: null });
    expect(overviewRunning({ recent: [{ job_id: "unknown", status: "running" }] }, null, null, until)?.[0]).toMatchObject({ target: null, machineId: null });
  });
});
