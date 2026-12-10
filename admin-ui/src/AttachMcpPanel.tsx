import { useEffect, useRef, useState } from "react";
import { adminMcpAttachRequest as manage, type McpAttachMachine } from "./api";
import { friendlyServerName, serverStatusLabel } from "./ui/format";

type Header = { id: number; name: string; value: string; sensitive: boolean };
type Argument = { id: number; value: string };
type Auth = "none" | "bearer" | "oauth";
type Outcome = { target: string; ref: string; state: "applied" | "waiting" | "failed"; health: string; auth: Auth; saved?: boolean; link?: string; note?: string; warning?: string };
type Inventory = { response: { servers: { ref: string; health?: { protocol?: { state?: string } } }[] } };

const protectedName = /authorization|cookie|token|key|secret|password|passwd|credential|signature/i;
const reservedName = /^(mcp-|proxy-|sec-|x-forwarded-)|^(accept|accept-encoding|content-type|content-length|content-encoding|connection|host|transfer-encoding|trailer|te|upgrade|keep-alive|origin|forwarded|last-event-id|user-agent|expect)$/i;
const sensitive = (header: Header) => header.sensitive || protectedName.test(header.name);
const machineName = (machine: McpAttachMachine) => friendlyServerName(machine.target, machine.name);
const byteLength = (value: string) => new TextEncoder().encode(value).length;
const healthLabel: Record<string, string> = { ready: "проверен", failed: "ошибка", auth_required: "требуется авторизация" };

function invalidHeaderValue(value: string) {
  return byteLength(value) > 2048 || [...value].some((character) => {
    const code = character.charCodeAt(0);
    return (code < 32 && code !== 9) || code === 127;
  });
}

function safeOAuthLink(value: string | undefined) {
  try {
    const url = new URL(value ?? "");
    if (["https:", "http:"].includes(url.protocol) && !url.username && !url.password) return url.href;
  } catch { /* malformed links are not rendered */ }
  return undefined;
}

async function oauthState(row: Outcome): Promise<Outcome> {
  const { response } = await manage<{ response: { state: string } }>({ action: "oauth_state", target: row.target, ref: row.ref });
  switch (response.state) {
    case "pending": return { ...row, state: "waiting", note: undefined };
    case "authorized": return { ...row, state: "applied", link: undefined, note: "OAuth: авторизован" };
    default: return { ...row, state: "failed", link: undefined, note: "OAuth: авторизация не завершена" };
  }
}

export default function AttachMcpPanel({ current, initialSource = "url", onBusyChange }: { current: string | null; initialSource?: "url" | "stdio"; onBusyChange?: (busy: boolean) => void }) {
  const [machines, setMachines] = useState<McpAttachMachine[]>([]);
  const [targets, setTargets] = useState<string[]>([]);
  const [source, setSource] = useState<"url" | "stdio">(initialSource);
  const [auth, setAuth] = useState<Auth>("none");
  const [name, setName] = useState("");
  const [ref, setRef] = useState("");
  const [url, setUrl] = useState("");
  const [sse, setSse] = useState(false);
  const [bearer, setBearer] = useState("");
  const [visible, setVisible] = useState(false);
  const [headers, setHeaders] = useState<Header[]>([]);
  const [command, setCommand] = useState("");
  const [args, setArgs] = useState<Argument[]>([]);
  const [results, setResults] = useState<Outcome[]>([]);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [review, setReview] = useState(false);
  const [error, setError] = useState("");
  const [machineError, setMachineError] = useState("");
  const rowId = useRef(0);
  const initialCurrent = useRef(current);

  useEffect(() => { onBusyChange?.(busy); }, [busy, onBusyChange]);

  const loadMachines = async (signal?: AbortSignal) => {
    setLoading(true);
    try {
      const { machines } = await manage<{ machines: McpAttachMachine[] }>({ action: "attach_targets" }, signal);
      setMachines(machines);
      setMachineError("");
      return machines;
    } catch {
      if (!signal?.aborted) setMachineError("Не удалось получить список одобренных машин.");
      return [];
    } finally {
      if (!signal?.aborted) setLoading(false);
    }
  };

  useEffect(() => {
    const controller = new AbortController();
    void loadMachines(controller.signal).then((list) => {
      if (controller.signal.aborted) return;
      const selected = list.find((machine) => machine.reachable && machine.target === initialCurrent.current)
        ?? list.find((machine) => machine.reachable && machine.local);
      if (selected) setTargets([selected.target]);
    });
    return () => controller.abort();
  }, []);

  const failed = results.filter((row) => row.state === "failed");
  const available = machines.filter((machine) => machine.reachable);
  const selected = available.filter((machine) => targets.includes(machine.target));
  const retryable = failed.filter((row) => available.some((machine) => machine.target === row.target));
  const submitted = results.length > 0;
  const canEdit = !submitted || failed.some((row) => !row.saved);
  const confirmation = submitted ? retryable.map((row) => machines.find((machine) => machine.target === row.target)!) : selected;

  useEffect(() => {
    if (busy || !results.some((row) => row.state === "waiting")) return;
    let active = true;
    const timer = window.setTimeout(async () => {
      const updated = await Promise.all(results.map(async (row) => {
        if (row.state !== "waiting") return row;
        try { return await oauthState(row); } catch { return row; }
      }));
      if (active) setResults(updated);
    }, 3500);
    return () => { active = false; window.clearTimeout(timer); };
  }, [busy, results]);

  const clearSecrets = () => {
    setVisible(false);
    setBearer("");
    setHeaders((rows) => rows.map((row) => sensitive(row) ? { ...row, value: "" } : row));
  };

  function validate() {
    if (!/^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$/.test(ref) || byteLength(name) > 128) return "Укажите ref: до 64 латинских букв, цифр, точек, дефисов или подчёркиваний.";
    if (source === "stdio") {
      if (!command || command.trim() !== command || byteLength(command) > 512 || args.some(({ value }) => byteLength(value) > 2048)) return "Укажите исполняемый файл и короткие отдельные аргументы.";
      return "";
    }
    try {
      const endpoint = new URL(url);
      if (!/^https?:\/\//.test(url) || /[\s#]/.test(url) || byteLength(url) > 2048 || endpoint.username || endpoint.password || [...endpoint.searchParams.keys()].some((key) => protectedName.test(key))) return "Введите HTTP(S) URL без учётных данных и фрагмента.";
    } catch { return "Введите действительный URL."; }
    if (auth === "bearer" && (!/^[a-zA-Z0-9._~+/-]+=*$/.test(bearer) || bearer.length > 4096)) return "Введите действительный Bearer-токен.";
    const names = new Set<string>();
    for (const header of headers) {
      const key = header.name.toLowerCase();
      if (!/^[!#$%&'*+.^_`|~0-9a-z-]{1,64}$/i.test(key) || names.has(key) || reservedName.test(key) || key === "authorization" && auth !== "none") return "Проверьте заголовки: без повторов и служебных имён. Не совмещайте Authorization с Bearer или OAuth2.";
      if (invalidHeaderValue(header.value) || sensitive(header) && !header.value.trim()) return "Проверьте значения заголовков: без переносов строк; секретное значение обязательно.";
      names.add(key);
    }
    return "";
  }

  function prepare(event: React.FormEvent) {
    event.preventDefault();
    if (!confirmation.length || busy) return;
    const validation = canEdit ? validate() : "";
    setError(validation);
    setVisible(false);
    if (!validation) setReview(true);
  }

  async function apply() {
    const chosen = submitted ? retryable : selected.map(({ target }): Outcome => ({ target, ref, auth: source === "url" ? auth : "none", state: "failed", health: "unchecked" }));
    const config = source === "stdio" ? { name, ref, command, args: args.map(({ value }) => value) }
      : { name, ref, url, auth, ...(auth === "bearer" ? { bearer } : {}), ...(sse ? { transport: "sse" } : {}), headers: headers.map(({ name, value, sensitive }) => ({ name, value, sensitive })) };
    setReview(false);
    setBusy(true);
    clearSecrets();
    await Promise.all(chosen.map(async (initial) => {
      let row = initial;
      try {
        if (!row.saved) {
          const { response } = await manage<{ response: { ref: string; protocol_health: string; warning?: string } }>({ action: "upsert", target: row.target, ...config });
          if (response.ref !== row.ref) throw new Error("unexpected ref");
          row = { ...row, saved: true, health: response.protocol_health, warning: response.warning };
        }
        if (row.auth === "oauth") {
          const { response } = await manage<{ response: { authorization_url?: string } }>({ action: "oauth_start", target: row.target, ref: row.ref });
          const link = safeOAuthLink(response.authorization_url);
          if (!link) throw new Error("invalid authorization link");
          row = { ...row, state: "waiting", link, note: undefined };
          try { row = await oauthState(row); } catch { /* refresh polls existing state */ }
        } else {
          row = { ...row, state: "applied", note: row.health === "failed" ? "Сохранено, но MCP не ответил на проверку протокола." : undefined };
        }
      } catch (caught) {
        const status = (caught as Error)?.message;
        row = { ...row, state: "failed", note: row.saved ? "Настройка сохранена. Запустить авторизацию OAuth не удалось."
          : status === "400" ? "Сервер отклонил параметры. Проверьте URL, HTTPS и поля формы."
          : status === "403" || status === "404" || status === "409" ? "Машина недоступна для подключения."
          : "Подключение не подтверждено. Проверьте состояние на машине." };
      }
      setResults((rows) => [...rows.filter(({ target }) => target !== row.target), row]);
    }));
    setBusy(false);
  }

  async function refresh() {
    setBusy(true);
    await loadMachines();
    const updated = await Promise.all(results.map(async (row) => {
      try {
        const { response } = await manage<Inventory>({ action: "list", target: row.target });
        const saved = response.servers.find(({ ref }) => ref === row.ref);
        const health = saved?.health?.protocol?.state;
        const checked = { ...row, health: health && health !== "unknown" ? health : row.health };
        if (row.saved && !saved) return { ...checked, state: "failed" as const, saved: false, note: "Сервер больше не найден на машине." };
      if (row.saved && row.auth === "oauth" && (row.link || row.state === "applied")) return await oauthState(checked);
        return checked;
      } catch { return { ...row, note: "Не удалось прочитать состояние на машине." }; }
    }));
    setResults(updated);
    setBusy(false);
  }

  return <section id="attach-mcp" className="card tool-native-card connect-agent-panel attach-mcp-panel" aria-labelledby="attach-mcp-title">
    <h2 id="attach-mcp-title">Подключить MCP</h2>
    {machineError && <p role="alert" className="warning-text">{machineError}</p>}
    {review ? <div>
      <p>Подключить <strong>{ref}</strong> к: {confirmation.map(machineName).join(", ")}.</p>
      <p className="muted-help">Значения заголовков, токены и аргументы скрыты в подтверждении.</p>
      {/^(http:)/.test(url) && source === "url" && <p className="warning-text">HTTP не шифрует соединение.</p>}
      <button type="button" className="button" onClick={() => void apply()}>Подтвердить</button>{" "}
      <button type="button" className="button secondary" onClick={() => setReview(false)}>Назад</button>
    </div> : <form onSubmit={prepare} autoComplete="off">
      <fieldset className="workspace-fieldset" disabled={busy || submitted}>
        <legend>Машины</legend>
        {loading && <p role="status">Проверяем машины…</p>}
        {!loading && machines.length === 0 && <p className="muted-help">Нет одобренных машин.</p>}
        <div className="mcp-checks">{machines.map((machine) => <label key={machine.target}><input type="checkbox" disabled={!machine.reachable} checked={targets.includes(machine.target) && machine.reachable}
          onChange={({ target }) => setTargets((ids) => target.checked ? [...ids, machine.target] : ids.filter((id) => id !== machine.target))} /> {machineName(machine)} · {machine.reachable ? "Доступна" : serverStatusLabel(machine.state)}</label>)}</div>
      </fieldset>
      {canEdit && <fieldset className="workspace-fieldset" disabled={busy}>
        <legend>Определение MCP</legend>
        <div className="form-grid">
          <label>Имя<input value={name} onChange={(event) => setName(event.target.value)} maxLength={128} /></label>
          <label>Ref<input value={ref} disabled={submitted} onChange={(event) => setRef(event.target.value)} maxLength={64} required /></label>
          <label>Источник<select value={source} disabled={submitted} onChange={(event) => { setSource(event.target.value as typeof source); clearSecrets(); }}><option value="url">URL</option><option value="stdio">Bash / stdio</option></select></label>
          {source === "url" ? <>
            <label>URL<input value={url} onChange={(event) => setUrl(event.target.value)} maxLength={2048} required /></label>
            <label>Авторизация<select value={auth} disabled={submitted} onChange={(event) => { setAuth(event.target.value as Auth); setBearer(""); setVisible(false); }}><option value="none">Без API-ключа</option><option value="oauth">OAuth2</option><option value="bearer">Bearer</option></select></label>
            {auth === "bearer" && <div><label htmlFor="attach-mcp-bearer">Bearer-токен</label><div className="connect-actions"><input id="attach-mcp-bearer" type={visible ? "text" : "password"} value={bearer} autoComplete="new-password" spellCheck={false} onChange={(event) => setBearer(event.target.value)} maxLength={4096} />
              <button type="button" className="button secondary" aria-label="Показывать Bearer-токен" aria-pressed={visible} aria-controls="attach-mcp-bearer" onClick={() => setVisible(!visible)}><svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" aria-hidden="true"><path d="M2 12s4-7 10-7 10 7 10 7-4 7-10 7S2 12 2 12Z"/><circle cx="12" cy="12" r="3"/>{visible && <path d="m3 3 18 18"/>}</svg></button></div></div>}
          </> : <label>Исполняемый файл<input value={command} onChange={(event) => setCommand(event.target.value)} maxLength={512} required /></label>}
        </div>
        {source === "stdio" ? <>
          <p className="muted-help">Каждая строка — один аргумент. Кавычки и подстановки Bash не обрабатываются.</p>
          {args.map((arg, index) => <div key={arg.id} className="connect-actions"><label>Аргумент {index + 1}<input value={arg.value} maxLength={2048} onChange={(event) => setArgs(args.map((row) => row.id === arg.id ? { ...row, value: event.target.value } : row))} /></label><button type="button" className="button secondary" aria-label={`Удалить аргумент ${index + 1}`} onClick={() => setArgs(args.filter((row) => row.id !== arg.id))}>Удалить</button></div>)}
          <button type="button" className="text-button" disabled={args.length >= 64} onClick={() => setArgs([...args, { id: ++rowId.current, value: "" }])}>Добавить аргумент</button>
        </> : <>
          {url.startsWith("http:") && <p className="warning-text">HTTP не шифрует соединение. Для публичного URL с учётными данными нужен HTTPS.</p>}
          <p className="muted-help">Дополнительные HTTP-заголовки — необязательно. Ключи, токены и отмеченные секреты сохраняются отдельно и больше не показываются.</p>
          {headers.map((header, index) => <div key={header.id} className="form-grid">
            <label>Имя заголовка {index + 1}<input maxLength={64} value={header.name} onChange={(event) => setHeaders(headers.map((row) => row.id === header.id ? { ...row, name: event.target.value, sensitive: sensitive(row) } : row))} /></label>
            <label>Значение заголовка {index + 1}<input type={sensitive(header) ? "password" : "text"} maxLength={2048} autoComplete={sensitive(header) ? "new-password" : "off"} value={header.value} onChange={(event) => setHeaders(headers.map((row) => row.id === header.id ? { ...row, value: event.target.value } : row))} /></label>
            <label><input type="checkbox" checked={sensitive(header)} disabled={protectedName.test(header.name)} onChange={(event) => setHeaders(headers.map((row) => row.id === header.id ? { ...row, sensitive: event.target.checked, value: event.target.checked ? row.value : "" } : row))} /> Секретное значение {index + 1}</label>
            <button type="button" className="button secondary" aria-label={`Удалить заголовок ${index + 1}`} onClick={() => setHeaders(headers.filter((row) => row.id !== header.id))}>Удалить</button>
          </div>)}
          <button type="button" className="text-button" disabled={headers.length >= 12} onClick={() => setHeaders([...headers, { id: ++rowId.current, name: "", value: "", sensitive: false }])}>Добавить заголовок</button>
          <details className="technical-details"><summary>Дополнительно</summary><label><input type="checkbox" checked={sse} onChange={(event) => setSse(event.target.checked)} /> Старый транспорт SSE</label></details>
        </>}
      </fieldset>}
      {error && <p role="alert" className="warning-text">{error}</p>}
      <div className="connect-actions">
        {!submitted || failed.length > 0 ? <button className="button" type="submit" disabled={busy || loading || confirmation.length === 0}>{submitted ? "Повторить только ошибки" : "Проверить и подключить"}</button> : null}
        <button type="button" className="button secondary" disabled={busy || loading} onClick={() => void refresh()}>Обновить состояние</button>
      </div>
    </form>}
    {busy && <p role="status">Обрабатываем запросы…</p>}
    {results.length > 0 && <ul aria-label="Результаты подключения" aria-live="polite">{results.map((row) => {
      const machine = machines.find(({ target }) => target === row.target);
      return <li key={row.target}><strong>{machine ? machineName(machine) : row.target}</strong> · {row.ref} · {row.state === "applied" ? "Применено" : row.state === "waiting" ? "Ожидает OAuth" : "Ошибка"}
        {` · Протокол: ${healthLabel[row.health] ?? "не проверен"}`}
        {row.warning === "unencrypted_http" && <span> · HTTP без шифрования</span>}
        {row.note && <span> · {row.note}</span>}
        {row.link && <> · <a href={row.link} target="_blank" rel="noopener noreferrer">Авторизовать OAuth</a></>}
      </li>;
    })}</ul>}
  </section>;
}
