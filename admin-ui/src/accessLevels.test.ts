import { describe, expect, it } from "vitest";
import type { AccessProfile } from "./api";
import {
  accessLevelForConnection,
  allowedTargetsForMachines,
  cloneConnectionProfile,
  defaultConsentLevel,
  isBuiltinProfile,
  machineHasAccess,
  parseFolderRoots,
  resolveAccessLevel,
  targetAllowed,
  toggleMachineTargets,
  type AccessMachine,
} from "./accessLevels";

const profile = (overrides: Partial<AccessProfile> = {}): AccessProfile => ({
  id: "custom-profile", name: "Рабочий", access_mode: "full", allowed_targets: ["*"],
  allowed_tools: ["*"], external_workspace_refs: [], version: 3, updated_at: "2026-12-10T12:00:00Z",
  ...overrides,
});
const owner = profile({ id: "owner-superuser", name: "Владелец" });
const worker = profile({ id: "preset-worker", name: "Работник", allowed_targets: ["hub", "shell:one", "file:one"] });
const readonly = profile({ id: "preset-readonly", name: "Только чтение", access_mode: "readonly" });
const profiles = [owner, worker, readonly, profile()];

const machines: AccessMachine[] = [
  { id: "one", targets: ["shell:one", "file:one", "control:one", "mcp:shell:one:git"] },
  { id: "two", targets: ["shell:two", "file:two", "control:two", "mcp:shell:two:git"] },
];

describe("access levels", () => {
  it.each([
    ["owner", "owner-superuser", "owner"],
    ["owner", null, "owner"],
    ["client", "preset-worker", "worker"],
    ["client", "preset-readonly", "readonly"],
    ["client", "custom-profile", "custom"],
    ["client", "owner-superuser", "custom"],
    ["owner", "preset-worker", "custom"],
    [undefined, "owner-superuser", "custom"],
    ["client", null, "custom"],
  ] as const)("maps role %s and profile %s to %s", (role, profile_id, level) => {
    expect(accessLevelForConnection({ role, profile_id }, profiles)).toBe(level);
  });

  it("does not claim owner when its profile is read-only", () => {
    expect(accessLevelForConnection({ role: "owner", profile_id: owner.id }, [{ ...owner, access_mode: "readonly" }])).toBe("custom");
  });

  it("defaults a new owner consent to owner and other viewers to readonly", () => {
    expect(defaultConsentLevel(true, null, profiles)).toBe("owner");
    expect(defaultConsentLevel(false, null, profiles)).toBe("readonly");
  });

  it("keeps the previous level on reconnect even for an owner", () => {
    expect(defaultConsentLevel(true, { role: "client", profile_id: "preset-readonly" }, profiles)).toBe("readonly");
    expect(defaultConsentLevel(true, { role: "client", profile_id: "custom-profile" }, profiles)).toBe("custom");
    expect(defaultConsentLevel(true, { role: undefined, profile_id: null }, profiles)).toBe("custom");
  });

  it("resolves owner to its existing full profile and role together", () => {
    expect(resolveAccessLevel("owner", profiles)).toEqual({ profile: owner, role: "owner", needsCreate: false });
    expect(() => resolveAccessLevel("owner", [])).toThrow("owner-superuser");
    expect(() => resolveAccessLevel("owner", [{ ...owner, access_mode: "readonly" }])).toThrow("режим");
  });

  it("creates a worker allow-list from the actual inventory excluding control", () => {
    const result = resolveAccessLevel("worker", [], undefined, ["hub", "shell:one", "control:one", "file:one", "mcp:shell:one:git", "hub", "control"]);
    expect(result).toMatchObject({ role: "client", needsCreate: true, profile: { id: "preset-worker", access_mode: "full", allowed_tools: ["*"], allowed_targets: ["hub", "shell:one", "file:one", "mcp:shell:one:git"] } });
    expect(() => resolveAccessLevel("worker", [])).toThrow("полный список целей");
  });

  it.each(["*", "control:one", "control:*", "co*", "*:*"])("rejects a worker preset that may allow control through %s", (target) => {
    expect(() => resolveAccessLevel("worker", [{ ...worker, allowed_targets: [target] }])).toThrow("разрешает управление");
  });

  it("accepts known safe namespace wildcards from an existing preset", () => {
    expect(resolveAccessLevel("worker", [{ ...worker, allowed_targets: ["hub", "shell:*", "file:*", "mcp:*"] }]).needsCreate).toBe(false);
  });

  it("creates readonly without requiring an inventory and reuses an existing preset", () => {
    expect(resolveAccessLevel("readonly", [])).toMatchObject({ role: "client", needsCreate: true, profile: { id: "preset-readonly", access_mode: "readonly", allowed_targets: ["*"], approval_mode: "read_only" } });
    expect(resolveAccessLevel("readonly", profiles)).toEqual({ role: "client", profile: readonly, needsCreate: false });
  });

  it("custom levels always receive client role, including copies of the owner", () => {
    const copy = cloneConnectionProfile(owner, "chatgpt", { allowed_targets: ["shell:one"] });
    expect(resolveAccessLevel("custom", [copy], copy.id)).toMatchObject({ role: "client", profile: copy, needsCreate: false });
    expect(() => resolveAccessLevel("custom", profiles, owner.id)).toThrow("Выберите свой");
    expect(() => resolveAccessLevel("custom", profiles, "missing")).toThrow("Выберите свой");
  });

  it("detects only the three builtins, leaving their copies custom", () => {
    expect(isBuiltinProfile(owner)).toBe(true);
    expect(isBuiltinProfile("preset-worker")).toBe(true);
    expect(isBuiltinProfile("owner-superuser-chatgpt")).toBe(false);
  });
});

describe("machine narrowing", () => {
  it("materialises wildcard access into only selected machines and existing global targets", () => {
    expect(allowedTargetsForMachines(owner, machines, ["two"], ["hub", "webhooks"]))
      .toEqual([...machines[1].targets, "hub", "webhooks"]);
    expect(owner.allowed_targets).toEqual(["*"]);
  });

  it("does not broaden a custom profile when an unrelated machine is selected", () => {
    const custom = profile({ allowed_targets: ["hub", "file:one"] });
    expect(allowedTargetsForMachines(custom, machines, ["two"], ["hub"])).toEqual(["hub"]);
    expect(allowedTargetsForMachines(custom, machines, ["one"], ["hub"])).toEqual(["file:one", "hub"]);
  });

  it("keeps the difference between no machine access and all machines", () => {
    expect(allowedTargetsForMachines(profile({ allowed_targets: [] }), machines, ["one", "two"])).toEqual([]);
    expect(allowedTargetsForMachines(owner, machines, [], [])).toEqual([]);
  });

  it("keeps partial tool/target permissions on untouched machines", () => {
    const partial = profile({ allowed_targets: ["hub", "file:one", "mcp:shell:two:git"] });
    expect(toggleMachineTargets(partial, machines, "one", ["hub"]))
      .toEqual(["mcp:shell:two:git", "hub"]);
  });

  it("explicitly enables an unselected machine and ignores unknown machine ids", () => {
    const restricted = profile({ allowed_targets: ["hub"] });
    expect(toggleMachineTargets(restricted, machines, "one", ["hub"]))
      .toEqual(["hub", ...machines[0].targets.filter((target) => !target.startsWith("control:"))]);
    expect(() => toggleMachineTargets(restricted, machines, "missing")).toThrow("не найдена");
  });

  it("keeps control excluded when a worker-derived profile switches a machine off and on", () => {
    const starting = profile({ id: "preset-worker", allowed_targets: ["hub", ...machines.flatMap((machine) => [...machine.targets]).filter((target) => !target.startsWith("control:"))] });
    const disabled = cloneConnectionProfile(starting, "chatgpt", { allowed_targets: toggleMachineTargets(starting, machines, "one", ["hub"]) });
    const enabled = toggleMachineTargets(disabled, machines, "one", ["hub"]);
    expect(new Set(enabled)).toEqual(new Set(starting.allowed_targets));
    expect(enabled).not.toContain("control:one");
    expect(enabled).not.toContain("control:two");
  });

  it("uses literal target names safely when reading existing wildcard policies", () => {
    expect(targetAllowed(["shell:machine.local"], "shell:machineXlocal")).toBe(false);
    expect(targetAllowed(["mcp:shell:machine.local:*"], "mcp:shell:machine.local:git")).toBe(true);
    expect(targetAllowed(["mcp:shell:machine.local:*"], "mcp:shell:machineXlocal:git")).toBe(false);
    expect(machineHasAccess(profile({ allowed_targets: ["file:one"] }), machines[0])).toBe(true);
    expect(machineHasAccess(profile({ allowed_targets: [] }), machines[0])).toBe(false);
  });
});

describe("connection-specific profile copies", () => {
  it("isolates policy changes and leaves optional unrestricted roots absent", () => {
    const source = profile({ external_workspace_refs: [{ machine_id: "one", workspace_path: "/srv", startup_document: "README.md", shell_target: "shell:one" }] });
    const copy = cloneConnectionProfile(source, "ChatGPT OAuth", { allowed_targets: ["file:one"] });
    expect(copy).toMatchObject({ allowed_targets: ["file:one"], version: 0, updated_at: null });
    expect(copy.id).toContain("ChatGPT-OAuth");
    expect(copy).not.toHaveProperty("read_roots");
    expect(copy).not.toHaveProperty("write_roots");
    copy.external_workspace_refs[0].workspace_path = "/changed";
    copy.allowed_tools.push("new-tool");
    expect(source.external_workspace_refs[0].workspace_path).toBe("/srv");
    expect(source.allowed_tools).toEqual(["*"]);
    expect(source.allowed_targets).toEqual(["*"]);
  });

  it("keeps empty roots as deny-all rather than removing the restriction", () => {
    const copy = cloneConnectionProfile(owner, "chatgpt", { read_roots: ["/srv/shared"], write_roots: [] });
    expect(copy.read_roots).toEqual(["/srv/shared"]);
    expect(copy.write_roots).toEqual([]);
    expect(owner).not.toHaveProperty("read_roots");
  });

  it("avoids collisions for similar ids and for repeated changes", () => {
    const first = cloneConnectionProfile(owner, "a/b", {});
    const second = cloneConnectionProfile(owner, "a:b", {});
    const third = cloneConnectionProfile(owner, "a/b", {}, [first.id]);
    expect(first.id).not.toBe(second.id);
    expect(third.id).toBe(`${first.id}-2`);
    expect(() => cloneConnectionProfile(owner, " ", {})).toThrow("идентификатор");
  });

  it("treats a whole line as one folder, preserving spaces and commas", () => {
    expect(parseFolderRoots(" /srv/my files \r\n\n/srv/a,b\n/srv/my files\n")).toEqual(["/srv/my files", "/srv/a,b"]);
    expect(parseFolderRoots(" \n")).toEqual([]);
  });
});
