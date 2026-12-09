import { describe, expect, it } from "vitest";
import { accessState, changeAccess, changeSelection, rootSelection, selectionState } from "./profileToolSelection";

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
