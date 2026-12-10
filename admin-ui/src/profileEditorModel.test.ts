import { describe, expect, it } from "vitest";
import type { AccessProfile, ProfileToolCatalog } from "./api";
import { copyProfile, isReadyProfile, newProfile, profileRootChips, profileToolSources, setFolderAclEnabled } from "./profileEditorModel";

const profile: AccessProfile = {
  id: "ops", name: "Операционный", access_mode: "full", allowed_targets: ["hub", "mcp:shell:alpha:files"],
  allowed_tools: ["hub/discover", "mcp:shell:alpha:files/*"], root_tools: null,
  tool_rules: [{ target: "mcp:shell:alpha:files", path: "/srv" }], read_roots: ["/srv"],
  external_workspace_refs: [], version: 3, updated_at: "2026-12-10T10:00:00Z",
};
const catalog: ProfileToolCatalog = {
  sources: [
    { target: "hub", name: "GPT Admin", status: "online", cache_status: "live", tools: [{ name: "discover" }, { name: "search" }] },
    { target: "mcp:shell:alpha:files", name: "Файлы", status: "offline", cache_status: "cached", tools: [{ name: "open" }, { name: "save" }] },
  ], truncated: false, default_root_tools: ["hub/discover"], eligible_default_root_tools: [],
};

describe("profile editor model", () => {
  it("maps the original target-scoped wildcard and inherited root without mutating policy", () => {
    const sources = profileToolSources(profile, catalog, [{ id: "alpha", name: "Сервер A", targets: ["mcp:shell:alpha:files"] }]);
    expect(sources[0]).toMatchObject({ allowed: "partial", root: "partial" });
    expect(sources[0].tools).toEqual([{ name: "discover", allowed: true, root: true }, { name: "search", allowed: false, root: false }]);
    expect(sources[1]).toMatchObject({ machineId: "alpha", machineName: "Сервер A", online: false, allowed: "all" });
    expect(sources[1].tools.every((tool) => tool.allowed)).toBe(true);
    expect(profile.root_tools).toBeNull();
  });

  it("requires both the target and the tool grant", () => {
    const sources = profileToolSources({ ...profile, allowed_targets: [] }, catalog);
    expect(sources.every((source) => source.allowed === "none" && source.tools.every((tool) => !tool.allowed))).toBe(true);
  });

  it("distinguishes unsupported root, inherited root, and an explicitly empty root", () => {
    expect(profileRootChips({ ...profile, root_tools: undefined }, catalog)).toEqual([]);
    expect(profileRootChips(profile, catalog)).toEqual([{ key: "hub/discover", label: "discover", allowed: true }]);
    expect(profileRootChips({ ...profile, root_tools: [] }, catalog)).toEqual([]);
    expect(newProfile(false)).not.toHaveProperty("root_tools");
    expect(newProfile(true).root_tools).toBeNull();
    expect(newProfile(true).external_workspace_refs).toEqual([]);
  });

  it("expands root wildcards and retains unavailable tools without granting access", () => {
    const chips = profileRootChips({ ...profile, allowed_targets: [], root_tools: ["mcp:shell:alpha:files/*", "mcp:shell:alpha:files/open", "mcp:old/*"] }, catalog);
    expect(chips).toEqual([
      { key: "mcp:shell:alpha:files/open", label: "open", allowed: false },
      { key: "mcp:shell:alpha:files/save", label: "save", allowed: false },
      { key: "mcp:old/*", label: "mcp:old/*", allowed: null },
    ]);
  });

  it("copies every restriction into a unique custom profile without sharing nested objects", () => {
    const source = { ...profile, id: "owner-superuser", target_group: { future: "opaque" }, target_folders: [{ read: ["/srv"] }], inspect_all_files: false };
    const copy = copyProfile(source, ["owner-superuser-copy", "owner-superuser-copy-2"]);
    expect(copy).toEqual({ ...source, id: "owner-superuser-copy-3", name: "Операционный · копия", version: 0, updated_at: null });
    expect(copy.tool_rules).not.toBe(source.tool_rules);
    expect(copy.target_folders).not.toBe(source.target_folders);
    expect(copy).not.toHaveProperty("write_roots");
    expect(isReadyProfile(copy.id)).toBe(false);
    expect(isReadyProfile(source.id)).toBe(true);
  });

  it("enables ACLs explicitly and removes both only when the user disables them", () => {
    expect(setFolderAclEnabled(profile, true)).toMatchObject({ read_roots: ["/srv"], write_roots: [] });
    const disabled = setFolderAclEnabled(profile, false);
    expect(disabled).not.toHaveProperty("read_roots");
    expect(disabled).not.toHaveProperty("write_roots");
    expect(disabled.tool_rules).toEqual(profile.tool_rules);
    expect(profile.read_roots).toEqual(["/srv"]);
  });
});
