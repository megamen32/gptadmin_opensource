import { useState } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import App from "./App";

vi.mock("./JobsScreen", () => ({ default: function JobsScreenFixture() {
  // Match the real screen's mount-time deep-link snapshot. A rerender alone
  // must not make the test pass: a new hash needs a fresh selected task.
  const [hash] = useState(() => window.location.hash);
  return <h1>Задачи {hash}</h1>;
} }));

const initialWidth = window.innerWidth;

beforeEach(() => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async () => new Response(JSON.stringify({ detail: "Нет связи в тесте" }), { status: 503 }));
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  Object.defineProperty(window, "innerWidth", { configurable: true, value: initialWidth });
  window.history.replaceState(null, "", "#instructions");
});

describe("Stage 3 shell navigation", () => {
  it.each(["", "#unknown"])('opens the new overview as the start screen for "%s"', async (hash) => {
    window.history.replaceState(null, "", hash || window.location.pathname);
    render(<App />);
    expect(screen.getByRole("heading", { name: "Обзор" })).toBeInTheDocument();
    expect(screen.getByRole("region", { name: "Главное" })).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Обзор" })).toHaveAttribute("aria-current", "page");
    await screen.findByRole("alert");
  });

  it("keeps every journal screen accessible without an administrator toggle", () => {
    window.history.replaceState(null, "", "#jobs");
    render(<App />);
    const journal = within(screen.getByRole("navigation", { name: "Журнал: подразделы" }));
    expect(journal.getAllByRole("link")).toHaveLength(9);
    for (const [label, hash] of [["Таймлайн", "#activity"], ["Команды", "#calls"], ["Запросы", "#requests"], ["Консоль", "#console"], ["Задачи", "#jobs"], ["Аудит", "#audit"], ["Ручной запуск", "#tools"], ["Изменения доступа", "#operations"], ["Технические данные", "#raw"]]) {
      expect(journal.getByRole("link", { name: label })).toHaveAttribute("href", hash);
    }
    expect(screen.getByRole("link", { name: "Журнал" })).toHaveAttribute("aria-current", "page");
  });

  it("places legacy infrastructure in Settings and retains the original hashes", async () => {
    window.history.replaceState(null, "", "#agents-legacy");
    render(<App />);
    expect(screen.getByRole("link", { name: "Настройки" })).toHaveAttribute("aria-current", "page");
    expect(screen.getByRole("link", { name: "Машины и MCP" })).not.toHaveAttribute("aria-current");
    const settings = within(screen.getByRole("navigation", { name: "Настройки: подразделы" }));
    for (const [label, hash] of [["Системные настройки", "#capabilities"], ["Инструкции", "#instructions"], ["Автоматизация", "#webhooks"], ["Токены и доступ", "#client-tools"], ["Серверы: диагностика", "#agents-legacy"], ["Сервисы MCP", "#mcpmanage"], ["Ресурсы MCP", "#resources"], ["Резервирование", "#failover"], ["Proxy-маршрут", "#proxyroute"], ["Версии и обновление", "#system"]]) {
      expect(settings.getByRole("link", { name: label })).toHaveAttribute("href", hash);
    }
    expect(await screen.findByRole("heading", { name: "Серверы" })).toBeInTheDocument();
  });

  it("accepts the settings alias without discarding its hash parameters", async () => {
    window.history.replaceState(null, "", "#settings?section=security");
    render(<App />);
    expect(window.location.hash).toBe("#settings?section=security");
    expect(screen.getByRole("link", { name: "Настройки" })).toHaveAttribute("aria-current", "page");
    expect(screen.getByRole("link", { name: "Системные настройки" })).toHaveAttribute("aria-current", "page");
    expect(await screen.findByRole("heading", { name: "Виртуальные MCP" })).toBeInTheDocument();
    await screen.findByText("Нет связи в тесте");
  });

  it("retains the old versions and update control under Settings", async () => {
    window.history.replaceState(null, "", "#system");
    render(<App />);
    expect(screen.getByRole("link", { name: "Настройки" })).toHaveAttribute("aria-current", "page");
    expect(screen.getByRole("link", { name: "Версии и обновление" })).toHaveAttribute("aria-current", "page");
    await userEvent.click(screen.getByText("Техническая информация", { selector: "summary" }));
    expect(screen.getByRole("button", { name: "Обновить этот узел" })).toBeInTheDocument();
    expect(vi.mocked(fetch).mock.calls.every(([, options]) => options?.method !== "POST")).toBe(true);
  });

  it("reopens a task when only the old hash's query changes and supports back navigation", () => {
    window.history.replaceState(null, "", "#jobs?server_id=shell%3Aalpha&job_id=one");
    render(<App />);
    expect(screen.getByRole("heading")).toHaveTextContent("job_id=one");
    act(() => {
      window.history.pushState(null, "", "#jobs?server_id=shell%3Abeta&job_id=two");
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });
    expect(screen.getByRole("heading")).toHaveTextContent("job_id=two");
    act(() => {
      window.history.replaceState(null, "", "#jobs?server_id=shell%3Aalpha&job_id=one");
      window.dispatchEvent(new PopStateEvent("popstate"));
    });
    expect(screen.getByRole("heading")).toHaveTextContent("job_id=one");
  });

  it("traps the 390px drawer focus, closes with Escape, and restores normal scrolling", async () => {
    Object.defineProperty(window, "innerWidth", { configurable: true, value: 390 });
    window.history.replaceState(null, "", "#jobs");
    render(<App />);
    // jsdom does not apply viewport media queries; exercise the drawer's
    // keyboard behavior through the mobile control regardless of CSS visibility.
    const trigger = screen.getByRole("button", { name: "Открыть меню", hidden: true });
    const user = userEvent.setup();
    await user.click(trigger);
    const drawer = screen.getByRole("dialog", { name: "Навигация" });
    const current = within(drawer).getByRole("link", { name: "Журнал" });
    expect(current).toHaveFocus();
    expect(screen.getByRole("main")).toHaveAttribute("inert");
    expect(document.body.style.overflow).toBe("hidden");
    const first = within(drawer).getByLabelText("Закрыть панель навигации");
    first.focus();
    await user.tab({ shift: true });
    expect(within(drawer).getByText("Дополнительно", { exact: true })).toHaveFocus();
    await user.keyboard("{Escape}");
    expect(screen.queryByRole("dialog", { name: "Навигация" })).not.toBeInTheDocument();
    expect(trigger).toHaveFocus();
    expect(trigger).toHaveAttribute("aria-expanded", "false");
    expect(screen.getByRole("main")).not.toHaveAttribute("inert");
    expect(document.body.style.overflow).toBe("");
  });

  it("closes the drawer when resizing back to a desktop layout", async () => {
    Object.defineProperty(window, "innerWidth", { configurable: true, value: 390 });
    window.history.replaceState(null, "", "#jobs");
    render(<App />);
    await userEvent.click(screen.getByRole("button", { name: "Открыть меню", hidden: true }));
    Object.defineProperty(window, "innerWidth", { configurable: true, value: 1200 });
    fireEvent.resize(window);
    expect(screen.queryByRole("dialog", { name: "Навигация" })).not.toBeInTheDocument();
    expect(screen.getByRole("main")).not.toHaveAttribute("inert");
    expect(document.body.style.overflow).toBe("");
  });
});
