export type Selection = "none" | "partial" | "all";
export type SelectionKind = "allowed" | "root";
export type ToolTreeFilter = "all" | "allowed" | "root";

export type ToolSource = {
  target: string;
  name?: string;
  machineId?: string;
  machineName?: string;
  online: boolean;
  allowed: Selection;
  root: Selection;
  tools: { name: string; allowed: boolean; root: boolean }[];
};

export type ToolMachineGroup = {
  id: string;
  name: string;
  machineId?: string;
  sources: ToolSource[];
};

/** Use explicit inventory metadata first, then canonical runtime namespaces. */
export function sourceMachineId(source: ToolSource, knownMachines: readonly string[] = []): string | undefined {
  if (source.machineId) return source.machineId;
  const direct = /^(?:shell|file|control):(.+)$/.exec(source.target);
  if (direct) return direct[1];
  if (!source.target.startsWith("mcp:shell:")) return undefined;
  const known = [...knownMachines].sort((a, b) => b.length - a.length)
    .find((machine) => source.target.startsWith(`mcp:shell:${machine}:`));
  if (known) return known;
  // Without a known parent, only an unambiguous canonical child is grouped.
  // Global and unusual targets remain visible in Other sources.
  return /^mcp:shell:([^:]+):[^:]+$/.exec(source.target)?.[1];
}

export function groupToolSources(sources: readonly ToolSource[]): ToolMachineGroup[] {
  const knownMachines = [...new Set(sources.flatMap((source) => {
    const direct = source.machineId || /^(?:shell|file|control):(.+)$/.exec(source.target)?.[1];
    return direct ? [direct] : [];
  }))];
  const groups = new Map<string, ToolMachineGroup>();
  for (const source of sources) {
    const machineId = sourceMachineId(source, knownMachines);
    const id = machineId ? `machine:${machineId}` : source.target === "hub" ? "hub" : "other";
    const name = machineId ? source.machineName || machineId : id === "hub" ? "GPT Admin" : "Другие источники";
    const group = groups.get(id);
    if (group) {
      group.sources.push(source);
      if (source.machineName) group.name = source.machineName;
    } else groups.set(id, { id, name, machineId, sources: [source] });
  }
  return [...groups.values()];
}

/** The full group, never the filtered or paginated view, is the mutation scope. */
export function machineSources(sources: readonly ToolSource[], machineId: string): ToolSource[] {
  return groupToolSources(sources).find((group) => group.machineId === machineId)?.sources ?? [];
}

/** Aggregate only the current catalog. This does not grant future machine MCPs. */
export function machineSelection(sources: readonly ToolSource[]): Selection {
  if (!sources.length || sources.every((source) => source.allowed === "none")) return "none";
  return sources.every((source) => source.allowed === "all") ? "all" : "partial";
}

export function sourceIsAtRoot(source: ToolSource): boolean {
  return source.allowed !== "none" && (source.root === "all" || source.tools.some((tool) => tool.allowed && tool.root));
}

/** Filters select MCPs; search narrows their leaves without changing grants. */
export function filterToolGroups(groups: readonly ToolMachineGroup[], query: string, filter: ToolTreeFilter): ToolMachineGroup[] {
  const needle = query.trim().toLocaleLowerCase();
  return groups.flatMap((group) => {
    const machineMatches = group.name.toLocaleLowerCase().includes(needle) || group.machineId?.toLocaleLowerCase().includes(needle);
    const sources = group.sources.flatMap((source) => {
      if (filter === "allowed" && source.allowed === "none") return [];
      if (filter === "root" && !sourceIsAtRoot(source)) return [];
      const sourceMatches = machineMatches || source.target.toLocaleLowerCase().includes(needle) || source.name?.toLocaleLowerCase().includes(needle);
      const tools = source.tools.filter((tool) => sourceMatches || tool.name.toLocaleLowerCase().includes(needle));
      return sourceMatches || tools.length ? [{ ...source, tools }] : [];
    });
    return sources.length ? [{ ...group, sources }] : [];
  });
}
