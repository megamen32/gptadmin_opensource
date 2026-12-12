export type TaskOutputStream = "stdout" | "stderr";
export type TaskOutputInput = { stream: TaskOutputStream; action: "download_begin" | "download_chunk" | "download_abort"; transfer_id?: string; offset?: number; max_bytes?: number };
export type OutputSnapshot = { transferId: string; size: number; sha256: string | null; expiresAt?: number };
const record = (value: unknown): Record<string, unknown> | null => value !== null && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : null;
function envelopes(value: unknown): Record<string, unknown>[] {
  const queue: unknown[] = [value], result: Record<string, unknown>[] = [];
  for (let i = 0; i < queue.length && i < 32; i++) {
    const row = record(queue[i]); if (!row) continue;
    result.push(row);
    for (const key of ["response", "result", "structuredContent", "transfer"]) if (record(row[key])) queue.push(row[key]);
  }
  return result;
}
export function taskOutputStreams(receipt: unknown): TaskOutputStream[] {
  const found = new Set<TaskOutputStream>();
  for (const row of envelopes(receipt)) if (row._spilled === true) {
    for (const stream of ["stdout", "stderr"] as const) {
      const path = row[stream + "_path"];
      if (typeof path === "string" && /^(\/|[a-z]:[\\/]|\\\\)/i.test(path) && !/[\0\r\n]/.test(path)) found.add(stream);
    }
  }
  return [...found];
}
export function outputPendingTask(value: unknown): string | null {
  for (const row of envelopes(value)) if (["working", "running", "queued", "dispatching"].includes(String(row.status))) {
    const id = row.job_id ?? row.task_id ?? row.taskId;
    if (typeof id === "string" && /^[a-zA-Z0-9._-]{1,256}$/.test(id)) return id;
  }
  return null;
}
export function assertOutputSuccess(value: unknown) {
  if (envelopes(value).some(row => row.isError === true || ["failed", "error", "cancelled"].includes(String(row.status)) || typeof row.error === "string" && row.error !== "")) {
    throw new Error("Исполнитель не смог прочитать сохранённый вывод.");
  }
}
export function outputTransfer(value: unknown): Record<string, unknown> {
  const rows = envelopes(value);
  assertOutputSuccess(value);
  const found = rows.find(row => typeof row.transfer_id === "string");
  if (!found) throw new Error("Нет подтверждённого результата чтения файла.");
  return found;
}
export function parseOutputSnapshot(value: unknown): OutputSnapshot {
  const row = outputTransfer(value);
  if (typeof row.transfer_id !== "string" || !row.transfer_id || typeof row.size !== "number" || !Number.isSafeInteger(row.size) || row.size < 0) throw new Error("Некорректный снимок вывода.");
  const expiresAt = typeof row.expires_at === "string" ? Date.parse(row.expires_at) : NaN;
  return { transferId: row.transfer_id, size: row.size, sha256: typeof row.sha256 === "string" && /^[0-9a-f]{64}$/.test(row.sha256) ? row.sha256 : null, ...(Number.isFinite(expiresAt) ? { expiresAt } : {}) };
}
export function decodeOutputChunk(value: unknown, snapshot: OutputSnapshot, offset: number, limit: number) {
  const row = outputTransfer(value);
  if (row.transfer_id !== snapshot.transferId || row.offset !== offset || typeof row.data_base64 !== "string" || row.data_base64.length > Math.ceil(limit / 3) * 4) throw new Error("Часть вывода не соответствует запросу.");
  let binary: string;
  try { binary = atob(row.data_base64); } catch { throw new Error("Повреждённая часть вывода."); }
  const end = offset + binary.length;
  if (btoa(binary) !== row.data_base64 || binary.length > limit || end > snapshot.size || row.next_offset !== end || row.eof !== (end === snapshot.size) || binary.length === 0 && end !== snapshot.size) throw new Error("Неполная часть вывода.");
  const bytes = new Uint8Array(new ArrayBuffer(binary.length));
  for (let i = 0; i < binary.length; i++) bytes[i] = binary.charCodeAt(i);
  return { bytes, nextOffset: end, eof: end === snapshot.size, sha256: typeof row.chunk_sha256 === "string" && /^[0-9a-f]{64}$/.test(row.chunk_sha256) ? row.chunk_sha256 : null };
}

// A page owns characters whose first byte lies inside the page. Only up to
// three neighbouring bytes are needed to decode a split UTF-8 code point.
const continuation = (byte: number) => byte >= 0x80 && byte <= 0xbf;
const sequenceSize = (byte: number) => byte < 0x80 ? 1 : byte >= 0xc2 && byte <= 0xdf ? 2 : byte >= 0xe0 && byte <= 0xef ? 3 : byte >= 0xf0 && byte <= 0xf4 ? 4 : 0;
const validUtf8 = (bytes: Uint8Array) => {
  try { new TextDecoder("utf-8", { fatal: true, ignoreBOM: true }).decode(bytes); return true; }
  catch { return false; }
};
function joinBytes(a: Uint8Array, b: Uint8Array) {
  const merged = new Uint8Array(a.length + b.length); merged.set(a); merged.set(b, a.length); return merged;
}
export function outputPageContext(bytes: Uint8Array, offset: number, size: number) {
  let start = bytes.length - 1;
  while (start >= 0 && bytes.length - start < 4 && continuation(bytes[start])) start--;
  const tail = start >= 0 ? Math.max(0, sequenceSize(bytes[start]) - (bytes.length - start)) : 0;
  return {
    before: offset > 0 && bytes.length && continuation(bytes[0]) ? Math.min(offset, 3) : 0,
    after: Math.min(tail, Math.max(0, size - offset - bytes.length)),
  };
}
export function decodeOutputPage(bytes: Uint8Array, before = new Uint8Array(), after = new Uint8Array()) {
  let skip = 0;
  for (let start = before.length - 1; start >= 0; start--) {
    const need = sequenceSize(before[start]) - (before.length - start);
    if (need > 0 && need <= bytes.length && validUtf8(joinBytes(before.subarray(start), bytes.subarray(0, need)))) {
      skip = need; break;
    }
  }
  let page = bytes.subarray(skip);
  const { after: need } = outputPageContext(bytes, 0, bytes.length + after.length);
  if (need && after.length >= need) {
    let start = bytes.length - 1;
    while (start >= 0 && bytes.length - start < 4 && continuation(bytes[start])) start--;
    if (start >= skip && validUtf8(joinBytes(bytes.subarray(start), after.subarray(0, need)))) {
      page = joinBytes(page, after.subarray(0, need));
    }
  }
  return new TextDecoder("utf-8", { ignoreBOM: true }).decode(page);
}
