import { afterEach, describe, expect, it, vi } from "vitest";
import { getAccessAudit, getAccessInventory, getAccessProfile, putAccessProfile, type AccessProfile } from "./api";

const profile: AccessProfile = {
  id: "custom-v2", name: "Мой профиль", access_mode: "full", instruction_set_id: "default",
  approval_mode: "bounded_autonomous", allowed_targets: ["hub", "shell:one"], allowed_tools: ["discover"],
  external_workspace_refs: [], version: 3, updated_at: null,
};

function json(body: unknown, headers: HeadersInit = {}): Response {
  return new Response(JSON.stringify(body), { headers: { "Content-Type": "application/json", ...headers } });
}

const host = { target: "shell:one", name: "Первый", state: "online", reachable: true, local: true };
const targets = [{ server_id: "hub", name: "Bez Hands" }, { server_id: "mcp:shell:one:git", name: "Git", parent_server_id: "shell:one", status: "online" }];

function inventoryApi(machineBody: unknown, inventoryBody: unknown) {
  return vi.spyOn(globalThis, "fetch").mockImplementation(async (_input, options) => {
    if (String(_input) === "/admin/api/machines") return new Response(JSON.stringify({ detail: "legacy endpoint absent" }), { status: 404, headers: { "Content-Type": "application/json" } });
    const request = JSON.parse(String(options?.body)) as { action?: string };
    return json(request.action === "attach_targets" ? machineBody : inventoryBody);
  });
}

afterEach(() => vi.restoreAllMocks());

describe("v2 profile compatibility", () => {
  it("keeps absent root catalog and opaque tool rules absent on read and write", async () => {
    const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async () => json(profile, { ETag: '"3"' }));
    const loaded = await getAccessProfile(profile.id);
    expect(loaded.value).not.toHaveProperty("root_tools");
    expect(loaded.value).not.toHaveProperty("tool_rules");
    await putAccessProfile(loaded.value, loaded.etag);
    const body = JSON.parse(String(fetchMock.mock.calls[1][1]?.body));
    expect(body).not.toHaveProperty("root_tools");
    expect(body).not.toHaveProperty("tool_rules");
  });

  it("round-trips an explicit empty root catalog and node-owned rules without dropping them", async () => {
    const rules = [{ target: "shell:one", opaque_server_rule: { mode: "specific", values: ["read", "write"] } }];
    const withCatalog = { ...profile, root_tools: [], tool_rules: rules };
    const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async () => json(withCatalog, { ETag: '"3"' }));
    const loaded = await getAccessProfile(profile.id);
    expect(loaded.value.root_tools).toEqual([]);
    expect(loaded.value.tool_rules).toEqual(rules);
    const saved = await putAccessProfile(loaded.value, loaded.etag);
    expect(saved.value.root_tools).toEqual([]);
    expect(saved.value.tool_rules).toEqual(rules);
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body))).toMatchObject({ root_tools: [], tool_rules: rules });
  });

  it("preserves supported root tools together with the existing ACL and ETag", async () => {
    const withCatalog = { ...profile, root_tools: ["discover", "ro"], read_roots: ["/srv/shared"], write_roots: [] };
    const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async () => json(withCatalog, { ETag: 'W/"3"' }));
    const loaded = await getAccessProfile(profile.id);
    await putAccessProfile(loaded.value, loaded.etag);
    expect(fetchMock.mock.calls[1][1]).toMatchObject({ headers: expect.objectContaining({ "If-Match": '"3"' }) });
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body))).toMatchObject({ root_tools: ["discover", "ro"], read_roots: ["/srv/shared"], write_roots: [] });
  });

  it.each(["ro", ["ro", 5]])("rejects malformed root_tools instead of advertising support: %j", async (root_tools) => {
    vi.spyOn(globalThis, "fetch").mockResolvedValue(json({ ...profile, root_tools }, { ETag: '"3"' }));
    await expect(getAccessProfile(profile.id)).rejects.toThrow("root_tools");
  });
});

describe("existing inventory endpoints", () => {
  it("uses legacy inventory operations only when the canonical endpoint is absent", async () => {
    const fetchMock = inventoryApi({ machines: [host] }, { ok: true, response: { complete: true, servers: targets } });
    const signal = new AbortController().signal;
    await expect(getAccessInventory(signal)).resolves.toEqual({ machines: [host], targets, complete: true });
    expect(fetchMock).toHaveBeenCalledTimes(3);
    expect(fetchMock.mock.calls.filter(([, init]) => init?.method === "POST").map(([url, init]) => ({ url, method: init?.method, credentials: init?.credentials, signal: init?.signal, body: JSON.parse(String(init?.body)) }))).toEqual([
      { url: "/admin/api/mcp/manage", method: "POST", credentials: "same-origin", signal, body: { action: "attach_targets" } },
      { url: "/admin/api/mcp/manage", method: "POST", credentials: "same-origin", signal, body: { target: "hub", action: "list" } },
    ]);
  });

  it("supports the existing unwrapped servers response without inventing targets", async () => {
    inventoryApi({ machines: [] }, { complete: true, servers: [{ server_id: "webhooks" }] });
    await expect(getAccessInventory()).resolves.toEqual({ machines: [], targets: [{ server_id: "webhooks" }], complete: true });
  });

  it.each([undefined, false, "true"])("does not label the inventory complete when completeness is %s", async (complete) => {
    inventoryApi({ machines: [host] }, { response: { complete, servers: targets } });
    expect((await getAccessInventory()).complete).toBe(false);
  });

  it("marks an otherwise complete catalog partial when any row lacks its exact target", async () => {
    inventoryApi({ machines: [host] }, { response: { complete: true, servers: [...targets, { name: "Unidentified MCP" }] } });
    const result = await getAccessInventory();
    expect(result.complete).toBe(false);
    expect(result.targets).toEqual(targets);
  });

  it("rejects a count-only inventory and an explicit Hub failure rather than claiming no machines", async () => {
    const fetchMock = inventoryApi({ machines: [host] }, { response: { complete: true, servers: 12 } });
    await expect(getAccessInventory()).rejects.toThrow("полный каталог");
    fetchMock.mockRestore();
    inventoryApi({ machines: [host] }, { ok: false, response: { complete: true, servers: [] } });
    await expect(getAccessInventory()).rejects.toThrow("получить цели");
  });

  it("rejects an invalid machine target instead of deriving an unrelated host id", async () => {
    inventoryApi({ machines: [{ ...host, target: "mcp:one" }] }, { response: { complete: true, servers: targets } });
    await expect(getAccessInventory()).rejects.toThrow("запись машины");
  });

  it("does not expose raw downstream secrets in an HTTP failure", async () => {
    vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response("private-downstream-token", { status: 502 }));
    await expect(getAccessInventory()).rejects.toMatchObject({ status: 502 });
    await expect(getAccessInventory()).rejects.not.toThrow("private-downstream-token");
  });
});

describe("existing audit endpoint", () => {
  it("passes the time window, page offset, and cancellation signal while preserving exact string dates", async () => {
    const event = { time: "2026-12-10T18:00:00+03:00", name: "tool_policy_decision", fields: { client_id: "chatgpt", policy_decision: "deny", reason: "папка не разрешена" } };
    const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(json({ events: [event], total: 1301 }));
    const signal = new AbortController().signal;
    await expect(getAccessAudit(1796907600, 500, signal)).resolves.toEqual({ events: [event], total: 1301, total_exact: false });
    const [url, options] = fetchMock.mock.calls[0];
    const query = new URL(String(url), "https://example.test").searchParams;
    expect(query.get("limit")).toBe("500");
    expect(query.get("offset")).toBe("500");
    expect(query.get("since")).toBe("1796907600");
    expect(query.get("name")).toBe("tool_policy_decision");
    expect(options).toMatchObject({ credentials: "same-origin", signal });
  });

  it("keeps missing totals unknown and does not fabricate event fields", async () => {
    vi.spyOn(globalThis, "fetch").mockResolvedValue(json({ events: [{ time: "2026-12-10T15:00:00Z", name: "tool_policy_decision" }] }));
    await expect(getAccessAudit(0)).resolves.toEqual({ events: [{ time: "2026-12-10T15:00:00Z", name: "tool_policy_decision", fields: {} }], total: null, total_exact: false });
  });

  it.each([-1, "1", null])("keeps invalid audit totals unknown: %j", async (total) => {
    vi.spyOn(globalThis, "fetch").mockResolvedValue(json({ events: [], total }));
    expect((await getAccessAudit(0)).total).toBeNull();
  });

  it("rejects a missing events envelope and malformed dates or fields", async () => {
    const fetchMock = vi.spyOn(globalThis, "fetch")
      .mockResolvedValueOnce(json({ total: 0 }))
      .mockResolvedValueOnce(json({ events: [{ time: 123, name: "tool_policy_decision", fields: {} }] }))
      .mockResolvedValueOnce(json({ events: [{ time: "2026-12-10", name: "tool_policy_decision", fields: [] }] }));
    await expect(getAccessAudit(0)).rejects.toThrow("журнал отказов");
    await expect(getAccessAudit(0)).rejects.toThrow("запись журнала");
    await expect(getAccessAudit(0)).rejects.toThrow("поля журнала");
    expect(fetchMock).toHaveBeenCalledTimes(3);
  });
});


describe("canonical read-only inventory", () => {
  it("uses one shared GET projection without discovery execution", async () => {
    const projection = { schema: "gptadmin.machines/v1", machines: [], targets: [{ server_id: "hub" }], target_to_machine: {}, coverage: { complete: true, target_catalog_complete: true } };
    const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(json(projection));
    expect(await getAccessInventory()).toEqual({ machines: [], targets: [{ server_id: "hub" }], projection, complete: true });
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock).toHaveBeenCalledWith("/admin/api/machines", expect.objectContaining({ credentials: "same-origin", cache: "no-store" }));
    expect(fetchMock.mock.calls[0][1]?.method).toBeUndefined();
  });
  it("does not fall back or execute a POST after an authority denial", async () => {
    const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify({ detail: "denied" }), { status: 403, headers: { "Content-Type": "application/json" } }));
    await expect(getAccessInventory()).rejects.toMatchObject({ status: 403 });
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock.mock.calls[0][0]).toBe("/admin/api/machines");
  });
});
