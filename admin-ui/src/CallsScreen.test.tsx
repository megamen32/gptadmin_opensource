import { afterEach, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import CallsScreen from "./CallsScreen";

const call = { id: "t1", at: Date.now(), machine: "alpha", target: "shell:alpha", tool: "shell_exec", state: "completed", request: "ls -la /srv", arguments: { cmd: "ls -la /srv" }, connection: "c1", connection_name: "Codex", session: "chat-one", exit_code: 0, duration_ms: 1500, answer_bytes: 2048, answer: "deleted" };
const broken = { ...call, id: "t2", machine: "beta", target: "shell:beta", state: "failed", request: "make test", exit_code: 2, connection_name: "Claude" };

function serve() {
  return vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const params = new URL(String(input), "https://example.test").searchParams;
    const page = params.get("id") ? { calls: [{ ...call, arguments: { cmd: "ls -la /srv\necho full" } }] }
      : params.get("cursor") ? { calls: [{ ...call, id: "t0", request: "uptime" }], next_cursor: "", machines: [{ machine: "alpha", problem: "" }] }
        : { calls: params.get("failed") ? [broken] : [call, broken], next_cursor: "older", machines: [{ machine: "alpha", problem: "", bytes: 1048576, limit_bytes: 262144000 }, { machine: "beta", problem: "" }, { machine: "gamma", problem: "offline" }] };
    return new Response(JSON.stringify(page), { status: 200 });
  });
}
afterEach(() => { cleanup(); vi.restoreAllMocks(); });

it("shows the command itself, who ran it and which machine did not answer", async () => {
  serve();
  render(<CallsScreen />);
  const row = await screen.findByRole("button", { name: /ls -la \/srv/ });
  expect(within(row).getByText(/Codex · чат chat-one · shell:alpha/)).toBeInTheDocument();
  expect(screen.getByRole("button", { name: /make test/ })).toHaveTextContent("код 2");
  expect(screen.getByText(/не на связи/)).toHaveTextContent("gamma");
  expect(screen.getByText(/1.0 МБ из 250.0 МБ/)).toBeInTheDocument();
});

it("opens the full request and narrows the list to one connection", async () => {
  const request = serve();
  const user = userEvent.setup();
  render(<CallsScreen />);
  await user.click(await screen.findByRole("button", { name: /ls -la \/srv/ }));
  const detail = screen.getByRole("complementary", { name: "Подробности вызова" });
  expect(await within(detail).findByText(/echo full/)).toBeInTheDocument();
  expect(within(detail).getByText(/текст уже удалён/)).toBeInTheDocument();
  await user.click(within(detail).getByRole("button", { name: "Только его вызовы" }));
  await waitFor(() => expect(request.mock.calls.some(([url]) => String(url).includes("connection=c1"))).toBe(true));
});

it("loads older calls and filters failures", async () => {
  const request = serve();
  const user = userEvent.setup();
  render(<CallsScreen />);
  await user.click(await screen.findByRole("button", { name: "Показать раньше" }));
  expect(await screen.findByRole("button", { name: /uptime/ })).toBeInTheDocument();
  expect(screen.getByRole("button", { name: /make test/ })).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Показать раньше" })).not.toBeInTheDocument();
  await user.click(screen.getByRole("checkbox", { name: "Только ошибки" }));
  await waitFor(() => expect(request.mock.calls.some(([url]) => String(url).includes("failed=1"))).toBe(true));
  await waitFor(() => expect(screen.queryByRole("button", { name: /ls -la/ })).not.toBeInTheDocument());
});

it("says why the journal cannot be read", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify({ detail: "unauthorized" }), { status: 401 }));
  render(<CallsScreen />);
  expect(await screen.findByRole("alert")).toHaveTextContent("unauthorized");
});
