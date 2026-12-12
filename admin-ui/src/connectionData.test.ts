import { describe, expect, it } from "vitest";
import type { AccessAuditEvent, AccessInventory, AccessProfile } from "./api";
import type { Connection } from "./connections";
import { canManageConnection, connectionDenials, connectionInventory, connectionStatus, foldersSummary, machineAccessState, profilePolicyMatches } from "./connectionData";

const profile: AccessProfile = { id: "custom", name: "Свой", access_mode: "full", allowed_targets: ["*"], allowed_tools: ["*"], external_workspace_refs: [], version: 1, updated_at: null };
const connection: Connection = {
  id: "chatgpt-1", client_id: "chatgpt-1", token_kind: "oauth", status: "registered", role: "client",
  profile_id: "custom", access_mode: null, scope: null, redirect_uris: [], issued_at: null, created_at: null,
  expires_at: null, revoked_at: null, label: "ChatGPT", registered: true, credentials: [],
  capabilities: { atomic_access: true, allowed_levels: ["owner", "worker", "readonly", "custom"], available_profiles: [], editable_constraints: [], requires_reconnect: false, unavailable_reasons: {}, can_revoke_connection: true, revocation_scope: "connection_access_and_refresh_credentials", running_operations: "already_admitted_operations_continue" },
};
const host = (id: string, name = id, reachable = true) => ({ target: `shell:${id}`, name, reachable, state: reachable ? "online" : "offline", local: false });

const since = Date.parse("2026-12-09T15:00:00Z");
const until = Date.parse("2026-12-10T15:00:00Z");
const event = (fields: Record<string, unknown> = {}, time = "2026-12-10T12:00:00Z", name = "tool_policy_decision"): AccessAuditEvent => ({
  name, time, fields: { client_id: connection.id, policy_decision: "deny", target: "shell:one", tool: "write_file", reason: "папка не разрешена", ...fields },
});

describe("profile copy verification", () => {
  it("preserves access policy while accepting harmless list/object ordering", () => {
    const restricted = { ...profile, allowed_targets: ["hub", "shell:one"], read_roots: [], tool_rules: [{ tool: "write_file", decision: "deny" }] };
    expect(profilePolicyMatches(restricted, { ...restricted, allowed_targets: ["shell:one", "hub"], tool_rules: [{ decision: "deny", tool: "write_file" }] })).toBe(true);
    expect(profilePolicyMatches(restricted, { ...restricted, read_roots: undefined })).toBe(false);
    expect(profilePolicyMatches(restricted, { ...restricted, tool_rules: undefined })).toBe(false);
    expect(profilePolicyMatches(restricted, { ...restricted, id: "wrong-profile" })).toBe(false);
  });
  it("rejects a broadened readonly copy and keeps instruction/approval policy", () => {
    const restricted: AccessProfile = { ...profile, access_mode: "readonly", allowed_tools: ["read_file"], instruction_set_id: "careful", approval_mode: "read_only" };
    expect(profilePolicyMatches(restricted, { ...restricted, access_mode: "full" })).toBe(false);
    expect(profilePolicyMatches(restricted, { ...restricted, allowed_tools: ["*"] })).toBe(false);
    expect(profilePolicyMatches(restricted, { ...restricted, instruction_set_id: "default" })).toBe(false);
    expect(profilePolicyMatches(restricted, { ...restricted, approval_mode: "unrestricted" })).toBe(false);
  });
});

describe("connection inventory grouping", () => {
  it("groups shell, file, control and child MCP targets without confusing host name prefixes", () => {
    const inventory: AccessInventory = {
      machines: [host("one"), host("one-long", "Второй", false)], complete: true,
      targets: [
        { server_id: "hub" }, { server_id: "shell:one" }, { server_id: "file:one" }, { server_id: "control:one" },
        { server_id: "mcp:shell:one:git" }, { server_id: "mcp:shell:one-long:git" }, { server_id: "file:one-long" }, { server_id: "webhooks" },
      ],
    };
    const before = structuredClone(inventory);
    const result = connectionInventory(inventory);
    expect(result.machines.find((machine) => machine.id === "one")).toMatchObject({ targets: ["shell:one", "file:one", "control:one", "mcp:shell:one:git"], online: true });
    expect(result.machines.find((machine) => machine.id === "one-long")).toMatchObject({ targets: ["shell:one-long", "mcp:shell:one-long:git", "file:one-long"], online: false });
    expect(result.otherTargets).toEqual(["hub", "webhooks"]);
    expect(new Set(result.targets).size).toBe(result.targets.length);
    expect(result.complete).toBe(true);
    expect(inventory).toEqual(before);
  });

  it("prefers explicit known parent metadata and includes a host present only in the registry", () => {
    const result = connectionInventory({
      machines: [host("one")], complete: true,
      targets: [{ server_id: "shell:two", status: "online", name: "Registry host" }, { server_id: "mcp:shell:one:unusual", parent_server_id: "shell:two" }],
    });
    expect(result.machines.find((machine) => machine.id === "one")?.targets).toEqual(["shell:one"]);
    expect(result.machines.find((machine) => machine.id === "two")).toMatchObject({ name: "Registry host", online: true, targets: ["shell:two", "mcp:shell:one:unusual"] });
  });

  it("retains unknown status and partial catalog status rather than inventing online data", () => {
    const result = connectionInventory({ machines: [], targets: [{ server_id: "shell:offline" }, { server_id: "unknown-global" }], complete: false });
    expect(result.machines[0]).toMatchObject({ id: "offline", online: null });
    expect(result.otherTargets).toEqual(["unknown-global"]);
    expect(result.complete).toBe(false);
  });

  it("reports all, none and partial machine access using every associated target", () => {
    const machine = { id: "one", targets: ["shell:one", "file:one", "mcp:shell:one:git"] };
    expect(machineAccessState(profile, machine)).toBe(true);
    expect(machineAccessState({ ...profile, allowed_targets: [] }, machine)).toBe(false);
    expect(machineAccessState({ ...profile, allowed_targets: ["file:one"] }, machine)).toBe("mixed");
    expect(machineAccessState(profile, { id: "empty", targets: [] })).toBe(false);
  });
});

describe("connection denial summaries", () => {
  it("groups exact target, tool and reason and sorts by count without guessing causes", () => {
    const summary = connectionDenials([
      event(), event(), event({ tool: "read_file" }), event({ reason: "машина не разрешена" }),
    ], connection, since, until);
    expect(summary).toHaveLength(3);
    expect(summary[0]).toEqual({ target: "shell:one", tool: "write_file", reason: "папка не разрешена", count: 2 });
    expect(summary).toEqual(expect.arrayContaining([
      { target: "shell:one", tool: "read_file", reason: "папка не разрешена", count: 1 },
      { target: "shell:one", tool: "write_file", reason: "машина не разрешена", count: 1 },
    ]));
  });

  it("filters exact source, exact connection id, decision and date range on the client", () => {
    expect(connectionDenials([
      event(),
      event({ client_id: "chatgpt-1-other" }),
      event({ policy_decision: "allow" }),
      event({ policy_decision: undefined, status: 403 }),
      event({}, "2026-12-09T14:59:59Z"),
      event({}, "2026-12-10T15:00:01Z"),
      event({}, "not-a-date"),
      event({}, "2026-12-10T12:00:00Z", "unrelated_event"),
    ], connection, since, until)).toEqual([{ target: "shell:one", tool: "write_file", reason: "папка не разрешена", count: 1 }]);
  });

  it("recognizes the connection's refresh credential and fallback actor fields but not conflicting client ids", () => {
    const withCredential = { ...connection, credentials: [{ ...connection, id: "refresh-1", token_kind: "oauth_refresh" }] };
    const summary = connectionDenials([
      event({ client_id: "refresh-1" }),
      event({ client_id: undefined, actor: connection.id }),
      event({ client_id: undefined, subject: connection.id }),
      event({ client_id: "another-client", actor: connection.id }),
      event({ client_id: 7, actor: connection.id }),
    ], withCredential, since, until);
    expect(summary[0].count).toBe(3);
  });

  it("handles ISO timezone offsets and includes the exact 24-hour boundaries", () => {
    const summary = connectionDenials([
      event({}, "2026-12-09T18:00:00+03:00"),
      event({}, "2026-12-10T18:00:00+03:00"),
      event({}, "2026-12-10T18:00:01+03:00"),
    ], connection, since, until);
    expect(summary[0].count).toBe(2);
  });

  it("uses recorded fallback fields and leaves unavailable causes as no data", () => {
    expect(connectionDenials([
      event({ target: undefined, server_id: "file:one", reason: undefined, policy_reason: "только чтение" }),
      event({ target: undefined, tool: undefined, reason: undefined }),
      event({ reason: { raw: "unstructured" }, denial_reason: "запись запрещена" }),
    ], connection, since, until)).toEqual(expect.arrayContaining([
      { target: "file:one", tool: "write_file", reason: "только чтение", count: 1 },
      { target: "нет данных", tool: "", reason: "нет данных", count: 1 },
      { target: "shell:one", tool: "write_file", reason: "запись запрещена", count: 1 },
    ]));
  });
});

describe("folder access summary", () => {
  it("distinguishes unrestricted roots, deny-all roots and a partially restricted policy", () => {
    expect(foldersSummary(profile)).toBe("все");
    expect(foldersSummary({ ...profile, read_roots: [], write_roots: [] })).toBe("нет доступа");
    expect(foldersSummary({ ...profile, read_roots: ["/srv"], write_roots: [] })).toBe("ограничены");
    expect(foldersSummary({ ...profile, read_roots: [], write_roots: undefined })).toBe("ограничены");
    expect(foldersSummary({ ...profile, read_roots: undefined, write_roots: [] })).toBe("ограничены");
  });

  it("does not count write access for a read-only profile", () => {
    expect(foldersSummary({ ...profile, access_mode: "readonly", write_roots: [] })).toBe("все");
    expect(foldersSummary({ ...profile, access_mode: "readonly", read_roots: [], write_roots: ["/srv"] })).toBe("нет доступа");
    expect(foldersSummary({ ...profile, access_mode: "readonly", read_roots: ["/srv"] })).toBe("ограничены");
  });
});

describe("connection action eligibility", () => {
  it("allows supported live credentials only when their registration and role are known", () => {
    expect(canManageConnection(connection)).toBe(true);
    expect(canManageConnection({ ...connection, capabilities: undefined })).toBe(false);
    expect(canManageConnection({ ...connection, capabilities: { ...connection.capabilities!, allowed_levels: [] } })).toBe(false);
    expect(canManageConnection({ ...connection, capabilities: { ...connection.capabilities!, atomic_access: false } })).toBe(false);
    expect(canManageConnection({ ...connection, token_kind: "managed_jwt", role: "owner" })).toBe(true);
    expect(canManageConnection({ ...connection, token_kind: "durable", role: "admin" })).toBe(true);
    expect(canManageConnection({ ...connection, role: undefined })).toBe(false);
    expect(canManageConnection({ ...connection, role: "unknown" })).toBe(false);
    expect(canManageConnection({ ...connection, token_kind: "legacy_ctl" })).toBe(false);
    expect(canManageConnection({ ...connection, registered: false })).toBe(false);
    expect(canManageConnection({ ...connection, revoked_at: 1700000000 })).toBe(false);
    expect(canManageConnection({ ...connection, status: "expired" })).toBe(false);
    expect(canManageConnection({ ...connection, status: "revoked" })).toBe(false);
  });

  it("reports disconnected or absent registrations before showing the credential type", () => {
    expect(connectionStatus({ ...connection, registered: false })).toBe("Регистрация отсутствует");
    expect(connectionStatus({ ...connection, revoked_at: 1700000000 })).toBe("Отключено");
    expect(connectionStatus({ ...connection, status: "expired" })).toBe("Срок истёк");
    expect(connectionStatus(connection)).toBe("OAuth");
    expect(connectionStatus({ ...connection, token_kind: "managed_jwt" })).toBe("Токен");
    expect(connectionStatus({ ...connection, token_kind: "legacy_ctl" })).toBe("Служебное подключение");
  });
});
