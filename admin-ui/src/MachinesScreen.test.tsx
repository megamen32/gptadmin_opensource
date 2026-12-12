import { afterEach, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import MachinesScreen from "./MachinesScreen";

afterEach(() => { cleanup(); window.history.replaceState(null, "", "#agents"); vi.restoreAllMocks(); });

const hosts = [
  { server_id: "shell:alpha", name: "Альфа", status: "online" },
  { server_id: "shell:beta", name: "Бета", status: "online" },
];
const toolCatalog = { sources: [{ target: "mcp:shell:alpha:files", name: "Files", status: "online", cache_status: "last_known", tools: [{ name: "read_file" }, { name: "write_file" }] }], truncated: false, default_root_tools: [], eligible_default_root_tools: [] };
const measured = { status: "available", sampled_at: "2026-12-10T10:00:00Z", cpu: { status: "available", utilization_percent: 12.5, cores: 4 }, memory: { status: "available", total_bytes: 8 * 1024 ** 3, used_bytes: 2 * 1024 ** 3 }, root_filesystem: { status: "available", total_bytes: 100 * 1024 ** 3, used_bytes: 80 * 1024 ** 3 } };

function response(body: unknown, status = 200) { return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } }); }
function list(target: string) {
  return { ok: true, response: { complete: true, servers: target === "shell:alpha" ? [{ ref: "files", name: "Файлы", status: "online", transport: "stdio" }, { ref: "pending", name: "Ожидающий MCP", status: "awaiting_approval" }] : [{ ref: "browser", name: "Браузер", status: "configured" }] } };
}
type Override = (path: string, init?: RequestInit) => Response | Promise<Response> | undefined;
function mockBackend(override?: Override) {
  return vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const path = String(input);
    const custom = override?.(path, init);
    if (custom !== undefined) return custom;
    // Explicit old-server compatibility: only endpoint absence permits fallback.
    if (path === "/admin/api/machines") return response({ detail: "not found" }, 404);
    if (path.startsWith("/admin/api/overview")) return response({ servers: hosts, jobs: { recent: [] } });
    if (path === "/admin/api/access-profiles?tool_tree=1") return response(toolCatalog);
    if (path === "/admin/api/mcp/manage") {
      const body = JSON.parse(String(init?.body)) as { action: string; target?: string };
      if (body.action === "list") return response(list(body.target ?? ""));
      if (body.action === "attach_targets") return response({ machines: hosts.map((host) => ({ target: host.server_id, name: host.name, state: host.status, reachable: true, local: host.server_id === "shell:alpha" })) });
    }
    throw new Error(`Unexpected request: ${path}`);
  });
}

it("shows host tabs, real MCP tools and tool search without sampling every machine", async () => {
  const fetchMock = mockBackend();
  const user = userEvent.setup();
  render(<MachinesScreen />);

  expect(await screen.findByRole("tab", { name: /Альфа/ })).toHaveAttribute("aria-selected", "true");
  expect(await screen.findByText("2 инстр. · из кэша")).toBeVisible();
  expect(screen.getByText("Одобрение: нет данных")).toBeVisible();
  expect(screen.queryByRole("button", { name: "Одобрить" })).toBeNull();
  expect(screen.getByRole("link", { name: "Запросы подтверждения" })).toHaveAttribute("href", "#security");
  expect(fetchMock.mock.calls.some(([input]) => String(input).includes("/servers/resources"))).toBe(false);

  await user.type(screen.getByRole("searchbox", { name: "Поиск MCP и инструментов" }), "write_file");
  expect(screen.getByRole("article", { name: /Файлы/ })).toBeVisible();
  expect(screen.queryByRole("article", { name: /Ожидающий/ })).toBeNull();

  await user.click(screen.getByRole("tab", { name: /Бета/ }));
  expect(await screen.findByRole("article", { name: /Браузер/ })).toBeVisible();
  expect(screen.queryByRole("article", { name: /Файлы/ })).toBeNull();
  expect(screen.getByRole("searchbox")).toHaveValue("");
  await user.keyboard("{ArrowLeft}");
  expect(screen.getByRole("tab", { name: /Альфа/ })).toHaveFocus();
  expect(screen.getByRole("tab", { name: /Альфа/ })).toHaveAttribute("aria-selected", "true");
});

it("reads a pending measurement by its existing job id and renders only measured percentages", async () => {
  const fetchMock = mockBackend((path) => {
    if (path === "/admin/api/servers/resources") return response({ server_id: "shell:alpha", status: "pending", job_id: "measure-1" });
    if (path === "/admin/api/tasks/measure-1") return response({ taskId: "measure-1", resultType: "complete", status: "completed", result: { structuredContent: { result: measured } } });
  });
  const user = userEvent.setup();
  render(<MachinesScreen />);

  await user.click(await screen.findByRole("button", { name: "Измерить ресурсы" }));
  expect(await screen.findByRole("article", { name: "CPU: 12,5%" })).toBeVisible();
  expect(screen.getByRole("article", { name: "Память: 25%" })).toBeVisible();
  expect(screen.getByRole("article", { name: "Диск: 80%" })).toBeVisible();
  expect(fetchMock.mock.calls.filter(([input]) => input === "/admin/api/servers/resources")).toHaveLength(1);
  expect(fetchMock).toHaveBeenCalledWith("/admin/api/servers/resources", expect.objectContaining({ method: "POST", body: JSON.stringify({ server_id: "shell:alpha" }) }));
  expect(fetchMock).toHaveBeenCalledWith("/admin/api/tasks/measure-1", expect.anything());

  await user.click(screen.getByRole("tab", { name: /Бета/ }));
  expect(screen.getByRole("article", { name: "CPU: нет данных" })).toBeVisible();
  await user.click(screen.getByRole("tab", { name: /Альфа/ }));
  expect(screen.getByRole("article", { name: "CPU: 12,5%" })).toBeVisible();
  expect(fetchMock.mock.calls.filter(([input]) => input === "/admin/api/servers/resources")).toHaveLength(1);
});

it("never paints a late resource response or MCP list on a different selected machine", async () => {
  let resolveList!: (value: Response) => void;
  let resolveResources!: (value: Response) => void;
  mockBackend((path, init) => {
    if (path === "/admin/api/servers/resources") return new Promise((resolve) => { resolveResources = resolve; });
    if (path === "/admin/api/mcp/manage" && JSON.parse(String(init?.body)).target === "shell:alpha") return new Promise((resolve) => { resolveList = resolve; });
  });
  const user = userEvent.setup();
  render(<MachinesScreen />);
  await user.click(await screen.findByRole("button", { name: "Измерить ресурсы" }));
  await user.click(screen.getByRole("tab", { name: /Бета/ }));
  expect(await screen.findByRole("article", { name: /Браузер/ })).toBeVisible();
  await act(async () => { resolveList(response(list("shell:alpha"))); resolveResources(response({ ...measured, server_id: "shell:alpha" })); });
  expect(screen.queryByRole("article", { name: /Файлы/ })).toBeNull();
  expect(screen.getByRole("article", { name: "CPU: нет данных" })).toBeVisible();
});

it("filters running tasks by exact host and does not invent a client, duration or stop operation", async () => {
  mockBackend((path) => {
    if (path.startsWith("/admin/api/overview")) return response({ servers: hosts, jobs: { recent: [
      { job_id: "work-a", server_id: "shell:alpha", status: "running", tool_name: "actual_tool", created_at: "2026-12-10T09:00:00Z" },
      { job_id: "work-b", server_id: "shell:beta", status: "running", tool_name: "other_host_tool" },
      { job_id: "finished", server_id: "shell:alpha", status: "completed", tool_name: "finished_tool" },
    ] } });
  });
  render(<MachinesScreen />);
  expect(await screen.findByText("actual_tool")).toBeVisible();
  expect(screen.queryByText("other_host_tool")).toBeNull();
  expect(screen.queryByText("finished_tool")).toBeNull();
  expect(screen.getByText("Клиент: нет данных · Длительность: нет данных")).toBeVisible();
  expect(screen.getByText("Остановка: нет данных")).toBeVisible();
  expect(screen.getByRole("link", { name: "Открыть задачу actual_tool" })).toHaveAttribute("href", "#jobs?server_id=shell%3Aalpha&job_id=work-a");
  expect(screen.queryByRole("button", { name: /Остановить/ })).toBeNull();
});

it("keeps a malformed inventory distinct from an authoritative empty list", async () => {
  mockBackend((path, init) => {
    if (path === "/admin/api/mcp/manage" && JSON.parse(String(init?.body)).action === "list") return response({ ok: true, response: { note: "unavailable" } });
  });
  render(<MachinesScreen />);
  expect(await screen.findByText(/Актуальный список MCP: нет данных/)).toBeVisible();
  expect(screen.queryByText("MCP пока не добавлены")).toBeNull();
  expect(screen.queryByRole("heading", { name: /MCP на этой машине · 0/ })).toBeNull();
});

it("opens the existing stdio attach form for the selected machine and prevents closing during its write", async () => {
  let resolveWrite!: (value: Response) => void;
  const fetchMock = mockBackend((path, init) => {
    if (path === "/admin/api/mcp/manage" && JSON.parse(String(init?.body)).action === "upsert") return new Promise((resolve) => { resolveWrite = resolve; });
  });
  const user = userEvent.setup();
  render(<MachinesScreen />);
  await user.click(await screen.findByRole("tab", { name: /Бета/ }));
  await user.click(screen.getByRole("button", { name: /Добавить MCP/ }));
  await user.click(screen.getByRole("button", { name: /Команда stdio/ }));
  const dialog = screen.getByRole("dialog", { name: "Добавить MCP" });
  const form = within(dialog);
  expect(await form.findByLabelText("Источник")).toHaveValue("stdio");
  await waitFor(() => expect(form.getByRole("checkbox", { name: /Бета/ })).toBeChecked());
  expect(form.getByRole("checkbox", { name: /Альфа/ })).not.toBeChecked();
  await user.type(form.getByLabelText("Ref"), "new-mcp");
  await user.type(form.getByLabelText("Исполняемый файл"), "python3");
  await user.click(form.getByRole("button", { name: "Проверить и подключить" }));
  await user.click(form.getByRole("button", { name: "Подтвердить" }));
  expect(form.getByRole("button", { name: "Закрыть" })).toBeDisabled();
  const writes = fetchMock.mock.calls.filter(([, init]) => init?.body && JSON.parse(String(init.body)).action === "upsert");
  expect(writes).toHaveLength(1);
  expect(JSON.parse(String(writes[0][1]?.body))).toEqual({ action: "upsert", target: "shell:beta", name: "", ref: "new-mcp", command: "python3", args: [] });
  await act(async () => resolveWrite(response({ response: { ref: "new-mcp", protocol_health: "ready" } })));
  expect(await form.findByText(/Применено/)).toBeVisible();
  await user.click(form.getByRole("button", { name: "Закрыть" }));
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("honestly marks the catalog unavailable while the HTTP source opens the working URL form", async () => {
  const fetchMock = mockBackend();
  const user = userEvent.setup();
  render(<MachinesScreen />);
  await user.click(await screen.findByRole("button", { name: /Добавить MCP/ }));
  await user.click(screen.getByRole("button", { name: /Из каталога/ }));
  expect(screen.getByText("Каталог MCP: нет данных")).toBeVisible();
  await user.click(screen.getByRole("button", { name: /URL HTTP/ }));
  expect(await screen.findByLabelText("URL")).toBeVisible();
  expect(screen.getByLabelText("Источник")).toHaveValue("url");
  expect(fetchMock.mock.calls.some(([, init]) => init?.body && JSON.parse(String(init.body)).action === "upsert")).toBe(false);
});

it("shows and edits the machine approved file directories", async () => {
  const user = userEvent.setup();
  const puts: Array<{ path: string; body: unknown }> = [];
  const fetchMock = mockBackend((path, init) => {
    if (path === "/admin/api/filesystem-roots" && (!init?.method || init.method === "GET")) {
      return response({ machines: { "shell:alpha": ["/srv/imports"] } });
    }
    if (path === "/admin/api/filesystem-roots/shell%3Aalpha" && init?.method === "PUT") {
      const body = JSON.parse(String(init.body)) as { roots: string[] };
      puts.push({ path, body });
      return response({ machine: "shell:alpha", roots: body.roots });
    }
    return undefined;
  });
  render(<MachinesScreen />);
  await waitFor(() => expect(screen.getByText("/srv/imports")).toBeTruthy());
  expect(fetchMock).toHaveBeenCalled();
  const input = screen.getByLabelText("Новая одобренная директория");
  await user.type(input, "/home/admin/ai-race");
  await user.click(screen.getByRole("button", { name: "Одобрить" }));
  await waitFor(() => expect(screen.getByText("/home/admin/ai-race")).toBeTruthy());
  await waitFor(() => expect(puts).toHaveLength(1));
  expect(puts[0].body).toEqual({ roots: ["/srv/imports", "/home/admin/ai-race"] });
  await user.click(screen.getByText("/srv/imports").closest("li")!.querySelector("button")!);
  await waitFor(() => expect(puts).toHaveLength(2));
  expect(puts[1].body).toEqual({ roots: ["/home/admin/ai-race"] });
});
