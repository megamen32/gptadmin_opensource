import { useState } from "react";
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";
import AccessLevelPicker from "./AccessLevelPicker";
import type { AccessLevel } from "./accessLevels";

afterEach(() => { cleanup(); vi.restoreAllMocks(); });

function ControlledPicker() {
  const [level, setLevel] = useState<AccessLevel>("owner");
  return <AccessLevelPicker value={level} onChange={setLevel} />;
}

it("uses native labelled radios with one keyboard selection", async () => {
  render(<ControlledPicker />);
  expect(screen.getByRole("radiogroup", { name: "Уровень доступа" })).toBeInTheDocument();
  expect(screen.getAllByRole("radio")).toHaveLength(4);
  await userEvent.tab();
  expect(screen.getByRole("radio", { name: "Владелец" })).toHaveFocus();
  await userEvent.keyboard("{ArrowRight}");
  expect(screen.getByRole("radio", { name: "Работник" })).toHaveFocus();
  expect(screen.getByRole("radio", { name: "Работник" })).toBeChecked();
  expect(screen.getByRole("radio", { name: "Владелец" })).not.toBeChecked();
});

it("cannot select a disabled owner option", async () => {
  const change = vi.fn();
  render(<AccessLevelPicker value="readonly" onChange={change} ownerAvailable={false} layout="rows" />);
  await userEvent.click(screen.getByRole("radio", { name: "Владелец" }));
  expect(change).not.toHaveBeenCalled();
  expect(screen.getByRole("radio", { name: "Владелец" })).toBeDisabled();
});

it("keeps separate picker instances in independent radio groups", () => {
  render(<><AccessLevelPicker value="owner" onChange={vi.fn()} /><AccessLevelPicker value="worker" onChange={vi.fn()} layout="rows" /></>);
  const owners = screen.getAllByRole("radio", { name: "Владелец" });
  expect((owners[0] as HTMLInputElement).name).not.toEqual((owners[1] as HTMLInputElement).name);
  expect(owners[0]).toBeChecked();
  expect(screen.getAllByRole("radio", { name: "Работник" })[1]).toBeChecked();
});
