import { act, cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, getAccessProfile, issueMcpToken, putAccessProfile, type AccessProfile, type TokenResponse } from "./api";
import NewConnectionSheet, { type NewConnectionSheetProps } from "./NewConnectionSheet";

vi.mock("./api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./api")>();
  return { ...actual, issueMcpToken: vi.fn(), putAccessProfile: vi.fn(), getAccessProfile: vi.fn() };
});

const profile = (id: string, access_mode: "full" | "readonly" = "full"): AccessProfile => ({
  id, name: id === "my-profile" ? "Только мой сервер" : id, access_mode,
  allowed_targets: ["*"], allowed_tools: ["*"], external_workspace_refs: [], version: 1, updated_at: null,
});
const readonlyProfile = profile("preset-readonly", "readonly");
const customProfile = profile("my-profile", "readonly");
const token: TokenResponse = { token_id: "issued-test-token", access_token: "test-only-bearer", client_id: "workstation", access_mode: "readonly", mcp_url: "https://hub.example.test/mcp" };

beforeEach(() => {
  vi.resetAllMocks();
  vi.mocked(issueMcpToken).mockResolvedValue(token);
  vi.mocked(putAccessProfile).mockImplementation(async (value) => ({ value: { ...value, version: 1 }, etag: '"1"' }));
});
afterEach(() => { cleanup(); vi.restoreAllMocks(); });

function renderSheet(changes: Partial<NewConnectionSheetProps> = {}) {
  const props: NewConnectionSheetProps = { profiles: [profile("owner-superuser"), readonlyProfile, customProfile], onClose: vi.fn(), onIssued: vi.fn(), ...changes };
  return { ...render(<NewConnectionSheet {...props} />), props };
}

describe("NewConnectionSheet", () => {
  it("issues only after the explicit click and displays the actual returned token and config", async () => {
    const user = userEvent.setup();
    const copy = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue();
    const persist = vi.spyOn(Storage.prototype, "setItem");
    const { props } = renderSheet();
    expect(screen.getByRole("dialog", { name: "Выдать доступ" })).toBeInTheDocument();
    expect(screen.getByRole("radio", { name: "Только чтение" })).toBeChecked();
    expect(issueMcpToken).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: "Выдать токен" })).toBeDisabled();

    await user.type(screen.getByRole("textbox", { name: "Идентификатор клиента" }), " workstation ");
    await user.click(screen.getByRole("button", { name: "Выдать токен" }));
    expect(issueMcpToken).toHaveBeenCalledExactlyOnceWith({ client_id: "workstation", ttl_days: 7, profile_id: "preset-readonly", access_mode: "readonly", role: "client" });
    expect(putAccessProfile).not.toHaveBeenCalled();
    expect(props.onIssued).toHaveBeenCalledExactlyOnceWith(token, readonlyProfile);
    expect(props.onClose).not.toHaveBeenCalled();
    expect(screen.getByRole("textbox", { name: "Токен подключения" })).toHaveValue(token.access_token);
    const configField = screen.getByRole("textbox", { name: "Конфигурация mcp.json" }) as HTMLTextAreaElement;
    expect(JSON.parse(configField.value)).toEqual({ mcpServers: { gptadmin: { type: "http", url: token.mcp_url, headers: { Authorization: `Bearer ${token.access_token}` } } } });
    expect(copy).not.toHaveBeenCalled();
    expect(persist).not.toHaveBeenCalled();
    await user.click(screen.getByRole("button", { name: "Скопировать mcp.json" }));
    expect(copy).toHaveBeenCalledExactlyOnceWith(configField.value);
    expect(screen.getByRole("status")).toHaveTextContent("Конфигурация скопирована.");
    expect(screen.queryByRole("button", { name: "Выдать токен" })).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Готово" }));
    expect(props.onClose).toHaveBeenCalledOnce();
  });

  it("creates a missing readonly preset with etag * before issuing with its exact mode", async () => {
    renderSheet({ profiles: [profile("owner-superuser")] });
    await userEvent.type(screen.getByRole("textbox", { name: "Идентификатор клиента" }), "workstation");
    await userEvent.click(screen.getByRole("button", { name: "Выдать токен" }));
    expect(putAccessProfile).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ id: "preset-readonly", allowed_targets: ["*"], allowed_tools: ["*"], access_mode: "readonly" }), "*");
    expect(vi.mocked(putAccessProfile).mock.invocationCallOrder[0]).toBeLessThan(vi.mocked(issueMcpToken).mock.invocationCallOrder[0]);
    expect(issueMcpToken).toHaveBeenCalledWith(expect.objectContaining({ role: "client", profile_id: "preset-readonly", access_mode: "readonly" }));
  });

  it("reads a concurrently created preset on creation conflict and then issues", async () => {
    vi.mocked(putAccessProfile).mockRejectedValueOnce(new ApiError(412, "Профиль уже существует"));
    vi.mocked(getAccessProfile).mockResolvedValueOnce({ value: readonlyProfile, etag: '"1"' });
    renderSheet({ profiles: [] });
    await userEvent.type(screen.getByRole("textbox", { name: "Идентификатор клиента" }), "workstation");
    await userEvent.click(screen.getByRole("button", { name: "Выдать токен" }));
    expect(getAccessProfile).toHaveBeenCalledExactlyOnceWith("preset-readonly");
    expect(issueMcpToken).toHaveBeenCalledOnce();
  });

  it("refuses an unsafe preset returned after a conflict", async () => {
    vi.mocked(putAccessProfile).mockRejectedValueOnce(new ApiError(409, "Конфликт"));
    vi.mocked(getAccessProfile).mockResolvedValueOnce({ value: profile("preset-readonly", "full"), etag: '"1"' });
    renderSheet({ profiles: [] });
    await userEvent.type(screen.getByRole("textbox", { name: "Идентификатор клиента" }), "workstation");
    await userEvent.click(screen.getByRole("button", { name: "Выдать токен" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("неверный режим доступа");
    expect(issueMcpToken).not.toHaveBeenCalled();
  });

  it("uses the custom profile mode and requires a profile selection", async () => {
    renderSheet();
    await userEvent.type(screen.getByRole("textbox", { name: "Идентификатор клиента" }), "workstation");
    await userEvent.click(screen.getByRole("radio", { name: "Свой" }));
    expect(screen.getByRole("button", { name: "Выдать токен" })).toBeDisabled();
    await userEvent.selectOptions(screen.getByRole("combobox", { name: "Свой профиль" }), "my-profile");
    await userEvent.click(screen.getByRole("button", { name: "Выдать токен" }));
    expect(issueMcpToken).toHaveBeenCalledExactlyOnceWith({ client_id: "workstation", ttl_days: 7, profile_id: "my-profile", access_mode: "readonly", role: "client" });
  });

  it("creates a worker preset from known targets without control targets", async () => {
    renderSheet({ knownTargets: ["hub", "control:registry", "shell:mac", "server:docs"] });
    await userEvent.type(screen.getByRole("textbox", { name: "Идентификатор клиента" }), "workstation");
    await userEvent.click(screen.getByRole("radio", { name: "Работник" }));
    await userEvent.click(screen.getByRole("button", { name: "Выдать токен" }));
    expect(putAccessProfile).toHaveBeenCalledWith(expect.objectContaining({ id: "preset-worker", allowed_targets: ["hub", "shell:mac", "server:docs"], access_mode: "full" }), "*");
    expect(issueMcpToken).toHaveBeenCalledWith(expect.objectContaining({ role: "client", profile_id: "preset-worker", access_mode: "full" }));
  });

  it("does not issue worker access without the target inventory", async () => {
    renderSheet();
    await userEvent.type(screen.getByRole("textbox", { name: "Идентификатор клиента" }), "workstation");
    await userEvent.click(screen.getByRole("radio", { name: "Работник" }));
    await userEvent.click(screen.getByRole("button", { name: "Выдать токен" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("нужен полный список целей");
    expect(issueMcpToken).not.toHaveBeenCalled();
    expect(putAccessProfile).not.toHaveBeenCalled();
  });

  it("blocks double submissions and keeps the modal open while issuing", async () => {
    let finish!: (value: TokenResponse) => void;
    vi.mocked(issueMcpToken).mockImplementationOnce(() => new Promise((resolve) => { finish = resolve; }));
    const { props } = renderSheet();
    await userEvent.type(screen.getByRole("textbox", { name: "Идентификатор клиента" }), "workstation");
    await userEvent.click(screen.getByRole("button", { name: "Выдать токен" }));
    expect(screen.getByRole("button", { name: "Выдаём…" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Отмена" })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Выдаём…" }));
    expect(issueMcpToken).toHaveBeenCalledOnce();
    expect(props.onClose).not.toHaveBeenCalled();
    await act(async () => { finish(token); });
    expect(screen.getByRole("textbox", { name: "Токен подключения" })).toHaveValue(token.access_token);
  });

  it("permits an explicit retry after a definite 403 rejection", async () => {
    vi.mocked(issueMcpToken).mockRejectedValueOnce(new ApiError(403, "Ошибка выпуска"));
    renderSheet();
    await userEvent.type(screen.getByRole("textbox", { name: "Идентификатор клиента" }), "workstation");
    await userEvent.click(screen.getByRole("button", { name: "Выдать токен" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Ошибка выпуска");
    expect(screen.queryByRole("textbox", { name: "Токен подключения" })).not.toBeInTheDocument();
    expect(issueMcpToken).toHaveBeenCalledOnce();
    await userEvent.click(screen.getByRole("button", { name: "Выдать токен" }));
    expect(issueMcpToken).toHaveBeenCalledTimes(2);
    expect(screen.getByRole("textbox", { name: "Токен подключения" })).toHaveValue(token.access_token);
  });

  it.each([
    ["network", new Error("Failed to fetch")],
    ["503", new ApiError(503, "Unavailable")],
    ["408", new ApiError(408, "Timed out")],
  ])("prevents repeated issuance when the token outcome is unknown after %s", async (_kind, failure) => {
    vi.mocked(issueMcpToken).mockRejectedValueOnce(failure);
    const onUnknown = vi.fn();
    const { props } = renderSheet({ onUnknown });
    await userEvent.type(screen.getByRole("textbox", { name: "Идентификатор клиента" }), "workstation");
    await userEvent.click(screen.getByRole("button", { name: "Выдать токен" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Результат выдачи токена неизвестен. Закройте окно и обновите подключения.");
    expect(onUnknown).toHaveBeenCalledOnce();
    expect(props.onIssued).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: "Выдать токен" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Отмена" })).toBeEnabled();
    expect(screen.getByRole("button", { name: "Закрыть" })).toBeEnabled();
    await userEvent.click(screen.getByRole("button", { name: "Выдать токен" }));
    expect(issueMcpToken).toHaveBeenCalledOnce();
    await userEvent.click(screen.getByRole("button", { name: "Отмена" }));
    expect(props.onClose).toHaveBeenCalledOnce();
  });

  it("permits retry if profile preparation failed before the token POST", async () => {
    vi.mocked(putAccessProfile).mockRejectedValueOnce(new ApiError(503, "Профили недоступны"));
    const onUnknown = vi.fn();
    renderSheet({ profiles: [], onUnknown });
    await userEvent.type(screen.getByRole("textbox", { name: "Идентификатор клиента" }), "workstation");
    await userEvent.click(screen.getByRole("button", { name: "Выдать токен" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Профили недоступны");
    expect(issueMcpToken).not.toHaveBeenCalled();
    expect(onUnknown).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: "Выдать токен" })).toBeEnabled();
    await userEvent.click(screen.getByRole("button", { name: "Выдать токен" }));
    expect(issueMcpToken).toHaveBeenCalledOnce();
    expect(screen.getByRole("textbox", { name: "Токен подключения" })).toHaveValue(token.access_token);
  });

  it("does not lose an issued token or issue twice when the inventory callback fails", async () => {
    renderSheet({ onIssued: () => { throw new Error("refresh failed"); } });
    await userEvent.type(screen.getByRole("textbox", { name: "Идентификатор клиента" }), "workstation");
    await userEvent.click(screen.getByRole("button", { name: "Выдать токен" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Токен выдан. Не удалось обновить список подключений.");
    expect(screen.getByRole("textbox", { name: "Токен подключения" })).toHaveValue(token.access_token);
    expect(screen.queryByRole("button", { name: "Выдать токен" })).not.toBeInTheDocument();
    expect(issueMcpToken).toHaveBeenCalledOnce();
  });

  it.each(["0", "1.5", "3651", ""])('rejects invalid TTL "%s" instead of silently coercing it', async (ttl) => {
    renderSheet();
    await userEvent.type(screen.getByRole("textbox", { name: "Идентификатор клиента" }), "workstation");
    const days = screen.getByRole("spinbutton", { name: "Срок действия, дней" });
    await userEvent.clear(days);
    if (ttl) await userEvent.type(days, ttl);
    expect(screen.getByRole("button", { name: "Выдать токен" })).toBeDisabled();
    expect(days).toHaveAttribute("aria-invalid", "true");
    expect(issueMcpToken).not.toHaveBeenCalled();
  });

  it("does not claim clipboard success after a clipboard error", async () => {
    const user = userEvent.setup();
    vi.spyOn(navigator.clipboard, "writeText").mockRejectedValue(new Error("denied"));
    renderSheet();
    await user.type(screen.getByRole("textbox", { name: "Идентификатор клиента" }), "workstation");
    await user.click(screen.getByRole("button", { name: "Выдать токен" }));
    await user.click(screen.getByRole("button", { name: "Скопировать токен" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Не удалось скопировать");
    expect(screen.getByRole("status")).toBeEmptyDOMElement();
  });
});
