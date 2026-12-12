import type { AccessProfile, ExternalWorkspaceRef, ProfileToolCatalog } from "./api";
import type { AccessMachine } from "./accessLevels";
import type { ToolSource } from "./ProfileToolTree";
import { accessState, rootSelection, selectionState } from "./profileToolSelection";

export const readyProfiles = [
  { id: "owner-superuser", name: "Владелец", color: "#AF52DE" },
  { id: "preset-worker", name: "Работник", color: "#0071E3" },
  { id: "preset-readonly", name: "Только чтение", color: "#34C759" },
] as const;

export function isReadyProfile(id: string): boolean {
  return readyProfiles.some((profile) => profile.id === id);
}

export function emptyWorkspace(): ExternalWorkspaceRef {
  return { machine_id: "", workspace_path: "", startup_document: "AGENTS.md", shell_target: "" };
}

export function newProfile(rootSupported: boolean): AccessProfile {
  return {
    id: "", name: "", access_mode: "readonly", allowed_targets: [], allowed_tools: [],
    ...(rootSupported ? { root_tools: null } : {}),
    external_workspace_refs: [], version: 0, updated_at: null,
  };
}

/** Copy all policy fields, including opaque restrictions and one-sided ACLs. */
export function copyProfile(profile: AccessProfile, existingIds: readonly string[]): AccessProfile {
  const base = `${profile.id}-copy`;
  let id = base;
  let suffix = 2;
  while (existingIds.includes(id)) id = `${base}-${suffix++}`;
  return { ...structuredClone(profile), id, name: `${profile.name} · копия`, version: 0, updated_at: null };
}

export function setFolderAclEnabled(profile: AccessProfile, enabled: boolean): AccessProfile {
  if (enabled) return { ...profile, read_roots: profile.read_roots ?? [], write_roots: profile.write_roots ?? [] };
  const next = { ...profile };
  delete next.read_roots;
  delete next.write_roots;
  return next;
}

export function profileToolSources(profile: AccessProfile, catalog: ProfileToolCatalog, machines: readonly AccessMachine[] = []): ToolSource[] {
  const roots = rootSelection(profile.root_tools, catalog.default_root_tools, catalog.eligible_default_root_tools);
  return catalog.sources.map((source) => {
    const machine = machines.find((item) => item.targets.includes(source.target));
    const targetAllowed = profile.allowed_targets.includes("*") || profile.allowed_targets.includes(source.target);
    const all = targetAllowed && (profile.allowed_tools.includes("*") || profile.allowed_tools.includes(`${source.target}/*`));
    const partial = targetAllowed && (selectionState(profile.allowed_tools, source.target) !== "none"
      || source.tools.some((tool) => accessState(profile.allowed_targets, profile.allowed_tools, source.target, tool.name)));
    return {
      target: source.target, name: source.name, online: source.status === "online",
      ...(machine ? { machineId: machine.id, machineName: machine.name || machine.id } : {}),
      allowed: all ? "all" : partial ? "partial" : "none",
      root: selectionState(roots, source.target),
      tools: source.tools.map(({ name }) => ({
        name, allowed: accessState(profile.allowed_targets, profile.allowed_tools, source.target, name),
        root: roots.includes(`${source.target}/*`) || roots.includes(`${source.target}/${name}`),
      })),
    };
  });
}

export type RootChip = { key: string; label: string; allowed: boolean | null };

/** Older servers may not declare the capability; preserve their explicit override behavior. */
export function supportsProfileRootTools(profile: AccessProfile | null, catalog: ProfileToolCatalog | null): boolean {
  return catalog?.root_tools_supported ?? (profile?.root_tools !== undefined);
}

/** Expand known wildcard members, retaining unknown/offline entries visibly. */
export function profileRootChips(profile: AccessProfile, catalog: ProfileToolCatalog | null): RootChip[] {
  if (!supportsProfileRootTools(profile, catalog)) return [];
  const roots = rootSelection(profile.root_tools, catalog?.default_root_tools ?? [], catalog?.eligible_default_root_tools ?? []);
  const chips = new Map<string, RootChip>();
  for (const entry of roots) {
    const source = catalog?.sources.find((item) => entry === `${item.target}/*` || item.tools.some((tool) => entry === `${item.target}/${tool.name}`));
    const tools = source?.tools.filter((tool) => entry === `${source.target}/*` || entry === `${source.target}/${tool.name}`) ?? [];
    if (!source || tools.length === 0) {
      chips.set(entry, { key: entry, label: entry, allowed: null });
      continue;
    }
    for (const tool of tools) {
      const key = `${source.target}/${tool.name}`;
      chips.set(key, { key, label: tool.name, allowed: accessState(profile.allowed_targets, profile.allowed_tools, source.target, tool.name) });
    }
  }
  return [...chips.values()];
}
