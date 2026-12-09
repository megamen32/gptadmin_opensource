import { useState } from "react";
import { enableGrepMeshBrowser, getGrepMeshBrowserEnrollment, revokeMcpToken } from "./api";

export default function GrepMeshBrowserEnrollment({ onEnabled }: { onEnabled: () => void }) {
  const [state, setState] = useState<Awaited<ReturnType<typeof getGrepMeshBrowserEnrollment>>>();
  const [profileID, setProfileID] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const profile = state?.profiles.find((item) => item.id === profileID);

  async function review() {
    setBusy(true);
    setState(undefined);
    setProfileID("");
    setError("");
    try { setState(await getGrepMeshBrowserEnrollment()); }
    catch (failure) { setError(String(failure)); }
    finally { setBusy(false); }
  }

  async function enable() {
    if (!state || !profile) return;
    setBusy(true);
    setError("");
    try {
      await enableGrepMeshBrowser(state.subject, profile);
      setState(await getGrepMeshBrowserEnrollment());
      onEnabled();
    } catch (failure) {
      setError(String(failure));
    } finally { setBusy(false); }
  }

  async function revoke() {
    if (!state?.connection_id) return;
    setBusy(true);
    setError("");
    try {
      await revokeMcpToken(state.connection_id);
      setState(await getGrepMeshBrowserEnrollment());
      setProfileID("");
      onEnabled();
    } catch (failure) {
      setError(String(failure));
    } finally { setBusy(false); }
  }

  return <section className="card client-controls" aria-labelledby="grepmesh-browser-title">
    <h2 id="grepmesh-browser-title">Плагин GrepMesh Browser</h2>
    <p>Войдите в GrepMesh через SSO, затем проверьте аккаунт и явно разрешите поиск по существующему профилю.</p>
    <button className="button" type="button" onClick={review} disabled={busy}>Проверить аккаунт GrepMesh</button>
    {error && <p role="alert">{error}</p>}
    {state && <>
      <p>Проверенный SSO-аккаунт: <strong>{state.subject}</strong></p>
      {state.connection_id ? <>
        <p>Подключение создано для профиля {state.profile_id}.</p>
        <button className="button" type="button" disabled={busy} onClick={revoke}>Отозвать доступ GrepMesh Browser</button>
      </> : <>
        {state.profiles.length === 0 ? <p>Нет подходящего профиля: нужен доступ только на чтение к точным целям GrepMesh и разрешённым папкам.</p> : <>
          <label>Профиль поиска <select value={profileID} onChange={(event) => setProfileID(event.target.value)} disabled={busy}>
            <option value="">Выберите профиль</option>
            {state.profiles.map((item) => <option key={item.id} value={item.id}>{item.name} ({item.id})</option>)}
          </select></label>
          {profile && <>
            <p>Папки: {profile.read_roots?.join(", ")}</p>
            <p>Цели: {profile.allowed_targets.join(", ")}</p>
          </>}
          <button className="button primary" type="button" disabled={!profile || busy} onClick={enable}>Включить GrepMesh Browser</button>
        </>}
      </>}
    </>}
  </section>;
}
