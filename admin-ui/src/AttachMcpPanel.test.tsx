import { afterEach, expect, it, vi } from "vitest";
import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import AttachMcpPanel from "./AttachMcpPanel";

const local = { target: "shell:fixture-local", name: "Fixture Local", local: true, reachable: true, state: "online" };
const peer = { target: "shell:fixture-peer", name: "Fixture Peer", local: false, reachable: true, state: "online" };
const offline = { target: "shell:fixture-offline", name: "Fixture Offline", local: false, reachable: false, state: "stale" };
type Payload = { action: string; target: string; [key: string]: unknown };

const json = (body: object, status = 200) => Response.json(body, { status });
const submit = () => userEvent.click(screen.getByRole("button", { name: "Проверить и подключить" }));
const confirm = () => userEvent.click(screen.getByRole("button", { name: "Подтвердить" }));

function api(handle: (req: Payload) => Response, machines = [local, peer, offline]) {
  const calls: Payload[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_input, options) => {
    const request = JSON.parse(String(options?.body)) as Payload;
    calls.push(request);
    return request.action === "attach_targets" ? json({ machines }) : handle(request);
  });
  return calls;
}

afterEach(() => { cleanup(); vi.restoreAllMocks(); });

it("defaults to the current reachable machine or local, disables stale machines and requires a target", async () => {
  api(() => { throw new Error("must not submit"); });
  const rendered = render(<AttachMcpPanel current={peer.target} />);
  const current = await screen.findByRole("checkbox", { name: /Fixture Peer/ });
  expect(current).toBeChecked();
  expect(screen.getByRole("checkbox", { name: /Fixture Local/ })).not.toBeChecked();
  expect(screen.getByRole("checkbox", { name: /Fixture Offline/ })).toBeDisabled();
  await userEvent.click(current);
  expect(screen.getByRole("button", { name: "Проверить и подключить" })).toBeDisabled();
  rendered.unmount();
  render(<AttachMcpPanel current={offline.target} />);
  expect(await screen.findByRole("checkbox", { name: /Fixture Local/ })).toBeChecked();
});

it("protects bearer and custom secrets through confirmation and partial failure, and retries only the failed machine", async () => {
  let peerAttempts = 0;
  const calls = api((request) => {
    if (request.action === "upsert" && request.target === peer.target && peerAttempts++ === 0) return json({ detail: "echo: test-bearer-7720 and cust-secret-7720" }, 502);
    if (request.action === "upsert") return json({ response: { ref: request.ref, protocol_health: "ready" } });
    return json({ response: { servers: [{ ref: "fixture", health: { protocol: { state: "ready" } } }] } });
  });
  const user = userEvent.setup();
  render(<AttachMcpPanel current={null} />);
  await user.click(await screen.findByRole("checkbox", { name: /Fixture Peer/ }));
  await user.type(screen.getByLabelText("Ref"), "fixture");
  await user.type(screen.getByLabelText("URL", { exact: true }), "https://example.test/mcp");
  await user.selectOptions(screen.getByLabelText("Авторизация"), "bearer");
  const token = screen.getByLabelText("Bearer-токен");
  const eye = screen.getByRole("button", { name: "Показывать Bearer-токен" });
  expect(token).toHaveAttribute("type", "password");
  await user.type(token, "test-bearer-7720");
  await user.tab();
  expect(eye).toHaveFocus();
  await user.keyboard(" ");
  expect(eye).toHaveAttribute("aria-pressed", "true");
  expect(token).toHaveAttribute("type", "text");
  expect(token).toHaveValue("test-bearer-7720");
  await user.click(screen.getByRole("button", { name: "Добавить заголовок" }));
  await user.type(screen.getByLabelText("Имя заголовка 1"), "Authorization");
  await submit();
  expect(screen.getByRole("alert")).toHaveTextContent("Не совмещайте Authorization с Bearer или OAuth2");
  await user.click(screen.getByRole("button", { name: "Удалить заголовок 1" }));
  await user.click(screen.getByRole("button", { name: "Добавить заголовок" }));
  await user.type(screen.getByLabelText("Имя заголовка 1"), "X-Custom");
  await user.click(screen.getByLabelText("Секретное значение 1"));
  const secret = screen.getByLabelText("Значение заголовка 1");
  expect(secret).toHaveAttribute("type", "password");
  await user.type(secret, "cust-secret-7720");
  await submit();
  expect(screen.getByText(/Fixture Local, Fixture Peer/)).toBeVisible();
  expect(screen.queryByDisplayValue("test-bearer-7720")).not.toBeInTheDocument();
  expect(screen.queryByDisplayValue("cust-secret-7720")).not.toBeInTheDocument();
  await confirm();

  const results = await screen.findByRole("list", { name: "Результаты подключения" });
  expect(within(results).getByText("Fixture Local").parentElement).toHaveTextContent("Применено");
  expect(within(results).getByText("Fixture Peer").parentElement).toHaveTextContent("Ошибка");
  expect(results).not.toHaveTextContent(/test-bearer|cust-secret/);
  expect(screen.getByLabelText("Bearer-токен")).toHaveAttribute("type", "password");
  expect(screen.getByLabelText("Bearer-токен")).toHaveValue("");
  expect(screen.getByLabelText("Значение заголовка 1")).toHaveValue("");
  await user.type(screen.getByLabelText("Bearer-токен"), "test-bearer-7720");
  await user.type(screen.getByLabelText("Значение заголовка 1"), "cust-secret-7720");
  await user.click(screen.getByRole("button", { name: "Повторить только ошибки" }));
  expect(screen.getByText(/к: Fixture Peer/)).toBeVisible();
  await confirm();
  expect(calls.filter(({ action }) => action === "upsert").map(({ target }) => target)).toEqual([local.target, peer.target, peer.target]);
  expect(screen.queryByLabelText("Bearer-токен")).not.toBeInTheDocument();
});

it("sends literal stdio argument boundaries without remote settings", async () => {
  const calls = api((request) => json({ response: { ref: request.ref, protocol_health: "ready" } }));
  render(<AttachMcpPanel current={null} />);
  await screen.findByRole("checkbox", { name: /Fixture Local/ });
  await userEvent.type(screen.getByLabelText("Ref"), "stdio-test");
  await userEvent.selectOptions(screen.getByLabelText("Источник"), "stdio");
  expect(screen.queryByLabelText("Авторизация")).not.toBeInTheDocument();
  await userEvent.type(screen.getByLabelText("Исполняемый файл"), "/bin/fixture");
  await userEvent.click(screen.getByRole("button", { name: "Добавить аргумент" }));
  await userEvent.type(screen.getByLabelText("Аргумент 1"), "a b;$literal");
  await userEvent.click(screen.getByRole("button", { name: "Добавить аргумент" }));
  await submit();
  await confirm();
  expect(calls[1]).toEqual({ action: "upsert", target: local.target, name: "", ref: "stdio-test", command: "/bin/fixture", args: ["a b;$literal", ""] });
});

it("starts native OAuth, renders its link and refreshes the existing authorization state", async () => {
  let authorized = false;
  const calls = api((req) => {
    if (req.action === "upsert") return json({ response: { ref: req.ref, protocol_health: "unchecked" } });
    if (req.action === "oauth_start") return json({ response: { authorization_url: "https://example.test/authorize" } });
    if (req.action === "list") return json({ response: { servers: [{ ref: "oauth-test" }] } });
    return json({ response: { state: authorized ? "authorized" : "pending" } });
  });
  render(<AttachMcpPanel current={null} />);
  await screen.findByRole("checkbox", { name: /Fixture Local/ });
  await userEvent.type(screen.getByLabelText("Ref"), "oauth-test");
  await userEvent.type(screen.getByLabelText("URL", { exact: true }), "https://example.test/mcp");
  expect(screen.getByLabelText("Авторизация")).toHaveValue("none");
  await userEvent.selectOptions(screen.getByLabelText("Авторизация"), "oauth");
  await submit();
  await confirm();
  expect(await screen.findByRole("link", { name: "Авторизовать OAuth" })).toHaveAttribute("href", "https://example.test/authorize");
  expect(await screen.findByText(/Ожидает OAuth/)).toBeVisible();
  expect(calls.map(({ action }) => action).slice(1)).toEqual(["upsert", "oauth_start", "oauth_state"]);
  authorized = true;
  await userEvent.click(screen.getByRole("button", { name: "Обновить состояние" }));
  expect(await screen.findByText(/OAuth: авторизован/)).toBeVisible();
  expect(screen.queryByRole("link", { name: "Авторизовать OAuth" })).not.toBeInTheDocument();
});
