import { useRef, useState } from "react";
import type { AccessProfile, ClientInventoryItem } from "./api";
import { accessLevelForConnection, accessLevelLabel, defaultConsentLevel, isBuiltinProfile, type AccessLevel } from "./accessLevels";
import AccessLevelPicker from "./AccessLevelPicker";
import "./ConsentScreen.css";

export type ConsentScreenProps = {
  client: { id: string; name: string; origin?: string };
  /** Supplied by a trusted server session, never by a URL or client role. */
  viewerRole: string | null;
  profiles: AccessProfile[];
  previousConnection?: ClientInventoryItem | null;
  onAuthorize: (level: AccessLevel, customProfileId?: string) => Promise<void> | void;
  onCancel: () => void;
  pending?: boolean;
  error?: string;
  integrationNote?: string;
};

/** The host owns the OAuth transaction, state/CSRF, and final callback. */
export default function ConsentScreen(props: ConsentScreenProps) {
  return <ConsentForm key={props.client.id} {...props} />;
}

function ConsentForm({
  client,
  viewerRole,
  profiles,
  previousConnection = null,
  onAuthorize,
  onCancel,
  pending = false,
  error = "",
  integrationNote,
}: ConsentScreenProps) {
  const isOwner = viewerRole === "owner";
  const [level, setLevel] = useState<AccessLevel>(() => defaultConsentLevel(isOwner, previousConnection, profiles));
  const [customProfileId, setCustomProfileId] = useState(previousConnection?.profile_id ?? "");
  const [submitting, setSubmitting] = useState(false);
  const [submitError, setSubmitError] = useState("");
  const submissionLock = useRef(false);
  const busy = pending || submitting;
  const customProfiles = profiles.filter((profile) => !isBuiltinProfile(profile));
  const customProfile = customProfiles.find((profile) => profile.id === customProfileId);
  const previousLevel = previousConnection ? accessLevelForConnection(previousConnection, profiles) : null;
  const previousProfile = profiles.find((profile) => profile.id === previousConnection?.profile_id);
  const canAuthorize = !busy && (level !== "owner" || isOwner) && (level !== "custom" || Boolean(customProfile));
  const shownError = submitError || error;

  function chooseLevel(next: AccessLevel) {
    setLevel(next);
    setSubmitError("");
  }

  async function authorize() {
    if (!canAuthorize || submissionLock.current) return;
    submissionLock.current = true;
    setSubmitting(true);
    setSubmitError("");
    try {
      await onAuthorize(level, level === "custom" ? customProfileId : undefined);
    } catch (failure) {
      setSubmitError(failure instanceof Error ? failure.message : "Не удалось разрешить подключение. Повторите попытку.");
    } finally {
      submissionLock.current = false;
      setSubmitting(false);
    }
  }

  return (
    <div className="consent-screen">
      <main className="consent-card" aria-labelledby="consent-title" aria-busy={busy}>
        <div className="consent-identities" aria-hidden="true">
          <span className="consent-app-mark">{client.name.slice(0, 1).toLocaleUpperCase("ru-RU") || "?"}</span>
          <svg width="56" height="12" viewBox="0 0 56 12"><path d="M2 6h52" stroke="#C7C7CC" strokeWidth="2" strokeDasharray="4 5" strokeLinecap="round" /><circle cx="28" cy="6" r="5" fill="#34C759" /></svg>
          <span className="consent-hub-mark">G</span>
        </div>
        <header className="consent-heading">
          <h1 id="consent-title">{client.name} подключается</h1>
          <p>{client.origin || client.id} · {isOwner ? "вход как владелец" : viewerRole ? "выбор доступа" : "роль аккаунта: нет данных"}</p>
        </header>

        {previousLevel && (
          <div className="consent-reconnect" role="note">
            <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" aria-hidden="true"><path d="M3 12a9 9 0 1 0 3-6.7L3 8M3 3v5h5" /></svg>
            <span>Переподключение. Было: <strong>{accessLevelLabel(previousLevel)}</strong>{previousLevel === "custom" && previousProfile ? ` (${previousProfile.name})` : ""}</span>
          </div>
        )}

        <AccessLevelPicker value={level} onChange={chooseLevel} disabled={busy} ownerAvailable={isOwner} layout="rows" label="Какой доступ дать" idPrefix="consent-level" />
        <p className="consent-legend">вызывать · писать · shell · секреты · админка</p>

        {level === "custom" && (
          <div className="consent-custom-profile">
            <label htmlFor="consent-profile">Свой профиль</label>
            <select id="consent-profile" value={customProfile ? customProfileId : ""} onChange={(event) => { setCustomProfileId(event.target.value); setSubmitError(""); }} disabled={busy}>
              <option value="">Выберите профиль</option>
              {customProfiles.map((profile) => <option key={profile.id} value={profile.id}>{profile.name || profile.id}</option>)}
            </select>
            {customProfiles.length === 0 && <p role="status">Своих профилей пока нет.</p>}
            {customProfile && <span className="consent-profile-mode">{customProfile.access_mode === "readonly" ? "Только чтение" : "Полный доступ"}</span>}
          </div>
        )}

        {integrationNote && <p className="consent-integration-note" role="note">{integrationNote}</p>}
        {shownError && <p className="consent-error" role="alert">{shownError}</p>}
        <div className="consent-actions">
          <button className="consent-allow" type="button" onClick={() => void authorize()} disabled={!canAuthorize}>{busy ? "Применяем…" : `Разрешить: ${accessLevelLabel(level)}`}</button>
          <button className="consent-cancel" type="button" onClick={onCancel} disabled={busy}>Отмена</button>
        </div>
      </main>
    </div>
  );
}
