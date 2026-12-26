import { useCallback, useEffect, useRef, useState } from "react";
import type { FormEvent } from "react";
import { ErrorNotice, PageHeader } from "./ui/Primitives";
import "./ActivityScreen.css";
import "./CallsScreen.css";

type Call = {
  id: string; at: number; machine: string; target: string; tool: string; state: string; request: string;
  arguments?: unknown; shortened_bytes?: number; connection?: string; connection_name?: string; client?: string;
  session?: string; account?: string; exit_code?: number; error?: string; duration_ms?: number; answer_bytes?: number; answer?: string;
};
type Machine = { machine: string; problem: string; off?: boolean; bytes?: number; limit_bytes?: number; lost?: number };
type CallsPage = { calls?: Call[]; next_cursor?: string; machines?: Machine[]; detail?: string };
type Filter = { q: string; machine: string; failed: boolean; connection: string; session: string };

const noFilter: Filter = { q: "", machine: "", failed: false, connection: "", session: "" };
const problems: Record<string, string> = {
  offline: "не на связи, её команды сейчас не видны",
  no_answer: "не ответила вовремя, попробуйте ещё раз",
  needs_update: "работает на прежней версии и команды ещё не записывает",
  journal_off: "журнал выключен",
};
const states: Record<string, string> = { completed: "Готово", failed: "Ошибка", running: "Выполняется", unknown: "Конец не записан" };

const dateLabel = (value: number) => new Intl.DateTimeFormat("ru-RU", { day: "2-digit", month: "2-digit", hour: "2-digit", minute: "2-digit", second: "2-digit" }).format(value);
function durationLabel(ms?: number): string {
  if (ms === undefined) return "";
  if (ms < 1000) return ms + " мс";
  return ms < 60000 ? (ms / 1000).toFixed(1) + " с" : (ms / 60000).toFixed(1) + " мин";
}
function sizeLabel(bytes?: number): string {
  if (bytes === undefined) return "";
  if (bytes < 1024) return bytes + " Б";
  if (bytes < 1 << 20) return Math.round(bytes / 1024) + " КБ";
  return bytes < 1 << 30 ? (bytes / (1 << 20)).toFixed(1) + " МБ" : (bytes / (1 << 30)).toFixed(1) + " ГБ";
}
const outcomeClass = (call: Call) => call.state === "failed" ? "error" : call.state === "completed" ? "ok" : "running";
const callerOf = (call: Call) => call.connection_name || call.client || "Не определён";
const chatOf = (call: Call) => call.session ? "чат " + call.session.slice(0, 8) : "";

async function readPage(filter: Filter, cursor: string, signal?: AbortSignal): Promise<CallsPage> {
  const params = new URLSearchParams({ limit: "50" });
  for (const key of ["q", "machine", "connection", "session"] as const) if (filter[key]) params.set(key, filter[key]);
  if (filter.failed) params.set("failed", "1");
  if (cursor) params.set("cursor", cursor);
  const response = await fetch("/admin/api/calls?" + params, { credentials: "same-origin", signal });
  const page = await response.json().catch(() => ({})) as CallsPage;
  if (!response.ok) throw new Error(page.detail || "Hub вернул HTTP " + response.status);
  return page;
}

function CallDetail({ call, onFilter, onClose }: { call: Call; onFilter: (next: Partial<Filter>) => void; onClose: () => void }) {
  const [full, setFull] = useState<{ id: string; value: unknown } | null>(null);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => {
    const controller = new AbortController();
    setError(null);
    fetch("/admin/api/calls?" + new URLSearchParams({ id: call.id, machine: call.machine }), { credentials: "same-origin", signal: controller.signal })
      .then((response) => response.json() as Promise<CallsPage>)
      .then((page) => { if (page.calls?.[0]) setFull({ id: call.id, value: page.calls[0].arguments }); else setError("Полный запрос сейчас недоступен"); })
      .catch((caught: Error) => { if (caught.name !== "AbortError") setError("Полный запрос сейчас недоступен"); });
    return () => controller.abort();
  }, [call.id, call.machine]);
  const args = (full?.id === call.id ? full.value : call.arguments) as Record<string, unknown> | undefined;
  const command = call.tool === "shell_exec" && typeof args?.cmd === "string" ? args.cmd : JSON.stringify(args ?? {}, null, 2);
  return <aside className="card activity-detail" aria-label="Подробности вызова">
    <div className="activity-detail-top"><span className={"activity-pill " + outcomeClass(call)}>{states[call.state] ?? call.state}</span><button className="text-button" type="button" onClick={onClose}>Закрыть</button></div>
    <h2>{call.tool}</h2>
    <pre className="calls-command">{command}</pre>
    <button className="button secondary" type="button" onClick={() => { void navigator.clipboard?.writeText(command); }}>Копировать</button>
    {error && <p role="alert" className="muted-help">{error}</p>}
    {!!call.shortened_bytes && <p className="muted-help">Запрос был длиннее: {sizeLabel(call.shortened_bytes)} не сохранено.</p>}
    <dl className="activity-facts">
      <div><dt>Кто</dt><dd>{callerOf(call)} {call.connection && <button className="text-button" type="button" onClick={() => onFilter({ connection: call.connection })}>Только его вызовы</button>}</dd></div>
      {call.session && <div><dt>Чат (со слов клиента)</dt><dd>{call.session} <button className="text-button" type="button" onClick={() => onFilter({ session: call.session })}>Только этот чат</button></dd></div>}
      <div><dt>Где</dt><dd>{call.target}</dd></div>
      <div><dt>Когда</dt><dd>{dateLabel(call.at)}</dd></div>
      {call.duration_ms !== undefined && <div><dt>Длительность</dt><dd>{durationLabel(call.duration_ms)}</dd></div>}
      {call.exit_code !== undefined && <div><dt>Код завершения</dt><dd>{call.exit_code}</dd></div>}
      {call.error && <div><dt>Ошибка</dt><dd>{call.error}</dd></div>}
      {call.answer_bytes !== undefined && <div><dt>Ответ</dt><dd>{sizeLabel(call.answer_bytes)}{call.answer === "deleted" ? ", текст уже удалён по сроку" : ""}</dd></div>}
    </dl>
  </aside>;
}

export default function CallsScreen() {
  const [filter, setFilter] = useState<Filter>(noFilter);
  const [search, setSearch] = useState("");
  const [calls, setCalls] = useState<Call[]>([]);
  const [machines, setMachines] = useState<Machine[]>([]);
  const [cursor, setCursor] = useState("");
  const [selected, setSelected] = useState<Call | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const generation = useRef(0);

  const load = useCallback(async (from: string, signal?: AbortSignal) => {
    const current = ++generation.current;
    setLoading(true); setError(null);
    try {
      const page = await readPage(filter, from, signal);
      if (current !== generation.current) return;
      setCalls((shown) => from ? [...shown, ...(page.calls ?? [])] : page.calls ?? []);
      setCursor(page.next_cursor ?? "");
      // Later pages ask only the machines that still have older calls.
      setMachines((known) => {
        const answered = page.machines ?? [];
        return from ? known.map((entry) => answered.find((next) => next.machine === entry.machine) ?? entry) : answered;
      });
    } catch (caught) {
      if (current === generation.current && (caught as Error).name !== "AbortError") setError(caught instanceof Error ? caught.message : "Не удалось прочитать журнал");
    } finally { if (current === generation.current) setLoading(false); }
  }, [filter]);
  useEffect(() => {
    const controller = new AbortController();
    void load("", controller.signal);
    return () => { controller.abort(); generation.current++; };
  }, [load]);

  const change = (next: Partial<Filter>) => { setSelected(null); setFilter((old) => ({ ...old, ...next })); };
  const silent = machines.filter((entry) => entry.problem || entry.off);
  const kept = machines.filter((entry) => entry.limit_bytes);
  const filtered = JSON.stringify(filter) !== JSON.stringify(noFilter);
  return <div className="page-shell activity-page">
    <PageHeader eyebrow="АКТИВНОСТЬ" title="Команды" description="Что именно запускал каждый агент. Записи лежат на той машине, где команда выполнялась."
      actions={<button className="button secondary" type="button" onClick={() => void load("")} disabled={loading}>{loading ? "Читаю…" : "Обновить"}</button>} />
    <div className="activity-controls card">
      <form className="activity-search" onSubmit={(event: FormEvent) => { event.preventDefault(); change({ q: search.trim() }); }}>
        <input aria-label="Поиск по командам" value={search} onChange={(event) => setSearch(event.target.value)} placeholder="Часть команды или аргументов" />
        <button className="button primary" type="submit">Найти</button>
        {filtered && <button className="button secondary" type="button" onClick={() => { setSearch(""); change(noFilter); }}>Сбросить</button>}
      </form>
      <div className="activity-control-line">
        <label>Машина <select value={filter.machine} onChange={(event) => change({ machine: event.target.value })}>
          <option value="">Все</option>
          {[...new Set([...machines.map((entry) => entry.machine), filter.machine])].filter(Boolean).map((name) => <option key={name} value={name}>{name}</option>)}
        </select></label>
        <label className="activity-live"><input type="checkbox" checked={filter.failed} onChange={(event) => change({ failed: event.target.checked })} /> Только ошибки</label>
      </div>
      {(filter.connection || filter.session) && <p className="muted-help">Показан{filter.session ? " один чат" : "о одно подключение"}. «Сбросить» вернёт все.</p>}
    </div>
    <ErrorNotice message={error} />
    {silent.map((entry) => <p className="calls-silent" role="status" key={entry.machine}><strong>{entry.machine}</strong>: {problems[entry.problem || "journal_off"] ?? "журнал не прочитан"}</p>)}
    <div className={selected ? "activity-content has-detail" : "activity-content"}>
      <section className="card activity-visual">
        <div className="calls-rows">
          {calls.map((call) => <button key={call.machine + call.id} type="button" className={"calls-row" + (selected?.id === call.id ? " active" : "")} onClick={() => setSelected(call)}>
            <span className={"activity-dot " + outcomeClass(call)} title={states[call.state] ?? call.state} />
            <span className="calls-main"><code>{call.request || call.tool}</code>
              <small>{[callerOf(call), chatOf(call), call.target, call.tool === "shell_exec" ? "" : call.tool].filter(Boolean).join(" · ")}</small></span>
            <span className="calls-side"><time>{dateLabel(call.at)}</time>
              <small>{[call.state === "completed" ? "" : states[call.state] ?? call.state, call.exit_code ? "код " + call.exit_code : "", durationLabel(call.duration_ms), sizeLabel(call.answer_bytes)].filter(Boolean).join(" · ")}</small></span>
          </button>)}
          {!calls.length && !loading && !error && <div className="activity-empty">Записанных команд по этому фильтру нет.</div>}
        </div>
        <div className="activity-footer"><span>{kept.map((entry) => entry.machine + ": " + sizeLabel(entry.bytes ?? 0) + " из " + sizeLabel(entry.limit_bytes) + (entry.lost ? ", пропущено записей: " + entry.lost : "")).join(" · ")}</span>
          {cursor && <button className="button secondary" type="button" disabled={loading} onClick={() => void load(cursor)}>Показать раньше</button>}</div>
      </section>
      {selected && <CallDetail call={selected} onFilter={change} onClose={() => setSelected(null)} />}
    </div>
  </div>;
}
