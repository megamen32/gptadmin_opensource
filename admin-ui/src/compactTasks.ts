export type CompactTask = {
  job_id: string; task_id: string; target: string; tool_name: string; status: string;
  created_at: number; queued_at?: number; started_at?: number; completed_at?: number; duration_ms?: number;
  machine_id?: string; revision: number; observed_at?: number; state_source?: string;
  caller: { client_id?: string; profile_id?: string; profile_version?: number; source?: string; connection_name?: string; connection_id?: string; profile_name?: string; native_session_status?: string; pid?: number; process_started_at_ms?: number };
  cancel: { supported: boolean; state: string; reason?: string };
};
export type TaskBucket = "all" | "active" | "queued" | "history";
export type CompactTaskFilters = { client_id?: string; machine_id?: string; pid?: string; target?: string; status?: string; bucket?: TaskBucket; task_id?: string; limit?: number; cursor?: string };
export type CompactTaskPage = {
  tasks: CompactTask[]; total: number; complete: boolean; next_cursor: string | null; observed_at?: number;
  coverage: { scope: string; complete: boolean; unknown_machine_total: number | null; active: number | null; queued: number | null; history: number | null };
};
const record = (value: unknown): Record<string, unknown> | null => value !== null && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : null;
const text = (value: unknown) => typeof value === "string" ? value : "";
const finite = (value: unknown): value is number => typeof value === "number" && Number.isFinite(value);
export function parseCompactTask(value: unknown): CompactTask {
  const row = record(value), caller = record(row?.caller), cancel = record(row?.cancel);
  const id = text(row?.task_id) || text(row?.job_id);
  if (!row || !/^[a-zA-Z0-9._-]{1,256}$/.test(id) || !text(row.target) || !text(row.status) || !finite(row.revision) || !Number.isInteger(row.revision) || row.revision < 0 || !finite(row.created_at)) throw new Error("Некорректная запись задачи.");
  const times = Object.fromEntries(["queued_at", "started_at", "completed_at", "duration_ms", "observed_at"].flatMap((key) => finite(row[key]) && row[key] >= 0 ? [[key, row[key]]] : []));
  return { job_id: id, task_id: id, target: text(row.target), tool_name: text(row.tool_name), status: text(row.status), revision: row.revision, created_at: row.created_at, ...times,
    ...(text(row.machine_id) ? { machine_id: text(row.machine_id) } : {}), state_source: text(row.state_source),
    caller: { ...(text(caller?.client_id) ? { client_id: text(caller?.client_id) } : {}), ...(text(caller?.profile_id) ? { profile_id: text(caller?.profile_id) } : {}), ...(finite(caller?.profile_version) ? { profile_version: caller.profile_version } : {}), source: text(caller?.source),
      connection_name: text(caller?.connection_name), connection_id: text(caller?.connection_id), profile_name: text(caller?.profile_name), native_session_status: text(caller?.native_session_status),
      ...(finite(caller?.pid) && finite(caller?.process_started_at_ms) ? {pid:caller.pid,process_started_at_ms:caller.process_started_at_ms} : {}) },
    cancel: { supported: cancel?.supported === true && row.revision > 0, state: text(cancel?.state) || "unknown", reason: text(cancel?.reason) } };
}
export function parseCompactTaskPage(value: unknown): CompactTaskPage {
  const body = record(value), coverage = record(body?.coverage);
  if (body?.schema !== "gptadmin.jobs/v2" || !Array.isArray(body.tasks) || !coverage || !finite(body.total) || body.total < 0 || !Number.isInteger(body.total)) throw new Error("Нет достоверного списка задач.");
  const count = (key: string) => { const bucket = record(coverage[key]); return bucket?.complete === true && finite(bucket.total) && bucket.total >= 0 ? bucket.total : null; };
  return { tasks: body.tasks.map(parseCompactTask), total: body.total, complete: body.complete === true, next_cursor: text(body.next_cursor) || null, ...(finite(body.observed_at) ? { observed_at: body.observed_at } : {}),
    coverage: { scope: text(coverage.scope), complete: coverage.complete === true, unknown_machine_total: finite(coverage.unknown_machine_total) ? coverage.unknown_machine_total : null, active: count("active"), queued: count("queued"), history: count("history") } };
}
export function compactTaskStatus(task: Pick<CompactTask, "status" | "cancel">): string {
  if (task.cancel.state === "requested" || task.status === "cancel_requested") return "Остановка запрошена";
  if (task.cancel.state === "cancelled_before_start") return "Отменена до запуска";
  const labels: Record<string, string> = { running: "Выполняется", dispatching: "Передаётся исполнителю", queued: "В очереди", queued_offline: "Ждёт подключения", input_required: "Ждёт ввода", completed: "Завершена", failed: "Ошибка", cancelled: "Остановлена" };
  return labels[task.status] || "Нет данных о состоянии";
}
export function compactTaskDuration(task: CompactTask, now: number): string {
  if (!task.started_at || task.started_at <= 0) return "ещё не запущена";
  const elapsed = task.duration_ms ?? (task.completed_at ? (task.completed_at - task.started_at) * 1000 : now - task.started_at * 1000);
  if (!Number.isFinite(elapsed) || elapsed < 0) return "нет данных";
  const seconds = Math.floor(elapsed / 1000);
  return seconds < 60 ? seconds + " с" : Math.floor(seconds / 60) + " мин " + seconds % 60 + " с";
}
export function taskReceiptText(value: unknown): string {
  const chunks: string[] = [];
  const visit = (item: unknown, depth: number) => {
    if (depth > 20 || item === null || typeof item !== "object") return;
    if (Array.isArray(item)) { item.forEach((v) => visit(v, depth + 1)); return; }
    for (const [key, nested] of Object.entries(item)) {
      if (["stdout", "stderr", "text", "message"].includes(key) && typeof nested === "string") chunks.push(nested);
      else if (!["data", "blob", "base64", "arguments", "params"].includes(key)) visit(nested, depth + 1);
    }
  };
  visit(value, 0); return chunks.join("\n");
}
