import { describe, expect, it } from "vitest";
import { accessState, changeAccess, changeMachineAccess, changeSelection, rootSelection, selectionState } from "./profileToolSelection";

describe("scoped tool selection", () => {
  it("uses a source wildcard for the whole source, including future tools", () => {
    const selection = changeSelection(["hub/discover", "shell:b/other"], "hub", ["discover", "search"], null, true);
    expect(selection).toEqual(["shell:b/other", "hub/*"]);
    expect(selectionState(selection, "hub")).toBe("all");
  });
  it("turns a wildcard into explicit remaining leaves and reports partial", () => {
    const selection = changeSelection(["hub/*", "shell:b/x"], "hub", ["discover", "search"], "search", false);
    expect(selection).toEqual(["shell:b/x", "hub/discover"]);
    expect(selectionState(selection, "hub")).toBe("partial");
  });
  it("never changes unrelated sources or legacy names", () => {
    expect(changeSelection(["discover", "shell:b/*", "hub/search"], "hub", ["search"], null, false)).toEqual(["discover", "shell:b/*"]);
    expect(selectionState(["shell:offline/previous"], "shell:offline")).toBe("partial");
  });
  it("retains curated inherited defaults before applying an override", () => {
    expect(rootSelection(null, ["hub/discover"], ["hub/expose_service"])).toEqual(["hub/discover", "hub/expose_service"]);
    expect(rootSelection([], ["hub/discover"], ["hub/expose_service"])).toEqual([]);
  });
});

describe("profile access selection", () => {
  it("grants a source and future tools only to the exact target", () => {
    expect(changeAccess({ allowed_targets: ["hub"], allowed_tools: ["discover"] }, "mcp:shell:h:app", null, true)).toEqual({ allowed_targets: ["hub", "mcp:shell:h:app"], allowed_tools: ["discover", "mcp:shell:h:app/*"] });
    expect(accessState(["mcp:shell:h:app"], ["mcp:shell:h:app/*"], "mcp:shell:h:app", "future")).toBe(true);
    expect(accessState(["mcp:shell:h:app"], ["mcp:shell:h:app/*"], "mcp:shell:h:other", "future")).toBe(false);
  });
  it("changes partial selections without touching other sources or legacy grants", () => {
    expect(changeAccess({ allowed_targets: ["hub", "shell:a"], allowed_tools: ["discover", "hub/search", "shell:a/read"] }, "hub", "search", false)).toEqual({ allowed_targets: ["hub", "shell:a"], allowed_tools: ["discover", "shell:a/read"] });
    expect(accessState(["hub"], ["discover"], "hub", "discover")).toBe(true);
    expect(accessState([], ["*"], "hub", "discover")).toBe(false);
  });
  it("does not silently widen access when adding a target under legacy wildcard grants", () => {
    expect(() => changeAccess({ allowed_targets: [], allowed_tools: ["*"] }, "shell:a", "read", true)).toThrow();
    expect(() => changeAccess({ allowed_targets: [], allowed_tools: ["shell:a/write"] }, "shell:a", "read", true)).toThrow();
    expect(() => changeAccess({ allowed_targets: [], allowed_tools: ["shell:a/*"] }, "shell:a", "read", true)).toThrow();
    expect(() => changeAccess({ allowed_targets: ["shell:a"], allowed_tools: ["read"] }, "shell:a", "read", false)).toThrow();
    expect(() => changeAccess({ allowed_targets: ["shell:a"], allowed_tools: ["*"] }, "shell:a", null, false)).toThrow();
    expect(() => changeAccess({ allowed_targets: ["shell:a"], allowed_tools: ["read", "shell:a/*"] }, "shell:a", null, false, ["read"])).toThrow();
  });
});

describe("machine catalog selection", () => {
  it("grants each current source without inventing a future-machine pattern", () => {
    const sources = Array.from({ length: 8 }, (_, index) => ({ target: `mcp:shell:host:app-${index}`, tools: ["read"] }));
    const original = { allowed_targets: ["shell:other"], allowed_tools: ["shell:other/read"], root_tools: ["shell:other/read"] };
    const next = changeMachineAccess(original, sources, true);
    expect(next.allowed_targets).toEqual(["shell:other", ...sources.map((source) => source.target)]);
    expect(next.allowed_tools).toEqual(["shell:other/read", ...sources.map((source) => `${source.target}/*`)]);
    expect(next.root_tools).toEqual(original.root_tools);
    expect(accessState(next.allowed_targets, next.allowed_tools, sources[7].target, "future-tool")).toBe(true);
    expect(accessState(next.allowed_targets, next.allowed_tools, "mcp:shell:host:future-app", "read")).toBe(false);
    expect(original.allowed_targets).toEqual(["shell:other"]);
    expect(original.allowed_tools).toEqual(["shell:other/read"]);
  });

  it("removes only the full supplied catalog group, keeping unrelated grants", () => {
    const profile = { allowed_targets: ["shell:host", "mcp:shell:host:browser", "shell:other"], allowed_tools: ["shell:host/*", "mcp:shell:host:browser/open", "shell:other/*"] };
    const next = changeMachineAccess(profile, [{ target: "shell:host", tools: ["exec"] }, { target: "mcp:shell:host:browser", tools: ["open"] }], false);
    expect(next.allowed_tools).toEqual(["shell:other/*"]);
    expect(next.allowed_targets).toEqual(profile.allowed_targets);
  });

  it("keeps the original profile intact if a later source fails its legacy-grant safeguard", () => {
    const profile = { allowed_targets: ["shell:host", "mcp:shell:host:browser"], allowed_tools: ["shell:host/*", "mcp:shell:host:browser/*", "open"] };
    const before = structuredClone(profile);
    expect(() => changeMachineAccess(profile, [{ target: "shell:host", tools: ["exec"] }, { target: "mcp:shell:host:browser", tools: ["open"] }], false)).toThrow(/прежние общие разрешения/);
    expect(profile).toEqual(before);
  });
});
