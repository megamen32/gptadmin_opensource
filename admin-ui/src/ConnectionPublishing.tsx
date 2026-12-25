import { useState } from "react";
import { setClientTool } from "./api";

const tool = "expose_service";

export default function ConnectionPublishing({ id, disabledTools, disabled, onSaved }: { id: string; disabledTools: string[]; disabled: boolean; onSaved: (disabledTools: string[]) => void }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  return <section className="v2-card"><h3>Публикация ссылок</h3>
    <label><input type="checkbox" checked={!disabledTools.includes(tool)} disabled={disabled || busy} onChange={async (event) => {
      const enabled = event.target.checked;
      setBusy(true); setError("");
      try { onSaved(await setClientTool(id, tool, enabled)); }
      catch { setError("Изменение не сохранено. Обновите подключения и повторите."); }
      finally { setBusy(false); }
    }} /> Может публиковать ссылки</label>
    <p className="v2-muted">Инструмент expose_service. Уже открытые ссылки работают до своего срока.</p>
    {error && <p className="v2-error" role="alert">{error}</p>}
  </section>;
}
