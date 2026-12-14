import { useEffect, useState } from "react";
import { getAccessProfiles, type AccessProfile } from "./api";

type Item = { secret_ref: string; name?: string; label: string; scope?: string[]; account?: string; created_at: string; visibility: "profile" | "shared" | "sets"; profile_id?: string; sets?: string[] };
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
  const audience = (item: Item) => item.visibility === "sets" ? `Наборы: ${item.sets?.map(id => data.sets?.[id] || "удалён").join(", ")}` : item.visibility === "shared" ? "Общий для разрешённых профилей" : `Профиль: ${profiles.find(p => p.id === item.profile_id)?.name || item.profile_id} (${item.profile_id})`;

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
        if (options.some(o => o.value === "shared") && options.length > 1) { setError("Выберите либо общий доступ, либо наборы."); return; }
        if (!window.confirm(`${metadata ? "Изменить" : "Добавить"} секрет «${fields.name}»? Доступ: ${options.map(o => o.text).join(", ")}.`)) return;
        if (select.value === "shared") fields.visibility = "shared";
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
          {Object.entries(data.sets ?? {}).map(([id, name]) => <option key={id} value={id}>{name}</option>)}
        </select></label>
        <p className="v2-muted">Выберите один или несколько наборов или только общий доступ. Owner видит все управляемые секреты.</p>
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
      <p>{audience(item)}</p>
      <p>{[item.scope?.join(", "), item.account, new Date(item.created_at).toLocaleString("ru-RU")].filter(Boolean).join(" · ")}</p>
      {item.visibility !== "profile" && <button className="v2-button" disabled={busy} onClick={() => { setMetadata(true); setEditing(item); }}>Изменить</button>}{" "}
      {item.visibility === "profile" && !profiles.some(p => p.id === item.profile_id) ? <span className="v2-notice">Профиль недоступен. Доступ закрыт.</span> : <button className="v2-button" disabled={busy} onClick={() => { setMetadata(false); setEditing(item); }}>Заменить</button>}{" "}
      <button className="v2-text-button v2-danger" disabled={busy} onClick={() => {
        if (window.confirm(`Удалить «${item.name || item.label}» без возможности восстановления? ${audience(item)}.`)) void run("delete", { ref: item.secret_ref, confirm: true });
      }}>Удалить</button>
    </article>)}
  </section>;
}
