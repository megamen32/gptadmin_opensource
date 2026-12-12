import type { AccessAuditEvent, AccessProfile, ClientInventoryItem } from "./api";
import { ACCESS_LEVELS, accessLevelForConnection, type AccessLevel } from "./accessLevels";
import { logicalConnections } from "./connections";
import { machineForTarget, parseMachineOverview, type MachineOverview } from "./machineData";

export type OverviewMetric = { count: number | null; series: number[] | null; partial: boolean };
export type OverviewAudit = { events: AccessAuditEvent[]; total: number | null; total_exact?: boolean; since: number; until: number };
export type OverviewDenials = OverviewMetric & { clientId: string | null; reasons: string[] };
export type OverviewConnections = { total: number; segments: { id: AccessLevel; label: string; count: number; color: string }[] };
export type OverviewMachine = { id: string; name: string; status: string; cpu: number | null; mcpCount: number | null };
export type OverviewFleet = { online: number; total: number; unknown: number; machines: OverviewMachine[]; pendingMcpCount: number | null; pendingMcpPartial: boolean };
export type OverviewRunning = { id: string; tool: string; target: string | null; who: string | null; machineId: string | null; machineName: string | null; durationMs: number | null };

const text = (value: unknown) => typeof value === "string" ? value.trim() : "";
function record(value: unknown): Record<string, unknown> | null {
  return value !== null && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : null;
}

/** Existing activity/jobs accept both Unix seconds and ISO timestamps. */
function milliseconds(value: unknown): number | null {
  if (typeof value === "number" || (typeof value === "string" && /^\d+(\.\d+)?$/.test(value))) {
    const number = Number(value);
    if (!Number.isFinite(number) || number <= 0) return null;
    return number < 1e12 ? number * 1000 : number;
  }
  if (typeof value !== "string") return null;
  const parsed = Date.parse(value);
  return Number.isFinite(parsed) && parsed > 0 ? parsed : null;
}

/** The supplied API has policy decisions, not a complete executed-call counter.
 * Neither denied/allowed decisions nor a bounded jobs list can replace it. */
export function unavailableCallMetric(): OverviewMetric {
  return { count: null, series: null, partial: false };
}

export function overviewDenials(audit: OverviewAudit | null): OverviewDenials {
  const unavailable: OverviewDenials = { count: null, series: null, partial: false, clientId: null, reasons: [] };
  if (!audit) return unavailable;
  if (!Number.isFinite(audit.since) || !Number.isFinite(audit.until) || audit.until <= audit.since) return { ...unavailable, partial: true };
  const valid = audit.events.flatMap((event) => {
    const time = milliseconds(event.time);
    return time === null || event.name !== "tool_policy_decision" ? [] : [{ event, time }];
  });
  // total is the number of ALL matching policy records, not the deny count.
  // Without every valid record a missing interval must not become a zero bin.
  const complete = audit.total_exact === true && audit.total !== null && Number.isInteger(audit.total) && audit.total >= 0
    && audit.total === audit.events.length && valid.length === audit.events.length;
  const denied = valid.filter(({ event, time }) => event.fields.policy_decision === "deny" && time >= audit.since && time <= audit.until);
  const byClient = new Map<string, number>();
  const reasons = new Set<string>();
  for (const { event } of denied) {
    const client = text(event.fields.client_id) || text(event.fields.actor) || text(event.fields.subject);
    if (client) byClient.set(client, (byClient.get(client) ?? 0) + 1);
    const reason = text(event.fields.reason) || text(event.fields.policy_reason) || text(event.fields.denial_reason);
    if (reason) reasons.add(reason);
  }
  const series = complete ? Array.from({ length: 24 }, () => 0) : null;
  if (series) {
    for (const { time } of denied) {
      const index = Math.min(series.length - 1, Math.floor((time - audit.since) / (audit.until - audit.since) * series.length));
      series[index] += 1;
    }
  }
  return {
    count: denied.length > 0 || complete ? denied.length : null,
    series,
    partial: !complete,
    clientId: [...byClient].sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]))[0]?.[0] ?? null,
    reasons: [...reasons].slice(0, 3),
  };
}

const levelColors: Record<AccessLevel, string> = { owner: "#1D1D1F", worker: "#0071E3", readonly: "#8EC5FF", custom: "#FF9F0A" };

export function overviewConnections(clients: ClientInventoryItem[] | null, profiles: AccessProfile[] | null): OverviewConnections | null {
  if (clients === null || profiles === null) return null;
  const active = logicalConnections(clients).filter((client) => client.registered && !client.revoked_at && !["expired", "revoked"].includes(client.status));
  return {
    total: active.length,
    segments: ACCESS_LEVELS.map(({ id, label }) => ({ id, label, count: active.filter((client) => accessLevelForConnection(client, profiles) === id).length, color: levelColors[id] })),
  };
}

function fleetValue(value: unknown): MachineOverview | null {
  if (value === null || value === undefined) return null;
  try { return parseMachineOverview(value); } catch { return null; }
}

export function overviewFleet(rawOverview: unknown): OverviewFleet | null {
  const fleet = fleetValue(rawOverview);
  if (fleet === null) return null;
  const pending = fleet.registered.filter((mcp) => mcp.status === "awaiting_approval").length;
  const pendingUnknown = fleet.registered.some((mcp) => !["online", "offline", "stale", "failed", "configured", "awaiting_approval", "disabled", "ready", "auth_required"].includes(mcp.status));
  return {
    online: fleet.machines.filter((machine) => machine.status === "online").length,
    total: fleet.machines.length,
    unknown: fleet.machines.filter((machine) => !["online", "offline", "stale", "failed"].includes(machine.status)).length,
    machines: fleet.machines.map((machine) => ({
      ...machine,
      // Sampling resources executes a new measurement. The overview contract
      // exposes no cached CPU snapshot; do not infer one from arbitrary meta.
      cpu: null,
      mcpCount: machine.counts ? machine.counts.registered : fleet.registered.filter((mcp) => machineForTarget(mcp.target, fleet.machines, mcp.parentId) === machine.id).length,
    })),
    pendingMcpCount: pending > 0 || !pendingUnknown ? pending : null,
    pendingMcpPartial: pendingUnknown,
  };
}

function recentJobs(value: unknown): Record<string, unknown>[] | null {
  const body = record(value);
  if (body?.schema === "gptadmin.jobs/v2") return Array.isArray(body.tasks) ? body.tasks.map(record).filter((row): row is Record<string, unknown> => row !== null) : null;
  if (!body || !Array.isArray(body.recent)) return null;
  return body.recent.map(record).filter((row): row is Record<string, unknown> => row !== null);
}

function clientForJob(id: string, audit: OverviewAudit | null, now: number): string | null {
  const candidates = new Set<string>();
  for (const event of audit?.events ?? []) {
    const time = milliseconds(event.time);
    if (event.name !== "tool_policy_decision" || event.fields.policy_decision !== "allow" || text(event.fields.result_reference) !== id || time === null || time > now) continue;
    if (audit && (time < audit.since || time > audit.until)) continue;
    const client = text(event.fields.client_id) || text(event.fields.actor) || text(event.fields.subject);
    if (client) candidates.add(client);
  }
  // Multiple actors for a reference are ambiguous, never choose the first.
  return candidates.size === 1 ? [...candidates][0] : null;
}

export function overviewRunning(rawJobs: unknown, rawOverview: unknown, audit: OverviewAudit | null, now: number): OverviewRunning[] | null {
  const body = record(rawOverview);
  const summaryJobs = body ? record(body.jobs) : null;
  const recent = recentJobs(summaryJobs);
  const background = Array.isArray(summaryJobs?.background) ? summaryJobs.background.map(record).filter((row): row is Record<string, unknown> => row !== null) : null;
  const dedicated = recentJobs(rawJobs);
  if (recent === null && background === null && dedicated === null) return null;
  const fleet = fleetValue(rawOverview);
  const knownMachines = fleet?.machines ?? [];
  const parents = new Map((fleet?.registered ?? []).filter((mcp) => mcp.parentId).map((mcp) => [mcp.target, mcp.parentId]));
  const jobs = new Map<string, Record<string, unknown>>();
  // The explicit jobs read takes precedence over a stale overview status.
  for (const row of [...(recent ?? []), ...(background ?? []), ...(dedicated ?? [])]) {
    const id = text(row.job_id) || text(row.task_id);
    if (id) jobs.set(id, row);
  }
  return [...jobs].flatMap(([id, row]): OverviewRunning[] => {
    if (!["running", "dispatching", "cancel_requested"].includes(text(row.status))) return [];
    const canonical = record(rawJobs)?.schema === "gptadmin.jobs/v2";
    const target = text(row.target) || text(row.server_id) || text(row.server);
    const machineId = canonical ? text(row.machine_id) || null : target ? machineForTarget(target, knownMachines, parents.get(target)) : null;
    const started = milliseconds(row.started_at);
    return [{
      id,
      tool: text(row.tool) || text(row.tool_name) || "нет данных",
      target: target || null,
      who: record(rawJobs)?.schema === "gptadmin.jobs/v2" ? text(record(row.caller)?.client_id) || null : clientForJob(id, audit, now),
      machineId,
      machineName: knownMachines.find((machine) => machine.id === machineId)?.name ?? null,
      durationMs: started !== null && Number.isFinite(now) && started <= now ? now - started : null,
    }];
  });
}
