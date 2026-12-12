import { beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, type AccessProfile, type ClientInventoryItem, type ClientAccessCapabilities, type ClientAccessOperation, type ClientAccessRequest, type ClientAccessState } from "./api";
import { changeAccessLevel, changeAccessScope, ensureAccessLevelProfile, pendingAccessChange, recoverAccessChange, retryAccessChange, restoreAccess, revokeAccessConnection, snapshotAccess, type AccessMutationApi } from "./accessMutations";

const owner: AccessProfile = { id: "owner-superuser", name: "Владелец", access_mode: "full", allowed_targets: ["*"], allowed_tools: ["*"], external_workspace_refs: [], version: 2, updated_at: null };
const worker: AccessProfile = { ...owner, id: "preset-worker", name: "Работник", allowed_targets: ["hub", "shell:one"] };
const previous: AccessProfile = { ...owner, id: "custom-old", name: "Свой", access_mode: "readonly" };
const capabilities: ClientAccessCapabilities = { atomic_access: true, allowed_levels: ["owner", "worker", "readonly", "custom"], available_profiles: [owner, worker, previous].map(({ id, version }) => ({ id, version })), editable_constraints: ["allowed_targets", "read_roots", "write_roots"], requires_reconnect: false, unavailable_reasons: {}, can_revoke_connection: true, revocation_scope: "connection_access_and_refresh_credentials", running_operations: "already_admitted_operations_continue" };
const connection: ClientInventoryItem = { id: "gptadmin-chatgpt", client_id: "gptadmin-chatgpt", token_kind: "oauth", status: "active", role: "client", access_mode: "readonly", profile_id: previous.id, scope: null, redirect_uris: [], issued_at: null, created_at: null, expires_at: null, revoked_at: null, binding_revision: 7, capabilities };

function mockApi(initial: ClientInventoryItem = connection) {
  const profiles = new Map([owner, worker, previous].map((p) => [p.id, structuredClone(p)]));
  const records = new Map<string, ClientAccessOperation>();
  let state: ClientAccessState = { client_id: initial.id, kind: initial.token_kind, role: initial.role!, profile_id: initial.profile_id || "", profile_version: initial.profile_id ? 2 : 0, binding_revision: initial.binding_revision!, access_mode: initial.access_mode || "full", state: "active" };
  const apply = async (id: string, input: ClientAccessRequest, revoke = false): Promise<ClientAccessOperation> => {
    const saved = records.get(input.request_key);
    if (saved) return { ...saved, current_access: { ...state }, replayed: true };
    if (id !== state.client_id || input.binding_revision !== state.binding_revision) throw new ApiError(412, "connection changed");
    const before = { ...state };
    let profile: AccessProfile | null = profiles.get(input.profile_id || state.profile_id) || null;
    if (input.undo_of) {
      const original = [...records.values()].find((r) => r.operation_id === input.undo_of);
      if (!original) throw new ApiError(404, "operation missing");
      state = { ...original.previous_access, binding_revision: state.binding_revision + 1 };
      profile = profiles.get(state.profile_id) || null;
    } else {
      if (!profile && input.profile_id?.startsWith("preset-")) profile = { ...owner, id: input.profile_id, version: 1, access_mode: input.level === "readonly" ? "readonly" : "full", allowed_targets: input.preset_targets || ["*"] };
      if (profile && input.constraints) {
        profile = { ...structuredClone(profile), ...input.constraints, id: "scoped-copy", version: 1, read_roots: input.constraints.read_roots ?? profile.read_roots, write_roots: input.constraints.write_roots ?? profile.write_roots };
        profiles.set(profile.id, profile);
      }
      state = { ...state, binding_revision: state.binding_revision + 1,
        ...(input.level ? { profile_id: profile!.id, profile_version: profile!.version, access_mode: profile!.access_mode, role: input.level === "owner" ? "owner" : "client" } : {}),
        ...(revoke ? { state: "revoked" } : {}) };
    }
    const result: ClientAccessOperation = { outcome: "applied", operation_id: "access_" + input.request_key, request_key: input.request_key, client_id: id, previous_access: before, access: { ...state }, current_access: { ...state }, profile, applied_at: 1797055500, replayed: false };
    records.set(input.request_key, result);
    return result;
  };
  const api: AccessMutationApi = {
    getClientAccess: vi.fn(async () => ({ access: { ...state }, capabilities })),
    putClientAccess: vi.fn((id, input) => apply(id, input)),
    revokeConnectionAccess: vi.fn((id, input) => apply(id, input, true)),
    getClientAccessOperation: vi.fn(async (_id, key) => { const r = records.get(key); if (!r) throw new ApiError(404, "not committed"); return { ...r, current_access: { ...state }, replayed: true }; }),
    putAccessProfile: vi.fn(async (p) => ({ value: { ...p, version: 1 }, etag: '"1"' })),
    getAccessProfile: vi.fn(async () => ({ value: worker, etag: '"2"' })),
  };
  return { api, records };
}
beforeEach(() => localStorage.clear());

describe("atomic access changes", () => {
  it("sends one conditional transaction and retains the actual saved revision for undo", async () => {
    const { api } = mockApi();
    const result = await changeAccessLevel({ connection, level: "owner", profiles: [owner, previous] }, api);
    expect(api.putClientAccess).toHaveBeenCalledExactlyOnceWith(connection.id, expect.objectContaining({ level: "owner", profile_id: owner.id, profile_version: 2, binding_revision: 7, request_key: expect.any(String), confirm: true }));
    expect(result.connection).toMatchObject({ role: "owner", profile_id: owner.id, binding_revision: 8 });
    expect(result.undo).toMatchObject({ clientId: connection.id, role: "client", profileId: previous.id, appliedRevision: 8, operationId: expect.stringMatching(/^access_/) });
    expect(api.putAccessProfile).not.toHaveBeenCalled();
    expect(pendingAccessChange(connection.id)).toBeNull();
    expect(connection.binding_revision).toBe(7);
  });

  it("recovers a committed request after response loss without a second write", async () => {
    const { api } = mockApi();
    const apply = api.putClientAccess;
    api.putClientAccess = vi.fn(async (id, input) => { expect(pendingAccessChange(id)?.request).toEqual(input); await apply(id, input); throw new TypeError("network disconnected"); });
    const result = await changeAccessLevel({ connection, level: "owner", profiles: [owner] }, api);
    expect(result.connection.binding_revision).toBe(8);
    expect(api.putClientAccess).toHaveBeenCalledTimes(1);
    expect(api.getClientAccessOperation).toHaveBeenCalledExactlyOnceWith(connection.id, expect.any(String));
    expect(pendingAccessChange(connection.id)).toBeNull();
  });

  it("keeps an unresolved key through reload and retries only the identical request explicitly", async () => {
    const { api } = mockApi();
    const apply = api.putClientAccess;
    api.putClientAccess = vi.fn().mockRejectedValueOnce(new ApiError(503, "not confirmed")).mockImplementation(apply);
    await expect(changeAccessLevel({ connection, level: "owner", profiles: [owner] }, api)).rejects.toMatchObject({ outcomeUnknown: true, refreshRequired: true });
    const pending = JSON.parse(localStorage.getItem("gptadmin.pending-access." + encodeURIComponent(connection.id))!);
    expect(pendingAccessChange(connection.id)).toEqual(pending);
    await expect(changeAccessLevel({ connection, level: "readonly", profiles: [] }, api)).rejects.toThrow("Сначала проверьте");
    await expect(recoverAccessChange(connection.id, api)).rejects.toMatchObject({ status: 404 });
    expect(api.putClientAccess).toHaveBeenCalledTimes(1);
    const result = await retryAccessChange(connection.id, api);
    expect(result.access.binding_revision).toBe(8);
    expect(api.putClientAccess).toHaveBeenNthCalledWith(2, connection.id, pending.request);
    expect(pendingAccessChange(connection.id)).toBeNull();
  });

  it.each([400, 403, 409, 412, 428])("treats a definite %s as no automatic replay and keeps conflicts explicit", async (status) => {
    const { api } = mockApi();
    vi.mocked(api.putClientAccess).mockRejectedValueOnce(new ApiError(status, "rejected"));
    await expect(changeAccessLevel({ connection, level: "owner", profiles: [owner] }, api)).rejects.toMatchObject({ outcomeUnknown: false, refreshRequired: [409, 412, 428].includes(status) });
    expect(api.putClientAccess).toHaveBeenCalledTimes(1);
    expect(api.getClientAccessOperation).not.toHaveBeenCalled();
    expect(pendingAccessChange(connection.id)).toBeNull();
  });

  it.each([0, 408, 499, 500, 502])("preserves uncertainty for %s without compensation", async (status) => {
    const { api } = mockApi();
    vi.mocked(api.putClientAccess).mockRejectedValueOnce(new ApiError(status, "unknown"));
    await expect(changeAccessLevel({ connection, level: "owner", profiles: [owner] }, api)).rejects.toMatchObject({ outcomeUnknown: true });
    expect(api.putClientAccess).toHaveBeenCalledTimes(1);
    expect(api.revokeConnectionAccess).not.toHaveBeenCalled();
    expect(api.putAccessProfile).not.toHaveBeenCalled();
    expect(pendingAccessChange(connection.id)).not.toBeNull();
  });

  it("puts a missing preset inside the atomic transaction and filters control targets", async () => {
    const { api } = mockApi();
    await changeAccessLevel({ connection, level: "worker", profiles: [], knownTargets: ["hub", "shell:one", "control:one"] }, api);
    expect(api.putClientAccess).toHaveBeenCalledWith(connection.id, expect.objectContaining({ profile_id: "preset-worker", profile_version: 0, preset_targets: ["hub", "shell:one"] }));
    expect(api.putAccessProfile).not.toHaveBeenCalled();
  });

  it("copies and binds constraints once while preserving explicit empty ACLs", async () => {
    const { api } = mockApi();
    const input = { ...connection, profile_id: owner.id, role: "owner", access_mode: "full" as const };
    const result = await changeAccessScope(input, owner, { allowed_targets: ["shell:one"], write_roots: [] }, api);
    expect(api.putClientAccess).toHaveBeenCalledExactlyOnceWith(connection.id, expect.objectContaining({ level: "custom", profile_id: owner.id, profile_version: 2, binding_revision: 7, constraints: { allowed_targets: ["shell:one"], write_roots: [] } }));
    expect(result.connection).toMatchObject({ role: "client", profile_id: "scoped-copy", binding_revision: 8 });
    expect(result.profile.write_roots).toEqual([]);
    expect(api.putAccessProfile).not.toHaveBeenCalled();
  });

  it("fails closed on a malformed result and retains the recovery key", async () => {
    const { api } = mockApi();
    const apply = api.putClientAccess;
    api.putClientAccess = vi.fn(async (id, input) => { const result = await apply(id, input); return { ...result, access: { ...result.access, role: "client" } }; });
    vi.mocked(api.getClientAccessOperation).mockRejectedValue(new ApiError(503, "recovery unavailable"));
    await expect(changeAccessLevel({ connection, level: "owner", profiles: [owner] }, api)).rejects.toMatchObject({ outcomeUnknown: true });
    expect(pendingAccessChange(connection.id)).not.toBeNull();
    expect(api.putClientAccess).toHaveBeenCalledTimes(1);
  });

  it("honours server capabilities and requires a known role and revision", async () => {
    const { api } = mockApi();
    for (const bad of [{ ...connection, role: undefined }, { ...connection, binding_revision: undefined }, { ...connection, capabilities: { ...capabilities, allowed_levels: ["readonly"], unavailable_reasons: { owner: "Reconnect required" } } }]) {
      await expect(changeAccessLevel({ connection: bad, level: "owner", profiles: [owner] }, api)).rejects.toThrow();
    }
    expect(api.putClientAccess).not.toHaveBeenCalled();
    expect(() => snapshotAccess({ ...connection, role: "unknown" })).toThrow("не сообщил роль");
  });

  it("does not substitute a newer revision during capability discovery", async () => {
    const { api } = mockApi();
    const original = await api.getClientAccess(connection.id);
    vi.mocked(api.getClientAccess).mockResolvedValue({ ...original, access: { ...original.access, binding_revision: 8 } });
    await expect(changeAccessLevel({ connection: { ...connection, capabilities: undefined }, level: "owner", profiles: [owner] }, api)).rejects.toMatchObject({ status: 412 });
    expect(api.putClientAccess).not.toHaveBeenCalled();
  });

  it("undoes from the operation receipt and refuses an intervening revision", async () => {
    const { api } = mockApi();
    const change = await changeAccessLevel({ connection, level: "owner", profiles: [owner] }, api);
    await expect(restoreAccess(change.undo, { ...change.connection, binding_revision: 9 }, api)).rejects.toMatchObject({ refreshRequired: true });
    expect(api.putClientAccess).toHaveBeenCalledTimes(1);
    const restored = await restoreAccess(change.undo, change.connection, api);
    expect(restored).toMatchObject({ profile_id: previous.id, role: "client", binding_revision: 9 });
    expect(api.putClientAccess).toHaveBeenLastCalledWith(connection.id, expect.objectContaining({ undo_of: change.undo.operationId, binding_revision: 8 }));
  });

  it("restores an unbound admin without inventing a replacement role or profile", async () => {
    const unbound = { ...connection, profile_id: null, role: "admin", access_mode: "full" as const };
    const { api } = mockApi(unbound);
    const change = await changeAccessLevel({ connection: unbound, level: "owner", profiles: [owner] }, api);
    expect(await restoreAccess(change.undo, change.connection, api)).toMatchObject({ profile_id: null, role: "admin", binding_revision: 9 });
    await expect(restoreAccess({ ...change.undo, clientId: "another" }, change.connection, api)).rejects.toThrow("отмены");
    expect(api.putClientAccess).toHaveBeenCalledTimes(2);
  });

  it("revokes only the exact connection through the conditional DELETE", async () => {
    const { api } = mockApi();
    expect(await revokeAccessConnection(connection, api)).toMatchObject({ id: connection.id, status: "revoked", binding_revision: 8 });
    expect(api.revokeConnectionAccess).toHaveBeenCalledExactlyOnceWith(connection.id, expect.objectContaining({ binding_revision: 7, confirm: true, request_key: expect.any(String) }));
    expect(api.putClientAccess).not.toHaveBeenCalled();
  });
});

describe("profile preparation for new credentials", () => {
  it("keeps issuance preparation separate from existing connection changes", async () => {
    const { api } = mockApi();
    expect(await ensureAccessLevelProfile({ level: "readonly", profiles: [] }, api)).toMatchObject({ role: "client", profile: { id: "preset-readonly", access_mode: "readonly" } });
    expect(api.putAccessProfile).toHaveBeenCalledTimes(1);
    expect(api.putClientAccess).not.toHaveBeenCalled();
    expect(await ensureAccessLevelProfile({ level: "owner", profiles: [owner] }, api)).toEqual({ profile: owner, role: "owner" });
  });

  it("reuses a concurrently created preset only on a definite conflict and validates it", async () => {
    const { api } = mockApi();
    vi.mocked(api.putAccessProfile).mockRejectedValueOnce(new ApiError(412, "exists"));
    expect(await ensureAccessLevelProfile({ level: "worker", profiles: [], knownTargets: ["hub"] }, api)).toEqual({ profile: worker, role: "client" });
    vi.mocked(api.putAccessProfile).mockResolvedValueOnce({ value: { ...worker, allowed_targets: ["*"] }, etag: '"2"' });
    await expect(ensureAccessLevelProfile({ level: "worker", profiles: [], knownTargets: ["hub"] }, api)).rejects.toThrow("разрешает управление");
  });
});
