import { useEffect, useState } from "react";
import { getPairConfirmation, type PairConfirmation } from "./api";

export default function PairConfirmationPanel({ revision }: { revision: number }) {
  const [open, setOpen] = useState(false);
  const [reload, setReload] = useState(0);
  const [state, setState] = useState<PairConfirmation | string>("Загрузка…");

  useEffect(() => {
    if (!open) return;
    const controller = new AbortController();
    let timer: number | undefined;
    const started = Date.now();
    setState("Загрузка…");
    getPairConfirmation(controller.signal).then(pair => {
      if (controller.signal.aborted) return;
      if (!pair) {
        setState("На этом узле нет активного запроса.");
        return;
      }
      // Use the host's clock for validity, allowing for the full request time.
      const deadline = started + (pair.expires_ms - pair.now_ms);
      const expire = () => {
        const remaining = deadline - Date.now();
        if (remaining <= 0) setState("Срок сверки истёк. Запросите новые слова.");
        else timer = window.setTimeout(expire, Math.min(remaining, 2147483647));
      };
      setState(pair);
      expire();
    }).catch(() => {
      if (!controller.signal.aborted) setState("Не удалось получить слова для сверки.");
    });
    return () => {
      controller.abort();
      window.clearTimeout(timer);
    };
  }, [open, revision, reload]);

  return <details className="v2-card" onToggle={event => {
    setOpen(event.currentTarget.open);
    if (!event.currentTarget.open) setState("Загрузка…");
  }}>
    <summary>Прямое подключение MCP · Сверить три слова</summary>
    <div role="status" style={{ overflowWrap: "anywhere" }}>
      {typeof state === "string" ? <p>{state}</p> : <>
        <p>Запрос от <bdi>{state.peer}</bdi> для <strong><bdi>{state.target}</bdi></strong></p>
        <h2 dir="ltr">{state.words.map((word, index) => <span key={index}>{index > 0 && " · "}<bdi>{word}</bdi></span>)}</h2>
        <p>Запрошенные инструменты: {state.tools.length === 0 ? "нет" : state.tools.map((tool, index) =>
          <span key={index}>{index > 0 && ", "}<bdi>{tool}</bdi></span>)}</p>
        <p>Действует до <time dateTime={new Date(state.expires_ms).toISOString()}>{new Date(state.expires_ms).toLocaleString("ru-RU")}</time></p>
        <p className="v2-muted">Сравните слова по порядку на обоих устройствах. Сверка не выдаёт доступ.</p>
      </>}
    </div>
    <button className="v2-text-button" type="button" onClick={() => setReload(value => value + 1)}>Обновить запрос</button>
  </details>;
}
