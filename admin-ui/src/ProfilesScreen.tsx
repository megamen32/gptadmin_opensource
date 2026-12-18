import { useEffect, useRef, useState } from "react";
import {
  ApiError, getAccessInventory, getAccessProfile, getAccessProfiles, getClients,
  getProfileToolCatalog, putAccessProfile,
  type AccessMode, type AccessProfile, type ClientInventoryItem, type ExternalWorkspaceRef, type ProfileToolCatalog,
} from "./api";
import { connectionInventory, type ConnectionMachine } from "./connectionData";
import { logicalConnections } from "./connections";
import { ProfileToolTree, type Kind } from "./ProfileToolTree";
import { machineSources } from "./profileToolTreeModel";
import { changeAccess, changeMachineAccess, changeSelection, rootSelection } from "./profileToolSelection";
import {
  copyProfile, emptyWorkspace, isReadyProfile, newProfile, profileRootChips,
  profileToolSources, readyProfiles, setFolderAclEnabled, supportsProfileRootTools,
} from "./profileEditorModel";
import "./ProfilesScreen.css";

type State = "loading" | "ready" | "empty" | "error" | "stale" | "reloading";

const splitList = (value: string) => value.split(",").map((item) => item.trim()).filter(Boolean);
const splitRoots = (value: string) => value.split("\n").map((item) => item.trim()).filter(Boolean);
const errorMessage = (error: unknown, fallback: string) => error instanceof Error ? error.message : fallback;

/** Keep delimiters while typing; the policy still receives parsed values. */
function ListField({ label, values, lines = false, onChange }: { label: string; values: string[]; lines?: boolean; onChange: (values: string[]) => void }) {
  const [text, setText] = useState<string | null>(null);
  return <label>{label}<textarea rows={lines ? 3 : 2} value={text ?? values.join(lines ? "\n" : ", ")}
    onChange={(event) => { setText(event.target.value); onChange((lines ? splitRoots : splitList)(event.target.value)); }}
    onBlur={() => setText(null)} /></label>;
}

function ProfileEditor({ draft, saved, creating, state, message, saving, catalog, catalogError, machines, clients, onChange, onSave, onReload, onCopy, onCancel, onReloadCatalog }: {
  draft: AccessProfile;
  saved: AccessProfile | null;
  creating: boolean;
  state: State;
  message: string | null;
  saving: boolean;
  catalog: ProfileToolCatalog | null;
  catalogError: boolean;
  machines: ConnectionMachine[];
  clients: ClientInventoryItem[] | null;
  onChange: (profile: AccessProfile) => void;
  onSave: () => void;
  onReload: () => void;
  onCopy: () => void;
  onCancel: () => void;
  onReloadCatalog: () => void;
}) {
  const [treeError, setTreeError] = useState<string | null>(null);
  const [rulesText, setRulesText] = useState(() => draft.tool_rules === undefined ? "" : JSON.stringify(draft.tool_rules, null, 2));
  const [rulesError, setRulesError] = useState<string | null>(null);
  const builtin = !creating && isReadyProfile(draft.id);
  const stale = state === "stale" || state === "reloading";
  const disabled = builtin || saving || stale;
  const dirty = saved === null || JSON.stringify(draft) !== JSON.stringify(saved);
  const validId = Boolean(draft.id.trim()) && !(!saved && isReadyProfile(draft.id.trim()));
  const canSave = validId && Boolean(draft.name.trim()) && dirty && !disabled && !rulesError;
  const rootSupported = supportsProfileRootTools(draft, catalog);
  const root = rootSelection(draft.root_tools, catalog?.default_root_tools ?? [], catalog?.eligible_default_root_tools ?? []);
  const sources = catalog ? profileToolSources(draft, catalog, machines) : [];
  const hub = sources.find((source) => source.target === "hub");
  const treeSources = sources.filter((source) => source.target !== "hub");
  const rootChips = profileRootChips(draft, catalog);
  const using = clients === null ? null : logicalConnections(clients).filter((client) =>
    client.registered && client.profile_id === draft.id && !client.revoked_at && !["revoked", "expired"].includes(client.status),
  );

  function changeTool(target: string, tool: string | null, kind: Kind, checked: boolean): void {
    if (disabled || !catalog || (kind === "root" && !rootSupported)) return;
    const tools = catalog.sources.find((source) => source.target === target)?.tools.map((item) => item.name) ?? [];
    setTreeError(null);
    try {
      onChange(kind === "root" ? { ...draft, root_tools: changeSelection(root, target, tools, tool, checked) }
        : changeAccess(draft, target, tool, checked, tools));
    } catch (error) { setTreeError(errorMessage(error, "Не удалось изменить доступ.")); }
  }

  function changeMachine(machineId: string, checked: boolean): void {
    if (disabled || !catalog || catalog.truncated) return;
    setTreeError(null);
    try {
      onChange(changeMachineAccess(draft, machineSources(treeSources, machineId).map((source) => ({
        target: source.target, tools: source.tools.map((tool) => tool.name),
      })), checked));
    } catch (error) { setTreeError(errorMessage(error, "Не удалось изменить доступ к машине.")); }
  }

  function updateWorkspace(index: number, field: keyof ExternalWorkspaceRef, value: string): void {
    onChange({ ...draft, external_workspace_refs: draft.external_workspace_refs.map((item, current) => current === index ? { ...item, [field]: value } : item) });
  }

  function changeRules(value: string): void {
    setRulesText(value);
    try {
      const next = { ...draft };
      if (value.trim()) next.tool_rules = JSON.parse(value) as unknown;
      else delete next.tool_rules;
      onChange(next);
      setRulesError(null);
    } catch { setRulesError("Некорректный JSON правил."); }
  }

  return <form className="p2-editor" aria-label="Редактор профиля" onSubmit={(event) => { event.preventDefault(); if (canSave) onSave(); }}>
    <section className="p2-card p2-profile-heading">
      <div className="p2-heading-row">
        <div><h2>{creating ? "Новый профиль" : draft.name || draft.id}</h2><span className="p2-muted">{builtin ? "Готовый уровень" : dirty ? "Есть изменения" : "Сохранено"}</span></div>
        <div className="p2-actions">
          {builtin ? <button className="v2-button v2-primary" type="button" onClick={onCopy} disabled={saving}>Создать копию</button>
            : <button className="v2-button v2-primary" type="submit" disabled={!canSave}>{saving ? "Сохраняем…" : creating ? "Создать профиль" : "Сохранить профиль"}</button>}
          {creating && <button className="v2-text-button" type="button" onClick={onCancel} disabled={saving}>Отмена</button>}
        </div>
      </div>
      {stale && <div className="p2-callout" role="alert"><strong>Профиль устарел</strong><span>Загрузка актуальной версии заменит несохранённые изменения.</span>{message && <span>{message}</span>}<button className="v2-text-button" type="button" disabled={state === "reloading"} onClick={onReload}>{state === "reloading" ? "Загрузка…" : "Загрузить актуальную версию"}</button></div>}
      {message && !stale && <p className={message === "Профиль сохранён" ? "p2-success" : "p2-error"} role={message === "Профиль сохранён" ? "status" : "alert"}>{message}</p>}
      <fieldset disabled={disabled} className="p2-identity">
        <label>Название профиля<input value={draft.name} required onChange={(event) => onChange({ ...draft, name: event.target.value })} /></label>
        {creating && <label>Идентификатор профиля<input value={draft.id} required onChange={(event) => onChange({ ...draft, id: event.target.value })} /></label>}
        <label>Режим доступа<select value={draft.access_mode} onChange={(event) => onChange({ ...draft, access_mode: event.target.value as AccessMode })}><option value="readonly">Только чтение</option><option value="full">Полный доступ</option></select></label>
      </fieldset>
      {!saved && draft.id && isReadyProfile(draft.id.trim()) && <p className="p2-error" role="alert">Этот идентификатор занят готовым уровнем.</p>}
      <div className="p2-usage"><span className="p2-muted">Используют:</span>{using === null ? <span className="p2-muted">нет данных</span> : using.length ? using.map((client) => <a className="p2-client-chip" key={client.id} href="#clients" title={client.client_id}>{client.label}</a>) : <span className="p2-muted">нет подключений</span>}</div>
      <div className="p2-root-preview"><h3>Наверху у клиента{rootSupported && rootChips.length > 0 ? ` · ${rootChips.length}` : ""}</h3>
        {rootSupported && <label>Корневые инструменты<select aria-label="Режим корневых инструментов" disabled={disabled || !catalog} value={draft.root_tools == null ? "inherit" : draft.root_tools.length === 0 ? "empty" : "explicit"} onChange={(event) => onChange({ ...draft, root_tools: event.target.value === "inherit" ? null : event.target.value === "empty" ? [] : [...root] })}><option value="inherit">Наследовать</option><option value="explicit">Явный список</option><option value="empty">Пустой список</option></select></label>}
        {!rootSupported || (!catalog && draft.root_tools == null) ? <span className="p2-muted">нет данных</span>
          : rootChips.length ? <div className="p2-chip-list">{rootChips.map((chip) => <code key={chip.key} className={`p2-root-chip ${chip.allowed === false ? "is-denied" : ""}`} title={`${chip.key}${chip.allowed === false ? " · доступ не разрешён" : ""}`}>{chip.label}</code>)}</div>
            : <span className="p2-muted">Ничего не выбрано</span>}
      </div>
    </section>
    <section className="p2-card p2-hub-tools" aria-label="Инструменты GPT Admin">
      <h3>GPT Admin <span>· нажмите, чтобы разрешить{rootSupported ? " · ★ = наверху" : ""}</span></h3>
      {hub?.tools.length ? <div className="p2-chip-list">{hub.tools.map((tool) => <span className={`p2-tool-chip ${tool.allowed ? "is-allowed" : ""}`} key={tool.name}>
        <button type="button" aria-label={`Доступ: hub/${tool.name}`} aria-pressed={tool.allowed} disabled={disabled} onClick={() => changeTool("hub", tool.name, "allowed", !tool.allowed)}>{tool.name}</button>
        {rootSupported && <button type="button" className={`p2-star ${tool.root ? "is-root" : ""}`} aria-label={`Наверху: hub/${tool.name}`} aria-pressed={tool.root} disabled={disabled} onClick={() => changeTool("hub", tool.name, "root", !tool.root)}>★</button>}
      </span>)}</div> : <span className="p2-muted">{catalog || catalogError ? "нет данных" : "Загрузка инструментов…"}</span>}
    </section>
    {treeError && <p className="p2-callout p2-error" role="alert">{treeError}</p>}
    {catalogError ? <section className="p2-card p2-callout" role="status"><span>Каталог инструментов: нет данных. Права профиля сохранены.</span><button className="v2-text-button" type="button" onClick={onReloadCatalog}>Повторить загрузку каталога</button></section>
      : catalog ? <section className="p2-card p2-tree-card" aria-label="Машины, MCP и инструменты">
        {catalog.truncated && <p className="p2-catalog-warning">Каталог неполный · выбор всей машины недоступен</p>}
        <ProfileToolTree sources={treeSources} rootSupported={rootSupported} disabled={disabled} catalogComplete={!catalog.truncated} onMachine={changeMachine}
          onSource={(target, kind, checked) => changeTool(target, null, kind, checked)}
          onTool={(target, tool, kind, checked) => changeTool(target, tool, kind, checked)} />
      </section> : <section className="p2-card" role="status">Загрузка каталога инструментов…</section>}
    <details className="p2-card p2-advanced"><summary>Расширенные</summary>
      <fieldset disabled={disabled}>
        {!creating && <label>Идентификатор профиля<input value={draft.id} disabled /></label>}
        <ListField label="Разрешённые цели" values={draft.allowed_targets} onChange={(values) => onChange({ ...draft, allowed_targets: values })} />
        <ListField label="Разрешённые инструменты" values={draft.allowed_tools} onChange={(values) => onChange({ ...draft, allowed_tools: values })} />
        <label>Набор инструкций<input value={draft.instruction_set_id ?? "default"} onChange={(event) => onChange({ ...draft, instruction_set_id: event.target.value })} /></label>
        <label>Режим выполнения<select value={draft.access_mode === "readonly" ? "read_only" : draft.approval_mode ?? "bounded_autonomous"} disabled={draft.access_mode === "readonly"} onChange={(event) => onChange({ ...draft, approval_mode: event.target.value })}><option value="unrestricted">Без дополнительных ограничений</option><option value="read_only">Только чтение</option><option value="ask_before_write">Подтверждать изменения</option><option value="bounded_autonomous">Ограниченная автономность</option></select></label>
        <label>Правила по аргументам (JSON)<textarea rows={5} value={rulesText} aria-invalid={Boolean(rulesError)} aria-describedby={rulesError ? "profile-rules-error" : undefined} onChange={(event) => changeRules(event.target.value)} /></label>
        {rulesError && <p id="profile-rules-error" className="p2-error" role="alert">{rulesError}</p>}
        <fieldset className="p2-folders"><legend>Доступ к папкам</legend>
          <label className="p2-checkbox-label"><input type="checkbox" aria-label="Ограничить доступ к папкам" checked={draft.read_roots !== undefined || draft.write_roots !== undefined} onChange={(event) => onChange(setFolderAclEnabled(draft, event.target.checked))} />Ограничить доступ к папкам</label>
          {(draft.read_roots !== undefined || draft.write_roots !== undefined) && <>
            <ListField label="Папки для чтения" lines values={draft.read_roots ?? []} onChange={(values) => onChange({ ...draft, read_roots: values })} />
            <ListField label="Папки для записи" lines values={draft.write_roots ?? []} onChange={(values) => onChange({ ...draft, write_roots: values })} />
            <p className="p2-muted">Одна папка на строку. Пустой список запрещает соответствующую операцию.</p>
          </>}
        </fieldset>
        <fieldset className="p2-workspaces"><legend>Внешние рабочие пространства</legend>
          {draft.external_workspace_refs.map((workspace, index) => <div className="p2-workspace" key={index}>
            <div className="p2-heading-row"><strong>Рабочее пространство {index + 1}</strong><button className="v2-text-button" type="button" aria-label={`Удалить рабочее пространство ${index + 1}`} onClick={() => onChange({ ...draft, external_workspace_refs: draft.external_workspace_refs.filter((_, current) => current !== index) })}>Удалить</button></div>
            <div className="p2-workspace-fields">
              <label>Машина<input aria-label={`Рабочее пространство ${index + 1}: machine id`} required value={workspace.machine_id} onChange={(event) => updateWorkspace(index, "machine_id", event.target.value)} /></label>
              <label>Путь<input aria-label={`Рабочее пространство ${index + 1}: путь`} required value={workspace.workspace_path} onChange={(event) => updateWorkspace(index, "workspace_path", event.target.value)} /></label>
              <label>Стартовый документ<input aria-label={`Рабочее пространство ${index + 1}: startup document`} value={workspace.startup_document} onChange={(event) => updateWorkspace(index, "startup_document", event.target.value)} /></label>
              <label>Цель Shell<input aria-label={`Рабочее пространство ${index + 1}: shell target`} required value={workspace.shell_target} onChange={(event) => updateWorkspace(index, "shell_target", event.target.value)} /></label>
            </div>
          </div>)}
          <button className="v2-button" type="button" onClick={() => onChange({ ...draft, external_workspace_refs: [...draft.external_workspace_refs, emptyWorkspace()] })}>Добавить рабочее пространство</button>
        </fieldset>
      </fieldset>
    </details>
  </form>;
}

export default function ProfilesScreen() {
  const [profiles, setProfiles] = useState<AccessProfile[]>([]);
  const [listState, setListState] = useState<State>("loading");
  const [listError, setListError] = useState<string | null>(null);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [draft, setDraft] = useState<AccessProfile | null>(null);
  const [saved, setSaved] = useState<AccessProfile | null>(null);
  const [etag, setEtag] = useState<string | null>(null);
  const [profileState, setProfileState] = useState<State>("empty");
  const [message, setMessage] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);
  const [saving, setSaving] = useState(false);
  const [editorVersion, setEditorVersion] = useState(0);
  const [catalog, setCatalog] = useState<ProfileToolCatalog | null>(null);
  const [catalogError, setCatalogError] = useState(false);
  const [machines, setMachines] = useState<ConnectionMachine[]>([]);
  const [clients, setClients] = useState<ClientInventoryItem[] | null>(null);
  const requestNumber = useRef(0);
  const listRequest = useRef(0);
  const catalogRequest = useRef(0);
  const mounted = useRef(true);
  const savingNow = useRef(false);

  async function loadProfile(id: string, keepStaleDraft = false): Promise<void> {
    const request = ++requestNumber.current;
    setSelectedId(id); setCreating(false); setMessage(null);
    if (keepStaleDraft) setProfileState("reloading");
    else { setProfileState("loading"); setDraft(null); setSaved(null); setEtag(null); }
    try {
      const result = await getAccessProfile(id);
      if (!mounted.current || request !== requestNumber.current) return;
      setDraft(result.value); setSaved(result.value); setEtag(result.etag); setProfileState("ready"); setEditorVersion((current) => current + 1);
    } catch (error) {
      if (!mounted.current || request !== requestNumber.current) return;
      setProfileState(keepStaleDraft ? "stale" : "error"); setMessage(errorMessage(error, "Не удалось загрузить профиль."));
    }
  }

  async function loadProfiles(selectFirst = false): Promise<void> {
    const selection = requestNumber.current;
    const request = ++listRequest.current;
    setListState("loading"); setListError(null);
    try {
      const result = await getAccessProfiles();
      if (!mounted.current || request !== listRequest.current) return;
      setProfiles(result); setListState(result.length ? "ready" : "empty");
      if (selectFirst && selection === requestNumber.current && result[0]) void loadProfile(result.find((profile) => !isReadyProfile(profile.id))?.id ?? result[0].id);
    } catch (error) {
      if (!mounted.current || request !== listRequest.current) return;
      setListState("error"); setListError(errorMessage(error, "Не удалось загрузить профили."));
    }
  }

  async function loadCatalog(): Promise<void> {
    const request = ++catalogRequest.current;
    setCatalogError(false);
    try { const result = await getProfileToolCatalog(); if (mounted.current && request === catalogRequest.current) setCatalog(result); }
    catch { if (mounted.current && request === catalogRequest.current) setCatalogError(true); }
  }

  useEffect(() => {
    mounted.current = true;
    let active = true;
    void loadProfiles(true);
    void loadCatalog();
    void getAccessInventory().then((inventory) => { if (active) setMachines(connectionInventory(inventory).machines); }).catch(() => { /* Canonical targets still group sources; no invented host names. */ });
    void getClients().then((result) => { if (active) setClients(result); }).catch(() => { /* Usage is optional and remains "нет данных". */ });
    return () => { active = false; mounted.current = false; requestNumber.current += 1; listRequest.current += 1; catalogRequest.current += 1; };
  }, []);

  function startCreate(source?: AccessProfile): void {
    requestNumber.current += 1;
    setCreating(true); setSelectedId(null); setSaved(null); setEtag("*"); setProfileState("ready"); setMessage(null); setEditorVersion((current) => current + 1);
    setDraft(source ? copyProfile(source, profiles.map((profile) => profile.id)) : newProfile(catalog?.root_tools_supported ?? (saved?.root_tools !== undefined || profiles.some((profile) => profile.root_tools !== undefined))));
  }

  async function saveProfile(): Promise<void> {
    if (!draft || !etag || savingNow.current || profileState !== "ready" || !draft.id.trim() || !draft.name.trim() || isReadyProfile(draft.id.trim())) return;
    const request = requestNumber.current;
    savingNow.current = true; setSaving(true); setMessage(null);
    try {
      const result = await putAccessProfile(draft, etag);
      if (!mounted.current) return;
      listRequest.current += 1;
      setProfiles((current) => current.some((profile) => profile.id === result.value.id) ? current.map((profile) => profile.id === result.value.id ? result.value : profile) : [...current, result.value]);
      setListState("ready");
      if (request !== requestNumber.current) return;
      setDraft(result.value); setSaved(result.value); setEtag(result.etag); setSelectedId(result.value.id); setCreating(false); setProfileState("ready"); setMessage("Профиль сохранён"); setEditorVersion((current) => current + 1);
    } catch (error) {
      if (!mounted.current || request !== requestNumber.current) return;
      if (error instanceof ApiError && error.status === 412) {
        setProfileState(creating ? "ready" : "stale");
        setMessage(creating ? "Этот идентификатор уже занят. Укажите другой." : null);
      } else {
        setProfileState("ready");
        setMessage(errorMessage(error, "Не удалось сохранить профиль."));
      }
    } finally { savingNow.current = false; if (mounted.current) setSaving(false); }
  }

  const usage = clients === null ? null : logicalConnections(clients).filter((client) => client.registered && !client.revoked_at && !["expired", "revoked"].includes(client.status));

  function profileRow(profile: AccessProfile, label: string, color: string) {
    const count = usage?.filter((client) => client.profile_id === profile.id).length;
    return <button type="button" key={profile.id} className={`p2-profile-row ${selectedId === profile.id ? "is-selected" : ""}`} aria-current={selectedId === profile.id ? "true" : undefined} onClick={() => void loadProfile(profile.id)}>
      <span className="p2-profile-dot" style={{ backgroundColor: color }} aria-hidden="true" /><span className="p2-profile-label">{label}</span><span className="p2-profile-count" title="Подключений">{count ?? "—"}</span>
    </button>;
  }

  return <div className="v2-page p2-page">
    <header className="p2-page-heading"><h1>Профили</h1><button className="v2-button v2-primary" type="button" onClick={() => startCreate()} disabled={saving}>+ Новый профиль</button></header>
    <div className="p2-layout">
      <aside className="p2-sidebar" aria-label="Список профилей">
        <section className="p2-card p2-profile-list">
          <h2>Готовые</h2>{readyProfiles.map((preset) => { const profile = profiles.find((item) => item.id === preset.id); return profile ? profileRow(profile, preset.name, preset.color)
            : <div className="p2-profile-row is-unavailable" key={preset.id}><span className="p2-profile-dot" style={{ backgroundColor: preset.color }} aria-hidden="true" /><span className="p2-profile-label">{preset.name}</span><span className="p2-muted">нет данных</span></div>; })}
          <h2>Свои</h2>{profiles.filter((profile) => !isReadyProfile(profile.id)).map((profile) => profileRow(profile, profile.name || profile.id, "#FF9F0A"))}
          {listState === "loading" && <p className="p2-list-state" role="status">Загрузка профилей…</p>}
          {listState === "ready" && !profiles.some((profile) => !isReadyProfile(profile.id)) && <p className="p2-list-state">Своих профилей пока нет</p>}
          {listState === "empty" && <div className="p2-list-state"><p>Профилей пока нет</p>{!creating && <button className="v2-text-button" type="button" onClick={() => startCreate()}>Создать профиль</button>}</div>}
          {listState === "error" && <div className="p2-list-state" role="alert"><strong>Не удалось загрузить профили</strong><p>{listError}</p><button className="v2-text-button" type="button" onClick={() => void loadProfiles(!draft)}>Повторить загрузку профилей</button></div>}
        </section>
        <section className="p2-card p2-cleanup" aria-label="Старые тестовые профили"><span className="p2-cleanup-icon" aria-hidden="true">▦</span><span>Старые тестовые<br /><span className="p2-muted">нет данных</span></span></section>
      </aside>
      <section className="p2-detail" aria-label="Выбранный профиль">
        {draft ? <ProfileEditor key={editorVersion} draft={draft} saved={saved} creating={creating} state={profileState} message={message} saving={saving} catalog={catalog} catalogError={catalogError} machines={machines} clients={clients}
          onChange={setDraft} onSave={() => void saveProfile()} onReload={() => { if (selectedId) void loadProfile(selectedId, true); }} onReloadCatalog={() => void loadCatalog()}
          onCopy={() => startCreate(draft)} onCancel={() => { if (profiles[0]) void loadProfile(profiles[0].id); else { requestNumber.current += 1; setDraft(null); setCreating(false); setProfileState("empty"); } }} />
          : profileState === "error" ? <div className="p2-card p2-callout" role="alert"><span>{message}</span><button className="v2-text-button" type="button" onClick={() => { if (selectedId) void loadProfile(selectedId); }}>Повторить загрузку профиля</button></div>
            : <div className="p2-card p2-empty" role="status">{profileState === "loading" || listState === "loading" ? "Загрузка профиля…" : "Выберите профиль из списка"}</div>}
      </section>
    </div>
  </div>;
}
