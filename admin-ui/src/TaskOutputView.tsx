import { useEffect, useRef, useState } from "react";
import { ApiError, getTaskReceipt, postTaskOutput } from "./api";
import { assertOutputSuccess, decodeOutputChunk, decodeOutputPage, outputPageContext, outputPendingTask, parseOutputSnapshot, type OutputSnapshot, type TaskOutputInput, type TaskOutputStream } from "./taskOutput";
import { ErrorNotice } from "./ui/Primitives";

const chunkBytes = 32 * 1024, downloadLimit = 64 * 1024 * 1024;
class PendingRead extends Error {
  taskId: string;
  constructor(taskId: string) { super("Чтение ещё выполняется. Сохранена ссылка на исходную задачу чтения."); this.taskId = taskId; }
}
const aborted = () => new DOMException("Чтение отменено", "AbortError");
function pause(signal: AbortSignal) {
  return new Promise<void>((resolve, reject) => {
    if (signal.aborted) { reject(aborted()); return; }
    const done = () => { signal.removeEventListener("abort", cancel); resolve(); };
    const timer = window.setTimeout(done, 250);
    const cancel = () => { window.clearTimeout(timer); signal.removeEventListener("abort", cancel); reject(aborted()); };
    signal.addEventListener("abort", cancel, { once: true });
  });
}
class UnknownBegin extends Error {
  constructor() { super("Ответ на открытие снимка потерян. Не отправляем новый запрос автоматически; проверьте историю задачи чтения."); }
}
type PendingOperation = { key: string; id: string };
type ReadAction = (signal: AbortSignal) => Promise<void>;
async function verifyDigest(bytes: Uint8Array<ArrayBuffer>, expected: string | null) {
  if (!expected) return;
  const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", bytes));
  const actual = [...digest].map(value => value.toString(16).padStart(2, "0")).join("");
  if (actual !== expected) throw new Error("Контрольная сумма вывода не совпала. Данные не показаны и не скачаны.");
}
export default function TaskOutputView({ taskId, stream }: { taskId: string; stream: TaskOutputStream }) {
  const [snapshot, setSnapshot] = useState<OutputSnapshot | null>(null);
  const [offset, setOffset] = useState(0), [text, setText] = useState("");
  const [busy, setBusy] = useState(false), [error, setError] = useState<string | null>(null), [pending, setPending] = useState<string | null>(null);
  const [downloaded, setDownloaded] = useState<number | null>(null);
  const [unknownBegin, setUnknownBegin] = useState(false);
  const active = useRef<AbortController | null>(null), currentSnapshot = useRef<OutputSnapshot | null>(null);
  const pendingOp = useRef<PendingOperation | null>(null), retryAction = useRef<ReadAction | null>(null);
  useEffect(() => () => {
    active.current?.abort();
    const current = currentSnapshot.current;
    if (current) void postTaskOutput(taskId, { stream, action: "download_abort", transfer_id: current.transferId }).catch(() => undefined);
  }, [taskId, stream]);
  const clearSnapshot = () => {
    currentSnapshot.current = null; setSnapshot(null); setOffset(0); setText(""); setDownloaded(null);
  };
  const operation = async (input: TaskOutputInput, signal: AbortSignal) => {
    const key = JSON.stringify(input);
    let response: Record<string, unknown>;
    let original = pendingOp.current;
    if (original && original.key !== key) throw new PendingRead(original.id);
    if (!original) {
      try { response = await postTaskOutput(taskId, input, signal); }
      catch (failure) {
        if (input.action === "download_begin" && !signal.aborted &&
            (!(failure instanceof ApiError) || failure.status >= 500 || failure.status === 408)) throw new UnknownBegin();
        throw failure;
      }
      const id = outputPendingTask(response);
      if (!id) return response;
      original = { key, id }; pendingOp.current = original;
    }
    const deadline = Date.now() + 25000;
    try {
      while (Date.now() < deadline) {
        await pause(signal);
        response = await getTaskReceipt(original.id, signal);
        if (!outputPendingTask(response)) {
          pendingOp.current = null; setPending(null); return response;
        }
      }
    } catch (failure) {
      if (signal.aborted) throw failure;
      // A transport failure does not invalidate the admitted receipt.
      throw new PendingRead(original.id);
    }
    throw new PendingRead(original.id);
  };
  const run = async (action: ReadAction, resume = false) => {
    if (active.current || pendingOp.current && !resume || unknownBegin) return;
    const controller = new AbortController(); active.current = controller; setBusy(true); setError(null);
    retryAction.current = action;
    try { await action(controller.signal); retryAction.current = null; }
    catch (failure) {
      if (!controller.signal.aborted) {
        setError(failure instanceof Error ? failure.message : "Не удалось прочитать вывод.");
        if (failure instanceof PendingRead) setPending(failure.taskId);
        else {
          retryAction.current = null;
          if (failure instanceof UnknownBegin) setUnknownBegin(true);
          const current = currentSnapshot.current;
          if (current?.expiresAt !== undefined && current.expiresAt <= Date.now()) {
            clearSnapshot(); setError("Срок снимка истёк. Откройте вывод заново.");
          }
        }
      }
    } finally { if (active.current === controller) active.current = null; if (!controller.signal.aborted) setBusy(false); }
  };
  const readChunk = async (current: OutputSnapshot, next: number, maxBytes: number, signal: AbortSignal) => {
    const value = await operation({ stream, action: "download_chunk", transfer_id: current.transferId, offset: next, max_bytes: maxBytes }, signal);
    const chunk = decodeOutputChunk(value, current, next, maxBytes);
    await verifyDigest(chunk.bytes, chunk.sha256);
    if (chunk.nextOffset !== Math.min(next + maxBytes, current.size)) throw new Error("Получена неполная часть файла.");
    return chunk;
  };
  const part = (current: OutputSnapshot, next: number): ReadAction => {
    let chunk: Awaited<ReturnType<typeof readChunk>> | undefined;
    let before: Uint8Array<ArrayBuffer> | undefined, after: Uint8Array<ArrayBuffer> | undefined;
    return async signal => {
      chunk ??= await readChunk(current, next, chunkBytes, signal);
      const context = outputPageContext(chunk.bytes, next, current.size);
      if (context.before && !before) before = (await readChunk(current, next - context.before, context.before, signal)).bytes;
      if (context.after && !after) after = (await readChunk(current, chunk.nextOffset, context.after, signal)).bytes;
      if (!signal.aborted) { setOffset(next); setText(decodeOutputPage(chunk.bytes, before, after)); }
    };
  };
  const open = () => {
    let current: OutputSnapshot | null = null;
    let read: ReadAction | null = null;
    return run(async signal => {
      if (!current) {
        current = parseOutputSnapshot(await operation({ stream, action: "download_begin" }, signal));
        currentSnapshot.current = current; setSnapshot(current); setOffset(0); setText("");
        read = part(current, 0);
      }
      await read!(signal);
    });
  };
  const release = async (current: OutputSnapshot, signal: AbortSignal) => {
    const result = await operation({ stream, action: "download_abort", transfer_id: current.transferId }, signal);
    assertOutputSuccess(result);
    clearSnapshot();
  };
  const download = () => {
    if (!snapshot) return;
    const current = snapshot, chunks: ArrayBuffer[] = [];
    let next = 0, read = false, saved = false;
    return run(async signal => {
      if (!saved) {
        setDownloaded(next);
        while ((!read || next < current.size) && !signal.aborted) {
          const chunk = await readChunk(current, next, chunkBytes, signal);
          chunks.push(chunk.bytes.buffer); next = chunk.nextOffset; read = true; setDownloaded(next);
        }
        if (signal.aborted) return;
        const blob = new Blob(chunks, { type: "application/octet-stream" });
        if (blob.size !== current.size) throw new Error("Размер скачанного вывода не совпал.");
        await verifyDigest(new Uint8Array(await blob.arrayBuffer()), current.sha256);
        const url = URL.createObjectURL(blob), anchor = document.createElement("a");
        anchor.href = url; anchor.download = taskId + "." + stream + ".txt"; anchor.click();
        window.setTimeout(() => URL.revokeObjectURL(url), 1000); saved = true; chunks.length = 0; setDownloaded(null);
      }
      // A successful download no longer occupies a snapshot slot.
      await release(current, signal);
    });
  };
  return <section className="task-output-file" aria-label={"Полный вывод " + stream}>
    {!snapshot && <button className="button secondary" type="button" disabled={busy || !!pending || unknownBegin} onClick={() => void open()}>Открыть полный {stream}</button>}
    {snapshot && <>
      <h4>{stream}: файл исполнителя · {snapshot.size.toLocaleString("ru-RU")} байт</h4>
      <pre className="raw-native-box job-full-result">{text || (snapshot.size === 0 ? "Файл пуст." : "Читаем часть файла…")}</pre>
      <div className="task-receipt-pages">
        <button className="text-button" type="button" disabled={busy || !!pending || offset === 0} onClick={() => void run(part(snapshot, Math.max(0, offset - chunkBytes)))}>Предыдущая часть {stream}</button>
        <span>Байты {offset}–{Math.min(offset + chunkBytes, snapshot.size)} из {snapshot.size}</span>
        <button className="text-button" type="button" disabled={busy || !!pending || offset + chunkBytes >= snapshot.size} onClick={() => void run(part(snapshot, offset + chunkBytes))}>Следующая часть {stream}</button>
      </div>
      {snapshot.size <= downloadLimit ? <button className="button secondary" type="button" disabled={busy || !!pending} onClick={() => void download()}>Скачать полный {stream}</button> : <p className="muted-help">Этот файл доступен здесь постранично. Скачивание в браузере поддерживается до 64 МиБ.</p>}
      <button className="text-button" type="button" disabled={busy || !!pending} onClick={() => void run(signal => release(snapshot, signal))}>Закрыть снимок {stream}</button>
    </>}
    {busy && <p role="status">{downloaded === null ? "Читаем вывод…" : "Скачано " + downloaded.toLocaleString("ru-RU") + " байт"}</p>}
    <ErrorNotice message={error} />
    {pending && <><button className="button secondary" type="button" disabled={busy} onClick={() => { if (retryAction.current) void run(retryAction.current, true); }}>Проверить исходное чтение {stream}</button>
      <a href={"#jobs?task_id=" + encodeURIComponent(pending)}>Открыть исходную задачу чтения</a></>}
  </section>;
}
