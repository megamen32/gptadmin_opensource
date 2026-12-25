import { useEffect, useRef, useState } from "react";
import PairConfirmationPanel from "./PairConfirmationPanel";
import {
  ApiError, getAccessAudit, getAccessInventory, getAccessProfiles, getClientAccess, getConnectionPage, getConnectionCredentialsPage,
  type AccessAuditEvent, type AccessProfile, type ConnectionPage,
} from "./api";
import { logicalConnections, type Connection } from "./connections";
import {
  accessLevelForConnection, accessLevelLabel, isBuiltinProfile, parseFolderRoots, toggleMachineTargets,
  type AccessLevel, type ConnectionProfilePatch,
} from "./accessLevels";
import { AccessMutationError, accessResultConnection, renameOAuthConnection, changeAccessLevel, changeAccessScope, pendingAccessChange, recoverAccessChange, retryAccessChange, restoreAccess, revokeAccessConnection, undoSnapshot, type AccessChangeResult, type AccessSnapshot } from "./accessMutations";
import { canManageConnection, connectionDenials, connectionInventory, connectionStatus, foldersSummary, machineAccessState } from "./connectionData";
import AccessLevelPicker from "./AccessLevelPicker";
import ConnectionProfiles from "./ConnectionProfiles";
import ConnectionPublishing from "./ConnectionPublishing";
import NewConnectionSheet from "./NewConnectionSheet";
import V2Dialog from "./V2Dialog";

type Inventory = ReturnType<typeof connectionInventory>;
type Audit = { events: AccessAuditEvent[]; total: number | null; total_exact?: boolean; since: number; until: number };

function errorText(error: unknown): string { return error instanceof Error ? error.message : "Не удалось сохранить изменение."; }
function selectedFromHash(): string { return new URLSearchParams(window.location.hash.split("?")[1] || "").get("client") || ""; }
function capabilityReason(code: string | undefined): string {
  const reasons: Record<string, string> = {
    delegated_profile_revision_is_pinned: "Профиль закреплён в выданных credentials. Для изменения доступа нужно переподключение.",
    owner_confirmed_reconnect_required: "Уровень «Владелец» требует нового подтверждённого подключения.",
    readonly_credential_requires_reconnect: "Эти credentials выданы только для чтения. Для расширения доступа нужно переподключение.",
    authority_readonly: "Изменения временно недоступны на этой ноде.",
    owner_required: "Для изменения подключения нужен доступ владельца.",
    connection_inactive: "Подключение неактивно.",
  };
  return code ? reasons[code] || "Это действие недоступно для выбранного подключения." : "";
}
function contactText(at: number | null | undefined): string {
  return at == null ? "Последний контакт: нет данных" : "Последний наблюдавшийся контакт: " + new Intl.DateTimeFormat("ru-RU", { dateStyle: "short", timeStyle: "short" }).format(new Date(at * 1000));
}

function ClientMark({ client, large = false }: { client: Connection; large?: boolean }) {
  const isChatGPT = client.label.startsWith("ChatGPT ·");
  return <span aria-hidden="true" className={`v2-client-mark ${isChatGPT ? "is-chatgpt" : client.token_kind === "oauth" ? "" : "is-token"} ${large ? "is-large" : ""}`}>{client.label.slice(0, 1).toLocaleUpperCase("ru-RU")}</span>;
}

function FolderSheet({ profile, busy, onClose, onSave }: { profile: AccessProfile; busy: boolean; onClose: () => void; onSave: (patch: ConnectionProfilePatch) => Promise<void> }) {
  const [limitRead, setLimitRead] = useState(profile.read_roots !== undefined);
  const [limitWrite, setLimitWrite] = useState(profile.write_roots !== undefined);
  const [read, setRead] = useState((profile.read_roots || []).join("\n"));
  const [write, setWrite] = useState((profile.write_roots || []).join("\n"));
  const [error, setError] = useState("");
  async function save() {
    setError("");
    try {
      await onSave({ read_roots: limitRead ? parseFolderRoots(read) : undefined, ...(profile.access_mode === "readonly" ? {} : { write_roots: limitWrite ? parseFolderRoots(write) : undefined }) });
    } catch (failure) { setError(errorText(failure)); }
  }
  return <V2Dialog title="Доступ к папкам" busy={busy} onClose={onClose}>
    <p className="v2-muted">Одна папка на строку. Пустой список запрещает соответствующее действие.</p>
    <div className="v2-folder-fields">
      <label><input type="checkbox" checked={limitRead} disabled={busy || profile.read_roots !== undefined} onChange={(event) => setLimitRead(event.target.checked)} />Ограничить чтение</label>
      {limitRead && <label className="v2-folder-textarea">Папки для чтения<textarea aria-label="Папки для чтения" value={read} disabled={busy} onChange={(event) => setRead(event.target.value)} placeholder="/srv/project" /></label>}
      {profile.access_mode !== "readonly" && <><label><input type="checkbox" checked={limitWrite} disabled={busy || profile.write_roots !== undefined} onChange={(event) => setLimitWrite(event.target.checked)} />Ограничить запись</label>
        {limitWrite && <label className="v2-folder-textarea">Папки для записи<textarea aria-label="Папки для записи" value={write} disabled={busy} onChange={(event) => setWrite(event.target.value)} placeholder="/srv/project" /></label>}</>}
    </div>
    {error && <p className="v2-error" role="alert">{error}</p>}
    <div className="v2-dialog-actions"><button className="v2-button" type="button" onClick={onClose} disabled={busy}>Отмена</button><button className="v2-button v2-primary" type="button" disabled={busy} onClick={() => void save()}>{busy ? "Применяем…" : "Применить"}</button></div>
  </V2Dialog>;
}

export default function ConnectionsScreen() {
  const [clients, setClients] = useState<Connection[]>([]);
  const [profiles, setProfiles] = useState<AccessProfile[]>([]);
  const [selectedId, setSelectedId] = useState(selectedFromHash);
  const selectedIdRef = useRef(selectedId);
  selectedIdRef.current = selectedId;
  const [query, setQuery] = useState("");
  const [appliedQuery, setAppliedQuery] = useState("");
  const [showInactive, setShowInactive] = useState(false);
  const [nextCursor, setNextCursor] = useState<string | null>(null);
  const [pageSnapshot, setPageSnapshot] = useState("");
  const [totalClients, setTotalClients] = useState(0);
  const [moreClients, setMoreClients] = useState(false);
  const [pageError, setPageError] = useState("");
  const [credentialsOpen, setCredentialsOpen] = useState(false);
  const [credentialsPage, setCredentialsPage] = useState<ConnectionPage | null>(null);
  const [credentialsError, setCredentialsError] = useState("");
  const [credentialsBusy, setCredentialsBusy] = useState(false);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [inventory, setInventory] = useState<Inventory | null>(null);
  const [inventoryError, setInventoryError] = useState("");
  const [audit, setAudit] = useState<Audit | null>(null);
  const [auditError, setAuditError] = useState("");
  const [moreAudit, setMoreAudit] = useState(false);
  const [revision, setRevision] = useState(0);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [requiresRefresh, setRequiresRefresh] = useState(false);
  const [undo, setUndo] = useState<AccessSnapshot | null>(null);
  const [notice, setNotice] = useState("");
  const [customOpen, setCustomOpen] = useState(false);
  const [folderOpen, setFolderOpen] = useState(false);
  const [disconnectOpen, setDisconnectOpen] = useState(false);
  const [newOpen, setNewOpen] = useState(false);
  const mutationLock = useRef(false);
  const paginationLock = useRef(false);
  const generation = useRef(0);
  const clientsLock = useRef(false);
  const credentialsLock = useRef(false);
  useEffect(() => {
    const timer = window.setTimeout(() => setAppliedQuery(query.trim()), 250);
    return () => window.clearTimeout(timer);
  }, [query]);

  useEffect(() => {
    const controller = new AbortController();
    const current = ++generation.current;
    setLoading(true); setLoadError(""); setPageError(""); setError(""); setUndo(null); setNotice(""); setNextCursor(null);
    setInventory(null); setInventoryError(""); setAudit(null); setAuditError("");
    const until = Date.now();
    const since = until - 86_400_000;
    void Promise.all([getConnectionPage({ state: showInactive ? "all" : "active", query: appliedQuery, signal: controller.signal }), getAccessProfiles(controller.signal)]).then(async ([page, profileRows]) => {
      let next = logicalConnections(page.clients);
      const focus = selectedFromHash();
      // A direct link and an unresolved operation remain reviewable even if
      // that connection is inactive or lies beyond the current first page.
      if (focus && !appliedQuery && !next.some((client) => client.id === focus)) {
        const focused = await getConnectionPage({ state: "all", query: focus, limit: 200, signal: controller.signal });
        const exact = logicalConnections(focused.clients).find((client) => client.id === focus);
        if (exact) next = [exact, ...next];
      }
      if (controller.signal.aborted) return;
      setClients(next); setProfiles(profileRows); setNextCursor(page.next_cursor); setPageSnapshot(page.snapshot); setTotalClients(page.total);
      setSelectedId((id) => next.some((client) => client.id === id) ? id : next.find(canManageConnection)?.id || next[0]?.id || "");
      setRequiresRefresh(false);
    }).catch((failure) => { if (!controller.signal.aborted) setLoadError(errorText(failure)); })
      .finally(() => { if (!controller.signal.aborted) setLoading(false); });
    void getAccessInventory(controller.signal).then((value) => { if (!controller.signal.aborted) setInventory(connectionInventory(value)); })
      .catch((failure) => { if (!controller.signal.aborted) setInventoryError(errorText(failure)); });
    void getAccessAudit(Math.floor(since / 1000), 0, controller.signal).then((page) => {
      if (!controller.signal.aborted) setAudit({ ...page, since, until });
    }).catch((failure) => { if (!controller.signal.aborted) setAuditError(errorText(failure)); });
    return () => { controller.abort(); if (generation.current === current) generation.current += 1; };
  }, [revision, appliedQuery, showInactive]);

  const row = clients.find((client) => client.id === selectedId) || null;
  const [nameDraft, setNameDraft] = useState<{ id: string; value: string } | null>(null);
  const [authority, setAuthority] = useState<{ row: Connection; current: Connection } | null>(null);
  useEffect(() => {
    setAuthority(null);
    if (!row || loading || row.capabilities?.unavailable_reasons.change !== "authority_readonly") return;
    let active = true;
    void getClientAccess(row.id).then(({ access, capabilities }) => {
      if (active) setAuthority({ row, current: { ...row, ...(typeof access.alias === "string" ? { bootstrap_label: access.alias, label: access.alias } : {}), capabilities, role: access.role, profile_id: access.profile_id || null,
        access_mode: access.access_mode, binding_revision: access.binding_revision, status: access.state } });
    }).catch((failure) => { if (active) setError(errorText(failure)); });
    return () => { active = false; };
  }, [row, loading]);
  const selected = authority && authority.row === row ? authority.current : row;
  const profile = profiles.find((item) => item.id === selected?.profile_id);
  const level = selected ? accessLevelForConnection(selected, profiles) : "custom";
  const pending = selected ? pendingAccessChange(selected.id) : null;
  const canManage = Boolean(selected && canManageConnection(selected)) && !pending && !requiresRefresh && !loading && !loadError;
  const canScope = canManage && Boolean(selected?.capabilities?.editable_constraints.length);
  const visible = clients.filter((client) => `${client.label} ${client.id} ${accessLevelLabel(accessLevelForConnection(client, profiles))}`.toLocaleLowerCase("ru-RU").includes(query.trim().toLocaleLowerCase("ru-RU")));
  const customProfiles = profiles.filter((item) => !isBuiltinProfile(item) && selected?.capabilities?.available_profiles.some((available) => available.id === item.id && available.version === item.version));
  const denials = audit && selected ? connectionDenials(audit.events, selected, audit.since, audit.until) : [];
  const auditComplete = audit !== null && audit.total_exact === true && audit.total !== null && audit.events.length === audit.total;
  const auditHasMore = audit !== null && audit.total !== null && audit.events.length < audit.total;
  const canRevoke = Boolean(selected?.capabilities?.can_revoke_connection && !selected.revoked_at && !["revoked", "expired"].includes(selected.status)) && !pending;

  useEffect(() => {
    setCredentialsPage(null); setCredentialsError("");
    if (!credentialsOpen || selected?.token_kind !== "oauth") return;
    const controller = new AbortController();
    setCredentialsBusy(true);
    void getConnectionCredentialsPage(selected.id, { signal: controller.signal }).then((page) => {
      if (!controller.signal.aborted) setCredentialsPage(page);
    }).catch((failure) => { if (!controller.signal.aborted) setCredentialsError(errorText(failure)); })
      .finally(() => { if (!controller.signal.aborted) setCredentialsBusy(false); });
    return () => controller.abort();
  }, [credentialsOpen, selectedId, selected?.binding_revision, revision]);

  function chooseClient(id: string) {
    if (mutationLock.current) return;
    setNameDraft(null); setSelectedId(id); window.history.replaceState(null, "", "#clients?client=" + encodeURIComponent(id)); setUndo(null); setError(""); setNotice(""); setCustomOpen(false); setFolderOpen(false); setDisconnectOpen(false); setCredentialsOpen(false);
  }

  function recordChange(result: AccessChangeResult) {
    setClients((items) => items.map((item) => item.id === result.connection.id ? { ...item, ...result.connection } : item));
    setProfiles((items) => [...items.filter((item) => item.id !== result.profile.id), result.profile]);
    setUndo(result.undo); setNotice(""); setCustomOpen(false);
  }

  function recordFailure(failure: unknown) {
    setError(errorText(failure));
    if ((failure instanceof AccessMutationError && failure.refreshRequired) || (failure instanceof ApiError && [409, 412, 428].includes(failure.status))) setRequiresRefresh(true);
  }

  async function saveName() {
    if (!selected || nameDraft?.id !== selected.id || mutationLock.current || pending || requiresRefresh || loading) return;
    mutationLock.current = true; setBusy(true); setError(""); setNotice("");
    try {
      const updated = await renameOAuthConnection(selected, nameDraft.value);
      setClients((items) => items.map((item) => item.id === updated.id
        ? { ...item, ...updated, label: updated.bootstrap_label || item.label } : item));
      setNameDraft(null); setNotice("Имя сохранено.");
    } catch (failure) { recordFailure(failure); }
    finally { mutationLock.current = false; setBusy(false); }
  }

  async function applyLevel(next: AccessLevel, customProfileId?: string) {
    if (!selected || !canManage || mutationLock.current) return;
    if (next === "custom" && !customProfileId) { setCustomOpen(true); return; }
    mutationLock.current = true; setBusy(true); setError(""); setUndo(null); setNotice("");
    try {
      recordChange(await changeAccessLevel({ connection: selected, level: next, profiles, customProfileId, knownTargets: inventory?.complete ? inventory.targets : undefined }));
    } catch (failure) { recordFailure(failure); }
    finally { mutationLock.current = false; setBusy(false); }
  }

  async function cancelChange() {
    if (!selected || !undo || mutationLock.current || requiresRefresh) return;
    mutationLock.current = true; setBusy(true); setError("");
    try {
      const restored = await restoreAccess(undo, selected);
      setClients((items) => items.map((item) => item.id === restored.id ? { ...item, ...restored } : item));
      setUndo(null); setNotice("Изменение отменено");
    } catch (failure) { recordFailure(failure); }
    finally { mutationLock.current = false; setBusy(false); }
  }

  async function saveScope(patchOrFactory: ConnectionProfilePatch | ((fresh: AccessProfile) => ConnectionProfilePatch)) {
    if (!selected || !canScope || !profile || mutationLock.current) return;
    mutationLock.current = true; setBusy(true); setError(""); setUndo(null); setNotice("");
    try {
      // The version the user reviewed is the write precondition. The server
      // copies its complete policy and binds it in the same authority commit.
      const patch = typeof patchOrFactory === "function" ? patchOrFactory(profile) : patchOrFactory;
      const result = await changeAccessScope(selected, profile, patch);
      recordChange(result); setFolderOpen(false);
    } catch (failure) { recordFailure(failure); throw failure; }
    finally { mutationLock.current = false; setBusy(false); }
  }

  async function toggleMachine(machineId: string) {
    if (!inventory?.complete) return;
    try { await saveScope((fresh) => ({ allowed_targets: toggleMachineTargets(fresh, inventory.machines, machineId, inventory.otherTargets) })); }
    catch { /* saveScope keeps the exact failure visible. */ }
  }

  async function disconnect() {
    if (!selected || !canRevoke || !disconnectOpen || mutationLock.current || requiresRefresh) return;
    mutationLock.current = true; setBusy(true); setError("");
    try {
      const revoked = await revokeAccessConnection(selected);
      setClients((items) => items.map((item) => item.id === selected.id ? { ...item, ...revoked } : item));
      setDisconnectOpen(false); setUndo(null); setNotice("Подключение отключено");
    } catch (failure) { setDisconnectOpen(false); recordFailure(failure); }
    finally { mutationLock.current = false; setBusy(false); }
  }

  async function recoverPending(retry: boolean) {
    if (!selected || !pending || mutationLock.current) return;
    mutationLock.current = true; setBusy(true); setError("");
    try {
      const result = await (retry ? retryAccessChange(selected.id) : recoverAccessChange(selected.id));
      const current = accessResultConnection(selected, result);
      setClients((items) => items.map((item) => item.id === current.id ? { ...item, ...current, label: current.bootstrap_label || item.label } : item));
      if (result.profile) setProfiles((items) => [...items.filter((item) => item.id !== result.profile!.id), result.profile!]);
      const changedAgain = result.current_access.binding_revision !== result.access.binding_revision;
      setUndo(!changedAgain && pending.action === "change" && !pending.request.undo_of && pending.request.alias === undefined ? undoSnapshot(result) : null);
      if (pending.request.alias !== undefined) setNameDraft(null);
      setRequiresRefresh(changedAgain);
      setNotice(changedAgain ? "Операция выполнена, затем доступ изменился ещё раз. Обновите данные." : "Результат операции восстановлен");
    } catch (failure) { recordFailure(failure); }
    finally { mutationLock.current = false; setBusy(false); }
  }

  async function loadMoreClients() {
    if (!nextCursor || clientsLock.current || busy) return;
    clientsLock.current = true; setMoreClients(true); setPageError("");
    const current = generation.current;
    try {
      const page = await getConnectionPage({ state: showInactive ? "all" : "active", query: appliedQuery, cursor: nextCursor });
      if (generation.current !== current) return;
      if (page.snapshot !== pageSnapshot) throw new Error("Список подключений изменился. Обновите его.");
      setClients((items) => [...items, ...logicalConnections(page.clients).filter((row) => !items.some((item) => item.id === row.id))]);
      setNextCursor(page.next_cursor); setTotalClients(page.total);
    } catch (failure) { if (generation.current === current) setPageError(errorText(failure)); }
    finally { clientsLock.current = false; setMoreClients(false); }
  }

  async function loadMoreCredentials() {
    if (!selected || !credentialsPage?.next_cursor || credentialsLock.current) return;
    credentialsLock.current = true; setCredentialsBusy(true); setCredentialsError("");
    const id = selected.id, current = generation.current;
    try {
      const page = await getConnectionCredentialsPage(id, { cursor: credentialsPage.next_cursor });
      if (generation.current !== current || selectedIdRef.current !== id) return;
      if (page.snapshot !== credentialsPage.snapshot) throw new Error("История обновилась. Закройте и откройте её снова.");
      setCredentialsPage({ ...page, clients: [...credentialsPage.clients, ...page.clients] });
    } catch (failure) { setCredentialsError(errorText(failure)); }
    finally { credentialsLock.current = false; setCredentialsBusy(false); }
  }

  async function loadMoreAudit() {
    if (!audit || paginationLock.current || auditComplete) return;
    paginationLock.current = true; setMoreAudit(true); setAuditError("");
    const current = generation.current;
    try {
      const page = await getAccessAudit(Math.floor(audit.since / 1000), audit.events.length);
      if (generation.current === current) setAudit({ ...audit, events: [...audit.events, ...page.events], total: page.total, total_exact: false });
    } catch (failure) { if (generation.current === current) setAuditError(errorText(failure)); }
    finally { paginationLock.current = false; setMoreAudit(false); }
  }

  return <div className="v2-page">
    <header className="v2-page-header"><h1>Подключения</h1><div className="v2-header-actions">
      <label className="v2-search"><svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="#6E6E73" strokeWidth="2" aria-hidden="true"><circle cx="11" cy="11" r="7" /><path d="M20 20l-4-4" /></svg><span className="v2-visually-hidden">Найти подключение</span><input type="search" value={query} disabled={busy} onChange={(event) => setQuery(event.target.value)} placeholder="Найти" /></label>
      <button className="v2-button v2-primary" type="button" onClick={() => setNewOpen(true)} disabled={loading || Boolean(loadError) || busy}>+ Выдать доступ</button>
      <button className="v2-icon-button" type="button" aria-label="Обновить подключения" title="Обновить" onClick={() => setRevision((value) => value + 1)} disabled={loading || busy || moreAudit}>↻</button>
    </div></header>
    <PairConfirmationPanel revision={revision} />
    <label className="v2-muted"><input type="checkbox" checked={showInactive} disabled={busy || loading || moreClients} onChange={(event) => setShowInactive(event.target.checked)} />Показать неактивные</label>
    {loadError && <div className="v2-error" role="alert">{loadError} <button className="v2-text-button" onClick={() => setRevision((value) => value + 1)}>Повторить</button></div>}
    {error && <div className="v2-error" role="alert">{error}{requiresRefresh && <button className="v2-text-button" onClick={() => setRevision((value) => value + 1)}>Обновить состояние</button>}</div>}
    {loading && <div className="v2-card v2-loading" role="status">Загрузка подключений…</div>}
    {!loading && !loadError && clients.length === 0 && <section className="v2-card"><h2>Подключений пока нет</h2><p className="v2-empty">Выдайте доступ новому агенту или подключите приложение по OAuth.</p></section>}
    {!loading && !loadError && clients.length > 0 && <div className="v2-connection-layout">
      <section className="v2-card v2-connection-list" aria-label="Список подключений">
        {visible.map((client) => { const clientLevel = accessLevelForConnection(client, profiles); return <button className={`v2-connection-row ${client.id === selectedId ? "is-selected" : ""}`} type="button" aria-label={`Открыть подключение ${client.label}`} aria-pressed={client.id === selectedId} key={client.id} onClick={() => chooseClient(client.id)} disabled={busy}>
          <ClientMark client={client} /><span className="v2-connection-row-copy"><strong>{client.label}</strong><small>{connectionStatus(client)}</small></span><span className={`v2-level-badge v2-level-badge--${clientLevel}`}>{accessLevelLabel(clientLevel)}</span>
        </button>; })}
        {visible.length === 0 && <p className="v2-empty">Подключений не найдено</p>}
        <p className="v2-muted">Найдено: {totalClients}</p>
        {nextCursor && <button className="v2-text-button" type="button" disabled={moreClients || busy} onClick={() => void loadMoreClients()}>{moreClients ? "Загружаем…" : "Ещё подключения"}</button>}
        {pageError && <p className="v2-error" role="alert">{pageError}</p>}
      </section>
      {selected && <section className="v2-connection-detail" aria-label="Выбранное подключение" aria-busy={busy}>
        <div className="v2-card v2-selected-client"><ClientMark client={selected} large /><div className="v2-selected-client-copy"><h2>{selected.label}</h2><code>{selected.id}</code></div>
          {undo && <span className="v2-applied" role="status">✓ Применено · <button type="button" disabled={busy || requiresRefresh} onClick={() => void cancelChange()}>Отменить</button></span>}
          {notice && <span className="v2-muted" role="status">{notice}</span>}
        </div>
        {selected.capabilities?.can_rename_connection && (nameDraft?.id === selected.id
          ? <form className="v2-card" onSubmit={(event) => { event.preventDefault(); void saveName(); }}>
            <label>Название подключения <input type="text" maxLength={80} value={nameDraft.value} onChange={(event) => setNameDraft({ id: selected.id, value: event.target.value })} /></label>
            <button type="submit" className="v2-button v2-primary" disabled={busy || loading || Boolean(pending) || requiresRefresh || new TextEncoder().encode(nameDraft.value.trim()).length > 80}>Сохранить имя</button>
            <button type="button" className="v2-button" disabled={busy} onClick={() => setNameDraft(null)}>Отмена</button>
          </form>
          : <button type="button" className="v2-button" disabled={busy || loading || Boolean(pending) || requiresRefresh} onClick={() => setNameDraft({ id: selected.id, value: selected.bootstrap_label ?? "" })}>Переименовать</button>)}

        <p className="v2-muted">{contactText(selected.last_seen_at)}</p>
        {pending && <div className="v2-card" role="status"><p>Сохранён запрос с неподтверждённым результатом. Проверьте его перед следующим изменением.</p><div className="v2-header-actions"><button className="v2-button v2-primary" type="button" disabled={busy} onClick={() => void recoverPending(false)}>Проверить результат</button><button className="v2-button" type="button" disabled={busy} onClick={() => void recoverPending(true)}>Повторить этот запрос</button></div></div>}
        <div className="v2-card"><h3>Уровень доступа</h3>
          <AccessLevelPicker value={customOpen ? "custom" : level} onChange={(next) => void applyLevel(next)} disabled={busy || !canManage} allowedLevels={selected.capabilities?.allowed_levels ?? []} unavailableReasons={Object.fromEntries(Object.entries(selected.capabilities?.unavailable_reasons ?? {}).map(([key, code]) => [key, capabilityReason(code)]))} />
          <p className="v2-level-legend">Точки: вызывать · писать · shell · секреты · админка</p>
          {selected.capabilities?.requires_reconnect && <p className="v2-notice">{capabilityReason(selected.capabilities.unavailable_reasons.change || selected.capabilities.unavailable_reasons.owner)}</p>}
          {!canManage && !requiresRefresh && !pending && <p className="v2-notice">{!selected.registered ? "Регистрация отсутствует. История токенов доступна для просмотра." : !selected.role ? "Роль подключения: нет данных. Изменение доступа недоступно." : ["revoked", "expired"].includes(selected.status) ? "Подключение неактивно." : capabilityReason(selected.capabilities?.unavailable_reasons.change) || "Для этого подключения изменение доступа недоступно."}</p>}
          {(customOpen || level === "custom") && canManage && <div className="v2-profile-select"><label htmlFor="connection-custom-profile">Свой профиль</label><select id="connection-custom-profile" value={level === "custom" && profile && !isBuiltinProfile(profile) ? profile.id : ""} disabled={busy} onChange={(event) => { if (event.target.value) void applyLevel("custom", event.target.value); }}><option value="">Выберите профиль</option>{customProfiles.map((item) => <option value={item.id} key={item.id}>{item.name || item.id}</option>)}</select>
            {customProfiles.length === 0 && <p className="v2-muted">Своих профилей пока нет. <a href="#profiles">Создать профиль</a></p>}
            {customOpen && <button className="v2-text-button" disabled={busy} type="button" onClick={() => setCustomOpen(false)}>Отменить выбор</button>}
          </div>}
          {level === "worker" && <p className="v2-muted">Разрешённые цели закреплены в профиле. Новые машины добавляются через «Профили».</p>}
        </div>
        {selected.registered && selected.profile_id && <ConnectionProfiles key={`${selected.id}:${selected.binding_revision}`} id={selected.id} disabled={busy || requiresRefresh || !!pending} onSaved={() => setRevision(value => value + 1)} />}
        {["owner", "admin"].includes(selected.role ?? "") && !["revoked", "expired"].includes(selected.status) && <ConnectionPublishing key={`publish:${selected.id}`} id={selected.id} disabledTools={selected.disabled_tools ?? []} disabled={busy || loading || requiresRefresh || !!pending}
          onSaved={(disabled_tools) => { setClients((items) => items.map((item) => item.id === selected.id ? { ...item, disabled_tools } : item)); }} />}
        <div className="v2-scope-grid"><div className="v2-card"><h3>Где</h3>
          {inventory?.machines.length && profile ? <div className="v2-chip-list">{inventory.machines.map((machine) => <button className="v2-machine-chip" key={machine.id} type="button" role="checkbox" aria-checked={machineAccessState(profile, machine)} aria-label={`${machine.name || machine.id}${machineAccessState(profile, machine) === "mixed" ? ": частичный доступ" : ""}`} disabled={busy || !canScope || !inventory.complete || machineAccessState(profile, machine) === false} onClick={() => void toggleMachine(machine.id)} title={machine.online === false ? "Машина не в сети" : undefined}>{machineAccessState(profile, machine) === "mixed" ? "− " : ""}{machine.name || machine.id}</button>)}</div> : <p className="v2-muted">нет данных</p>}
          {inventoryError && <p className="v2-muted">{inventoryError}</p>}
          {inventory && !inventory.complete && <p className="v2-muted">Каталог неполный. Изменение списка машин недоступно.</p>}
          <div className="v2-folder-summary"><span>Папки: <strong>{profile ? foldersSummary(profile) : "нет данных"}</strong></span><button className="v2-text-button" type="button" onClick={() => setFolderOpen(true)} disabled={!profile || !canScope || busy}>{profile && foldersSummary(profile) !== "все" ? "Изменить" : "Сузить"}</button></div>
        </div><div className="v2-card"><h3>Видит наверху</h3>{profile?.root_tools == null ? <p className="v2-muted">нет данных</p> : profile.root_tools.length === 0 ? <p className="v2-muted">Нет инструментов</p> : <div className="v2-chip-list">{profile.root_tools.map((tool) => <code className="v2-tool-chip" key={tool}>{tool}</code>)}</div>}</div></div>
        <div className="v2-card v2-denial-list"><h3>Отказы за сутки</h3>
          {!audit && <p className="v2-empty">{auditError ? "нет данных" : "Загрузка журнала…"}</p>}
          {audit && denials.length === 0 && <p className="v2-empty">{auditComplete ? "Отказов нет" : "В загруженной части отказов нет"}</p>}
          {denials.map((denial) => <div className="v2-denial-row" key={JSON.stringify([denial.target, denial.tool, denial.reason])}><span className="v2-denial-count">×{denial.count}</span><code>{denial.target}{denial.tool ? ` · ${denial.tool}` : ""}</code><span>{denial.reason}</span></div>)}
          {auditError && <p className="v2-muted">{auditError}</p>}
          {audit && !auditComplete && <div className="v2-denial-pagination"><span className="v2-muted">Часть журнала: {audit.events.length}{audit.total === null ? " событий" : ` из ${audit.total}`}</span>{auditHasMore && <button className="v2-text-button" type="button" disabled={moreAudit} onClick={() => void loadMoreAudit()}>{moreAudit ? "Загружаем…" : "Загрузить ещё"}</button>}</div>}
        </div>
        <div className="v2-detail-actions"><a href="#activity">История вызовов →</a><button type="button" className="v2-text-button v2-danger" onClick={() => setDisconnectOpen(true)} disabled={!canRevoke || busy || requiresRefresh}>Отключить подключение</button></div>
        {selected.token_kind === "oauth" && <div className="v2-card"><button className="v2-text-button" type="button" aria-expanded={credentialsOpen} disabled={busy} onClick={() => setCredentialsOpen((value) => !value)}>История credentials{selected.credentials_count !== undefined ? " · " + selected.credentials_count : ""}</button>
          {credentialsOpen && <div>{credentialsPage?.clients.map((credential) => <p key={credential.id}><code>{credential.id}</code> · {connectionStatus({ ...selected, ...credential })}</p>)}{credentialsPage?.total === 0 && <p className="v2-muted">История пуста.</p>}{credentialsBusy && <p className="v2-muted">Загрузка истории…</p>}{credentialsError && <p className="v2-error" role="alert">{credentialsError}</p>}{credentialsPage?.next_cursor && <button className="v2-text-button" type="button" disabled={credentialsBusy} onClick={() => void loadMoreCredentials()}>Ещё credentials</button>}<p className="v2-muted">История доступна только для просмотра. Для отключения всех credentials отзовите подключение.</p></div>}
        </div>}
      </section>}
    </div>}
    {folderOpen && profile && <FolderSheet key={`${selectedId}-${profile.id}`} profile={profile} busy={busy} onClose={() => setFolderOpen(false)} onSave={saveScope} />}
    {disconnectOpen && selected && <V2Dialog title="Отключить подключение?" busy={busy} onClose={() => setDisconnectOpen(false)}><p><strong>{selected.label}</strong></p><p className="v2-muted">{selected.token_kind === "oauth" ? "Все access и refresh credentials этого подключения перестанут приниматься. Для повторного доступа потребуется новое подключение." : "Эти credentials перестанут приниматься. Для повторного подключения потребуются новые."} Уже принятые операции продолжат выполнение.</p>{error && <p className="v2-error" role="alert">{error}</p>}<div className="v2-dialog-actions"><button className="v2-button" disabled={busy} type="button" onClick={() => setDisconnectOpen(false)}>Отмена</button><button className="v2-button v2-danger" disabled={busy} type="button" onClick={() => void disconnect()}>{busy ? "Отключаем…" : "Подтвердить отключение"}</button></div></V2Dialog>}
    {newOpen && <NewConnectionSheet profiles={profiles} knownTargets={inventory?.complete ? inventory.targets : undefined} onClose={() => setNewOpen(false)} onUnknown={() => setRevision((value) => value + 1)} onIssued={(token, issuedProfile) => { setProfiles((items) => [...items.filter((item) => item.id !== issuedProfile.id), issuedProfile]); setSelectedId(token.token_id); setRevision((value) => value + 1); }} />}
  </div>;
}
