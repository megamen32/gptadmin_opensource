import { describe, expect, it } from "vitest";
import { filterToolGroups, groupToolSources, machineSelection, machineSources, sourceIsAtRoot, sourceMachineId, type ToolSource } from "./profileToolTreeModel";

function source(target: string, extra: Partial<ToolSource> = {}): ToolSource {
  return { target, online: true, allowed: "none", root: "none", tools: [{ name: "read", allowed: false, root: false }, { name: "write", allowed: false, root: false }], ...extra };
}

describe("machine/source hierarchy", () => {
  it("groups canonical namespaces with exact machine boundaries and keeps unowned sources visible", () => {
    const input = [source("hub"), source("shell:host-a"), source("mcp:shell:host-ab:browser"), source("file:host-a"), source("control:host-a"), source("mcp:shell:host-a:calendar"), source("mcp:global"), source("custom-target")];
    const groups = groupToolSources(input);
    expect(groups.map((group) => group.name)).toEqual(["GPT Admin", "host-a", "host-ab", "Другие источники"]);
    expect(machineSources(input, "host-a").map((item) => item.target)).toEqual(["shell:host-a", "file:host-a", "control:host-a", "mcp:shell:host-a:calendar"]);
    expect(groups.at(-1)?.sources.map((item) => item.target)).toEqual(["mcp:global", "custom-target"]);
    expect(machineSources(input, "missing")).toEqual([]);
  });

  it("uses inventory ownership and labels before canonical inference", () => {
    const input = [source("shell:host", { machineName: "Основной сервер" }), source("mcp:shell:other:browser", { machineId: "host", machineName: "Основной сервер" })];
    expect(groupToolSources(input)).toMatchObject([{ machineId: "host", name: "Основной сервер", sources: input }]);
    expect(sourceMachineId(input[1])).toBe("host");
  });

  it("requires a known parent for ambiguous child IDs and chooses the longest exact parent", () => {
    expect(sourceMachineId(source("mcp:shell:host:zone:browser"))).toBeUndefined();
    expect(sourceMachineId(source("mcp:shell:host:zone:browser"), ["host", "host:zone"])).toBe("host:zone");
    expect(groupToolSources([source("mcp:shell:host:zone:browser")])[0].name).toBe("Другие источники");
  });

  it("summarizes the whole catalog group as none, partial or all", () => {
    expect(machineSelection([])).toBe("none");
    expect(machineSelection([source("shell:host")])).toBe("none");
    expect(machineSelection([source("shell:host", { allowed: "partial" })])).toBe("partial");
    expect(machineSelection([source("shell:host", { allowed: "all" }), source("mcp:shell:host:app")])).toBe("partial");
    expect(machineSelection([source("shell:host", { allowed: "all" }), source("mcp:shell:host:app", { allowed: "all" })])).toBe("all");
  });
});

describe("tree search and source filters", () => {
  it("matches machine labels, MCP names and tools without mutating the source catalog", () => {
    const input = [source("mcp:shell:host:app", { name: "Календарь", machineName: "Основной сервер" }), source("mcp:shell:other:app", { name: "Браузер" })];
    const before = structuredClone(input);
    const groups = groupToolSources(input);
    expect(filterToolGroups(groups, "ОСНОВНОЙ", "all")[0].sources[0].tools).toHaveLength(2);
    expect(filterToolGroups(groups, "календарь", "all")[0].sources[0].target).toBe(input[0].target);
    expect(filterToolGroups(groups, "WRITE", "all").flatMap((group) => group.sources).map((item) => item.tools.map((tool) => tool.name))).toEqual([["write"], ["write"]]);
    expect(filterToolGroups(groups, "missing", "all")).toEqual([]);
    expect(input).toEqual(before);
  });

  it("filters sources by effective root visibility and keeps the full source scope for editing", () => {
    const input = [
      source("mcp:shell:host:allowed", { allowed: "partial", tools: [{ name: "read", allowed: true, root: false }, { name: "write", allowed: false, root: false }] }),
      source("mcp:shell:host:root", { allowed: "partial", root: "partial", tools: [{ name: "read", allowed: true, root: true }, { name: "write", allowed: false, root: false }] }),
      source("mcp:shell:host:denied-root", { root: "all" }),
    ];
    const groups = groupToolSources(input);
    expect(filterToolGroups(groups, "", "allowed")[0].sources.map((item) => item.target)).toEqual([input[0].target, input[1].target]);
    const root = filterToolGroups(groups, "", "root")[0].sources;
    expect(root.map((item) => item.target)).toEqual([input[1].target]);
    expect(root[0].tools).toHaveLength(2);
    expect(machineSources(input, "host")).toHaveLength(3);
    expect(sourceIsAtRoot(source("mcp:shell:host:all", { allowed: "all", root: "all", tools: [] }))).toBe(true);
    expect(sourceIsAtRoot(source("mcp:shell:host:denied-leaf", { allowed: "partial", root: "partial", tools: [{ name: "read", allowed: false, root: true }] }))).toBe(false);
  });
});
