import type { AccessMode, AccessProfile, ClientInventoryItem } from "./api";

export type AccessLevel = "owner" | "worker" | "readonly" | "custom";
export type AccessRole = "owner" | "client";

export const ACCESS_LEVELS: readonly { id: AccessLevel; label: string }[] = [
  { id: "owner", label: "Владелец" },
  { id: "worker", label: "Работник" },
  { id: "readonly", label: "Только чтение" },
  { id: "custom", label: "Свой" },
];

export const BUILTIN_PROFILE_IDS = ["owner-superuser", "preset-worker", "preset-readonly"] as const;

export function isBuiltinProfile(profile: AccessProfile | string): boolean {
  const id = typeof profile === "string" ? profile : profile.id;
  return BUILTIN_PROFILE_IDS.some((builtin) => builtin === id);
}

export function accessLevelLabel(level: AccessLevel): string {
  return ACCESS_LEVELS.find((item) => item.id === level)!.label;
}

export function accessLevelForConnection(
  connection: Pick<ClientInventoryItem, "role" | "profile_id">,
  profiles: readonly AccessProfile[] = [],
): AccessLevel {
  const profile = profiles.find((item) => item.id === connection.profile_id);
  if (connection.role === "owner" && (!connection.profile_id || (connection.profile_id === "owner-superuser" && (!profile || profile.access_mode === "full")))) return "owner";
  if (connection.role === "client" && connection.profile_id === "preset-worker" && (!profile || profile.access_mode === "full")) return "worker";
  if (connection.role === "client" && connection.profile_id === "preset-readonly" && (!profile || profile.access_mode === "readonly")) return "readonly";
  return "custom";
}

/** A reconnect never replaces an existing binding with a broader default. */
export function defaultConsentLevel(
  isOwner: boolean,
  connection: Pick<ClientInventoryItem, "role" | "profile_id"> | null,
  profiles: readonly AccessProfile[] = [],
): AccessLevel {
  return connection ? accessLevelForConnection(connection, profiles) : isOwner ? "owner" : "readonly";
}

function unique(values: readonly string[]): string[] {
  return [...new Set(values.map((value) => value.trim()).filter(Boolean))];
}

export function isControlTarget(target: string): boolean {
  return target === "control" || target.startsWith("control:");
}

function mayAllowControl(pattern: string): boolean {
  if (isControlTarget(pattern)) return true;
  // Only the existing asterisk grammar is understood by this UI. Do not treat
  // an unverified matcher expression as a safe worker restriction.
  if (pattern.includes("?") || pattern.includes("[")) return true;
  const wildcard = pattern.indexOf("*");
  if (wildcard < 0) return false;
  const prefix = pattern.slice(0, wildcard);
  return "control:".startsWith(prefix) || prefix.startsWith("control:") || "control".startsWith(prefix);
}

export type ResolvedAccessLevel = {
  profile: AccessProfile;
  role: AccessRole;
  needsCreate: boolean;
};

function emptyPreset(id: string, name: string, accessMode: AccessMode, targets: string[]): AccessProfile {
  return {
    id,
    name,
    access_mode: accessMode,
    allowed_targets: targets,
    allowed_tools: ["*"],
    external_workspace_refs: [],
    instruction_set_id: "default",
    approval_mode: accessMode === "readonly" ? "read_only" : "bounded_autonomous",
    version: 0,
    updated_at: null,
  };
}

/**
 * The current API is an allow-list; it documents no negative target patterns.
 * A new worker preset therefore contains the complete CURRENT inventory minus
 * control targets. Its caller must not pass a partial or unavailable inventory.
 * Future targets require an explicit refresh, rather than silently granting '*'.
 */
export function resolveAccessLevel(
  level: AccessLevel,
  profiles: readonly AccessProfile[],
  customProfileId?: string,
  knownTargets?: readonly string[],
): ResolvedAccessLevel {
  if (level === "custom") {
    const profile = profiles.find((item) => item.id === customProfileId);
    if (!profile || isBuiltinProfile(profile)) throw new Error("Выберите свой профиль доступа.");
    return { profile, role: "client", needsCreate: false };
  }
  const id = level === "owner" ? "owner-superuser" : `preset-${level}`;
  const existing = profiles.find((item) => item.id === id);
  const expectedMode = level === "readonly" ? "readonly" : "full";
  if (existing) {
    if (existing.access_mode !== expectedMode) throw new Error(`Профиль «${accessLevelLabel(level)}» имеет неверный режим доступа.`);
    // Never label an obviously unrestricted profile as the worker preset.
    if (level === "worker" && existing.allowed_targets.some(mayAllowControl)) {
      throw new Error("Профиль «Работник» разрешает управление. Исправьте его в разделе «Профили».");
    }
    return { profile: existing, role: level === "owner" ? "owner" : "client", needsCreate: false };
  }
  if (level === "owner") throw new Error("Профиль owner-superuser не найден. Обновите список профилей.");
  if (level === "worker" && knownTargets === undefined) {
    throw new Error("Для уровня «Работник» нужен полный список целей. Обновите список машин и MCP.");
  }
  const targets = level === "worker"
    ? unique(knownTargets!).filter((target) => !isControlTarget(target) && !target.includes("*") && !target.includes("?"))
    : ["*"];
  return {
    profile: emptyPreset(id, accessLevelLabel(level), expectedMode, targets),
    role: "client",
    needsCreate: true,
  };
}

export type AccessMachine = {
  id: string;
  name?: string;
  targets: readonly string[];
};

/** Matches existing allow-list entries for presentation/materialisation only. */
export function targetAllowed(allowedTargets: readonly string[], target: string): boolean {
  return allowedTargets.some((pattern) => {
    if (pattern === "*" || pattern === target) return true;
    if (!pattern.includes("*")) return false;
    const escaped = pattern.split("*").map((part) => part.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")).join(".*");
    return new RegExp(`^${escaped}$`).test(target);
  });
}

export function machineHasAccess(profile: AccessProfile, machine: AccessMachine): boolean {
  return machine.targets.some((target) => targetAllowed(profile.allowed_targets, target));
}

/**
 * Narrows an existing policy to selected machines without expanding the source
 * policy. Wildcards are materialised from the supplied complete inventory.
 * Known global targets (such as 'hub') stay available when previously allowed.
 */
export function allowedTargetsForMachines(
  profile: AccessProfile,
  machines: readonly AccessMachine[],
  selectedMachineIds: readonly string[],
  otherTargets: readonly string[] = [],
): string[] {
  const selected = new Set(selectedMachineIds);
  const machineTargets = new Set(machines.flatMap((machine) => [...machine.targets]));
  const selectedTargets = machines.filter((machine) => selected.has(machine.id)).flatMap((machine) => [...machine.targets]);
  const explicitGlobalTargets = profile.allowed_targets.filter((target) => !target.includes("*") && !machineTargets.has(target));
  return unique([...selectedTargets, ...otherTargets.filter((target) => !machineTargets.has(target)), ...explicitGlobalTargets])
    .filter((target) => targetAllowed(profile.allowed_targets, target));
}

/** Enabling a machine never introduces previously ungranted control targets. */
export function toggleMachineTargets(
  profile: AccessProfile,
  machines: readonly AccessMachine[],
  machineId: string,
  otherTargets: readonly string[] = [],
): string[] {
  const machine = machines.find((item) => item.id === machineId);
  if (!machine) throw new Error("Машина больше не найдена. Обновите список.");
  const selected = machines.filter((item) => machineHasAccess(profile, item)).map((item) => item.id);
  if (selected.includes(machineId)) return allowedTargetsForMachines(profile, machines, selected.filter((id) => id !== machineId), otherTargets);
  const enabledTargets = machine.targets.filter((target) => !isControlTarget(target) || targetAllowed(profile.allowed_targets, target));
  return unique([...profile.allowed_targets, ...enabledTargets]);
}

export type ConnectionProfilePatch = Pick<Partial<AccessProfile>, "allowed_targets" | "read_roots" | "write_roots">;

// Human-readable connection suffix plus a stable hash prevents punctuation and
// truncation from causing two distinct connections to overwrite the same copy.
function connectionSuffix(connectionId: string): string {
  let hash = 2166136261;
  for (const char of connectionId) hash = Math.imul(hash ^ char.charCodeAt(0), 16777619) >>> 0;
  const slug = connectionId.replace(/[^a-zA-Z0-9_-]+/g, "-").replace(/^-+|-+$/g, "").slice(0, 40) || "client";
  return `${slug}-${hash.toString(36)}`;
}

/** Copying also isolates custom profiles which may be shared by other clients. */
export function cloneConnectionProfile(
  profile: AccessProfile,
  connectionId: string,
  patch: ConnectionProfilePatch,
  existingIds: readonly string[] = [],
): AccessProfile {
  if (!connectionId.trim()) throw new Error("Не указан идентификатор подключения.");
  const baseId = `${profile.id.slice(0, 60)}-${connectionSuffix(connectionId)}`;
  const used = new Set(existingIds);
  let id = baseId;
  for (let suffix = 2; used.has(id); suffix += 1) id = `${baseId}-${suffix}`;
  return {
    ...structuredClone(profile),
    ...structuredClone(patch),
    id,
    name: `${profile.name || profile.id} · ${connectionId}`,
    version: 0,
    updated_at: null,
  };
}

export function parseFolderRoots(value: string): string[] {
  // One folder per line; commas and spaces are valid path characters.
  return unique(value.split(/\r?\n/));
}
