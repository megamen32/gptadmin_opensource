import { parseMachineOverview } from "./machineData";
import type { AccessAuditEvent, AccessInventory, AccessProfile } from "./api";
import type { Connection } from "./connections";
import { targetAllowed, type AccessMachine } from "./accessLevels";

export type ConnectionMachine = AccessMachine & { online: boolean | null };

export function connectionInventory(inventory: AccessInventory): { machines: ConnectionMachine[]; targets: string[]; otherTargets: string[]; complete: boolean } {
  if (inventory.projection) {
    const projection = parseMachineOverview(inventory.projection);
    const machines: ConnectionMachine[] = projection.machines.map((machine) => ({ id: machine.id, name: machine.name, targets: machine.targets ?? [], online: machine.status === "online" ? true : machine.status === "unknown" ? null : false }));
    const machineTargets = new Set(machines.flatMap((machine) => [...machine.targets]));
    const targets = [...new Set(inventory.targets.map((target) => target.server_id))];
    return { machines, targets, otherTargets: targets.filter((target) => !machineTargets.has(target)), complete: inventory.complete && projection.complete === true };
  }
  const machines = new Map<string, ConnectionMachine>();
  for (const host of inventory.machines) {
    machines.set(host.target, { id: host.target.slice("shell:".length), name: host.name, targets: [host.target], online: host.reachable });
  }
  for (const target of inventory.targets) {
    if (target.server_id.startsWith("shell:") && !machines.has(target.server_id)) {
      machines.set(target.server_id, { id: target.server_id.slice("shell:".length), name: target.name || target.server_id.slice("shell:".length), targets: [target.server_id], online: target.status === undefined ? null : target.status === "online" });
    }
  }
  const targets = [...new Set([...inventory.targets.map((target) => target.server_id), ...machines.keys()])];
  const otherTargets: string[] = [];
  for (const target of inventory.targets) {
    // Namespace boundaries avoid assigning e.g. host-ab to host-a. Explicit
    // parent metadata takes precedence over a canonical runtime target name.
    const owner = target.parent_server_id && machines.has(target.parent_server_id)
      ? machines.get(target.parent_server_id)
      : [...machines.entries()].sort((a, b) => b[0].length - a[0].length).find(([shell]) =>
        target.server_id === shell || target.server_id === `file:${shell.slice(6)}` || target.server_id === `control:${shell.slice(6)}` || target.server_id.startsWith(`mcp:${shell}:`),
      )?.[1];
    if (owner) owner.targets = [...new Set([...owner.targets, target.server_id])];
    else otherTargets.push(target.server_id);
  }
  return { machines: [...machines.values()].sort((a, b) => (a.name || a.id).localeCompare(b.name || b.id)), targets, otherTargets, complete: inventory.complete };
}

export function machineAccessState(profile: AccessProfile, machine: AccessMachine): boolean | "mixed" {
  const allowed = machine.targets.filter((target) => targetAllowed(profile.allowed_targets, target)).length;
  return allowed === 0 ? false : allowed === machine.targets.length ? true : "mixed";
}

export type DenialSummary = { target: string; tool: string; reason: string; count: number };

/** No inference from a tool name or HTTP error: only recorded policy denials. */
export function connectionDenials(events: readonly AccessAuditEvent[], connection: Connection, since: number, until: number): DenialSummary[] {
  const ids = new Set([connection.id, connection.client_id, ...connection.credentials.map((item) => item.id)]);
  const groups = new Map<string, DenialSummary>();
  for (const event of events) {
    const time = Date.parse(event.time);
    if (event.name !== "tool_policy_decision" || !Number.isFinite(time) || time < since || time > until || event.fields.policy_decision !== "deny") continue;
    const client = event.fields.client_id || event.fields.actor || event.fields.subject;
    if (typeof client !== "string" || !ids.has(client)) continue;
    const target = text(event.fields.target) || text(event.fields.server_id) || "нет данных";
    const tool = text(event.fields.tool);
    const reason = text(event.fields.reason) || text(event.fields.policy_reason) || text(event.fields.denial_reason) || "нет данных";
    const key = JSON.stringify([target, tool, reason]);
    const prior = groups.get(key);
    if (prior) prior.count += 1;
    else groups.set(key, { target, tool, reason, count: 1 });
  }
  return [...groups.values()].sort((a, b) => b.count - a.count || a.target.localeCompare(b.target));
}

function text(value: unknown): string { return typeof value === "string" ? value : ""; }

/** Refuse to bind a copy if an older server dropped any access-bearing field. */
export function profilePolicyMatches(expected: AccessProfile, actual: AccessProfile): boolean {
  const sets = ["allowed_targets", "allowed_tools", "read_roots", "write_roots", "root_tools"] as const;
  const fields = ["id", "access_mode", "tool_rules", "instruction_set_id", "approval_mode", "external_workspace_refs"] as const;
  return sets.every((key) => JSON.stringify(expected[key] === undefined ? undefined : [...new Set(expected[key])].sort()) === JSON.stringify(actual[key] === undefined ? undefined : [...new Set(actual[key])].sort()))
    && fields.every((key) => JSON.stringify(canonicalValue(expected[key])) === JSON.stringify(canonicalValue(actual[key])));
}

function canonicalValue(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(canonicalValue);
  if (value !== null && typeof value === "object") return Object.fromEntries(Object.entries(value).sort(([a], [b]) => a.localeCompare(b)).map(([key, item]) => [key, canonicalValue(item)]));
  return value;
}

export function foldersSummary(profile: AccessProfile): string {
  const read = profile.read_roots;
  const write = profile.write_roots;
  if (read === undefined && (write === undefined || profile.access_mode === "readonly")) return "все";
  if (read?.length === 0 && (write?.length === 0 || profile.access_mode === "readonly")) return "нет доступа";
  return "ограничены";
}

export function connectionStatus(connection: Connection): string {
  if (!connection.registered) return "Регистрация отсутствует";
  if (connection.revoked_at || connection.status === "revoked") return "Отключено";
  if (connection.status === "expired") return "Срок истёк";
  if (connection.token_kind === "oauth") return "OAuth";
  if (connection.token_kind === "legacy_ctl") return "Служебное подключение";
  return "Токен";
}

export function canManageConnection(connection: Connection): boolean {
  return connection.registered && connection.capabilities?.atomic_access === true && connection.capabilities.allowed_levels.length > 0 && ["oauth", "managed_jwt", "durable"].includes(connection.token_kind)
    && !connection.revoked_at && !["revoked", "expired"].includes(connection.status)
    && ["owner", "admin", "client"].includes(connection.role || "");
}
