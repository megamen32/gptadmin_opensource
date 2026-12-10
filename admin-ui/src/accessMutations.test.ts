import { describe, expect, it, vi } from "vitest";
import { ApiError, type AccessProfile, type ClientInventoryItem } from "./api";
import { AccessMutationError, changeAccessLevel, ensureAccessLevelProfile, restoreAccess, snapshotAccess, type AccessMutationApi } from "./accessMutations";

const owner: AccessProfile = { id: "owner-superuser", name: "Владелец", access_mode: "full", allowed_targets: ["*"], allowed_tools: ["*"], external_workspace_refs: [], version: 2, updated_at: null };
const worker: AccessProfile = { ...owner, id: "preset-worker", name: "Работник", allowed_targets: ["hub", "shell:one"] };
const previous: AccessProfile = { ...owner, id: "custom-old", name: "Свой", access_mode: "readonly" };
const connection: ClientInventoryItem = {
  id: "gptadmin-chatgpt", client_id: "gptadmin-chatgpt", token_kind: "oauth", status: "registered",
  role: "client", access_mode: null, profile_id: previous.id, scope: null, redirect_uris: [],
  issued_at: null, created_at: null, expires_at: null, revoked_at: null,
};

function mockApi() {
  const events: string[] = [];
  const api: AccessMutationApi = {
    bindingRevision: vi.fn(async () => 7),
    putClientBinding: vi.fn(async (id, profileId) => { events.push(`bind:${id}:${profileId}`); }),
    deleteClientBinding: vi.fn(async (id) => { events.push(`unbind:${id}`); }),
    setClientRole: vi.fn(async (id, role) => { events.push(`role:${id}:${role}`); }),
    putAccessProfile: vi.fn(async (profile, etag) => { events.push(`profile:${profile.id}:${etag}`); return { value: { ...profile, version: 1 }, etag: '"1"' }; }),
    getAccessProfile: vi.fn(async () => ({ value: worker, etag: '"2"' })),
  };
  return { api, events };
}

describe("changeAccessLevel", () => {
  it("binds owner-superuser before setting owner role in one operation", async () => {
    const { api, events } = mockApi();
    const result = await changeAccessLevel({ connection, level: "owner", profiles: [owner, previous] }, api);
    expect(events).toEqual([`bind:${connection.id}:owner-superuser`, `role:${connection.id}:owner`]);
    expect(result.connection).toMatchObject({ role: "owner", profile_id: "owner-superuser", access_mode: "full" });
    expect(result.undo).toEqual({ clientId: connection.id, profileId: previous.id, role: "client" });
    expect(connection.profile_id).toBe(previous.id);
    expect(api.putAccessProfile).not.toHaveBeenCalled();
  });

  it("compensates a failed role change by restoring the exact previous binding", async () => {
    const { api, events } = mockApi();
    vi.mocked(api.setClientRole).mockImplementationOnce(async () => { events.push("role:failed"); throw new Error("offline"); });
    await expect(changeAccessLevel({ connection, level: "owner", profiles: [owner] }, api)).rejects.toMatchObject({ name: "AccessMutationError", rollbackFailed: false });
    expect(events).toEqual([`bind:${connection.id}:owner-superuser`, "role:failed", `bind:${connection.id}:${previous.id}`]);
  });

  it("deletes the temporary binding when previously unbound", async () => {
    const { api } = mockApi();
    vi.mocked(api.setClientRole).mockRejectedValueOnce(new Error("role rejected"));
    await expect(changeAccessLevel({ connection: { ...connection, profile_id: null }, level: "owner", profiles: [owner] }, api)).rejects.toThrow("Прежний профиль восстановлен");
    expect(api.deleteClientBinding).toHaveBeenCalledWith(connection.id, 7);
    expect(api.putClientBinding).toHaveBeenCalledTimes(1);
  });

  it("does not try to change the role when the binding fails", async () => {
    const { api } = mockApi();
    const originalError = new Error("connection lost after sending binding");
    vi.mocked(api.putClientBinding).mockRejectedValueOnce(originalError);
    await expect(changeAccessLevel({ connection, level: "owner", profiles: [owner] }, api)).rejects.toMatchObject({ name: "AccessMutationError", outcomeUnknown: true, originalError });
    expect(api.setClientRole).not.toHaveBeenCalled();
    expect(api.putClientBinding).toHaveBeenCalledTimes(1);
  });

  it("marks ambiguous HTTP binding failures unknown but distinguishes a definite 403 rejection", async () => {
    for (const status of [0, 408, 499, 502, 403]) {
      const { api } = mockApi();
      vi.mocked(api.putClientBinding).mockRejectedValueOnce(new ApiError(status, "write response"));
      await expect(changeAccessLevel({ connection, level: "owner", profiles: [owner] }, api)).rejects.toMatchObject({
        outcomeUnknown: status !== 403, rollbackFailed: false,
      });
      expect(api.setClientRole).not.toHaveBeenCalled();
      expect(api.putClientBinding).toHaveBeenCalledTimes(1);
    }
  });

  it("retains unknown role outcome after a successful binding rollback without writing the role again", async () => {
    const { api } = mockApi();
    vi.mocked(api.setClientRole).mockRejectedValueOnce(new ApiError(502, "proxy lost response"));
    await expect(changeAccessLevel({ connection, level: "owner", profiles: [owner] }, api)).rejects.toMatchObject({
      outcomeUnknown: true, rollbackFailed: false, message: expect.stringContaining("Состояние роли неизвестно"),
    });
    expect(api.putClientBinding).toHaveBeenLastCalledWith(connection.id, previous.id, 2, 7);
    expect(api.setClientRole).toHaveBeenCalledExactlyOnceWith(connection.id, "owner");
  });

  it("reports a definite role rejection with successful rollback as known", async () => {
    const { api } = mockApi();
    vi.mocked(api.setClientRole).mockRejectedValueOnce(new ApiError(403, "role forbidden"));
    await expect(changeAccessLevel({ connection, level: "owner", profiles: [owner] }, api)).rejects.toMatchObject({
      outcomeUnknown: false, rollbackFailed: false, message: "Не удалось сохранить роль. Прежний профиль восстановлен.",
    });
    expect(api.putClientBinding).toHaveBeenLastCalledWith(connection.id, previous.id, 2, 7);
    expect(api.setClientRole).toHaveBeenCalledTimes(1);
  });

  it("surfaces failure of both the role change and its rollback", async () => {
    const { api } = mockApi();
    const roleError = new Error("role error");
    const rollbackError = new Error("rollback error");
    vi.mocked(api.setClientRole).mockRejectedValueOnce(roleError);
    vi.mocked(api.putClientBinding).mockResolvedValueOnce(undefined).mockRejectedValueOnce(rollbackError);
    await expect(changeAccessLevel({ connection, level: "owner", profiles: [owner] }, api))
      .rejects.toMatchObject({ rollbackFailed: true, originalError: roleError, rollbackError });
  });

  it("creates a missing worker exactly once with etag '*' then binds and sets role", async () => {
    const { api, events } = mockApi();
    const result = await changeAccessLevel({ connection, level: "worker", profiles: [], knownTargets: ["hub", "shell:one", "control:one"] }, api);
    expect(events).toEqual(["profile:preset-worker:*", `bind:${connection.id}:preset-worker`, `role:${connection.id}:client`]);
    expect(api.putAccessProfile).toHaveBeenCalledWith(expect.objectContaining({ allowed_targets: ["hub", "shell:one"] }), "*");
    await changeAccessLevel({ connection: result.connection, level: "worker", profiles: [result.profile] }, api);
    expect(api.putAccessProfile).toHaveBeenCalledTimes(1);
  });

  it("creates readonly with readonly mode and never updates the owner profile", async () => {
    const { api } = mockApi();
    const result = await changeAccessLevel({ connection, level: "readonly", profiles: [owner] }, api);
    expect(api.putAccessProfile).toHaveBeenCalledWith(expect.objectContaining({ id: "preset-readonly", access_mode: "readonly", allowed_targets: ["*"] }), "*");
    expect(result.connection.role).toBe("client");
  });

  it("reuses a preset created by another tab only on an explicit version conflict", async () => {
    const { api } = mockApi();
    vi.mocked(api.putAccessProfile).mockRejectedValueOnce(new ApiError(412, "exists"));
    const result = await changeAccessLevel({ connection, level: "worker", profiles: [], knownTargets: ["hub"] }, api);
    expect(api.getAccessProfile).toHaveBeenCalledWith("preset-worker");
    expect(result.profile).toEqual(worker);
  });

  it("does not hide a failed preset creation or bind anything afterwards", async () => {
    const { api } = mockApi();
    vi.mocked(api.putAccessProfile).mockRejectedValueOnce(new Error("network down"));
    await expect(changeAccessLevel({ connection, level: "readonly", profiles: [] }, api)).rejects.toThrow("network down");
    expect(api.getAccessProfile).not.toHaveBeenCalled();
    expect(api.putClientBinding).not.toHaveBeenCalled();
  });

  it("validates the persisted preset before granting it", async () => {
    const { api } = mockApi();
    vi.mocked(api.putAccessProfile).mockResolvedValueOnce({ value: { ...worker, allowed_targets: ["*"] }, etag: '"1"' });
    await expect(changeAccessLevel({ connection, level: "worker", profiles: [], knownTargets: ["hub"] }, api)).rejects.toThrow("разрешает управление");
    expect(api.putClientBinding).not.toHaveBeenCalled();
  });

  it("requires a known previous role so undo cannot accidentally escalate access", async () => {
    const { api } = mockApi();
    await expect(changeAccessLevel({ connection: { ...connection, role: undefined }, level: "owner", profiles: [owner] }, api)).rejects.toThrow("не сообщил роль");
    expect(api.putClientBinding).not.toHaveBeenCalled();
    expect(api.setClientRole).not.toHaveBeenCalled();
    expect(() => snapshotAccess({ ...connection, role: "unrecognized" })).toThrow("не сообщил роль");
  });

  it("downgrades owner to client when binding a narrowed custom copy", async () => {
    const { api, events } = mockApi();
    const custom = { ...owner, id: "owner-superuser-chatgpt", allowed_targets: ["shell:one"], read_roots: ["/srv/shared"], write_roots: [] };
    await changeAccessLevel({ connection: { ...connection, role: "owner", profile_id: owner.id }, level: "custom", customProfileId: custom.id, profiles: [owner, custom] }, api);
    expect(events).toEqual([`bind:${connection.id}:${custom.id}`, `role:${connection.id}:client`]);
  });
});

describe("restoreAccess", () => {
  it("restores the original role as well as profile", async () => {
    const { api, events } = mockApi();
    const current = { ...connection, role: "owner", profile_id: owner.id };
    const result = await restoreAccess({ clientId: connection.id, profileId: previous.id, role: "admin" }, current, api);
    expect(events).toEqual([`bind:${connection.id}:${previous.id}`, `role:${connection.id}:admin`]);
    expect(result).toMatchObject({ profile_id: previous.id, role: "admin", access_mode: null });
  });

  it("restores an unbound connection using delete binding and role", async () => {
    const { api, events } = mockApi();
    await restoreAccess({ clientId: connection.id, profileId: null, role: "client" }, { ...connection, role: "owner", profile_id: owner.id }, api);
    expect(events).toEqual([`unbind:${connection.id}`, `role:${connection.id}:client`]);
  });

  it("rejects undo belonging to another connection before any write", async () => {
    const { api } = mockApi();
    await expect(restoreAccess({ clientId: "another", profileId: null, role: "client" }, connection, api)).rejects.toThrow("не совпадает");
    expect(api.deleteClientBinding).not.toHaveBeenCalled();
    expect(api.putClientBinding).not.toHaveBeenCalled();
  });

  it("retains the current binding if restoring the old role fails", async () => {
    const { api, events } = mockApi();
    vi.mocked(api.setClientRole).mockRejectedValueOnce(new Error("role rejected"));
    const current = { ...connection, profile_id: owner.id, role: "owner" };
    await expect(restoreAccess({ clientId: connection.id, profileId: null, role: "client" }, current, api)).rejects.toBeInstanceOf(AccessMutationError);
    expect(events).toEqual([`unbind:${connection.id}`, `bind:${connection.id}:owner-superuser`]);
  });
});


describe("ensureAccessLevelProfile", () => {
  it("prepares readonly for token issuance without mutating any binding or role", async () => {
    const { api, events } = mockApi();
    const result = await ensureAccessLevelProfile({ level: "readonly", profiles: [] }, api);
    expect(result).toMatchObject({ role: "client", profile: { id: "preset-readonly", access_mode: "readonly" } });
    expect(events).toEqual(["profile:preset-readonly:*"]);
    expect(api.putClientBinding).not.toHaveBeenCalled();
    expect(api.setClientRole).not.toHaveBeenCalled();
  });

  it("uses the existing owner profile without recreating it", async () => {
    const { api, events } = mockApi();
    expect(await ensureAccessLevelProfile({ level: "owner", profiles: [owner] }, api)).toEqual({ profile: owner, role: "owner" });
    expect(events).toEqual([]);
  });
});
