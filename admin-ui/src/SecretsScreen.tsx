import { useEffect, useState } from "react";
import { getAccessProfiles, type AccessProfile } from "./api";

type Item = { secret_ref: string; name?: string; label: string; scope?: string[]; account?: string; created_at: string; visibility: "profile" | "shared" | "sets" | "decoy"; profile_id?: string; sets?: string[] };
type Result = { items?: Item[]; sets?: Record<string, string> };
type Fields = Record<string, string | boolean | number | string[]>;

export async function vault<T = Result>(action: string, fields: Fields = {}): Promise<T> {
  const response = await fetch("/admin/api/secrets", {
    method: "POST", cache: "no-store", credentials: "same-origin", redirect: "error",
    headers: { "Content-Type": "application/json" }, body: JSON.stringify({ action, ...fields }),
  });
  if (!response.ok) throw response.status;
  return response.json();
}

export default function SecretsScreen() {
  const [data, setData] = useState<Result>({});
  const [busy, setBusy] = useState(true);
  const [error, setError] = useState("");
  const [editing, setEditing] = useState<Item | "new" | null>(null);
  const [metadata, setMetadata] = useState(false);
  const [profiles, setProfiles] = useState<AccessProfile[]>([]);
  const audience = (item: Item) => item.visibility === "sets" ? `Наборы: ${item.sets?.map(id => data.sets?.[id] || "удалён").join(", ")}` : item.visibility === "decoy" ? "Приманка: значение ненастоящее, о чтении появится запись в журнале" : item.visibility === "shared" ? "Общий для разрешённых профилей" : `Профиль: ${profiles.find(p => p.id === item.profile_id)?.name || item.profile_id} (${item.profile_id})`;

  useEffect(() => {
    let active = true;
    Promise.all([vault("list"), getAccessProfiles()]).then(([result, available]) => {
      if (active) { setData(result); setProfiles(available); }
    }).catch(() => {
      if (active) setError("Хранилище недоступно. Проверьте вход администратора и доступность профилей.");
    }).finally(() => { if (active) setBusy(false); });
    return () => { active = false; };
  }, []);

  async function run(action: string, fields: Fields = {}) {
    setBusy(true); setError("");
    try {
      if (action === "list") setProfiles(await getAccessProfiles());
      setData(await vault(action, fields));
      setEditing(null);
    } catch (status) {
      if (status === 403) { setData({}); setEditing(null); }
      setError(status === 409 ? "Запись уже существует или изменилась. Обновите список." : status === 403 ? "Требуется вход администратора." : "Не удалось выполнить операцию.");
    } finally { setBusy(false); }
  }

  return <section className="v2-page">
    <header className="v2-page-header"><h1>Секреты</h1>{data.items && <div className="v2-header-actions">
      <button className="v2-button" disabled={busy} onClick={() => void run("list")}>Обновить</button>
      <button className="v2-button v2-primary" disabled={busy} onClick={() => { setMetadata(false); setEditing("new"); }}>Добавить секрет</button>
    </div>}</header>
    <p>Значения скрыты и недоступны для просмотра. Имя, сайт и аккаунт видны в списке.</p>
    {error && <p role="alert" className="v2-error">{error}</p>}
    {busy && !data.items && <p role="status">Загрузка…</p>}
    {data.items && <section className="v2-card"><h2>Наборы секретов</h2>
      <p>Один секрет может входить в несколько наборов. Выберите набор в разделе <a href="#clients">Подключения</a>.</p>
      <form onSubmit={event => {
        event.preventDefault(); const input = event.currentTarget.querySelector("input")!;
        void run("create_set", { name: input.value, confirm: true }); input.value = "";
      }}><label>Новый набор<input required maxLength={100} /></label><button className="v2-button" disabled={busy}>Создать набор</button></form>
      {Object.entries(data.sets ?? {}).map(([id, name]) => <div key={id}>{name}{" "}<button className="v2-text-button v2-danger" disabled={busy} onClick={() => {
        if (window.confirm(`Удалить набор «${name}»? Его подключения потеряют доступ. Значения сохранятся.`)) void run("delete_set", { secret_set: id, confirm: true });
      }}>Удалить набор</button></div>)}
    </section>}
    {editing && <form className="v2-card" autoComplete="off" key={editing === "new" ? "new" : editing.secret_ref} onSubmit={event => {
      event.preventDefault();
      const form = event.currentTarget;
      const value = form.querySelector<HTMLInputElement>("input[type=password]");
      const fields: Fields = Object.fromEntries(new FormData(form)) as Record<string, string>;
      if (editing === "new" || metadata) {
        const select = form.querySelector("select")!;
        const options = Array.from(select.selectedOptions);
        if (options.some(o => o.value === "shared" || o.value === "decoy") && options.length > 1) { setError("Выберите что-то одно: общий доступ, приманку или наборы."); return; }
        if (!window.confirm(`${metadata ? "Изменить" : "Добавить"} секрет «${fields.name}»? Доступ: ${options.map(o => o.text).join(", ")}.`)) return;
        if (select.value === "shared" || select.value === "decoy") fields.visibility = select.value;
        else { fields.visibility = "sets"; fields.sets = options.map(o => o.value); }
      } else if (!window.confirm(`Заменить значение «${editing.name}»? ${audience(editing)}. Прежняя ссылка перестанет работать.`)) return;
      if (editing !== "new") fields.ref = editing.secret_ref;
      void run(editing === "new" ? "add" : metadata ? "update" : "replace", { ...fields, ...(value ? { value: value.value } : {}), confirm: true });
      if (value) value.value = "";
    }}>
      {editing === "new" || metadata ? <>
        <label>Имя<input name="name" required defaultValue={editing === "new" ? "" : editing.name} /></label>
        <label>Кому доступен<select multiple required defaultValue={editing === "new" ? [] : editing.visibility === "shared" ? ["shared"] : editing.sets}>
          <option value="shared">Общий для разрешённых профилей</option>
          {editing === "new" && <option value="decoy">Приманка: видна как обычный секрет</option>}
          {Object.entries(data.sets ?? {}).map(([id, name]) => <option key={id} value={id}>{name}</option>)}
        </select></label>
        <p className="v2-muted">Выберите один или несколько наборов или только общий доступ. Owner видит все управляемые секреты. Для приманки впишите выдуманное значение и имя, которое не нужно ни одной настоящей задаче.</p>
        <label>Сайты или приложения через запятую<input name="scope" defaultValue={editing === "new" ? "" : editing.scope?.join(", ")} /></label>
        <label>Аккаунт<input name="account" defaultValue={editing === "new" ? "" : editing.account} /></label>
      </> : <><h2>{editing.name || editing.label}</h2><p>{audience(editing)}</p><input type="hidden" name="ref" value={editing.secret_ref} /></>}
  {!metadata && <label>Новое значение<input type="password" autoComplete="new-password" required /></label>}
      <button className="v2-button v2-primary" disabled={busy}>Сохранить</button>{" "}
      <button className="v2-button" type="button" onClick={() => setEditing(null)}>Отмена</button>
    </form>}
    {data.items?.length === 0 && <p className="v2-empty">Сохранённых секретов пока нет.</p>}
    {data.items?.map(item => <article className="v2-card" key={item.secret_ref} style={{ overflowWrap: "anywhere" }}>
      <h2>{item.name || item.label}</h2>
      <VaultHistory reference={item.secret_ref} />
      <VaultReveal reference={item.secret_ref} />
      <p>{audience(item)}</p>
      <p>{[item.scope?.join(", "), item.account, new Date(item.created_at).toLocaleString("ru-RU")].filter(Boolean).join(" · ")}</p>
      {item.visibility !== "profile" && item.visibility !== "decoy" && <button className="v2-button" disabled={busy} onClick={() => { setMetadata(true); setEditing(item); }}>Изменить</button>}{" "}
      {item.visibility === "profile" && !profiles.some(p => p.id === item.profile_id) ? <span className="v2-notice">Профиль недоступен. Доступ закрыт.</span> : <button className="v2-button" disabled={busy} onClick={() => { setMetadata(false); setEditing(item); }}>Заменить</button>}{" "}
      <button className="v2-text-button v2-danger" disabled={busy} onClick={() => {
        if (window.confirm(`Удалить «${item.name || item.label}» без возможности восстановления? ${audience(item)}.`)) void run("delete", { ref: item.secret_ref, confirm: true });
      }}>Удалить</button>
    </article>)}
  </section>;
}

type VaultBegin = { password?: boolean; publicKey?: Omit<PublicKeyCredentialRequestOptions, "challenge" | "allowCredentials"> & { challenge: string; allowCredentials?: Array<Omit<PublicKeyCredentialDescriptor, "id"> & {id: string}> } };
function VaultReveal({ reference }: { reference: string }) {
  const [open, setOpen] = useState(false);
  const [options, setOptions] = useState<VaultBegin>();
  const [value, setValue] = useState("");
  const [unmasked, setUnmasked] = useState(false);
  const [error, setError] = useState("");
  useEffect(() => {
    if (!value) return;
    const timer = window.setTimeout(() => { setValue(""); setUnmasked(false); setOpen(false); }, 15000);
    return () => window.clearTimeout(timer);
  }, [value]);
  async function begin() {
    setError(""); setValue(""); setOpen(true);
    try { setOptions(await vault<VaultBegin>("reveal_begin", {ref: reference})); }
    catch { setError("Подтверждение недоступно."); }
  }
  async function show(fields: Fields) {
    setError("");
    try { const result = await vault<{value:string}>("reveal", {ref:reference, ...fields}); setValue(result.value); setOptions(undefined); }
    catch { setError("Не удалось подтвердить просмотр. Начните заново."); setOptions(undefined); }
  }
  async function touch() {
    try {
      const request = options?.publicKey;
      if (!request) throw new Error("missing challenge");
      const decode = (s:string) => Uint8Array.from(atob(s.replace(/-/g,"+").replace(/_/g,"/")+"=".repeat((4-s.length%4)%4)), c=>c.charCodeAt(0));
      const encode = (b:ArrayBuffer) => btoa(Array.from(new Uint8Array(b), v=>String.fromCharCode(v)).join("")).replace(/\+/g,"-").replace(/\//g,"_").replace(/=+$/,"");
      const credential = await navigator.credentials.get({publicKey:{...request, challenge:decode(request.challenge), allowCredentials:request.allowCredentials?.map(c=>({...c,id:decode(c.id)}))}}) as PublicKeyCredential | null;
      if (!credential) throw new Error("no credential");
      const response = credential.response as AuthenticatorAssertionResponse;
      await show({assertion: {id:credential.id,rawId:encode(credential.rawId),type:credential.type,response:{clientDataJSON:encode(response.clientDataJSON),authenticatorData:encode(response.authenticatorData),signature:encode(response.signature),userHandle:response.userHandle ? encode(response.userHandle) : null}}} as unknown as Fields);
    } catch { setError("Не удалось подтвердить просмотр. Начните заново."); setOptions(undefined); }
  }
  return <section>
    {!open && <button className="v2-button" type="button" onClick={() => void begin()}>Показать значение</button>}
    {open && !value && options?.password && <form autoComplete="off" onSubmit={event => {
      event.preventDefault(); const form=event.currentTarget; const password=form.querySelector<HTMLInputElement>('[name=password]')!; const code=form.querySelector<HTMLInputElement>('[name=code]')!;
      void show({password:password.value,code:code.value}); password.value=""; code.value="";
    }}><label>Пароль владельца<input type="password" name="password" autoComplete="current-password" required /></label><label>Код подтверждения, если включён<input name="code" autoComplete="one-time-code" /></label><button className="v2-button">Подтвердить просмотр</button></form>}
    {open && !value && options?.publicKey && <button className="v2-button" type="button" onClick={() => void touch()}>Подтвердить через Touch ID</button>}
    {value && <><label>Значение секрета<input aria-label="Значение секрета" type={unmasked ? "text" : "password"} value={value} readOnly autoComplete="off" /></label><button className="v2-button" type="button" onClick={() => setUnmasked(!unmasked)}>{unmasked ? "Маскировать" : "Показать текст"}</button></>}
    {error && <p role="alert">{error}</p>}
    {open && <button className="v2-button" type="button" onClick={() => {setOpen(false);setOptions(undefined);setValue("");setUnmasked(false);setError("");}}>Скрыть</button>}
  </section>;
}

type Usage = { time: string; actor: string; method: string; destination: string; command: string; outcome: string };
function VaultHistory({ reference }: { reference: string }) {
  const [rows, setRows] = useState<Usage[]>();
  const [coverage, setCoverage] = useState<{last_use:string;tracking_since:string;coverage:string}>();
  const [error, setError] = useState(false);
  return <details onToggle={event => {
    if (!event.currentTarget.open) return;
    setError(false);
    void vault<{events: Usage[];last_use:string;tracking_since:string;coverage:string}>("history", {ref: reference}).then(result => {setRows(result.events);setCoverage(result);}).catch(() => setError(true));
  }}><summary>История использования</summary>
    {error ? <p role="alert">История недоступна</p> : rows && <>
      <p>{rows.length ? `Последнее в недавнем журнале: ${new Date(rows[0].time).toLocaleString("ru-RU")}` : "В недавнем журнале нет записей"}</p>
      {coverage?.coverage === "incomplete" && <p>История неполная: некоторые использования могут отсутствовать.</p>}
      {coverage?.last_use && <p>Последнее учтённое: {new Date(coverage.last_use).toLocaleString("ru-RU")}; учёт с {new Date(coverage.tracking_since).toLocaleString("ru-RU")}. Более раннее использование неизвестно.</p>}
      <p>Показаны недавние операции. Идентификаторы подключения, назначения и инструмента обезличены.</p>
      {rows.map((row, i) => <p key={i}>{new Date(row.time).toLocaleString("ru-RU")} · Подключение: {row.actor} · {row.method} · Назначение: {row.destination} · Инструмент: {row.command} · {row.outcome}</p>)}
    </>}
  </details>;
}
