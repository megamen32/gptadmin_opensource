import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { AccessAuditEvent, AccessProfile, ClientInventoryItem } from "./api";
import ConnectionsScreen from "./ConnectionsScreen";

const owner: AccessProfile = { id: "owner-superuser", name: "Владелец", access_mode: "full", allowed_targets: ["*"], allowed_tools: ["*"], external_workspace_refs: [], instruction_set_id: "default", approval_mode: "unrestricted", version: 2, updated_at: null };
const custom: AccessProfile = { ...owner, id: "custom-old", name: "Текущий профиль", allowed_targets: ["hub", "shell:one", "file:one"] };
const otherCustom: AccessProfile = { ...custom, id: "custom-next", name: "Исследования", access_mode: "readonly" };
const worker: AccessProfile = { ...owner, id: "preset-worker", name: "Работник", allowed_targets: ["hub", "shell:one", "file:one", "shell:two", "file:two"] };
const readonly: AccessProfile = { ...owner, id: "preset-readonly", name: "Только чтение", access_mode: "readonly" };
const oauth: ClientInventoryItem = {
  id: "oauth-registration-row", client_id: "gptadmin-chatgpt", token_kind: "oauth", status: "registered", role: "client",
  profile_id: custom.id, access_mode: null, scope: null, redirect_uris: ["https://chatgpt.com/oauth/callback"],
  issued_at: null, created_at: null, expires_at: null, revoked_at: null, binding_revision: 3,
};
const token: ClientInventoryItem = { ...oauth, id: "bot-token-id", client_id: "automation-bot", token_kind: "managed_jwt", status: "active", redirect_uris: [], role: "client", profile_id: worker.id, access_mode: "full", binding_revision: 1 };
const targetNames = ["hub", "shell:one", "file:one", "control:one", "mcp:shell:one:git", "shell:two", "file:two", "control:two", "mcp:shell:two:git"];

function json(body: unknown, status = 200, headers: HeadersInit = {}): Response {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json", ...headers } });
}

type Write = { path: string; method: string; body: Record<string, unknown> | null; etag: string | null };
type FixtureOptions = {
  selected?: Partial<ClientInventoryItem>;
  profiles?: AccessProfile[];
  optionalFailures?: boolean;
  roleFailure?: boolean;
  deferredRole?: Promise<Response>;
  copyResponse?: (profile: AccessProfile) => AccessProfile;
  audit?: (offset: number) => { events: AccessAuditEvent[]; total?: number };
};

function fixture(options: FixtureOptions = {}) {
  const writes: Write[] = [];
  const profiles = new Map((options.profiles || [owner, custom, otherCustom, worker, readonly]).map((profile) => [profile.id, structuredClone(profile)]));
  let clients = [structuredClone({ ...oauth, ...options.selected }), structuredClone(token)];
  let roleFailure = Boolean(options.roleFailure);
  const auditOffsets: number[] = [];
  const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const path = String(input);
    const method = init?.method || "GET";
    if (path === "/admin/api/clients" && method === "GET") return json({ clients });
    if (path === "/admin/api/access-profiles" && method === "GET") return json({ profiles: [...profiles.values()] });
    if (path === "/admin/api/mcp/manage") {
      if (options.optionalFailures) return json({ detail: "Каталог временно недоступен" }, 503);
      const body = JSON.parse(String(init?.body)) as { action?: string };
      if (body.action === "attach_targets") return json({ machines: [{ target: "shell:one", name: "Первый", state: "online", reachable: true, local: true }, { target: "shell:two", name: "Второй", state: "online", reachable: true, local: false }] });
      return json({ ok: true, response: { complete: true, servers: targetNames.map((server_id) => ({ server_id, status: "online" })) } });
    }
    if (path.startsWith("/admin/api/audit?")) {
      if (options.optionalFailures) return json({ detail: "Журнал временно недоступен" }, 503);
      const offset = Number(new URL(path, "https://example.test").searchParams.get("offset"));
      auditOffsets.push(offset);
      return json(options.audit?.(offset) || { events: [], total: 0 });
    }
    const profileMatch = /^\/admin\/api\/access-profiles\/(.+)$/.exec(path);
    if (profileMatch && method === "GET") {
      const profile = profiles.get(decodeURIComponent(profileMatch[1]));
      return profile ? json(profile, 200, { ETag: `"${profile.version}"` }) : json({ detail: "Profile missing" }, 404);
    }
    const body = init?.body ? JSON.parse(String(init.body)) as Record<string, unknown> : null;
    writes.push({ path, method, body, etag: new Headers(init?.headers).get("If-Match") });
    if (profileMatch && method === "PUT" && body) {
      const id = decodeURIComponent(profileMatch[1]);
      const profile = { ...body, id, external_workspace_refs: body.workspace_refs || [], version: 1, updated_at: null } as AccessProfile;
      profiles.set(id, profile);
      return json(options.copyResponse ? options.copyResponse(profile) : profile, 200, { ETag: '"1"' });
    }
    const bindingMatch = /^\/admin\/api\/client-bindings\/(.+)$/.exec(path);
    if (bindingMatch && (method === "PUT" || method === "DELETE") && body) {
      const id = decodeURIComponent(bindingMatch[1]);
      const target = clients.find((client) => (client.token_kind === "oauth" ? client.client_id : client.id) === id);
      // The real server compares both on every write; mirror that so stale reads fail here too.
      if (!target || body.binding_revision !== target.binding_revision || body.confirm !== true) return json({ detail: "binding revision conflict" }, 409);
      if (method === "PUT") {
        if (body.profile_version !== profiles.get(String(body.profile_id))?.version) return json({ detail: "profile version conflict" }, 409);
        clients = clients.map((client) => client === target ? { ...client, profile_id: String(body.profile_id), binding_revision: (client.binding_revision ?? 0) + 1 } : client);
        return json({ client_id: id, profile_id: body.profile_id });
      }
      clients = clients.map((client) => client === target ? { ...client, profile_id: null, binding_revision: (client.binding_revision ?? 0) + 1 } : client);
      return json({ ok: true, unbound: true });
    }
    const roleMatch = /^\/admin\/api\/client-roles\/(.+)$/.exec(path);
    if (roleMatch && method === "PUT" && body) {
      if (roleFailure) { roleFailure = false; return json({ detail: "Role save failed" }, 500); }
      if (options.deferredRole) return options.deferredRole;
      const id = decodeURIComponent(roleMatch[1]);
      clients = clients.map((client) => (client.token_kind === "oauth" ? client.client_id : client.id) === id ? { ...client, role: String(body.role) } : client);
      return json({ ok: true });
    }
    if (path === `/admin/api/clients/${token.id}` && method === "DELETE") return json({ ok: true, revoked: true, token_id: token.id });
    throw new Error(`Unexpected API request: ${method} ${path}`);
  });
  return { writes, profiles, fetchMock, auditOffsets };
}

async function ready() {
  render(<ConnectionsScreen />);
  await screen.findByRole("heading", { name: "ChatGPT · chatgpt" });
  await waitFor(() => expect(screen.getByRole("radio", { name: "Владелец" })).toBeEnabled());
}

function mutationKinds(writes: Write[]) {
  return writes.map((write) => ({ path: write.path, method: write.method, body: write.body }));
}

beforeEach(() => window.history.replaceState(null, "", "#clients?client=gptadmin-chatgpt"));
afterEach(() => { cleanup(); vi.restoreAllMocks(); window.history.replaceState(null, "", "#overview"); });

describe("ConnectionsScreen access workflows", () => {
  it("sets owner in one click using the canonical OAuth id, then undoes both changes", async () => {
    const { writes } = fixture();
    await ready();
    await userEvent.click(screen.getByRole("radio", { name: "Владелец" }));
    expect(await screen.findByRole("button", { name: "Отменить" })).toBeEnabled();
    expect(screen.getByRole("radio", { name: "Владелец" })).toBeChecked();
    expect(mutationKinds(writes)).toEqual([
      { path: "/admin/api/client-bindings/gptadmin-chatgpt", method: "PUT", body: expect.objectContaining({ profile_id: owner.id, confirm: true }) },
      { path: "/admin/api/client-roles/gptadmin-chatgpt", method: "PUT", body: { role: "owner" } },
    ]);
    await userEvent.click(screen.getByRole("button", { name: "Отменить" }));
    expect(await screen.findByText("Изменение отменено")).toBeInTheDocument();
    expect(screen.getByRole("radio", { name: "Свой" })).toBeChecked();
    expect(mutationKinds(writes).slice(2)).toEqual([
      { path: "/admin/api/client-bindings/gptadmin-chatgpt", method: "PUT", body: expect.objectContaining({ profile_id: custom.id, confirm: true }) },
      { path: "/admin/api/client-roles/gptadmin-chatgpt", method: "PUT", body: { role: "client" } },
    ]);
  });

  it("shows a failed role change and restores the previous binding without claiming success", async () => {
    const { writes } = fixture({ roleFailure: true });
    await ready();
    await userEvent.click(screen.getByRole("radio", { name: "Владелец" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Прежний профиль восстановлен");
    expect(screen.getByRole("radio", { name: "Свой" })).toBeChecked();
    expect(screen.queryByRole("button", { name: "Отменить" })).not.toBeInTheDocument();
    expect(mutationKinds(writes)).toEqual([
      { path: "/admin/api/client-bindings/gptadmin-chatgpt", method: "PUT", body: expect.objectContaining({ profile_id: owner.id, confirm: true }) },
      { path: "/admin/api/client-roles/gptadmin-chatgpt", method: "PUT", body: { role: "owner" } },
      { path: "/admin/api/client-bindings/gptadmin-chatgpt", method: "PUT", body: expect.objectContaining({ profile_id: custom.id, confirm: true }) },
    ]);
    expect(screen.getByRole("radio", { name: "Владелец" })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Обновить состояние" }));
    await waitFor(() => expect(screen.getByRole("radio", { name: "Владелец" })).toBeEnabled());
  });

  it("does not bind a profile copy when the server loses an existing folder restriction", async () => {
    const restricted = { ...custom, read_roots: ["/srv/allowed"] };
    const { writes } = fixture({ profiles: [owner, restricted], copyResponse: (saved) => ({ ...saved, read_roots: undefined }) });
    await ready();
    await userEvent.click(await screen.findByRole("checkbox", { name: /Первый/ }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Сервер не подтвердил ограничения профиля");
    expect(writes).toHaveLength(1);
    expect(writes[0].path).toMatch(/^\/admin\/api\/access-profiles\//);
    expect(screen.queryByRole("button", { name: "Отменить" })).not.toBeInTheDocument();
  });

  it("opens custom selection without a write and applies only the chosen profile", async () => {
    const { writes } = fixture({ selected: { role: "owner", profile_id: owner.id } });
    await ready();
    await userEvent.click(screen.getByRole("radio", { name: "Свой" }));
    expect(screen.getByRole("combobox", { name: "Свой профиль" })).toHaveValue("");
    expect(writes).toEqual([]);
    await userEvent.selectOptions(screen.getByRole("combobox", { name: "Свой профиль" }), otherCustom.id);
    await screen.findByRole("button", { name: "Отменить" });
    expect(writes.map((write) => write.body)).toEqual([expect.objectContaining({ profile_id: otherCustom.id, confirm: true }), { role: "client" }]);
    expect(screen.getByRole("combobox", { name: "Свой профиль" })).toHaveValue(otherCustom.id);
  });

  it("narrows an owner through an isolated profile copy, sets client role, and supports undo", async () => {
    const preservedOwner = { ...owner, root_tools: ["discover"], tool_rules: [{ opaque: "preserve-me" }] };
    const { writes, profiles } = fixture({ selected: { role: "owner", profile_id: owner.id }, profiles: [preservedOwner, custom] });
    await ready();
    await userEvent.click(await screen.findByRole("checkbox", { name: "Первый" }));
    await screen.findByRole("button", { name: "Отменить" });
    const copyWrite = writes[0];
    expect(copyWrite.etag).toBe("*");
    expect(copyWrite.path).not.toBe(`/admin/api/access-profiles/${owner.id}`);
    expect(copyWrite.body).toMatchObject({ allowed_targets: ["shell:two", "file:two", "control:two", "mcp:shell:two:git", "hub"], root_tools: ["discover"], tool_rules: [{ opaque: "preserve-me" }] });
    expect(copyWrite.body).not.toHaveProperty("read_roots");
    expect(copyWrite.body).not.toHaveProperty("write_roots");
    const copyId = String(copyWrite.body?.id);
    expect(writes.slice(1).map((write) => write.body)).toEqual([expect.objectContaining({ profile_id: copyId, confirm: true }), { role: "client" }]);
    expect(profiles.get(owner.id)).toEqual(preservedOwner);
    expect(screen.getByRole("checkbox", { name: "Первый" })).toHaveAttribute("aria-checked", "false");
    expect(screen.getByRole("radio", { name: "Свой" })).toBeChecked();
    await userEvent.click(screen.getByRole("button", { name: "Отменить" }));
    await screen.findByText("Изменение отменено");
    expect(screen.getByRole("radio", { name: "Владелец" })).toBeChecked();
    expect(screen.getByRole("checkbox", { name: "Первый" })).toHaveAttribute("aria-checked", "true");
  });

  it("keeps an omitted read ACL absent and an explicitly empty write ACL deny-all", async () => {
    const { writes, profiles } = fixture({ selected: { role: "owner", profile_id: owner.id } });
    await ready();
    await userEvent.click(screen.getByRole("button", { name: "Сузить" }));
    const dialog = screen.getByRole("dialog", { name: "Доступ к папкам" });
    await userEvent.click(within(dialog).getByRole("checkbox", { name: "Ограничить запись" }));
    expect(within(dialog).getByRole("textbox", { name: "Папки для записи" })).toHaveValue("");
    await userEvent.click(within(dialog).getByRole("button", { name: "Применить" }));
    await screen.findByRole("button", { name: "Отменить" });
    expect(writes[0].body).toMatchObject({ write_roots: [] });
    expect(writes[0].body).not.toHaveProperty("read_roots");
    expect(profiles.get(owner.id)).not.toHaveProperty("write_roots");
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });

  it("leaves missing optional data explicit while owner changes remain available", async () => {
    const { writes } = fixture({ optionalFailures: true });
    await ready();
    const catalog = screen.getByRole("heading", { name: "Видит наверху" }).closest(".v2-card") as HTMLElement;
    expect(within(catalog).getByText("нет данных")).toBeInTheDocument();
    expect(within(catalog).queryByText("discover")).not.toBeInTheDocument();
    expect(await screen.findByText("Журнал временно недоступен")).toBeInTheDocument();
    expect(screen.queryByText("Отказов нет", { exact: true })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("radio", { name: "Владелец" }));
    await screen.findByRole("button", { name: "Отменить" });
    expect(writes).toHaveLength(2);
  });

  it("requires token revoke confirmation, allows cancellation, and keeps OAuth revoke unavailable", async () => {
    const { writes } = fixture();
    await ready();
    expect(screen.getByRole("button", { name: "Отключить подключение" })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Открыть подключение automation-bot" }));
    await userEvent.click(screen.getByRole("button", { name: "Отключить подключение" }));
    expect(screen.getByRole("dialog", { name: "Отключить подключение?" })).toBeInTheDocument();
    expect(writes).toEqual([]);
    await userEvent.click(screen.getByRole("button", { name: "Отмена" }));
    expect(writes).toEqual([]);
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Отключить подключение" }));
    await userEvent.click(screen.getByRole("button", { name: "Подтвердить отключение" }));
    expect(await screen.findByText("Подключение отключено")).toBeInTheDocument();
    expect(writes).toEqual([{ path: `/admin/api/clients/${token.id}`, method: "DELETE", body: null, etag: null }]);
    expect(screen.getByRole("button", { name: "Отключить подключение" })).toBeDisabled();
  });

  it("does not claim no denials for a partial audit and pages the existing log", async () => {
    const timestamp = new Date(Date.now() - 3_600_000).toISOString();
    const allowed = { time: timestamp, name: "tool_policy_decision", fields: { client_id: oauth.client_id, policy_decision: "allow" } };
    const denied = { time: timestamp, name: "tool_policy_decision", fields: { client_id: oauth.client_id, policy_decision: "deny", target: "file:one", tool: "write_file", reason: "папка не разрешена" } };
    const { auditOffsets } = fixture({ audit: (offset) => ({ total: 2, events: offset === 0 ? [allowed] : [denied] }) });
    await ready();
    expect(await screen.findByText("В загруженной части отказов нет")).toBeInTheDocument();
    expect(screen.queryByText("Отказов нет", { exact: true })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Загрузить ещё" }));
    expect(await screen.findByText("папка не разрешена")).toBeInTheDocument();
    expect(auditOffsets).toEqual([0, 1]);
    expect(screen.queryByRole("button", { name: "Загрузить ещё" })).not.toBeInTheDocument();
  });

  it("keeps the active connection fixed while a mutation is pending, including during search", async () => {
    let completeRole: ((value: Response) => void) | undefined;
    const deferredRole = new Promise<Response>((resolve) => { completeRole = resolve; });
    const { writes } = fixture({ deferredRole });
    await ready();
    await userEvent.click(screen.getByRole("radio", { name: "Владелец" }));
    expect(screen.getByRole("radio", { name: "Работник" })).toBeDisabled();
    await userEvent.type(screen.getByRole("searchbox", { name: "Найти подключение" }), "automation-bot");
    const other = screen.getByRole("button", { name: "Открыть подключение automation-bot" });
    expect(other).toBeDisabled();
    await userEvent.click(other);
    expect(screen.getByRole("heading", { name: "ChatGPT · chatgpt" })).toBeInTheDocument();
    expect(writes).toHaveLength(2);
    await act(async () => { completeRole!(json({ ok: true })); });
    await waitFor(() => expect(other).toBeEnabled());
    await userEvent.click(other);
    expect(screen.getByRole("heading", { name: "automation-bot" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Отменить" })).not.toBeInTheDocument();
  });
});
