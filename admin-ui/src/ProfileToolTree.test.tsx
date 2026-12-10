import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ProfileToolTree, type ToolSource } from "./ProfileToolTree";
import { machineSources } from "./profileToolTreeModel";

const sources: ToolSource[] = [
  { target: "hub", online: true, tools: [{ name: "discover", allowed: true, root: true }, { name: "search", allowed: false, root: false }], allowed: "partial", root: "partial" },
  { target: "mcp:shell:host:browser", online: false, tools: [{ name: "open", allowed: true, root: false }], allowed: "all", root: "none" },
];
afterEach(cleanup);

describe("profile tool tree", () => {
  it("shows partial state and sends independent source and root actions", () => {
    const onSource = vi.fn();
    const onTool = vi.fn();
    render(<ProfileToolTree sources={sources} onSource={onSource} onTool={onTool} />);
    const access = screen.getByRole("checkbox", { name: "Доступ: hub" }) as HTMLInputElement;
    const root = screen.getByRole("checkbox", { name: "В корне: hub" }) as HTMLInputElement;
    expect(access.indeterminate).toBe(true);
    expect(root.indeterminate).toBe(true);
    expect(access).toHaveAttribute("aria-checked", "mixed");
    expect(root).toHaveAttribute("aria-checked", "mixed");
    fireEvent.click(access);
    fireEvent.click(root);
    expect(onSource).toHaveBeenCalledWith("hub", "allowed", true);
    expect(onSource).toHaveBeenCalledWith("hub", "root", true);
    fireEvent.click(screen.getByRole("checkbox", { name: "В корне: hub/search" }));
    expect(onTool).toHaveBeenCalledWith("hub", "search", "root", true);
  });

  it("shows offline last-known data and filters without selecting hidden tools", () => {
    render(<ProfileToolTree sources={sources} onSource={vi.fn()} onTool={vi.fn()} />);
    fireEvent.click(screen.getByRole("button", { name: "Развернуть машину host" }));
    expect(screen.getByText("Не в сети · последние известные инструменты")).toBeInTheDocument();
    fireEvent.change(screen.getByRole("searchbox", { name: "Поиск инструментов" }), { target: { value: "search" } });
    expect(screen.getByText("search")).toBeInTheDocument();
    expect(screen.queryByText("discover")).not.toBeInTheDocument();
    expect(screen.queryByText("mcp:shell:host:browser")).not.toBeInTheDocument();
    expect(within(screen.getByRole("group", { name: "hub" })).getByRole("checkbox", { name: "Доступ: hub" })).toBeInTheDocument();
    expect(screen.getByText(/Выбор источника действует на все инструменты, включая скрытые поиском/)).toBeInTheDocument();
    fireEvent.change(screen.getByRole("searchbox", { name: "Поиск инструментов" }), { target: { value: "not-found" } });
    expect(screen.getByText("Ничего не найдено")).toBeInTheDocument();
  });

  it("does not claim an empty offline cache contains last-known tools", () => {
    render(<ProfileToolTree sources={[{ target: "shell:lost", online: false, tools: [], allowed: "none", root: "none" }]} onSource={vi.fn()} onTool={vi.fn()} />);
    expect(screen.getByText("Не в сети · нет сохранённых инструментов")).toBeInTheDocument();
  });

  it("summarizes all machine sources and changes the complete group even under search", () => {
    const machineCatalog: ToolSource[] = Array.from({ length: 8 }, (_, index) => ({ target: `mcp:shell:host:app-${index}`, online: true, allowed: index === 0 ? "all" : "none", root: "none", tools: [{ name: `read-${index}`, allowed: index === 0, root: false }] }));
    const onMachine = vi.fn((machineId: string) => machineSources(machineCatalog, machineId));
    render(<ProfileToolTree sources={machineCatalog} onSource={vi.fn()} onTool={vi.fn()} onMachine={onMachine} />);
    const machine = screen.getByRole("checkbox", { name: "Доступ к машине: host" }) as HTMLInputElement;
    expect(machine).toHaveAttribute("aria-checked", "mixed");
    expect(machine.indeterminate).toBe(true);
    expect(screen.getByRole("img", { name: "8 источников, разрешено 1" })).toBeInTheDocument();
    fireEvent.change(screen.getByRole("searchbox", { name: "Поиск инструментов" }), { target: { value: "read-7" } });
    expect(screen.getByRole("group", { name: "mcp:shell:host:app-7" })).toBeInTheDocument();
    expect(screen.queryByRole("group", { name: "mcp:shell:host:app-0" })).not.toBeInTheDocument();
    expect(screen.getByRole("img", { name: "8 источников, разрешено 1" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("checkbox", { name: "Доступ к машине: host" }));
    expect(onMachine).toHaveBeenCalledWith("host", true);
    expect(onMachine.mock.results[0].value).toHaveLength(8);
  });

  it("shows six sources per machine at a time and reveals the next six", () => {
    const machineCatalog: ToolSource[] = Array.from({ length: 14 }, (_, index) => ({ target: `mcp:shell:host:app-${index}`, online: true, allowed: "none", root: "none", tools: [] }));
    render(<ProfileToolTree sources={machineCatalog} onSource={vi.fn()} onTool={vi.fn()} onMachine={vi.fn()} />);
    expect(screen.getAllByRole("group", { name: /^mcp:shell:host:/ })).toHaveLength(6);
    fireEvent.click(screen.getByRole("button", { name: "Показать ещё 6" }));
    expect(screen.getAllByRole("group", { name: /^mcp:shell:host:/ })).toHaveLength(12);
    fireEvent.click(screen.getByRole("button", { name: "Показать ещё 2" }));
    expect(screen.getAllByRole("group", { name: /^mcp:shell:host:/ })).toHaveLength(14);
    expect(screen.queryByRole("button", { name: /Показать ещё/ })).not.toBeInTheDocument();
  });

  it("filters allowed and root sources and hides unsupported root controls", () => {
    const catalog: ToolSource[] = [
      ...sources,
      { target: "mcp:shell:host:denied", online: true, allowed: "none", root: "all", tools: [] },
    ];
    const { rerender } = render(<ProfileToolTree sources={catalog} onSource={vi.fn()} onTool={vi.fn()} />);
    fireEvent.click(screen.getByRole("button", { name: "Разрешено" }));
    expect(screen.getByRole("group", { name: "hub" })).toBeInTheDocument();
    expect(screen.getByRole("group", { name: "mcp:shell:host:browser" })).toBeInTheDocument();
    expect(screen.queryByRole("group", { name: "mcp:shell:host:denied" })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Наверху" }));
    expect(screen.getByRole("group", { name: "hub" })).toBeInTheDocument();
    expect(screen.queryByRole("group", { name: "mcp:shell:host:browser" })).not.toBeInTheDocument();
    rerender(<ProfileToolTree sources={catalog} onSource={vi.fn()} onTool={vi.fn()} rootSupported={false} />);
    expect(screen.queryByRole("button", { name: "Наверху" })).not.toBeInTheDocument();
    expect(screen.queryByRole("checkbox", { name: /^В корне:/ })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Все" })).toHaveAttribute("aria-pressed", "true");
    expect(screen.getByRole("checkbox", { name: "Доступ: hub" })).toBeEnabled();
  });

  it("disables batch selection for an incomplete catalog while retaining exact source edits", () => {
    const onMachine = vi.fn();
    const { rerender } = render(<ProfileToolTree sources={[sources[1]]} onSource={vi.fn()} onTool={vi.fn()} onMachine={onMachine} catalogComplete={false} />);
    expect(screen.getByRole("checkbox", { name: "Доступ к машине: host" })).toBeDisabled();
    expect(screen.getByRole("checkbox", { name: "Доступ: mcp:shell:host:browser" })).toBeEnabled();
    expect(screen.getByText(/Каталог неполный/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("checkbox", { name: "Доступ к машине: host" }));
    expect(onMachine).not.toHaveBeenCalled();
    rerender(<ProfileToolTree sources={[sources[1]]} onSource={vi.fn()} onTool={vi.fn()} onMachine={onMachine} disabled />);
    for (const checkbox of screen.getAllByRole("checkbox")) expect(checkbox).toBeDisabled();
    expect(screen.getByRole("searchbox", { name: "Поиск инструментов" })).toBeEnabled();
  });
});
