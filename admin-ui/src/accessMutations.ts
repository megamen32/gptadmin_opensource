import {
  ApiError,
  deleteClientBinding,
  getAccessProfile,
  getClients,
  putAccessProfile,
  putClientBinding,
  setClientRole,
  type AccessProfile,
  type ClientInventoryItem,
} from "./api";
import { resolveAccessLevel, type AccessLevel, type AccessRole } from "./accessLevels";

export type AccessSnapshot = { clientId: string; profileId: string | null; role: string };

export type AccessMutationApi = {
  // The server compares the revision on every binding write, so it is read
  // immediately before each one instead of being carried over a prior write.
  bindingRevision: (id: string) => Promise<number>;
  putClientBinding: (id: string, profileId: string, profileVersion: number, bindingRevision: number) => Promise<unknown>;
  deleteClientBinding: (id: string, bindingRevision: number) => Promise<unknown>;
  setClientRole: (id: string, role: string) => Promise<void>;
  putAccessProfile: (profile: AccessProfile, etag: string) => Promise<{ value: AccessProfile; etag: string }>;
  getAccessProfile: (id: string) => Promise<{ value: AccessProfile; etag: string }>;
};

async function currentBindingRevision(id: string): Promise<number> {
  // An OAuth connection is bound under its client_id, other credentials under their own id.
  const revision = (await getClients()).find((client) => (client.token_kind === "oauth" ? client.client_id : client.id) === id && client.binding_revision !== undefined)?.binding_revision;
  if (revision === undefined) throw new Error("Сервер не поддерживает проверку версии привязки. Профиль не изменён.");
  return revision;
}

const defaultApi: AccessMutationApi = { bindingRevision: currentBindingRevision, putClientBinding, deleteClientBinding, setClientRole, putAccessProfile, getAccessProfile };

// Only a definite HTTP rejection establishes that a write did not happen.
// A lost response or server/proxy error can follow an already-applied write.
function mutationOutcomeUnknown(error: unknown): boolean {
  if (!(error instanceof ApiError)) return true;
  return error.status < 400 || error.status >= 500 || error.status === 408 || error.status === 499;
}

export class AccessMutationError extends Error {
  readonly rollbackFailed: boolean;
  readonly outcomeUnknown: boolean;
  readonly originalError: unknown;
  readonly rollbackError: unknown;

  constructor(message: string, originalError: unknown, rollbackError?: unknown) {
    super(message);
    this.name = "AccessMutationError";
    this.originalError = originalError;
    this.rollbackError = rollbackError;
    this.rollbackFailed = rollbackError !== undefined;
    this.outcomeUnknown = mutationOutcomeUnknown(originalError) || (rollbackError !== undefined && mutationOutcomeUnknown(rollbackError));
  }
}

export function snapshotAccess(connection: ClientInventoryItem): AccessSnapshot {
  if (!connection.role || !["client", "owner", "admin"].includes(connection.role)) {
    throw new Error("Сервер не сообщил роль подключения. Обновите данные перед изменением доступа.");
  }
  return { clientId: connection.id, profileId: connection.profile_id, role: connection.role };
}

async function bindSnapshot(snapshot: AccessSnapshot, api: AccessMutationApi): Promise<void> {
  const revision = await api.bindingRevision(snapshot.clientId);
  if (snapshot.profileId === null) {
    await api.deleteClientBinding(snapshot.clientId, revision);
    return;
  }
  const { value } = await api.getAccessProfile(snapshot.profileId);
  await api.putClientBinding(snapshot.clientId, snapshot.profileId, value.version, revision);
}

/** There is no backend transaction: compensate the binding if role save fails. */
async function applySnapshot(
  desired: AccessSnapshot,
  previous: AccessSnapshot,
  api: AccessMutationApi,
): Promise<void> {
  if (desired.clientId !== previous.clientId) throw new Error("Подключение для отмены не совпадает с выбранным.");
  try {
    await bindSnapshot(desired, api);
  } catch (error) {
    throw new AccessMutationError(
      mutationOutcomeUnknown(error)
        ? "Результат смены профиля неизвестен. Обновите подключение перед следующим изменением."
        : error instanceof Error ? error.message : "Сервер отклонил смену профиля.",
      error,
    );
  }
  try {
    await api.setClientRole(desired.clientId, desired.role);
  } catch (error) {
    try {
      await bindSnapshot(previous, api);
    } catch (rollbackError) {
      throw new AccessMutationError("Не удалось сохранить роль и вернуть прежний профиль. Обновите подключение и проверьте его доступ.", error, rollbackError);
    }
    throw new AccessMutationError(
      mutationOutcomeUnknown(error)
        ? "Не удалось подтвердить смену роли. Прежний профиль восстановлен. Состояние роли неизвестно: обновите подключение."
        : "Не удалось сохранить роль. Прежний профиль восстановлен.",
      error,
    );
  }
}

export type ChangeAccessLevelInput = {
  connection: ClientInventoryItem;
  level: AccessLevel;
  profiles: readonly AccessProfile[];
  customProfileId?: string;
  knownTargets?: readonly string[];
};

export type AccessChangeResult = {
  connection: ClientInventoryItem;
  profile: AccessProfile;
  undo: AccessSnapshot;
};

export type EnsureAccessLevelInput = Omit<ChangeAccessLevelInput, "connection">;

/** Resolve/create a profile for explicit consent or token issuance, without binding. */
export async function ensureAccessLevelProfile(
  input: EnsureAccessLevelInput,
  api: AccessMutationApi = defaultApi,
): Promise<{ profile: AccessProfile; role: AccessRole }> {
  const resolved = resolveAccessLevel(input.level, input.profiles, input.customProfileId, input.knownTargets);
  let profile = resolved.profile;
  if (resolved.needsCreate) {
    try {
      profile = (await api.putAccessProfile(profile, "*")).value;
    } catch (error) {
      // A concurrent owner may have created the same preset. Only a genuine
      // creation conflict is recoverable; network/authorization errors surface.
      const status = error instanceof Error && "status" in error ? error.status : undefined;
      if (status !== 409 && status !== 412) throw error;
      profile = (await api.getAccessProfile(profile.id)).value;
    }
    // Validate the persisted value as carefully as an existing profile.
    profile = resolveAccessLevel(input.level, [profile], input.customProfileId, input.knownTargets).profile;
  }
  return { profile, role: resolved.role };
}

/** Preset creation happens only on the explicit first selection. */
export async function changeAccessLevel(
  input: ChangeAccessLevelInput,
  api: AccessMutationApi = defaultApi,
): Promise<AccessChangeResult> {
  const undo = snapshotAccess(input.connection);
  const resolved = await ensureAccessLevelProfile(input, api);
  const profile = resolved.profile;
  await applySnapshot({ clientId: input.connection.id, profileId: profile.id, role: resolved.role }, undo, api);
  return {
    connection: { ...input.connection, profile_id: profile.id, role: resolved.role, access_mode: profile.access_mode },
    profile,
    undo,
  };
}

/** One-level undo restores the exact former binding (including no binding). */
export async function restoreAccess(
  snapshot: AccessSnapshot,
  currentConnection: ClientInventoryItem,
  api: AccessMutationApi = defaultApi,
): Promise<ClientInventoryItem> {
  const current = snapshotAccess(currentConnection);
  await applySnapshot(snapshot, current, api);
  return {
    ...currentConnection,
    profile_id: snapshot.profileId,
    role: snapshot.role,
    // This field is unknown until the inventory is reloaded; don't retain the
    // access_mode from the profile we just unbound.
    access_mode: null,
  };
}
