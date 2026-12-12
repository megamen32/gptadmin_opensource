import { afterEach, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import JobsScreen from "./JobsScreen";

afterEach(() => {
  cleanup();
  window.history.replaceState(null, "", "#jobs");
  vi.restoreAllMocks();
});

function response(body: object) {
  return new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } });
}

it("opens the exact historical task linked from an offline node while listing history by its exact server id", async () => {
  const serverId = "shell:host-a";
  window.history.replaceState(null, "", `#jobs?server_id=${encodeURIComponent(serverId)}&job_id=historical-task-7`);
  const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const path = String(input);
    if (path.startsWith("/admin/api/jobs?")) {
      const query = new URL(path, "http://localhost").searchParams;
      expect(query.get("view")).toBe("compact");
      const id = query.get("task_id") || "newer-task-8";
      return response({ schema: "gptadmin.jobs/v2", tasks: [{ job_id: id, task_id: id, target: serverId, status: "completed", tool_name: "system_inspect", created_at: 1700000000, revision: 1, caller: {}, cancel: { supported: false, state: "not_requested" } }], total: 1, complete: true, coverage: { scope: "node_task_ledger", complete: true, active: { total: 0, complete: true }, queued: { total: 0, complete: true }, history: { total: 1, complete: true } } });
    }
    if (path === "/admin/api/tasks/historical-task-7") {
      return response({ resultType: "complete", taskId: "historical-task-7", status: "failed", error: { message: "historical result retained" } });
    }
    throw new Error(`Unexpected request ${path}`);
  });
  render(<JobsScreen />);

  expect(await screen.findByRole("heading", { name: "historical-task-7" })).toBeInTheDocument();
  expect(await screen.findByText(/historical result retained/)).toBeInTheDocument();
  expect(screen.getAllByText("shell:host-a", { selector: "code" }).length).toBeGreaterThan(0);
  expect(fetchMock.mock.calls.some(([path, init]) => String(path).startsWith("/admin/api/jobs?") && new URL(String(path), "http://localhost").searchParams.get("target") === serverId && init?.credentials === "same-origin")).toBe(true);
  expect(fetchMock).toHaveBeenCalledWith("/admin/api/tasks/historical-task-7", expect.objectContaining({ credentials: "same-origin" }));
});
