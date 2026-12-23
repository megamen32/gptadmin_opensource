import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import ProfilesScreen from "./ProfilesScreen";
import { ApiError, getAccessInventory, getAccessProfile, getAccessProfiles, getClients, getProfileToolCatalog, putAccessProfile, type AccessProfile, type ProfileToolCatalog } from "./api";

vi.mock("./api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./api")>();
  return { ...actual, getAccessInventory: vi.fn(), getAccessProfile: vi.fn(), getAccessProfiles: vi.fn(), getClients: vi.fn(), getProfileToolCatalog: vi.fn(), putAccessProfile: vi.fn() };
});

const profile: AccessProfile = {
  id: "custom", name: "Мой профиль", access_mode: "full", allowed_targets: ["hub"], allowed_tools: ["hub/discover"],
  root_tools: null, tool_rules: [{ target: "hub", tool: "discover", actions: ["read"] }],
  target_group: { untouched: true }, read_roots: ["/srv/shared"], external_workspace_refs: [], version: 3, updated_at: "2026-12-10T10:00:00Z",
};
const catalog: ProfileToolCatalog = {
  sources: [
    { target: "hub", name: "Bez Hands", status: "online", cache_status: "live", tools: [{ name: "discover" }, { name: "search" }] },
    ...Array.from({ length: 8 }, (_, index) => ({ target: `mcp:shell:alpha:child-${index}`, name: `MCP ${index}`, status: "online", cache_status: "live", tools: [{ name: "read" }, { name: "write" }] })),
  ], truncated: false, default_root_tools: ["hub/discover"], eligible_default_root_tools: [],
};

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => { resolve = done; });
  return { promise, resolve };
}

beforeEach(() => {
  vi.resetAllMocks();
  vi.mocked(getAccessProfiles).mockResolvedValue([profile]);
  vi.mocked(getAccessProfile).mockResolvedValue({ value: profile, etag: '"v3"' });
  vi.mocked(getProfileToolCatalog).mockResolvedValue(catalog);
  vi.mocked(getAccessInventory).mockRejectedValue(new Error("unavailable"));
  vi.mocked(getClients).mockResolvedValue([]);
  vi.mocked(putAccessProfile).mockImplementation(async (value) => ({ value: { ...value, version: 4 }, etag: '"v4"' }));
});
afterEach(cleanup);

describe("Profiles v2", () => {
  it("keeps inherited roots independent from permission chips and preserves opaque ACL fields", async () => {
    vi.mocked(getProfileToolCatalog).mockResolvedValue({ ...catalog, sources: catalog.sources.slice(0, 1) });
    render(<ProfilesScreen />);
    const chip = await screen.findByRole("button", { name: "Наверху: hub/search" });
    expect(screen.getByRole("button", { name: "Доступ: hub/discover" })).toHaveAttribute("aria-pressed", "true");
    await userEvent.click(chip);
    expect(screen.getByRole("button", { name: "Доступ: hub/search" })).toHaveAttribute("aria-pressed", "false");
    await userEvent.click(screen.getByRole("button", { name: "Сохранить профиль" }));
    await screen.findByText("Профиль сохранён");
    expect(putAccessProfile).toHaveBeenCalledWith({ ...profile, root_tools: ["hub/discover", "hub/search"] }, '"v3"');
  });

  it("hides every root control if the API omits root_tools and does not add the field on save", async () => {
    const legacy = { ...profile };
    delete legacy.root_tools;
    vi.mocked(getAccessProfile).mockResolvedValue({ value: legacy, etag: '"v3"' });
    render(<ProfilesScreen />);
    const access = await screen.findByRole("button", { name: "Доступ: hub/search" });
    expect(screen.queryByRole("button", { name: /^Наверху/ })).not.toBeInTheDocument();
    expect(screen.queryByRole("checkbox", { name: /^В корне:/ })).not.toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "Наверху у клиента" }).parentElement).toHaveTextContent("нет данных");
    await userEvent.click(access);
    await userEvent.click(screen.getByRole("button", { name: "Сохранить профиль" }));
    await screen.findByText("Профиль сохранён");
    expect(vi.mocked(putAccessProfile).mock.calls[0][0]).not.toHaveProperty("root_tools");
  });

  it("shows inherited roots when the server declares support but the profile omits the override", async () => {
    const inherited = { ...profile };
    delete inherited.root_tools;
    vi.mocked(getAccessProfile).mockResolvedValue({ value: inherited, etag: '"v3"' });
    vi.mocked(getProfileToolCatalog).mockResolvedValue({ ...catalog, root_tools_supported: true });
    render(<ProfilesScreen />);
    expect(await screen.findByRole("button", { name: "Наверху: hub/discover" })).toHaveAttribute("aria-pressed", "true");
    expect(screen.getByLabelText("Режим корневых инструментов")).toHaveValue("inherit");
    await userEvent.click(screen.getByRole("button", { name: "Доступ: hub/search" }));
    await userEvent.click(screen.getByRole("button", { name: "Сохранить профиль" }));
    await screen.findByText("Профиль сохранён");
    expect(vi.mocked(putAccessProfile).mock.calls[0][0]).not.toHaveProperty("root_tools");
  });

  it("selects all current MCPs of a machine, including those hidden by search and pagination", async () => {
    render(<ProfilesScreen />);
    await screen.findByRole("checkbox", { name: "Доступ к машине: alpha" });
    expect(screen.queryByRole("checkbox", { name: "Доступ: mcp:shell:alpha:child-7" })).not.toBeInTheDocument();
    await userEvent.type(screen.getByRole("searchbox", { name: "Поиск инструментов" }), "MCP 1");
    await userEvent.click(screen.getByRole("checkbox", { name: "Доступ к машине: alpha" }));
    await userEvent.click(screen.getByRole("button", { name: "Сохранить профиль" }));
    await screen.findByText("Профиль сохранён");
    const written = vi.mocked(putAccessProfile).mock.calls[0][0];
    expect(written.allowed_targets).toEqual(["hub", ...catalog.sources.slice(1).map((source) => source.target)]);
    expect(written.allowed_tools).toEqual(["hub/discover", ...catalog.sources.slice(1).map((source) => `${source.target}/*`)]);
    expect(written.root_tools).toBeNull();
    expect(written.target_group).toEqual(profile.target_group);
    expect(written.read_roots).toEqual(profile.read_roots);
    expect(written).not.toHaveProperty("write_roots");
  });

  it("disables a machine batch on a truncated catalog while preserving exact edits", async () => {
    vi.mocked(getProfileToolCatalog).mockResolvedValue({ ...catalog, truncated: true });
    render(<ProfilesScreen />);
    expect(await screen.findByRole("checkbox", { name: "Доступ к машине: alpha" })).toBeDisabled();
    expect(screen.getByRole("checkbox", { name: "Доступ: mcp:shell:alpha:child-0" })).toBeEnabled();
  });

  it("keeps ready profiles read-only and creates a complete custom copy with If-Match *", async () => {
    const owner: AccessProfile = { ...profile, id: "owner-superuser", name: "Владелец", allowed_targets: ["*"], allowed_tools: ["*"] };
    vi.mocked(getAccessProfiles).mockResolvedValue([owner]);
    vi.mocked(getAccessProfile).mockResolvedValue({ value: owner, etag: '"owner-v3"' });
    render(<ProfilesScreen />);
    expect(await screen.findByLabelText("Название профиля")).toBeDisabled();
    expect(screen.getByRole("button", { name: "Доступ: hub/search" })).toBeDisabled();
    expect(screen.queryByRole("button", { name: "Сохранить профиль" })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Создать копию" }));
    expect(screen.getByLabelText("Идентификатор профиля")).toHaveValue("owner-superuser-copy");
    await userEvent.click(screen.getByRole("button", { name: "Создать профиль" }));
    await screen.findByText("Профиль сохранён");
    expect(putAccessProfile).toHaveBeenCalledWith({ ...owner, id: "owner-superuser-copy", name: "Владелец · копия", version: 0, updated_at: null }, "*");
  });

  it("does not infer cleanup eligibility from profile names or the update time", async () => {
    vi.mocked(getAccessProfiles).mockResolvedValue([{ ...profile, id: "probe-old", name: "probe-old", updated_at: "2020-01-01T00:00:00Z" }]);
    render(<ProfilesScreen />);
    await screen.findByLabelText("Название профиля");
    const cleanupCard = screen.getByRole("region", { name: "Старые тестовые профили" });
    expect(cleanupCard).toHaveTextContent("нет данных");
    expect(within(cleanupCard).queryByRole("button", { name: "Убрать" })).not.toBeInTheDocument();
  });

  it("does not replace another selected profile when an earlier save completes", async () => {
    const second = { ...profile, id: "second", name: "Второй профиль" };
    vi.mocked(getAccessProfiles).mockResolvedValue([profile, second]);
    vi.mocked(getAccessProfile).mockImplementation(async (id) => ({ value: id === second.id ? second : profile, etag: '"v3"' }));
    const pending = deferred<{ value: AccessProfile; etag: string }>();
    vi.mocked(putAccessProfile).mockReturnValue(pending.promise);
    render(<ProfilesScreen />);
    fireEvent.change(await screen.findByLabelText("Название профиля"), { target: { value: "Обновлённый первый" } });
    await userEvent.click(screen.getByRole("button", { name: "Сохранить профиль" }));
    await userEvent.click(screen.getByRole("button", { name: /Второй профиль/ }));
    await waitFor(() => expect(screen.getByLabelText("Название профиля")).toHaveValue("Второй профиль"));
    await act(async () => pending.resolve({ value: { ...profile, name: "Обновлённый первый", version: 4 }, etag: '"v4"' }));
    expect(screen.getByLabelText("Название профиля")).toHaveValue("Второй профиль");
    expect(screen.queryByText("Профиль сохранён")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /Обновлённый первый/ })).toBeInTheDocument();
  });

  it("keeps a create-only draft editable when another admin takes its ID", async () => {
    vi.mocked(putAccessProfile).mockRejectedValueOnce(new ApiError(412, "access profile already exists"));
    render(<ProfilesScreen />);
    await screen.findByLabelText("Название профиля");
    await userEvent.click(screen.getByRole("button", { name: "+ Новый профиль" }));
    const name = screen.getByLabelText("Название профиля");
    const id = screen.getByLabelText("Идентификатор профиля");
    fireEvent.change(name, { target: { value: "Мой новый профиль" } });
    fireEvent.change(id, { target: { value: "taken-id" } });
    await userEvent.selectOptions(screen.getByLabelText("Режим корневых инструментов"), "empty");
    await userEvent.click(screen.getByRole("button", { name: "Создать профиль" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Этот идентификатор уже занят. Укажите другой.");
    expect(id).toBeEnabled();
    expect(name).toHaveValue("Мой новый профиль");
    expect(screen.getByLabelText("Режим корневых инструментов")).toHaveValue("empty");
    expect(screen.queryByRole("button", { name: "Загрузить актуальную версию" })).not.toBeInTheDocument();
    fireEvent.change(id, { target: { value: "new-id" } });
    await userEvent.click(screen.getByRole("button", { name: "Создать профиль" }));
    await screen.findByText("Профиль сохранён");
    expect(putAccessProfile).toHaveBeenNthCalledWith(1, expect.objectContaining({ id: "taken-id", root_tools: [] }), "*");
    expect(putAccessProfile).toHaveBeenNthCalledWith(2, expect.objectContaining({ id: "new-id", root_tools: [] }), "*");
    expect(getAccessProfile).toHaveBeenCalledTimes(1);
  });

  it("keeps a stale edit on screen until the exact profile reload succeeds", async () => {
    const second = { ...profile, id: "second", name: "Второй профиль" };
    const latest = { ...second, name: "Версия другого админа", root_tools: [], version: 4 };
    vi.mocked(getAccessProfiles).mockResolvedValue([profile, second]);
    vi.mocked(getAccessProfile).mockImplementation(async (id) => ({ value: id === second.id ? second : profile, etag: '"v3"' }));
    vi.mocked(putAccessProfile).mockRejectedValueOnce(new ApiError(412, "access profile version does not match"));
    render(<ProfilesScreen />);
    await screen.findByLabelText("Название профиля");
    await userEvent.click(screen.getByRole("button", { name: /Второй профиль/ }));
    await waitFor(() => expect(screen.getByLabelText("Название профиля")).toHaveValue(second.name));
    fireEvent.change(screen.getByLabelText("Название профиля"), { target: { value: "Мои несохранённые изменения" } });
    await userEvent.click(screen.getByRole("button", { name: "Сохранить профиль" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Профиль устарел");
    expect(screen.getByRole("button", { name: "Сохранить профиль" })).toBeDisabled();

    vi.mocked(getAccessProfile).mockRejectedValueOnce(new Error("Временно недоступно"));
    await userEvent.click(screen.getByRole("button", { name: "Загрузить актуальную версию" }));
    await screen.findByText("Временно недоступно");
    expect(screen.getByLabelText("Название профиля")).toHaveValue("Мои несохранённые изменения");
    expect(screen.getByRole("button", { name: "Сохранить профиль" })).toBeDisabled();
    vi.mocked(getAccessProfile).mockResolvedValueOnce({ value: latest, etag: '"v4"' });
    await userEvent.click(screen.getByRole("button", { name: "Загрузить актуальную версию" }));
    await waitFor(() => expect(screen.getByLabelText("Название профиля")).toHaveValue(latest.name));
    expect(vi.mocked(getAccessProfile).mock.calls.map(([id]) => id)).toEqual(["custom", "second", "second", "second"]);
    expect(screen.getByLabelText("Режим корневых инструментов")).toHaveValue("empty");
    await userEvent.selectOptions(screen.getByLabelText("Режим корневых инструментов"), "inherit");
    await userEvent.click(screen.getByRole("button", { name: "Сохранить профиль" }));
    await screen.findByText("Профиль сохранён");
    expect(putAccessProfile).toHaveBeenNthCalledWith(2, { ...latest, root_tools: null }, '"v4"');
  });

  it("keeps a newly saved profile in the list when the initial list request arrives late", async () => {
    const pending = deferred<AccessProfile[]>();
    vi.mocked(getAccessProfiles).mockReturnValue(pending.promise);
    render(<ProfilesScreen />);
    await userEvent.click(screen.getByRole("button", { name: "+ Новый профиль" }));
    fireEvent.change(screen.getByLabelText("Название профиля"), { target: { value: "Новый сохранённый" } });
    fireEvent.change(screen.getByLabelText("Идентификатор профиля"), { target: { value: "new-custom" } });
    await userEvent.click(screen.getByRole("button", { name: "Создать профиль" }));
    await screen.findByText("Профиль сохранён");
    await act(async () => pending.resolve([profile]));
    expect(screen.getByRole("button", { name: /Новый сохранённый/ })).toBeInTheDocument();
    expect(screen.getByLabelText("Название профиля")).toHaveValue("Новый сохранённый");
    expect(getAccessProfile).not.toHaveBeenCalled();
  });

  it("blocks saving malformed advanced JSON and retains the existing rules", async () => {
    render(<ProfilesScreen />);
    await screen.findByLabelText("Название профиля");
    await userEvent.click(screen.getByText("Расширенные"));
    fireEvent.change(screen.getByLabelText("Правила по аргументам (JSON)"), { target: { value: "{" } });
    expect(screen.getByRole("alert")).toHaveTextContent("Некорректный JSON");
    expect(screen.getByRole("button", { name: "Сохранить профиль" })).toBeDisabled();
    expect(putAccessProfile).not.toHaveBeenCalled();
  });

  it("accepts comma-separated targets and multiline roots during normal typing", async () => {
    render(<ProfilesScreen />);
    await screen.findByLabelText("Название профиля");
    await userEvent.click(screen.getByText("Расширенные"));
    const targets = screen.getByLabelText("Разрешённые цели");
    await userEvent.clear(targets);
    await userEvent.type(targets, "hub, shell:alpha");
    const roots = screen.getByLabelText("Папки для чтения");
    await userEvent.clear(roots);
    await userEvent.type(roots, "/srv/one\n/srv/two");
    await userEvent.click(screen.getByRole("button", { name: "Сохранить профиль" }));
    await screen.findByText("Профиль сохранён");
    expect(vi.mocked(putAccessProfile).mock.calls[0][0]).toMatchObject({ allowed_targets: ["hub", "shell:alpha"], read_roots: ["/srv/one", "/srv/two"] });
  });
});
