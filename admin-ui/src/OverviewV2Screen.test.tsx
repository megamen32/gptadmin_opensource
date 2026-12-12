import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import OverviewV2Screen from "./OverviewV2Screen";

const now = Date.parse("2026-12-10T18:00:00Z");
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const overview = {
  servers: [
    { server_id: "hub", name: "GPT Admin", status: "online", kind: "hub" },
    { server_id: "shell:alpha", name: "Alpha", status: "online" },
    { server_id: "file:alpha", name: "Файлы Alpha", status: "online" },
    { server_id: "control:alpha", name: "Управление Alpha", status: "online" },
    { server_id: "shell:beta", name: "Beta", status: "offline" },
    { server_id: "shell:gamma", name: "Gamma", status: "online" },
    { server_id: "mcp:shell:alpha:git", name: "Git", status: "online", parent_server_id: "shell:alpha" },
    { server_id: "mcp:shell:alpha:pending", name: "Browser", status: "awaiting_approval", parent_server_id: "shell:alpha" },
  ],
  jobs: { recent: [{ job_id: "job-active", server_id: "mcp:shell:alpha:git", tool_name: "git_status", status: "running", created_at: now / 1000 - 120 }] },
};
const jobs = { recent: [
  { job_id: "job-active", server_id: "mcp:shell:alpha:git", tool_name: "git_status", status: "running", created_at: now / 1000 - 120, started_at: now / 1000 - 65 },
  { job_id: "job-queued", server_id: "shell:alpha", tool_name: "queued_command", status: "queued", created_at: now / 1000 - 90 },
], count: 2 };
const audit = { events: [
  { time: new Date(now - 90_000).toISOString(), name: "tool_policy_decision", fields: { policy_decision: "allow", client_id: "ChatGPT", result_reference: "job-active", target: "mcp:shell:alpha:git", tool: "git_status" } },
  { time: new Date(now - 45_000).toISOString(), name: "tool_policy_decision", fields: { policy_decision: "deny", client_id: "ChatGPT", target: "shell:beta", tool: "exec" } },
  { time: new Date(now - 20_000).toISOString(), name: "tool_policy_decision", fields: { policy_decision: "deny", client_id: "ChatGPT", target: "shell:beta", tool: "exec" } },
], total: 3 };
const profiles = { profiles: [
  { id: "owner-superuser", name: "Владелец", access_mode: "full", allowed_targets: ["*"], allowed_tools: ["*"], external_workspace_refs: [], version: 1, updated_at: null },
  { id: "preset-worker", name: "Работник", access_mode: "full", allowed_targets: ["hub"], allowed_tools: ["*"], external_workspace_refs: [], version: 1, updated_at: null },
  { id: "custom", name: "Свой", access_mode: "readonly", allowed_targets: [], allowed_tools: [], external_workspace_refs: [], version: 1, updated_at: null },
] };
const clients = { clients: [
  { id: "chat", client_id: "chat", token_kind: "oauth", status: "registered", role: "owner", profile_id: "owner-superuser", redirect_uris: ["https://chatgpt.com/oauth/callback"] },
  { id: "refresh1", client_id: "chat", token_kind: "oauth_refresh", status: "active", role: "owner", profile_id: "owner-superuser" },
  { id: "refresh2", client_id: "chat", token_kind: "oauth_refresh", status: "active", role: "owner", profile_id: "owner-superuser" },
  { id: "worker", client_id: "worker", token_kind: "managed_jwt", status: "active", role: "client", profile_id: "preset-worker" },
  { id: "custom", client_id: "custom", token_kind: "managed_jwt", status: "active", role: "client", profile_id: "custom" },
  { id: "revoked", client_id: "revoked", token_kind: "managed_jwt", status: "revoked", role: "owner", profile_id: "owner-superuser", revoked_at: now / 1000 - 10 },
] };

function responseFor(input: RequestInfo | URL): Response {
  const url = String(input);
  if (url.startsWith("/admin/api/overview?")) return json(overview);
  if (url.startsWith("/admin/api/jobs?")) return json(jobs);
  if (url.startsWith("/admin/api/audit?")) return json(audit);
  if (url === "/admin/api/clients") return json(clients);
  if (url === "/admin/api/access-profiles") return json(profiles);
  throw new Error(`Unexpected overview request: ${url}`);
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => { resolve = done; });
  return { promise, resolve };
}

function managedConnectionApi(options: { roleStatus?: number; revokeBeforeClick?: boolean } = {}) {
  let bound = "preset-worker";
  let role = "client";
  let revision = 9;
  let clientReads = 0;
  const writes: { url: string; body: Record<string, unknown> }[] = [];
  const spy = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/admin/api/clients") {
      clientReads += 1;
      return json({ clients: clients.clients.map((client) => client.id === "chat" ? {
        ...client, profile_id: bound, role, binding_revision: revision,
        ...(options.revokeBeforeClick && clientReads > 1 ? { status: "revoked", revoked_at: now / 1000 } : {}),
      } : client) });
    }
    if (url.startsWith("/admin/api/audit?")) return json({ ...audit, events: audit.events.map((event) => ({ ...event, fields: { ...event.fields, client_id: "chat" } })) });
    if (url.startsWith("/admin/api/access-profiles/")) {
      const profile = profiles.profiles.find((item) => item.id === decodeURIComponent(url.split("/").at(-1)!));
      if (!profile) throw new Error("Unknown profile in mutation test");
      return new Response(JSON.stringify(profile), { headers: { "Content-Type": "application/json", ETag: '"v1"' } });
    }
    if (url === "/admin/api/client-bindings/chat" && init?.method === "PUT") {
      const body = JSON.parse(String(init.body)) as Record<string, unknown>;
      writes.push({ url, body });
      expect(body.confirm).toBe(true);
      expect(body.profile_version).toBe(1);
      expect(body.binding_revision).toBe(revision);
      bound = String(body.profile_id);
      revision += 1;
      return json({ client_id: "chat", profile_id: bound });
    }
    if (url === "/admin/api/client-roles/chat" && init?.method === "PUT") {
      const body = JSON.parse(String(init.body)) as Record<string, unknown>;
      writes.push({ url, body });
      if (body.role === "owner" && options.roleStatus) return json({ detail: "Role rejected" }, options.roleStatus);
      role = String(body.role);
      return json({ ok: true });
    }
    return responseFor(input);
  });
  return {
    spy, writes, state: () => ({ bound, role, revision }),
    changeOutsideOverview: () => { bound = "custom"; role = "client"; revision += 1; },
  };
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ["Date"] });
  vi.setSystemTime(now);
});
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.useRealTimers(); });

describe("Overview v2", () => {
  it("renders real fleet, denial and connection summaries without counting virtual targets or refresh credentials twice", async () => {
    const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => responseFor(input));
    render(<OverviewV2Screen />);
    await waitFor(() => expect(screen.getByLabelText("Машины в сети")).toHaveTextContent(/2\s*\/\s*3/));
    expect(screen.getByLabelText("Отказы в доступе")).toHaveTextContent("2");
    const levels = screen.getByLabelText("Подключения по уровню");
    expect(levels).toHaveTextContent(/Владелец\s*1/);
    expect(levels).toHaveTextContent(/Работник\s*1/);
    expect(levels).toHaveTextContent(/Свой\s*1/);
    expect(screen.getByLabelText("Вызовы")).toHaveTextContent("нет данных");
    expect(screen.getByLabelText("Машины")).toHaveTextContent("CPU: нет данных");
    expect(screen.getByLabelText("Сейчас выполняется")).toHaveTextContent("git_status");
    expect(screen.getByLabelText("Сейчас выполняется")).toHaveTextContent("ChatGPT");
    expect(screen.getByLabelText("Сейчас выполняется")).not.toHaveTextContent("queued_command");
    expect(screen.getByLabelText("Длительность: 1:05")).toBeInTheDocument();
    const jobLink = new URL(screen.getByRole("link", { name: "Задача git_status" }).getAttribute("href")!, "https://example.test");
    const jobQuery = new URLSearchParams(jobLink.hash.split("?")[1]);
    expect(jobQuery.get("server_id")).toBe("mcp:shell:alpha:git");
    expect(jobQuery.get("job_id")).toBe("job-active");
    expect(fetchMock.mock.calls.every(([, options]) => options?.method === undefined || options.method === "GET")).toBe(true);
    expect(fetchMock.mock.calls.some(([input]) => String(input).includes("/client-bindings") || String(input).includes("/resources"))).toBe(false);
  });

  it("has one navigation action per decision row and does not invent cleanup or approval mutations", async () => {
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => responseFor(input));
    render(<OverviewV2Screen />);
    await waitFor(() => expect(screen.getByLabelText("Машины в сети")).toHaveTextContent(/2\s*\/\s*3/));
    for (const [label, href] of [["Отказы доступа", "#clients"], ["MCP ждут одобрения", "#agents"], ["Старые профили", "#profiles"]]) {
      const row = screen.getByLabelText(label);
      const actions = within(row).getAllByRole("link");
      expect(actions).toHaveLength(1);
      expect(actions[0]).toHaveAttribute("href", href);
      expect(within(row).queryByRole("button")).not.toBeInTheDocument();
    }
    expect(screen.getByLabelText("Старые профили")).toHaveTextContent("нет данных");
  });

  it("keeps independent panels usable when fleet loading fails", async () => {
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => String(input).startsWith("/admin/api/overview?") ? json({ detail: "offline" }, 503) : responseFor(input));
    render(<OverviewV2Screen />);
    await waitFor(() => expect(screen.getByLabelText("Подключения по уровню")).toHaveTextContent(/Владелец\s*1/));
    expect(screen.getByLabelText("Машины в сети")).toHaveTextContent("нет данных");
    expect(screen.getByLabelText("Отказы в доступе")).toHaveTextContent("2");
    expect(screen.getByRole("link", { name: "Задача git_status" })).toHaveAttribute("href", "#jobs?server_id=mcp%3Ashell%3Aalpha%3Agit&job_id=job-active");
    expect(screen.getByRole("button", { name: "Обновить" })).toBeEnabled();
  });

  it("does not show an unavailable inventory or audit as zero", async () => {
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = String(input);
      return url.startsWith("/admin/api/audit?") || url === "/admin/api/clients" ? json({ detail: "unavailable" }, 503) : responseFor(input);
    });
    render(<OverviewV2Screen />);
    await waitFor(() => expect(screen.getByLabelText("Машины в сети")).toHaveTextContent(/2\s*\/\s*3/));
    expect(screen.getByLabelText("Отказы в доступе")).toHaveTextContent("нет данных");
    expect(screen.getByLabelText("Подключения по уровню")).toHaveTextContent("нет данных");
  });

  it("marks a bounded audit sample partial instead of presenting it as a complete period", async () => {
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => String(input).startsWith("/admin/api/audit?") ? json({ ...audit, total: 701 }) : responseFor(input));
    render(<OverviewV2Screen />);
    await waitFor(() => expect(screen.getByLabelText("Отказы в доступе")).toHaveTextContent(/≥\s*2/));
    expect(screen.getByLabelText("Отказы в доступе")).toHaveTextContent(/выборк|част|загруж/);
    expect(within(screen.getByLabelText("Отказы в доступе")).queryByRole("img")).not.toBeInTheDocument();
  });

  it("changes the period and ignores an older audit response even if its fetch ignores abort", async () => {
    const first = deferred<Response>();
    let audits = 0;
    const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      if (String(input).startsWith("/admin/api/audit?")) {
        audits += 1;
        return audits === 1 ? first.promise : json({ events: [], total: 0, total_exact: true, coverage: { complete: true } });
      }
      return responseFor(input);
    });
    render(<OverviewV2Screen />);
    await userEvent.click(screen.getByRole("button", { name: "Час" }));
    await waitFor(() => expect(audits).toBe(2));
    await waitFor(() => expect(screen.getByLabelText("Отказы в доступе")).toHaveTextContent("0"));
    await act(async () => first.resolve(json(audit)));
    expect(screen.getByLabelText("Отказы в доступе")).toHaveTextContent("0");
    expect(screen.getByLabelText("Отказы в доступе")).not.toHaveTextContent("2");
    const requests = fetchMock.mock.calls.filter(([input]) => String(input).startsWith("/admin/api/audit?"));
    const query = new URL(String(requests[1][0]), "https://example.test").searchParams;
    expect(query.get("since")).toBe(String(Math.floor((now - 3_600_000) / 1000)));
    expect(requests[0][1]?.signal?.aborted).toBe(true);
  });

  it("aborts all reads on unmount", async () => {
    const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => responseFor(input));
    const view = render(<OverviewV2Screen />);
    await waitFor(() => expect(screen.getByLabelText("Машины в сети")).toHaveTextContent(/2\s*\/\s*3/));
    view.unmount();
    expect(fetchMock.mock.calls.length).toBeGreaterThanOrEqual(5);
    expect(fetchMock.mock.calls.every(([, options]) => options?.signal?.aborted)).toBe(true);
  });

  it("filters running tasks by the client badge and restores the complete snapshot", async () => {
    const otherJob = { job_id: "job-other", server_id: "shell:beta", tool_name: "other_task", status: "running", started_at: now / 1000 - 20 };
    const otherAudit = { time: new Date(now - 30_000).toISOString(), name: "tool_policy_decision", fields: { policy_decision: "allow", client_id: "Other", result_reference: "job-other" } };
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      if (String(input).startsWith("/admin/api/jobs?")) return json({ recent: [...jobs.recent, otherJob], count: 3 });
      if (String(input).startsWith("/admin/api/audit?")) return json({ events: [...audit.events, otherAudit], total: 4 });
      return responseFor(input);
    });
    render(<OverviewV2Screen />);
    await screen.findByRole("link", { name: "Задача other_task" });
    await userEvent.click(screen.getByRole("button", { name: "Показать задачи клиента ChatGPT" }));
    expect(screen.getByRole("link", { name: "Задача git_status" })).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "Задача other_task" })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Все клиенты" }));
    expect(screen.getByRole("link", { name: "Задача other_task" })).toBeInTheDocument();
  });

  it("applies Owner through the existing revision-aware mutation and undoes the same connection after a period change", async () => {
    const api = managedConnectionApi();
    render(<OverviewV2Screen />);
    await userEvent.dblClick(await screen.findByRole("button", { name: "Дать уровень «Владелец»" }));
    await screen.findByRole("button", { name: "Отменить" });
    expect(api.state()).toMatchObject({ bound: "owner-superuser", role: "owner", revision: 10 });
    expect(api.writes).toEqual([
      { url: "/admin/api/client-bindings/chat", body: { profile_id: "owner-superuser", profile_version: 1, binding_revision: 9, confirm: true } },
      { url: "/admin/api/client-roles/chat", body: { role: "owner" } },
    ]);
    await userEvent.click(screen.getByRole("button", { name: "Час" }));
    await userEvent.click(await screen.findByRole("button", { name: "Отменить" }));
    await waitFor(() => expect(api.state()).toMatchObject({ bound: "preset-worker", role: "client", revision: 11 }));
    expect(api.writes.slice(2)).toEqual([
      { url: "/admin/api/client-bindings/chat", body: { profile_id: "preset-worker", profile_version: 1, binding_revision: 10, confirm: true } },
      { url: "/admin/api/client-roles/chat", body: { role: "client" } },
    ]);
  });

  it("rolls the binding back if the role is rejected and reports the failure", async () => {
    const api = managedConnectionApi({ roleStatus: 403 });
    render(<OverviewV2Screen />);
    await userEvent.click(await screen.findByRole("button", { name: "Дать уровень «Владелец»" }));
    await screen.findByText(/Прежний профиль восстановлен/);
    expect(api.writes.map((write) => write.body)).toEqual([
      { profile_id: "owner-superuser", profile_version: 1, binding_revision: 9, confirm: true },
      { role: "owner" },
      { profile_id: "preset-worker", profile_version: 1, binding_revision: 10, confirm: true },
    ]);
    expect(api.state()).toMatchObject({ bound: "preset-worker", role: "client" });
    expect(screen.queryByRole("button", { name: "Отменить" })).not.toBeInTheDocument();
  });

  it("requires an explicit reload after an unknown write outcome", async () => {
    const api = managedConnectionApi({ roleStatus: 503 });
    render(<OverviewV2Screen />);
    await userEvent.click(await screen.findByRole("button", { name: "Дать уровень «Владелец»" }));
    await screen.findByText(/Состояние роли неизвестно/);
    const next = screen.queryByRole("button", { name: "Дать уровень «Владелец»" });
    expect(next === null || next.hasAttribute("disabled")).toBe(true);
    expect(screen.getByRole("button", { name: "Обновить состояние" })).toBeEnabled();
    expect(api.writes).toHaveLength(3);
    await userEvent.click(screen.getByRole("button", { name: "Час" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Обновить" })).toBeEnabled());
    expect(screen.getByRole("button", { name: "Обновить состояние" })).toBeEnabled();
    expect(screen.queryByRole("button", { name: "Дать уровень «Владелец»" })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Обновить состояние" }));
    await screen.findByRole("button", { name: "Дать уровень «Владелец»" });
    expect(api.writes).toHaveLength(3);
  });

  it("does not grant access if the target connection is revoked before the click is processed", async () => {
    const api = managedConnectionApi({ revokeBeforeClick: true });
    render(<OverviewV2Screen />);
    await userEvent.click(await screen.findByRole("button", { name: "Дать уровень «Владелец»" }));
    await waitFor(() => expect(within(screen.getByLabelText("Отказы доступа")).getByRole("alert")).toBeInTheDocument());
    expect(api.writes).toEqual([]);
  });

  it("refuses to undo over a later external change to the same connection", async () => {
    const api = managedConnectionApi();
    render(<OverviewV2Screen />);
    await userEvent.click(await screen.findByRole("button", { name: "Дать уровень «Владелец»" }));
    await screen.findByRole("button", { name: "Отменить" });
    api.changeOutsideOverview();
    await userEvent.click(screen.getByRole("button", { name: "Отменить" }));
    await screen.findByText(/Доступ подключения уже изменён/);
    expect(api.state()).toMatchObject({ bound: "custom", role: "client" });
    expect(api.writes).toHaveLength(2);
    expect(screen.getByRole("button", { name: "Обновить состояние" })).toBeEnabled();
  });
});
