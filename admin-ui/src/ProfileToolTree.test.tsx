import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ProfileToolTree, type ToolSource } from "./ProfileToolTree";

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
    fireEvent.click(access);
    fireEvent.click(root);
    expect(onSource).toHaveBeenCalledWith("hub", "allowed", true);
    expect(onSource).toHaveBeenCalledWith("hub", "root", true);
    fireEvent.click(screen.getByRole("checkbox", { name: "В корне: hub/search" }));
    expect(onTool).toHaveBeenCalledWith("hub", "search", "root", true);
  });

  it("shows offline last-known data and filters without selecting hidden tools", () => {
    render(<ProfileToolTree sources={sources} onSource={vi.fn()} onTool={vi.fn()} />);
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
});
