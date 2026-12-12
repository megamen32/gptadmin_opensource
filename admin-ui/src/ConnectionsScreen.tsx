import { useEffect, useRef, useState } from "react";
import {
  getAccessAudit, getAccessInventory, getAccessProfile, getAccessProfiles, getClients, putAccessProfile, revokeMcpToken,
  type AccessAuditEvent, type AccessProfile,
} from "./api";
import { logicalConnections, type Connection } from "./connections";
import {
  accessLevelForConnection, accessLevelLabel, cloneConnectionProfile, isBuiltinProfile, parseFolderRoots, toggleMachineTargets,
  type AccessLevel, type ConnectionProfilePatch,
} from "./accessLevels";
import { AccessMutationError, changeAccessLevel, restoreAccess, type AccessChangeResult, type AccessSnapshot } from "./accessMutations";
import { canManageConnection, connectionDenials, connectionInventory, connectionStatus, foldersSummary, machineAccessState, profilePolicyMatches } from "./connectionData";
import AccessLevelPicker from "./AccessLevelPicker";
import NewConnectionSheet from "./NewConnectionSheet";
import V2Dialog from "./V2Dialog";

type Inventory = ReturnType<typeof connectionInventory>;
type Audit = { events: AccessAuditEvent[]; total: number | null; total_exact?: boolean; since: number; until: number };

function errorText(error: unknown): string { return error instanceof Error ? error.message : "Не удалось сохранить изменение."; }
function selectedFromHash(): string { return new URLSearchParams(window.location.hash.split("?")[1] || "").get("client") || ""; }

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
      <label><input type="checkbox" checked={limitRead} disabled={busy} onChange={(event) => setLimitRead(event.target.checked)} />Ограничить чтение</label>
      {limitRead && <label className="v2-folder-textarea">Папки для чтения<textarea aria-label="Папки для чтения" value={read} disabled={busy} onChange={(event) => setRead(event.target.value)} placeholder="/srv/project" /></label>}
      {profile.access_mode !== "readonly" && <><label><input type="checkbox" checked={limitWrite} disabled={busy} onChange={(event) => setLimitWrite(event.target.checked)} />Ограничить запись</label>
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
  const [query, setQuery] = useState("");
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

  useEffect(() => {
    const controller = new AbortController();
    const current = ++generation.current;
    setLoading(true); setLoadError(""); setError(""); setUndo(null); setNotice("");
    setInventory(null); setInventoryError(""); setAudit(null); setAuditError("");
    const until = Date.now();
    const since = until - 86_400_000;
    void Promise.all([getClients(), getAccessProfiles()]).then(([rows, profileRows]) => {
      if (controller.signal.aborted) return;
      const next = logicalConnections(rows);
      setClients(next); setProfiles(profileRows);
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
  }, [revision]);

  const selected = clients.find((client) => client.id === selectedId) || null;
  const profile = profiles.find((item) => item.id === selected?.profile_id);
  const level = selected ? accessLevelForConnection(selected, profiles) : "custom";
  const canManage = Boolean(selected && canManageConnection(selected)) && !requiresRefresh && !loading && !loadError;
  const visible = clients.filter((client) => `${client.label} ${client.id} ${accessLevelLabel(accessLevelForConnection(client, profiles))}`.toLocaleLowerCase("ru-RU").includes(query.trim().toLocaleLowerCase("ru-RU")));
  const customProfiles = profiles.filter((item) => !isBuiltinProfile(item));
  const denials = audit && selected ? connectionDenials(audit.events, selected, audit.since, audit.until) : [];
  const auditComplete = audit !== null && audit.total_exact === true && audit.total !== null && audit.events.length === audit.total;
  const auditHasMore = audit !== null && audit.total !== null && audit.events.length < audit.total;
  const canRevoke = Boolean(selected && ["managed_jwt", "durable"].includes(selected.token_kind) && !selected.revoked_at && !["revoked", "expired"].includes(selected.status));

  function chooseClient(id: string) {
    if (mutationLock.current) return;
    setSelectedId(id); setUndo(null); setError(""); setNotice(""); setCustomOpen(false); setFolderOpen(false); setDisconnectOpen(false);
  }

  function recordChange(result: AccessChangeResult) {
    setClients((items) => items.map((item) => item.id === result.connection.id ? { ...item, ...result.connection } : item));
    setProfiles((items) => [...items.filter((item) => item.id !== result.profile.id), result.profile]);
    setUndo(result.undo); setNotice(""); setCustomOpen(false);
  }

  function recordFailure(failure: unknown) {
    setError(errorText(failure));
    if (failure instanceof AccessMutationError && (failure.rollbackFailed || failure.outcomeUnknown)) setRequiresRefresh(true);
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
    if (!selected || !canManage || !selected.profile_id || mutationLock.current) return;
    mutationLock.current = true; setBusy(true); setError(""); setUndo(null); setNotice("");
    try {
      // Copy a fresh profile so opaque rules and one-sided folder ACLs survive.
      const fresh = (await getAccessProfile(selected.profile_id)).value;
      const patch = typeof patchOrFactory === "function" ? patchOrFactory(fresh) : patchOrFactory;
      const copy = cloneConnectionProfile(fresh, selected.id, patch, profiles.map((item) => item.id));
      const saved = (await putAccessProfile(copy, "*")).value;
      if (!profilePolicyMatches(copy, saved)) throw new Error("Сервер не подтвердил ограничения профиля. Подключение не изменено.");
      const result = await changeAccessLevel({ connection: selected, level: "custom", profiles: [...profiles, saved], customProfileId: saved.id });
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
      await revokeMcpToken(selected.id);
      setClients((items) => items.map((item) => item.id === selected.id ? { ...item, status: "revoked", revoked_at: Date.now() / 1000 } : item));
      setDisconnectOpen(false); setUndo(null); setNotice("Подключение отключено");
    } catch (failure) {
      const mutationError = new AccessMutationError("Результат отключения неизвестен. Обновите состояние подключения.", failure);
      if (mutationError.outcomeUnknown) { setDisconnectOpen(false); recordFailure(mutationError); }
      else recordFailure(failure);
    }
    finally { mutationLock.current = false; setBusy(false); }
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
      <label className="v2-search"><svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="#6E6E73" strokeWidth="2" aria-hidden="true"><circle cx="11" cy="11" r="7" /><path d="M20 20l-4-4" /></svg><span className="v2-visually-hidden">Найти подключение</span><input type="search" value={query} onChange={(event) => setQuery(event.target.value)} placeholder="Найти" /></label>
      <button className="v2-button v2-primary" type="button" onClick={() => setNewOpen(true)} disabled={loading || Boolean(loadError) || busy}>+ Выдать доступ</button>
      <button className="v2-icon-button" type="button" aria-label="Обновить подключения" title="Обновить" onClick={() => setRevision((value) => value + 1)} disabled={loading || busy || moreAudit}>↻</button>
    </div></header>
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
      </section>
      {selected && <section className="v2-connection-detail" aria-label="Выбранное подключение" aria-busy={busy}>
        <div className="v2-card v2-selected-client"><ClientMark client={selected} large /><div className="v2-selected-client-copy"><h2>{selected.label}</h2><code>{selected.id}</code></div>
          {undo && <span className="v2-applied" role="status">✓ Применено · <button type="button" disabled={busy || requiresRefresh} onClick={() => void cancelChange()}>Отменить</button></span>}
          {notice && <span className="v2-muted" role="status">{notice}</span>}
        </div>
        <div className="v2-card"><h3>Уровень доступа</h3>
          <AccessLevelPicker value={customOpen ? "custom" : level} onChange={(next) => void applyLevel(next)} disabled={busy || !canManage} />
          <p className="v2-level-legend">Точки: вызывать · писать · shell · секреты · админка</p>
          {!canManage && !requiresRefresh && <p className="v2-notice">{!selected.registered ? "Регистрация отсутствует. История токенов доступна для просмотра." : !selected.role ? "Роль подключения: нет данных. Изменение доступа недоступно." : ["revoked", "expired"].includes(selected.status) ? "Подключение неактивно." : "Для этого служебного подключения изменение доступа недоступно."}</p>}
          {(customOpen || level === "custom") && canManage && <div className="v2-profile-select"><label htmlFor="connection-custom-profile">Свой профиль</label><select id="connection-custom-profile" value={level === "custom" && profile && !isBuiltinProfile(profile) ? profile.id : ""} disabled={busy} onChange={(event) => { if (event.target.value) void applyLevel("custom", event.target.value); }}><option value="">Выберите профиль</option>{customProfiles.map((item) => <option value={item.id} key={item.id}>{item.name || item.id}</option>)}</select>
            {customProfiles.length === 0 && <p className="v2-muted">Своих профилей пока нет. <a href="#profiles">Создать профиль</a></p>}
            {customOpen && <button className="v2-text-button" disabled={busy} type="button" onClick={() => setCustomOpen(false)}>Отменить выбор</button>}
          </div>}
          {level === "worker" && <p className="v2-muted">Разрешённые цели закреплены в профиле. Новые машины добавляются через «Профили».</p>}
        </div>
        <div className="v2-scope-grid"><div className="v2-card"><h3>Где</h3>
          {inventory?.machines.length && profile ? <div className="v2-chip-list">{inventory.machines.map((machine) => <button className="v2-machine-chip" key={machine.id} type="button" role="checkbox" aria-checked={machineAccessState(profile, machine)} aria-label={`${machine.name || machine.id}${machineAccessState(profile, machine) === "mixed" ? ": частичный доступ" : ""}`} disabled={busy || !canManage || !inventory.complete} onClick={() => void toggleMachine(machine.id)} title={machine.online === false ? "Машина не в сети" : undefined}>{machineAccessState(profile, machine) === "mixed" ? "− " : ""}{machine.name || machine.id}</button>)}</div> : <p className="v2-muted">нет данных</p>}
          {inventoryError && <p className="v2-muted">{inventoryError}</p>}
          {inventory && !inventory.complete && <p className="v2-muted">Каталог неполный. Изменение списка машин недоступно.</p>}
          <div className="v2-folder-summary"><span>Папки: <strong>{profile ? foldersSummary(profile) : "нет данных"}</strong></span><button className="v2-text-button" type="button" onClick={() => setFolderOpen(true)} disabled={!profile || !canManage || busy}>{profile && foldersSummary(profile) !== "все" ? "Изменить" : "Сузить"}</button></div>
        </div><div className="v2-card"><h3>Видит наверху</h3>{profile?.root_tools == null ? <p className="v2-muted">нет данных</p> : profile.root_tools.length === 0 ? <p className="v2-muted">Нет инструментов</p> : <div className="v2-chip-list">{profile.root_tools.map((tool) => <code className="v2-tool-chip" key={tool}>{tool}</code>)}</div>}</div></div>
        <div className="v2-card v2-denial-list"><h3>Отказы за сутки</h3>
          {!audit && <p className="v2-empty">{auditError ? "нет данных" : "Загрузка журнала…"}</p>}
          {audit && denials.length === 0 && <p className="v2-empty">{auditComplete ? "Отказов нет" : "В загруженной части отказов нет"}</p>}
          {denials.map((denial) => <div className="v2-denial-row" key={JSON.stringify([denial.target, denial.tool, denial.reason])}><span className="v2-denial-count">×{denial.count}</span><code>{denial.target}{denial.tool ? ` · ${denial.tool}` : ""}</code><span>{denial.reason}</span></div>)}
          {auditError && <p className="v2-muted">{auditError}</p>}
          {audit && !auditComplete && <div className="v2-denial-pagination"><span className="v2-muted">Часть журнала: {audit.events.length}{audit.total === null ? " событий" : ` из ${audit.total}`}</span>{auditHasMore && <button className="v2-text-button" type="button" disabled={moreAudit} onClick={() => void loadMoreAudit()}>{moreAudit ? "Загружаем…" : "Загрузить ещё"}</button>}</div>}
        </div>
        <div className="v2-detail-actions"><a href="#activity">История вызовов →</a><button type="button" className="v2-text-button v2-danger" onClick={() => setDisconnectOpen(true)} disabled={!canRevoke || busy || requiresRefresh}>Отключить подключение</button></div>
        {selected.token_kind === "oauth" && <p className="v2-disconnect-note">Отзыв OAuth-подключения недоступен в текущем API.</p>}
      </section>}
    </div>}
    {folderOpen && profile && <FolderSheet key={`${selectedId}-${profile.id}`} profile={profile} busy={busy} onClose={() => setFolderOpen(false)} onSave={saveScope} />}
    {disconnectOpen && selected && <V2Dialog title="Отключить подключение?" busy={busy} onClose={() => setDisconnectOpen(false)}><p><strong>{selected.label}</strong></p><p className="v2-muted">Токен перестанет работать. Для повторного подключения потребуется новый токен.</p>{error && <p className="v2-error" role="alert">{error}</p>}<div className="v2-dialog-actions"><button className="v2-button" disabled={busy} type="button" onClick={() => setDisconnectOpen(false)}>Отмена</button><button className="v2-button v2-danger" disabled={busy} type="button" onClick={() => void disconnect()}>{busy ? "Отключаем…" : "Подтвердить отключение"}</button></div></V2Dialog>}
    {newOpen && <NewConnectionSheet profiles={profiles} knownTargets={inventory?.complete ? inventory.targets : undefined} onClose={() => setNewOpen(false)} onUnknown={() => setRevision((value) => value + 1)} onIssued={(token, issuedProfile) => { setProfiles((items) => [...items.filter((item) => item.id !== issuedProfile.id), issuedProfile]); setSelectedId(token.token_id); setRevision((value) => value + 1); }} />}
  </div>;
}
