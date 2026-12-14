import { afterEach, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import App from "./App";

afterEach(() => { cleanup(); vi.restoreAllMocks(); });

it("shows distinct capability choices without treating preferences as grants", async () => {
  window.history.replaceState(null, "", "#capabilities");
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const url = String(input);
    if (url === "/admin/api/settings") return Response.json({ settings: { stale_mcp_retention_days: 30, preferred_slots: {} }, revision: 1, schema: { settings: [] } });
    if (url.includes("virtual-mcps")) return Response.json({ virtual_mcps: [] });
    if (url.includes("history")) return Response.json({ history: [] });
    if (url.includes("registry-maintenance")) return Response.json({ candidates: [], tombstones: [] });
    return Response.json({});
  });
  render(<App />);
  await screen.findByText("Возможности");
  for (const name of ["Browser Use", "Computer Use", "Secrets", "Memory", "Cloud OS", "GPT-Approval для macOS", "iPhone MCP"]) expect(screen.getByText(name)).toBeTruthy();
  expect(screen.getByText(/не предоставляют доступ/i)).toBeTruthy();
});
