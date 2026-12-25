import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";
import ConnectionPublishing from "./ConnectionPublishing";

afterEach(() => { cleanup(); vi.restoreAllMocks(); });
const answer = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

it("turns link publishing off for one connection and reports the stored state", async () => {
  const send = vi.spyOn(globalThis, "fetch").mockResolvedValue(answer({ ok: true, disabled_tools: ["expose_service"] }));
  const saved = vi.fn();
  const view = render(<ConnectionPublishing id="app/one" disabledTools={[]} disabled={false} onSaved={saved} />);
  const box = screen.getByRole("checkbox", { name: "Может публиковать ссылки" });
  expect(box).toBeChecked();
  await userEvent.click(box);
  expect(send.mock.calls[0][0]).toBe("/admin/api/client-tools/app%2Fone");
  expect(send.mock.calls[0][1]).toMatchObject({ method: "PUT", body: JSON.stringify({ tool: "expose_service", enabled: false }) });
  expect(saved).toHaveBeenCalledWith(["expose_service"]);
  view.rerender(<ConnectionPublishing id="app/one" disabledTools={["expose_service"]} disabled={false} onSaved={saved} />);
  expect(screen.getByRole("checkbox", { name: "Может публиковать ссылки" })).not.toBeChecked();
});

it("keeps the old state when the server refuses", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(answer({ detail: "no" }, 409));
  const saved = vi.fn();
  render(<ConnectionPublishing id="one" disabledTools={[]} disabled={false} onSaved={saved} />);
  await userEvent.click(screen.getByRole("checkbox", { name: "Может публиковать ссылки" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("не сохранено");
  expect(saved).not.toHaveBeenCalled();
  expect(screen.getByRole("checkbox", { name: "Может публиковать ссылки" })).toBeChecked();
});
