import { describe, expect, it } from "vitest";
import type { ProfileToolCatalog, ServerResourceSummary } from "./api";
import { filterMachineMcps, machineForTarget, machineToolCount, mergeMachineMcps, parseMachineMcpInventory, parseMachineOverview, resourceGauges, runningMachineJobs, type Machine } from "./machineData";

const machines: Machine[] = [
  { id: "shell:host-1", name: "Первый", status: "online" },
  { id: "shell:host-10", name: "Десятый", status: "online" },
  { id: "shell:host-1:nested", name: "Вложенный", status: "online" },
];
const catalog: ProfileToolCatalog = { sources: [{ target: "mcp:shell:host-1:files", name: "Files", status: "offline", cache_status: "last_known", tools: [{ name: "read_file" }, { name: "write_file" }] }], truncated: false, default_root_tools: [], eligible_default_root_tools: [] };

describe("machine overview and scoped MCP inventory", () => {
  it("keeps machines separate from file/control aliases and missing jobs separate from an empty list", () => {
    const body = { servers: [{ server_id: "shell:host-1", name: "Первый", status: "online" }, { server_id: "file:host-1", status: "online" }, { server_id: "control:host-1", status: "online" }, { server_id: "mcp:shell:host-1:files", name: "Files" }] };
    expect(parseMachineOverview(body).machines).toEqual([machines[0]]);
    expect(parseMachineOverview(body).jobs).toBeNull();
    expect(parseMachineOverview({ ...body, jobs: { recent: [] } }).jobs).toEqual([]);
    expect(() => parseMachineOverview({ jobs: {} })).toThrow("Нет данных о машинах");
  });

  it("requires a real list and retains incompleteness instead of reporting an empty machine", () => {
    expect(() => parseMachineMcpInventory({ ok: true, response: { note: "unavailable" } }, "shell:host-1")).toThrow();
    expect(() => parseMachineMcpInventory({ ok: false, servers: [] }, "shell:host-1")).toThrow();
    expect(parseMachineMcpInventory({ response: { servers: [] } }, "shell:host-1")).toEqual({ servers: [], complete: false });
    expect(parseMachineMcpInventory({ response: { servers: [], complete: true } }, "shell:host-1")).toEqual({ servers: [], complete: true });
    expect(parseMachineMcpInventory({ response: { servers: [{ name: "No ID" }], complete: true } }, "shell:host-1").complete).toBe(false);
  });

  it("resolves local supervisor refs and merges runtime status without duplicating a service", () => {
    const inventory = parseMachineMcpInventory({ response: { complete: true, servers: [{ server_id: "files", ref: "files", name: "Files", status: "configured", enabled: true, transport: "stdio" }] } }, "shell:host-1");
    expect(inventory.servers[0].target).toBe("mcp:shell:host-1:files");
    const registered = parseMachineOverview({ servers: [{ server_id: "mcp:shell:host-1:files", name: "Files runtime", status: "online" }] }).registered;
    expect(mergeMachineMcps("shell:host-1", machines, registered, inventory)).toEqual([{ ...inventory.servers[0], status: "online" }]);
    const disabled = { ...inventory, servers: [{ ...inventory.servers[0], enabled: false }] };
    expect(mergeMachineMcps("shell:host-1", machines, registered, disabled)[0].status).toBe("disabled");
  });

  it("does not assign a similarly named host, nested host, hub or file target to the selected machine", () => {
    expect(machineForTarget("mcp:shell:host-10:files", machines)).toBe("shell:host-10");
    expect(machineForTarget("mcp:shell:host-1:nested:files", machines)).toBe("shell:host-1:nested");
    expect(machineForTarget("file:host-1", machines)).toBe("shell:host-1");
    expect(machineForTarget("control:host-10", machines)).toBe("shell:host-10");
    const inventory = parseMachineMcpInventory({ servers: [{ server_id: "hub", kind: "hub" }, { server_id: "file:host-1" }, { server_id: "mcp:shell:host-10:files" }, { server_id: "mcp:shell:host-1:nested:files" }] }, "shell:host-1");
    expect(mergeMachineMcps("shell:host-1", machines, [], inventory)).toEqual([]);
    expect(inventory.complete).toBe(false);
  });

  it("preserves explicit parent metadata, including a noncanonical MCP id", () => {
    const registered = parseMachineOverview({ servers: [
      { server_id: "mcp:shell:host-1:unusual", parent_server_id: "shell:host-10", name: "Unusual" },
      { server_id: "legacy-child", parent_server_id: "shell:host-10", name: "Legacy" },
    ] }).registered;
    expect(mergeMachineMcps("shell:host-1", machines, registered, null)).toEqual([]);
    const rows = mergeMachineMcps("shell:host-10", machines, registered, null);
    expect(rows.map((row) => row.target)).toEqual(["mcp:shell:host-1:unusual", "legacy-child"]);
    expect(runningMachineJobs([{ id: "legacy-job", target: "legacy-child", status: "running", tool: "read" }], "shell:host-10", machines, rows)?.map((job) => job.id)).toEqual(["legacy-job"]);
    expect(runningMachineJobs([{ id: "unusual-job", target: "mcp:shell:host-1:unusual", status: "running", tool: "read" }], "shell:host-1", machines, registered)).toEqual([]);
    const inventory = parseMachineMcpInventory({ servers: [{ ref: "unusual" }] }, "shell:host-1");
    expect(mergeMachineMcps("shell:host-1", machines, registered, inventory)).toEqual([]);
  });

  it("searches tool names and does not present an uncached empty list as zero tools", () => {
    const row = parseMachineMcpInventory({ servers: [{ ref: "files", name: "Файлы" }] }, "shell:host-1").servers[0];
    expect(filterMachineMcps([row], "WRITE_FILE", catalog)).toEqual([row]);
    expect(filterMachineMcps([row], "nothing", catalog)).toEqual([]);
    expect(machineToolCount(row, catalog)).toEqual({ count: 2, cached: true, truncated: false });
    expect(machineToolCount(row, { ...catalog, sources: [{ ...catalog.sources[0], cache_status: "empty", tools: [] }] })).toBeNull();
    expect(machineToolCount(row, null)).toBeNull();
  });

  it("shows only explicitly running jobs for the exact machine or its known MCP targets", () => {
    const row = parseMachineMcpInventory({ servers: [{ ref: "files" }] }, "shell:host-1").servers[0];
    const overview = parseMachineOverview({ servers: [], jobs: { recent: [
      { job_id: "a", server_id: "shell:host-1", status: "running", tool_name: "shell_exec" },
      { job_id: "b", server_id: row.target, status: "running", tool_name: "read_file" },
      { job_id: "c", server_id: "shell:host-10", status: "running", tool_name: "other_host" },
      { job_id: "d", server_id: "shell:host-1", status: "queued", tool_name: "queued" },
      { job_id: "e", server_id: "shell:host-1", status: "completed", tool_name: "completed" },
      { job_id: "f", server_id: "file:host-1", status: "running", tool_name: "file_read" },
      { job_id: "g", server_id: "control:host-1", status: "running", tool_name: "status" },
      { job_id: "h", server_id: "mcp:shell:host-1:unlisted", status: "running", tool_name: "read" },
    ], background: [{ job_id: "a", server_id: "shell:host-1", status: "running", tool_name: "shell_exec" }] } });
    expect(runningMachineJobs(overview.jobs, "shell:host-1", machines, [row])?.map((job) => job.id)).toEqual(["a", "b", "f", "g", "h"]);
    expect(runningMachineJobs(null, "shell:host-1", machines, [row])).toBeNull();
  });
});

describe("resource gauges", () => {
  const summary: ServerResourceSummary = { server_id: "shell:host-1", status: "available", sampled_at: "2026-12-10T10:00:00Z", cpu: { status: "available", utilization_percent: 12.5, cores: 4 }, memory: { status: "available", total_bytes: 8 * 1024 ** 3, used_bytes: 2 * 1024 ** 3 }, root_filesystem: { status: "available", total_bytes: 100 * 1024 ** 3, used_bytes: 80 * 1024 ** 3 } };

  it("uses measured percentages and bytes", () => {
    expect(resourceGauges(summary).map((gauge) => gauge.percent)).toEqual([12.5, 25, 80]);
    expect(resourceGauges(summary)[1].detail).toBe("2 из 8 ГиБ");
  });

  it("never turns missing, invalid, unavailable or impossible measurements into zero", () => {
    expect(resourceGauges(null).every((gauge) => gauge.percent === null && gauge.value === "нет данных")).toBe(true);
    const invalid = { ...summary, cpu: { status: "unavailable" as const, utilization_percent: 0 }, memory: { status: "available" as const, used_bytes: 1, total_bytes: 0 }, root_filesystem: { status: "partial" as const, used_bytes: 101, total_bytes: 100 } };
    expect(resourceGauges(invalid).map((gauge) => gauge.percent)).toEqual([null, null, null]);
    expect(resourceGauges({ ...summary, cpu: { status: "available", utilization_percent: 0 } })[0].value).toBe("0%");
  });
});
