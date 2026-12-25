import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { AccessAuditEvent, AccessProfile, ClientInventoryItem, ClientAccessCapabilities } from "./api";
import ConnectionsScreen from "./ConnectionsScreen";

const owner: AccessProfile = { id: "owner-superuser", name: "Владелец", access_mode: "full", allowed_targets: ["*"], allowed_tools: ["*"], external_workspace_refs: [], instruction_set_id: "default", approval_mode: "unrestricted", version: 2, updated_at: null };
const custom: AccessProfile = { ...owner, id: "custom-old", name: "Текущий профиль", allowed_targets: ["hub", "shell:one", "file:one"] };
const otherCustom: AccessProfile = { ...custom, id: "custom-next", name: "Исследования", access_mode: "readonly" };
const worker: AccessProfile = { ...owner, id: "preset-worker", name: "Работник", allowed_targets: ["hub", "shell:one", "file:one", "shell:two", "file:two"] };
const readonly: AccessProfile = { ...owner, id: "preset-readonly", name: "Только чтение", access_mode: "readonly" };
const caps: ClientAccessCapabilities = { atomic_access: true, allowed_levels: ["owner", "worker", "readonly", "custom"], available_profiles: [owner, custom, otherCustom, worker, readonly].map(({ id, version }) => ({ id, version })), editable_constraints: ["allowed_targets", "read_roots", "write_roots"], requires_reconnect: false, unavailable_reasons: {}, can_revoke_connection: true, revocation_scope: "connection_access_and_refresh_credentials", running_operations: "already_admitted_operations_continue" };
const oauth: ClientInventoryItem = { id: "gptadmin-chatgpt", client_id: "gptadmin-chatgpt", token_kind: "oauth", status: "active", role: "client", profile_id: custom.id, access_mode: "full", scope: null, redirect_uris: ["https://chatgpt.com/oauth/callback"], issued_at: null, created_at: null, expires_at: null, revoked_at: null, binding_revision: 3, capabilities: caps, credentials_count: 2, last_seen_at: null, last_seen_coverage: "unavailable" };
const token: ClientInventoryItem = { ...oauth, id: "bot-token-id", client_id: "automation-bot", token_kind: "managed_jwt", redirect_uris: [], profile_id: worker.id, binding_revision: 1, capabilities: { ...caps, revocation_scope: "this_credential" } };
const targets = ["hub", "shell:one", "file:one", "control:one", "mcp:shell:one:git", "shell:two", "file:two", "control:two", "mcp:shell:two:git"];
const json = (body: unknown, status = 200, headers: HeadersInit = {}) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json", ...headers } });
type Write = { path: string; method: string; body: Record<string, unknown> | null };
type Options = { selected?: Partial<ClientInventoryItem>; profiles?: AccessProfile[]; optionalFailures?: boolean; writeStatus?: number; deferredMutation?: Promise<void>; lostResponse?: boolean; recoveryBlocked?: boolean; pageSize?: number; extraInactive?: boolean; audit?: (offset: number) => { events: AccessAuditEvent[]; total?: number } };

function fixture(options: Options = {}) {
  const writes: Write[] = [];
  const reads: string[] = [];
  const profiles = new Map((options.profiles || [owner, custom, otherCustom, worker, readonly]).map((p) => [p.id, structuredClone(p)]));
  let clients = [structuredClone({ ...oauth, ...options.selected }), structuredClone(token)];
  if (options.extraInactive) clients.push({ ...token, id: "old-token", client_id: "old-bot", status: "revoked", revoked_at: 1700000000 });
  const receipts = new Map<string, Record<string, unknown>>();
  let recoveryBlocked = Boolean(options.recoveryBlocked);
  const auditOffsets: number[] = [];
  const state = (c: ClientInventoryItem) => ({ client_id: c.id, kind: c.token_kind, alias: c.bootstrap_label, role: c.role, profile_id: c.profile_id || "", profile_version: profiles.get(c.profile_id || "")?.version || 0, binding_revision: c.binding_revision, access_mode: c.access_mode || "full", state: c.status });
  const page = (rows: ClientInventoryItem[], query: URLSearchParams) => {
    const offset = Number(query.get("cursor") || 0), size = options.pageSize || 100;
    return { clients: rows.slice(offset, offset + size), total: rows.length, total_exact: true, snapshot: "fixture-snapshot", ...(offset + size < rows.length ? { next_cursor: String(offset + size) } : {}) };
  };
  const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const path = String(input), method = init?.method || "GET", url = new URL(path, "https://example.test");
    if (method === "GET") reads.push(path);
    if (path === "/admin/api/machines") return json({ detail: "legacy endpoint absent" }, 404);
    if (url.pathname === "/admin/api/clients" && method === "GET") {
      if (url.searchParams.get("view") === "credentials") return json(page([
        { ...token, id: "refresh-new", client_id: oauth.id, token_kind: "oauth_refresh", status: "active", issued_at: 1700000200 },
        { ...token, id: "refresh-old", client_id: oauth.id, token_kind: "oauth_refresh", status: "revoked", issued_at: 1700000100, revoked_at: 1700000190 },
      ], url.searchParams));
      if (!url.searchParams.has("view")) return json({ clients });
      const q = (url.searchParams.get("q") || "").toLowerCase();
      return json(page(clients.filter((c) => (url.searchParams.get("state") === "all" || !["revoked", "expired"].includes(c.status)) && (c.id + " " + c.client_id).toLowerCase().includes(q)), url.searchParams));
    }
    if (path === "/admin/api/access-profiles" && method === "GET") return json({ profiles: [...profiles.values()] });
    if (path === "/admin/api/mcp/manage") {
      if (options.optionalFailures) return json({ detail: "Каталог временно недоступен" }, 503);
      const body = JSON.parse(String(init?.body));
      return body.action === "attach_targets" ? json({ machines: [{ target: "shell:one", name: "Первый", state: "online", reachable: true, local: true }, { target: "shell:two", name: "Второй", state: "online", reachable: true, local: false }] })
        : json({ ok: true, response: { complete: true, servers: targets.map((server_id) => ({ server_id, status: "online" })) } });
    }
    if (path.startsWith("/admin/api/audit?")) {
      if (options.optionalFailures) return json({ detail: "Журнал временно недоступен" }, 503);
      const offset = Number(url.searchParams.get("offset")); auditOffsets.push(offset);
      return json(options.audit?.(offset) || { events: [], total: 0 });
    }
    if (url.pathname.startsWith("/admin/api/access-profiles/") && method === "GET") {
      const p = profiles.get(decodeURIComponent(url.pathname.split("/").at(-1)!));
      return p ? json(p, 200, { ETag: '"' + p.version + '"' }) : json({ detail: "missing" }, 404);
    }
    if (url.pathname.startsWith("/admin/api/client-access/") && method === "GET") {
      if (recoveryBlocked) return json({ detail: "Recovery unavailable" }, 503);
      const saved = receipts.get(url.searchParams.get("request_key") || "");
      if (!saved) return json({ detail: "Operation not found" }, 404);
      const c = clients.find((item) => item.id === saved.client_id)!;
      return json({ ...saved, current_access: state(c), replayed: true });
    }
    const body = init?.body ? JSON.parse(String(init.body)) as Record<string, unknown> : null;
    if (path === "/admin/api/secrets" && method === "POST" && body?.action === "binding") return json({ binding_revision: 0, secret_set: "", instruction_set: "default" });
    if (path === "/admin/api/instruction-sets" && method === "GET") return json({ instruction_sets: [] });
    writes.push({ path, method, body });
    if ((url.pathname.startsWith("/admin/api/client-access/") && method === "PUT") || (url.pathname.startsWith("/admin/api/clients/") && method === "DELETE")) {
      if (options.writeStatus) return json({ detail: "Access transaction rejected" }, options.writeStatus);
      await options.deferredMutation;
      const id = decodeURIComponent(url.pathname.split("/").at(-1)!);
      const c = clients.find((item) => item.id === id)!;
      if (!body || body.binding_revision !== c.binding_revision || body.confirm !== true) return json({ detail: "connection changed" }, 412);
      const before = state(c);
      let profile = profiles.get(String(body.profile_id || c.profile_id));
      let next = { ...c, binding_revision: c.binding_revision! + 1 };
      if (typeof body.alias === "string") {
        if (body.expected_alias !== (c.bootstrap_label ?? "")) return json({ detail: "Alias changed" }, 412);
        next = { ...c, binding_revision: c.binding_revision!, bootstrap_label: body.alias };
        profile = undefined;
      } else if (body.undo_of) {
        const original = [...receipts.values()].find((r) => r.operation_id === body.undo_of)!;
        const old = original.previous_access as ReturnType<typeof state>;
        next = { ...next, role: old.role, profile_id: old.profile_id || null, access_mode: old.access_mode as "full" | "readonly" };
        profile = profiles.get(old.profile_id);
      } else if (method === "DELETE") next = { ...next, status: "revoked", revoked_at: 1797055500 };
      else {
        if (body.constraints) {
          profile = { ...structuredClone(profile!), ...(body.constraints as object), id: "connection-scope-copy", version: 1 };
          if (profile.read_roots === null) delete profile.read_roots;
          if (profile.write_roots === null) delete profile.write_roots;
          profiles.set(profile.id, profile);
        }
        next = { ...next, profile_id: profile!.id, role: body.level === "owner" ? "owner" : "client", access_mode: profile!.access_mode };
      }
      clients = clients.map((item) => item.id === id ? next : item);
      const reply = { ok: true, outcome: "applied", operation_id: "access_" + body.request_key, request_key: body.request_key, client_id: id, previous_access: before, access: state(next), current_access: state(next), profile, applied_at: 1797055500, replayed: false };
      receipts.set(String(body.request_key), reply);
      if (options.lostResponse) throw new TypeError("response lost after commit");
      return json(reply);
    }
    throw new Error("Unexpected request " + method + " " + path);
  });
  return { writes, reads, profiles, fetchMock, auditOffsets, allowRecovery: () => { recoveryBlocked = false; } };
}
async function ready() {
  const view = render(<ConnectionsScreen />);
  await screen.findByRole("heading", { name: "ChatGPT · chatgpt" });
  await waitFor(() => expect(screen.getByRole("radio", { name: "Владелец" })).toBeEnabled());
  return view;
}
beforeEach(() => { localStorage.clear(); window.history.replaceState(null, "", "#clients?client=gptadmin-chatgpt"); });
afterEach(() => { cleanup(); vi.restoreAllMocks(); window.history.replaceState(null, "", "#overview"); });

describe("ConnectionsScreen atomic access workflows", () => {
  it.each([["owner", 1], ["client", 0]])("offers the link publishing switch only to a role that can publish: %s", async (role, count) => {
    fixture({ selected: { role, disabled_tools: ["expose_service"] } });
    await ready();
    const boxes = screen.queryAllByRole("checkbox", { name: "Может публиковать ссылки" });
    expect(boxes).toHaveLength(count);
    if (count) expect(boxes[0]).not.toBeChecked();
  });

  it("renames one OAuth connection without changing its identity or access", async () => {
    const { writes } = fixture({ selected: { bootstrap_label: "Work", capabilities: { ...caps, can_rename_connection: true } } });
    render(<ConnectionsScreen />);
    await screen.findByRole("heading", { name: "Work" });
    await userEvent.click(screen.getByRole("button", { name: "Переименовать" }));
    const field = screen.getByRole("textbox", { name: "Название подключения" });
    await userEvent.clear(field);
    await userEvent.type(field, "Рабочий чат");
    await userEvent.click(screen.getByRole("button", { name: "Сохранить имя" }));
    await screen.findByRole("heading", { name: "Рабочий чат" });
    expect(writes).toEqual([{ path: "/admin/api/client-access/gptadmin-chatgpt", method: "PUT", body: { expected_alias: "Work", alias: "Рабочий чат", binding_revision: 3, confirm: true, request_key: expect.any(String) } }]);
  });

  it("uses one transaction then one conditional undo for the same OAuth connection", async () => {
    const { writes } = fixture(); await ready();
    await userEvent.click(screen.getByRole("radio", { name: "Владелец" }));
    await screen.findByRole("button", { name: "Отменить" });
    expect(screen.getByRole("radio", { name: "Владелец" })).toBeChecked();
    expect(writes).toEqual([{ path: "/admin/api/client-access/gptadmin-chatgpt", method: "PUT", body: expect.objectContaining({ level: "owner", profile_id: owner.id, profile_version: 2, binding_revision: 3, confirm: true, request_key: expect.any(String) }) }]);
    await userEvent.click(screen.getByRole("button", { name: "Отменить" }));
    await screen.findByText("Изменение отменено");
    expect(screen.getByRole("radio", { name: "Свой" })).toBeChecked();
    expect(writes[1]).toMatchObject({ method: "PUT", body: { undo_of: expect.stringMatching(/^access_/), binding_revision: 4, confirm: true } });
  });

  it("shows a definite rejection without any rollback or partial success", async () => {
    const { writes } = fixture({ writeStatus: 412 }); await ready();
    await userEvent.click(screen.getByRole("radio", { name: "Владелец" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Access transaction rejected");
    expect(screen.getByRole("radio", { name: "Свой" })).toBeChecked();
    expect(screen.getByRole("radio", { name: "Владелец" })).toBeDisabled();
    expect(screen.queryByRole("button", { name: "Отменить" })).not.toBeInTheDocument();
    expect(writes).toHaveLength(1);
    await userEvent.click(screen.getByRole("button", { name: "Обновить состояние" }));
    await waitFor(() => expect(screen.getByRole("radio", { name: "Владелец" })).toBeEnabled());
  });

  it("opens custom selection without a write and applies only an available profile", async () => {
    const { writes } = fixture({ selected: { role: "owner", profile_id: owner.id, capabilities: { ...caps, available_profiles: [owner, otherCustom].map(({ id, version }) => ({ id, version })) } } }); await ready();
    await userEvent.click(screen.getByRole("radio", { name: "Свой" }));
    expect(writes).toEqual([]);
    expect(screen.queryByRole("option", { name: "Текущий профиль" })).not.toBeInTheDocument();
    await userEvent.selectOptions(screen.getByRole("combobox", { name: "Свой профиль" }), otherCustom.id);
    await screen.findByRole("button", { name: "Отменить" });
    expect(writes).toHaveLength(1);
    expect(writes[0].body).toMatchObject({ level: "custom", profile_id: otherCustom.id });
  });

  it("narrows a profile and binds its copy in one request, preserving opaque source rules", async () => {
    const preserved = { ...owner, root_tools: ["discover"], tool_rules: [{ opaque: "preserve-me" }] };
    const { writes, profiles } = fixture({ selected: { role: "owner", profile_id: owner.id }, profiles: [preserved, custom] }); await ready();
    await userEvent.click(await screen.findByRole("checkbox", { name: "Первый" }));
    await screen.findByRole("button", { name: "Отменить" });
    expect(writes).toHaveLength(1);
    expect(writes[0]).toMatchObject({ path: "/admin/api/client-access/gptadmin-chatgpt", method: "PUT", body: { level: "custom", profile_id: owner.id, profile_version: 2, binding_revision: 3, constraints: { allowed_targets: ["shell:two", "file:two", "control:two", "mcp:shell:two:git", "hub"] } } });
    expect(profiles.get(owner.id)).toEqual(preserved);
    expect(profiles.get("connection-scope-copy")).toMatchObject({ root_tools: ["discover"], tool_rules: [{ opaque: "preserve-me" }] });
    expect(screen.getByRole("checkbox", { name: "Первый" })).toHaveAttribute("aria-checked", "false");
    await userEvent.click(screen.getByRole("button", { name: "Отменить" }));
    await screen.findByText("Изменение отменено");
    expect(screen.getByRole("radio", { name: "Владелец" })).toBeChecked();
  });

  it("sends an explicit empty write ACL and preserves inherited reading", async () => {
    const { writes, profiles } = fixture({ selected: { role: "owner", profile_id: owner.id } }); await ready();
    await userEvent.click(screen.getByRole("button", { name: "Сузить" }));
    const dialog = screen.getByRole("dialog", { name: "Доступ к папкам" });
    await userEvent.click(within(dialog).getByRole("checkbox", { name: "Ограничить запись" }));
    await userEvent.click(within(dialog).getByRole("button", { name: "Применить" }));
    await screen.findByRole("button", { name: "Отменить" });
    expect(writes).toHaveLength(1);
    expect(writes[0].body).toMatchObject({ constraints: { read_roots: null, write_roots: [] } });
    expect(profiles.get(owner.id)).not.toHaveProperty("write_roots");
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });

  it("keeps unavailable optional sources explicit without blocking a permitted level", async () => {
    const { writes } = fixture({ optionalFailures: true }); await ready();
    expect(await screen.findByText("Журнал временно недоступен")).toBeInTheDocument();
    expect(screen.queryByText("Отказов нет", { exact: true })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("radio", { name: "Владелец" }));
    await screen.findByRole("button", { name: "Отменить" });
    expect(writes).toHaveLength(1);
  });

  it("revokes OAuth only after confirmation through the same revision guard", async () => {
    const { writes } = fixture(); await ready();
    await userEvent.click(screen.getByRole("button", { name: "Отключить подключение" }));
    expect(screen.getByRole("dialog")).toHaveTextContent(/access.*refresh/i);
    await userEvent.click(screen.getByRole("button", { name: "Отмена" }));
    expect(writes).toEqual([]);
    await userEvent.click(screen.getByRole("button", { name: "Отключить подключение" }));
    await userEvent.click(screen.getByRole("button", { name: "Подтвердить отключение" }));
    await screen.findByText("Подключение отключено");
    expect(writes).toEqual([{ path: "/admin/api/clients/gptadmin-chatgpt", method: "DELETE", body: expect.objectContaining({ binding_revision: 3, confirm: true, request_key: expect.any(String) }) }]);
    expect(screen.getByRole("button", { name: "Отключить подключение" })).toBeDisabled();
  });

  it("recovers a lost response after reloading the screen without repeating a write", async () => {
    const f = fixture({ lostResponse: true, recoveryBlocked: true });
    const view = await ready();
    await userEvent.click(screen.getByRole("radio", { name: "Владелец" }));
    await screen.findByText(/Результат операции пока неизвестен/);
    expect(f.writes).toHaveLength(1);
    view.unmount();
    f.allowRecovery();
    render(<ConnectionsScreen />);
    await screen.findByRole("button", { name: "Проверить результат" });
    expect(screen.getByRole("radio", { name: "Работник" })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Проверить результат" }));
    await screen.findByText("Результат операции восстановлен");
    expect(screen.getByRole("radio", { name: "Владелец" })).toBeChecked();
    expect(f.writes).toHaveLength(1);
    expect(screen.queryByRole("button", { name: "Повторить этот запрос" })).not.toBeInTheDocument();
  });

  it("uses server capabilities to disable escalation while retaining connection revoke", async () => {
    fixture({ selected: { capabilities: { ...caps, allowed_levels: ["readonly", "custom"], requires_reconnect: true, unavailable_reasons: { owner: "readonly_credential_requires_reconnect", worker: "readonly_credential_requires_reconnect" } } } });
    render(<ConnectionsScreen />);
    await screen.findByRole("heading", { name: "ChatGPT · chatgpt" });
    expect(screen.getByRole("radio", { name: "Владелец" })).toBeDisabled();
    expect(screen.getByRole("radio", { name: "Работник" })).toBeDisabled();
    expect(screen.getByRole("radio", { name: "Только чтение" })).toBeEnabled();
    expect(screen.getByRole("button", { name: "Отключить подключение" })).toBeEnabled();
  });

  it("loads credential history on demand and never substitutes issuance for last contact", async () => {
    const { reads, writes } = fixture(); await ready();
    expect(screen.getByText("Последний контакт: нет данных")).toBeInTheDocument();
    expect(reads.some((url) => url.includes("view=credentials"))).toBe(false);
    await userEvent.click(screen.getByRole("button", { name: /История credentials/ }));
    await screen.findByText("refresh-old");
    expect(reads.some((url) => url.includes("view=credentials") && url.includes("client_id=gptadmin-chatgpt"))).toBe(true);
    expect(writes).toEqual([]);
    expect(screen.getAllByRole("button", { name: /Открыть подключение/ })).toHaveLength(2);
  });

  it("pages credential history for the automatically selected connection without a deep link", async () => {
    window.history.replaceState(null, "", "#clients");
    const { reads, writes } = fixture({ pageSize: 1 }); await ready();
    expect(window.location.hash).toBe("#clients");
    await userEvent.click(screen.getByRole("button", { name: /История credentials/ }));
    await screen.findByText("refresh-new");
    expect(screen.queryByText("refresh-old")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Ещё credentials" }));
    await screen.findByText("refresh-old");
    expect(reads.some((url) => url.includes("view=credentials") && url.includes("cursor=1"))).toBe(true);
    expect(writes).toEqual([]);
  });

  it("pages connections with inactive credentials hidden until requested", async () => {
    const { reads } = fixture({ extraInactive: true, pageSize: 1 }); await ready();
    expect(screen.queryByRole("button", { name: "Открыть подключение old-bot" })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Ещё подключения" }));
    await screen.findByRole("button", { name: "Открыть подключение automation-bot" });
    await userEvent.click(screen.getByRole("checkbox", { name: "Показать неактивные" }));
    await waitFor(() => expect(reads.some((url) => url.includes("state=all"))).toBe(true));
    await waitFor(() => expect(screen.getByRole("button", { name: "Ещё подключения" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Ещё подключения" }));
    await userEvent.click(await screen.findByRole("button", { name: "Ещё подключения" }));
    await screen.findByRole("button", { name: "Открыть подключение old-bot" });
  });

  it("does not claim no denials for a partial audit and pages it independently", async () => {
    const time = new Date(Date.now() - 3_600_000).toISOString();
    const allowed = { time, name: "tool_policy_decision", fields: { client_id: oauth.client_id, policy_decision: "allow" } };
    const denied = { time, name: "tool_policy_decision", fields: { client_id: oauth.client_id, policy_decision: "deny", target: "file:one", tool: "write_file", reason: "папка не разрешена" } };
    const { auditOffsets } = fixture({ audit: (offset) => ({ total: 2, events: offset === 0 ? [allowed] : [denied] }) }); await ready();
    await screen.findByText("В загруженной части отказов нет");
    await userEvent.click(screen.getByRole("button", { name: "Загрузить ещё" }));
    await screen.findByText("папка не разрешена");
    expect(auditOffsets).toEqual([0, 1]);
  });

  it("keeps connection selection and search fixed during a pending mutation", async () => {
    let finish!: () => void;
    const deferredMutation = new Promise<void>((resolve) => { finish = resolve; });
    const { writes } = fixture({ deferredMutation }); await ready();
    await userEvent.click(screen.getByRole("radio", { name: "Владелец" }));
    const other = screen.getByRole("button", { name: "Открыть подключение automation-bot" });
    expect(other).toBeDisabled();
    expect(screen.getByRole("searchbox", { name: "Найти подключение" })).toBeDisabled();
    expect(writes).toHaveLength(1);
    await act(async () => finish());
    await waitFor(() => expect(other).toBeEnabled());
    await userEvent.click(other);
    expect(screen.getByRole("heading", { name: "automation-bot" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Отменить" })).not.toBeInTheDocument();
  });
});
