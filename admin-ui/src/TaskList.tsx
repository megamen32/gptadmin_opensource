import TaskOutputView from "./TaskOutputView";
import { shortId } from "./connections";
import { taskOutputStreams } from "./taskOutput";
import { useCallback, useEffect, useRef, useState } from "react";
import { ApiError, cancelCompactTask, getCompactTasks, getTaskReceipt } from "./api";
import { compactTaskDuration, compactTaskStatus, taskReceiptText, type CompactTask, type CompactTaskFilters, type CompactTaskPage, type TaskBucket } from "./compactTasks";
import { formatTimestamp, friendlyActionName } from "./ui/format";
import { ErrorNotice } from "./ui/Primitives";
import "./TaskList.css";

const errorText = (error: unknown) => error instanceof Error ? error.message : "Не удалось прочитать задачи.";
const chunkSize = 64 * 1024;
function ReceiptView({ id, receipt }: { id: string; receipt: Record<string, unknown> }) {
  const [part, setPart] = useState(0), [raw, setRaw] = useState(false);
  const output = taskReceiptText(receipt), parts = Math.max(1, Math.ceil(output.length / chunkSize));
  const download = () => {
    const url = URL.createObjectURL(new Blob([JSON.stringify(receipt, null, 2)], { type: "application/json" }));
    const anchor = document.createElement("a"); anchor.href = url; anchor.download = id + ".json"; anchor.click(); setTimeout(() => URL.revokeObjectURL(url), 1000);
  };
  return <section className="detail-section">
    <h3>Сохранённый результат</h3>
    <pre className="raw-native-box job-full-result">{output ? output.slice(part * chunkSize, (part + 1) * chunkSize) : "Текстового вывода нет. Структурированные данные и ссылки на файлы доступны в квитанции."}</pre>
    {parts > 1 && <div className="task-receipt-pages"><button type="button" className="text-button" disabled={part === 0} onClick={() => setPart((n) => n - 1)}>Предыдущая часть</button><span>Часть {part + 1} из {parts}</span><button type="button" className="text-button" disabled={part + 1 >= parts} onClick={() => setPart((n) => n + 1)}>Следующая часть</button></div>}
    {taskOutputStreams(receipt).map(stream => <TaskOutputView key={stream} taskId={id} stream={stream} />)}
    <button className="button secondary" type="button" onClick={download}>Скачать квитанцию JSON</button>
    <button className="text-button" type="button" aria-expanded={raw} onClick={() => setRaw(!raw)}>{raw ? "Скрыть Raw" : "Показать Raw"}</button>
    {raw && <pre className="raw-native-box">{JSON.stringify(receipt, null, 2)}</pre>}
  </section>;
}
export default function TaskList({ initialFilters = {}, initialTaskId = "", compact = false }: { initialFilters?: CompactTaskFilters; initialTaskId?: string; compact?: boolean }) {
  const [filters, setFilters] = useState<CompactTaskFilters>(() => ({ bucket: compact ? "active" : "all", ...initialFilters }));
  const [draft, setDraft] = useState(filters), [revision, setRevision] = useState(0);
  const [search, setSearch] = useState("");
  const [pageKey, setPageKey] = useState<string | null>(null);
  const filtersRef = useRef(filters), pageKeyRef = useRef<string | null>(null);
  filtersRef.current = filters;
  const [page, setPage] = useState<CompactTaskPage | null>(null), [jobs, setJobs] = useState<CompactTask[]>([]);
  const [loading, setLoading] = useState(true), [error, setError] = useState<string | null>(null);
  const [selectedId, setSelectedId] = useState(initialTaskId), [selected, setSelected] = useState<CompactTask | null>(null);
  const [receipt, setReceipt] = useState<Record<string, unknown> | null>(null), [detailLoading, setDetailLoading] = useState(false);
  const [blocked, setBlocked] = useState<Record<string, boolean>>({}), [busy, setBusy] = useState<Record<string, boolean>>({});
  const mutations = useRef(new Set<string>()), loadSequence = useRef(0), detailSequence = useRef(0);
  const metadataSequence = useRef(0), latest = useRef(new Map<string, CompactTask>()), blockedSince = useRef(new Map<string, number>());
  const detailRequest = useRef<AbortController | null>(null), selectedRef = useRef(selectedId);
  selectedRef.current = selectedId;
  const [now, setNow] = useState(Date.now);
  useEffect(() => { const timer = window.setInterval(() => setNow(Date.now()), 1000); return () => window.clearInterval(timer); }, []);
  // All three metadata producers share a monotonic revision cache. Only an
  // actual read begun after a failed POST may remove that task's retry block.
  const remember = useCallback((task: CompactTask, read?: number): CompactTask => {
    const previous = latest.current.get(task.task_id);
    if (previous && previous.revision > task.revision) return previous;
    latest.current.set(task.task_id, task);
    const failed = blockedSince.current.get(task.task_id);
    if (read !== undefined && failed !== undefined && read > failed) {
      blockedSince.current.delete(task.task_id);
      setBlocked((current) => { const next = { ...current }; delete next[task.task_id]; return next; });
    }
    return task;
  }, []);
  const load = useCallback(async (cursor?: string, signal?: AbortSignal) => {
    const requested = filtersRef.current, key = JSON.stringify(requested);
    if (cursor && pageKeyRef.current !== key) return;
    const sequence = ++loadSequence.current, read = ++metadataSequence.current;
    setLoading(true); setError(null);
    try {
      const next = await getCompactTasks({ ...requested, limit: compact ? 20 : 50, ...(cursor ? { cursor } : {}) }, signal);
      if (signal?.aborted || sequence !== loadSequence.current || key !== JSON.stringify(filtersRef.current)) return;
      const tasks = next.tasks.map(task => remember(task, read));
      pageKeyRef.current = key; setPageKey(key); setPage(next);
      setJobs((current) => cursor ? [...new Map([...current, ...tasks].map((task) => [task.task_id, task])).values()] : tasks);
      const matching = tasks.find((task) => task.task_id === selectedRef.current); if (matching) setSelected(matching);
    } catch (failure) { if (!signal?.aborted && sequence === loadSequence.current) setError(errorText(failure)); }
    finally { if (!signal?.aborted && sequence === loadSequence.current) setLoading(false); }
  }, [compact, remember]);
  useEffect(() => { const controller = new AbortController(); void load(undefined, controller.signal); return () => controller.abort(); }, [load, revision, filters]);
  const open = useCallback(async (id: string, known: CompactTask | null = null) => {
    detailRequest.current?.abort(); const controller = new AbortController(); detailRequest.current = controller;
    const sequence = ++detailSequence.current;
    selectedRef.current = id;
    setSelectedId(id); setSelected(known ? remember(known) : latest.current.get(id) ?? null); setReceipt(null); setDetailLoading(true); setError(null);
    const read = known ? undefined : ++metadataSequence.current;
    const metadata = known ? Promise.resolve(known) : getCompactTasks({ task_id: id, limit: 1 }, controller.signal).then((body) => body.tasks.find(task => task.task_id === id) ?? null);
    const results = await Promise.allSettled([getTaskReceipt(id, controller.signal), metadata]);
    if (controller.signal.aborted || sequence !== detailSequence.current) return;
    const [detail, meta] = results;
    if (detail.status === "fulfilled") setReceipt(detail.value); else setError(errorText(detail.reason));
    if (meta.status === "fulfilled" && meta.value) {
      const task = remember(meta.value, read);
      setSelected(task);
      setJobs(current => current.map(item => item.task_id === id ? task : item));
    }
    setDetailLoading(false);
  }, [remember]);
  useEffect(() => { if (initialTaskId) void open(initialTaskId); return () => { detailRequest.current?.abort(); detailSequence.current += 1; }; }, [initialTaskId, open]);
  const cancel = async (task: CompactTask) => {
    if (!task.cancel.supported || blockedSince.current.has(task.task_id) || mutations.current.has(task.task_id)) return;
    mutations.current.add(task.task_id); setBusy((current) => ({ ...current, [task.task_id]: true })); setError(null);
    try {
      const result = remember(await cancelCompactTask(task.task_id, task.revision));
      setJobs((current) => current.map((item) => item.task_id === task.task_id ? result : item));
      if (selectedRef.current === task.task_id) setSelected(result);
      // The mutation can move a row to a different bucket; the new first page
      // supplies both the rows and all totals for the current filters.
      pageKeyRef.current = null; setPageKey(null);
      await load();
    } catch (failure) {
      blockedSince.current.set(task.task_id, ++metadataSequence.current);
      setBlocked((current) => ({ ...current, [task.task_id]: true }));
      setError(failure instanceof ApiError && failure.status === 412 ? "Задача изменилась в другом окне. Обновите её состояние перед остановкой." : "Результат остановки не подтверждён. Обновите состояние исходной задачи; команда автоматически не повторяется.");
    } finally { mutations.current.delete(task.task_id); setBusy((current) => ({ ...current, [task.task_id]: false })); }
  };
  const cancelButton = (task: CompactTask) => task.cancel.supported ? <button className="text-button task-cancel" type="button" aria-label={"Остановить задачу " + task.task_id} disabled={busy[task.task_id] || blocked[task.task_id] || loading} onClick={() => void cancel(task)}>{busy[task.task_id] ? "Запрашиваем остановку…" : "Остановить"}</button> : null;
  const count = (n: number | null | undefined) => n == null ? "нет данных" : n;
  const pageCurrent = pageKey === JSON.stringify(filters);
  const needle = search.trim().toLocaleLowerCase();
  const visibleJobs = needle ? jobs.filter(task => [task.tool_name, friendlyActionName(task.tool_name), task.task_id, task.target].some(value => value.toLocaleLowerCase().includes(needle))) : jobs;
  return <div className={compact ? "task-list task-list-compact" : "task-list"}>
    <div className="task-list-heading">
      <div className="task-counts" aria-label="Количество задач"><span>Активные: {count(page?.coverage.active)}</span><span>В очереди: {count(page?.coverage.queued)}</span><span>История: {count(page?.coverage.history)}</span></div>
      <button className="button secondary" type="button" aria-label="Обновить задачи" disabled={loading} onClick={() => { setRevision((n) => n + 1); if (selectedRef.current) void open(selectedRef.current); }}>{loading ? "Обновляем…" : "Обновить задачи"}</button>
    </div>
    {page && <p className="muted-help">{!pageCurrent && "Предыдущий снимок. "}Показано {jobs.length} из {page.total}. {page.coverage.scope === "node_task_ledger" ? "История этого узла." : "Область истории не подтверждена."} {page.observed_at ? "Снимок: " + formatTimestamp(page.observed_at) + "." : ""} {!page.coverage.complete && "Полнота истории не подтверждена."} {!!page.coverage.unknown_machine_total && "Для " + page.coverage.unknown_machine_total + " задач машина запуска не записана."}</p>}
    <ErrorNotice message={error} />
    {!compact && <form className="task-filters" aria-label="Фильтры задач" onSubmit={(event) => { event.preventDefault(); const next = { ...draft }; filtersRef.current = next; setFilters(next); }}>
      <label>Клиент<input aria-label="Идентификатор клиента" value={draft.client_id ?? ""} onChange={(event) => setDraft({ ...draft, client_id: event.target.value })} /></label>
      <label>Машина<input aria-label="Идентификатор машины" value={draft.machine_id ?? ""} onChange={(event) => setDraft({ ...draft, machine_id: event.target.value })} /></label>
      <label>PID<input aria-label="PID процесса" inputMode="numeric" value={draft.pid ?? ""} onChange={(event) => setDraft({ ...draft, pid: event.target.value })} /></label>
      <label>Цель<input aria-label="Точная цель задачи" value={draft.target ?? ""} onChange={(event) => setDraft({ ...draft, target: event.target.value })} /></label>
      <label>Раздел<select aria-label="Раздел задач" value={draft.bucket ?? "all"} onChange={(event) => setDraft({ ...draft, bucket: event.target.value as TaskBucket })}><option value="all">Все задачи</option><option value="active">Активные</option><option value="queued">Очередь</option><option value="history">История</option></select></label>
      <label>Статус<select aria-label="Статус задач" value={draft.status ?? ""} onChange={(event) => setDraft({ ...draft, status: event.target.value })}><option value="">Любой</option><option value="running">Выполняется</option><option value="cancel_requested">Остановка запрошена</option><option value="completed">Завершена</option><option value="failed">Ошибка</option><option value="cancelled">Остановлена</option></select></label>
      <button className="button secondary" type="submit" disabled={loading}>Применить фильтры</button>
    </form>}
    <section className={"job-native-layout " + (selectedId ? "has-detail" : "")}>
      <article className="card job-native-list">
        <label className="muted-help">Поиск по загруженным задачам<input aria-label="Поиск по загруженным задачам" placeholder="Имя инструмента или ID" value={search} onChange={event => setSearch(event.target.value)} /></label>
        {needle && <p className="muted-help">Найдено {visibleJobs.length} из {jobs.length} загруженных. Поиск не охватывает незагруженные страницы.</p>}
        <div className="compact-list">{visibleJobs.map((task) => <div key={task.task_id} className="task-row-with-actions">
          <button type="button" className={"job-native-row " + (selectedId === task.task_id ? "selected" : "")} aria-label={"Открыть задачу " + task.task_id} onClick={() => void open(task.task_id, task)}>
            <span className={"job-state job-" + task.status}>{compactTaskStatus(task)}</span>
            <span className="job-native-main"><strong>{friendlyActionName(task.tool_name)}</strong><span>{task.caller.connection_name || task.caller.client_id || "Клиент: нет данных"}</span>{task.caller.connection_id && <code>{shortId(task.caller.connection_id)}</code>}<small>Профиль: {task.caller.profile_name || task.caller.profile_id || "нет данных"} · {compactTaskDuration(task, now)}</small><code>{task.target}</code><small>Машина: {task.machine_id ?? "не записана"} · В очереди с {formatTimestamp(task.queued_at ?? task.created_at)}</small></span>
          </button>{cancelButton(task)}
        </div>)}</div>
        {!loading && jobs.length === 0 && <p className="muted-help">{page?.coverage.complete ? "Задачи по этим условиям не найдены." : "Нет подтверждённых данных о задачах."}</p>}
        {page?.next_cursor && <div className="load-more-row"><button className="button secondary" type="button" disabled={loading || !pageCurrent} onClick={() => void load(page.next_cursor!)}>Показать ещё</button></div>}
      </article>
      {selectedId && <aside className="card job-detail-pane"><div className="card-heading"><h2 className="job-detail-heading">{selectedId}</h2><button className="text-button" type="button" onClick={() => { detailRequest.current?.abort(); detailSequence.current += 1; selectedRef.current = ""; setSelectedId(""); setSelected(null); setReceipt(null); }}>Закрыть</button></div>
        {selected && <dl className="detail-facts"><div><dt>Состояние</dt><dd>{compactTaskStatus(selected)}</dd></div><div><dt>Клиент</dt><dd>{selected.caller.client_id ?? "не записан"}</dd></div><div><dt>Профиль</dt><dd>{selected.caller.profile_id ?? "не записан"}</dd></div><div><dt>Машина запуска</dt><dd>{selected.machine_id ?? "не записана"}</dd></div><div><dt>Цель</dt><dd><code>{selected.target}</code></dd></div><div><dt>В очереди</dt><dd>{formatTimestamp(selected.queued_at ?? selected.created_at)}</dd></div><div><dt>Начало</dt><dd>{selected.started_at ? formatTimestamp(selected.started_at) : "ещё не запущена"}</dd></div><div><dt>Окончание</dt><dd>{selected.completed_at ? formatTimestamp(selected.completed_at) : "не подтверждено"}</dd></div><div><dt>Длительность</dt><dd>{compactTaskDuration(selected, now)}</dd></div></dl>}
        {selected && <dl className="detail-facts">
          <div><dt>Кто запустил</dt><dd>{selected.caller.connection_name || "Имя не записано"} · {selected.caller.connection_id || "подключение неизвестно"}</dd></div>
          <div><dt>Профиль при запуске</dt><dd>{selected.caller.profile_name || "Имя не записано"}{!!selected.caller.profile_version && ` · v${selected.caller.profile_version}`}</dd></div>
          <div><dt>Сессия клиента</dt><dd>{selected.caller.native_session_status === "not_supplied" ? "не передана" : selected.caller.native_session_status === "client_declared" ? "указана клиентом, не проверена" : "не записана"}</dd></div>
          <div><dt>Процесс</dt><dd>{selected.caller.pid && selected.caller.process_started_at_ms ? `PID ${selected.caller.pid} · ${new Date(selected.caller.process_started_at_ms).toISOString()}` : "нет данных"}</dd></div>
        </dl>}
        {detailLoading ? <p role="status">Загружаем исходную квитанцию…</p> : receipt && <ReceiptView key={selectedId} id={selectedId} receipt={receipt} />}
      </aside>}
    </section>
  </div>;
}
