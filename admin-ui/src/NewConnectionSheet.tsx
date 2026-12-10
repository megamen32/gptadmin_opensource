import { useRef, useState, type FormEvent } from "react";
import { issueMcpToken, type AccessProfile, type TokenResponse } from "./api";
import { accessLevelLabel, isBuiltinProfile, type AccessLevel } from "./accessLevels";
import { ensureAccessLevelProfile } from "./accessMutations";
import AccessLevelPicker from "./AccessLevelPicker";
import V2Dialog from "./V2Dialog";
import "./NewConnectionSheet.css";

export type NewConnectionSheetProps = {
  profiles: AccessProfile[];
  knownTargets?: readonly string[];
  onClose: () => void;
  onIssued: (token: TokenResponse, profile: AccessProfile) => void;
  onUnknown?: () => void;
};

function connectionConfig(url: string, accessToken: string): string {
  return JSON.stringify({
    mcpServers: {
      gptadmin: { type: "http", url, headers: { Authorization: `Bearer ${accessToken}` } },
    },
  }, null, 2);
}

export default function NewConnectionSheet({ profiles, knownTargets, onClose, onIssued, onUnknown }: NewConnectionSheetProps) {
  const [clientId, setClientId] = useState("");
  const [ttlDays, setTtlDays] = useState("7");
  const [level, setLevel] = useState<AccessLevel>("readonly");
  const [customProfileId, setCustomProfileId] = useState("");
  const [issuing, setIssuing] = useState(false);
  const [outcomeUnknown, setOutcomeUnknown] = useState(false);
  const [error, setError] = useState("");
  const [copyMessage, setCopyMessage] = useState("");
  const [issued, setIssued] = useState<{ token: TokenResponse; profile: AccessProfile; level: AccessLevel } | null>(null);
  const inFlight = useRef(false);
  const completed = useRef(false);
  const unknownSubmission = useRef(false);
  const customProfiles = profiles.filter((profile) => !isBuiltinProfile(profile));
  const requestedDays = Number(ttlDays);
  const validTTL = ttlDays.trim() !== "" && Number.isInteger(requestedDays) && requestedDays >= 1 && requestedDays <= 3650;
  const validProfile = level !== "custom" || customProfiles.some((profile) => profile.id === customProfileId);
  const canIssue = Boolean(clientId.trim()) && validTTL && validProfile && !issuing && !issued && !outcomeUnknown;
  const mcpUrl = issued?.token.mcp_url?.trim() || `${window.location.origin}/mcp`;
  const mcpConfig = issued ? connectionConfig(mcpUrl, issued.token.access_token) : "";

  async function issue(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!canIssue || inFlight.current || completed.current || unknownSubmission.current) return;
    inFlight.current = true;
    setIssuing(true);
    setError("");
    let tokenAttempted = false;
    try {
      const { profile, role } = await ensureAccessLevelProfile({ level, profiles, customProfileId, knownTargets });
      tokenAttempted = true;
      const token = await issueMcpToken({
        client_id: clientId.trim(),
        ttl_days: requestedDays,
        access_mode: profile.access_mode,
        profile_id: profile.id,
        role,
      });
      completed.current = true;
      setIssued({ token, profile, level });
      // The token already exists. A list-refresh failure must not invite a
      // second issuance or erase the only copy currently shown to the user.
      try { onIssued(token, profile); }
      catch { setError("Токен выдан. Не удалось обновить список подключений."); }
    } catch (failure) {
      const status = failure instanceof Error && "status" in failure ? failure.status : undefined;
      const definiteRejection = typeof status === "number" && status >= 400 && status < 500 && status !== 408;
      if (tokenAttempted && !definiteRejection) {
        // A transport failure can arrive after issuance committed. Keep this
        // sheet from issuing again until the user reconciles the inventory.
        unknownSubmission.current = true;
        setOutcomeUnknown(true);
        setError("Результат выдачи токена неизвестен. Закройте окно и обновите подключения.");
        try { onUnknown?.(); } catch { /* The unknown state remains visible. */ }
      } else {
        setError(failure instanceof Error ? failure.message : "Не удалось выдать токен подключения.");
      }
    } finally {
      inFlight.current = false;
      setIssuing(false);
    }
  }

  async function copy(value: string, label: string) {
    setCopyMessage("");
    setError("");
    if (!navigator.clipboard?.writeText) {
      setError("Буфер обмена недоступен. Выделите текст и скопируйте вручную.");
      return;
    }
    try {
      await navigator.clipboard.writeText(value);
      setCopyMessage(`${label} скопирован${label === "Конфигурация" ? "а" : ""}.`);
    } catch {
      setError("Не удалось скопировать. Выделите текст и скопируйте вручную.");
    }
  }

  return (
    <V2Dialog title={issued ? "Подключение создано" : "Выдать доступ"} onClose={onClose} busy={issuing}>
      <div className="new-connection-sheet">
        {error && <p className="new-connection-error" role="alert">{error}</p>}
        {issued ? (
          <section className="new-connection-result" aria-label="Выданный токен">
            <div className="new-connection-summary"><strong>{issued.token.client_id || clientId.trim()}</strong><span>{accessLevelLabel(issued.level)}</span></div>
            <p className="new-connection-hint">Скопируйте токен или конфигурацию для MCP-клиента.</p>
            <label htmlFor="new-connection-token">Токен подключения</label>
            <textarea id="new-connection-token" className="new-connection-token" value={issued.token.access_token} readOnly spellCheck={false} rows={3} />
            <button type="button" className="new-connection-secondary" onClick={() => void copy(issued.token.access_token, "Токен")}>Скопировать токен</button>
            <label htmlFor="new-connection-url">Адрес MCP</label>
            <input id="new-connection-url" value={mcpUrl} readOnly />
            <label htmlFor="new-connection-config">Конфигурация mcp.json</label>
            <textarea id="new-connection-config" className="new-connection-config" value={mcpConfig} readOnly spellCheck={false} rows={10} />
            <button type="button" className="new-connection-primary" onClick={() => void copy(mcpConfig, "Конфигурация")}>Скопировать mcp.json</button>
            <p className="new-connection-copy-status" role="status">{copyMessage}</p>
            <button type="button" className="new-connection-secondary" onClick={onClose}>Готово</button>
          </section>
        ) : (
          <form onSubmit={(event) => void issue(event)} aria-label="Новое подключение по токену">
            <p className="new-connection-hint">Подключение по токену</p>
            <div className="new-connection-fields">
              <label>Идентификатор клиента<input name="client-id" value={clientId} onChange={(event) => setClientId(event.target.value)} placeholder="Например, opencode-mac" autoComplete="off" required disabled={issuing || outcomeUnknown} /></label>
              <div className="new-connection-field"><label>Срок действия, дней<input name="ttl-days" type="number" min="1" max="3650" step="1" value={ttlDays} onChange={(event) => setTtlDays(event.target.value)} aria-invalid={!validTTL} aria-describedby="new-connection-ttl-hint" required disabled={issuing || outcomeUnknown} /></label><small id="new-connection-ttl-hint">От 1 до 3650</small></div>
            </div>
            <div className="new-connection-levels"><h3>Уровень доступа</h3><AccessLevelPicker value={level} onChange={setLevel} disabled={issuing || outcomeUnknown} idPrefix="new-connection-level" /></div>
            {level === "custom" && <label>Свой профиль<select value={customProfileId} onChange={(event) => setCustomProfileId(event.target.value)} disabled={issuing || outcomeUnknown} required><option value="">Выберите профиль</option>{customProfiles.map((profile) => <option value={profile.id} key={profile.id}>{profile.name || profile.id}</option>)}</select>{customProfiles.length === 0 && <small>Своих профилей пока нет.</small>}</label>}
            <div className="new-connection-actions"><button type="button" className="new-connection-secondary" onClick={onClose} disabled={issuing}>Отмена</button><button type="submit" className="new-connection-primary" disabled={!canIssue}>{issuing ? "Выдаём…" : "Выдать токен"}</button></div>
          </form>
        )}
      </div>
    </V2Dialog>
  );
}
