import { useState, type FormEvent } from "react";
import { putMachineDisplay, type MachineDisplayAction } from "./api";
import type { Machine } from "./machineData";

export default function MachineDisplayControls({ machine, candidates, revision, onSave }: {
  machine: Machine;
  candidates: Machine[];
  revision: number;
  onSave: () => void;
}) {
  const [alias, setAlias] = useState(machine.displayAlias ?? "");
  const [peer, setPeer] = useState("");
  const [confirmed, setConfirmed] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const canAssociate = candidates.length > 0 && (!machine.physicalId || machine.physicalSource === "owner_confirmed");

  const save = async (action: MachineDisplayAction) => {
    setBusy(true);
    setError("");
    try {
      await putMachineDisplay(revision, machine.id, action);
      onSave();
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : "Не удалось сохранить настройки отображения.");
    } finally {
      setBusy(false);
    }
  };
  const submitAlias = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    void save({ action: "rename", alias });
  };
  return <section className="v2-machine-identity" aria-label="Отображение машины">
    <form onSubmit={submitAlias}>
      <label>Алиас машины<input aria-label="Алиас машины" maxLength={80} value={alias} onChange={(event) => setAlias(event.target.value)} disabled={busy} /></label>
      <button type="submit" className="v2-button" disabled={busy || alias.trim() === (machine.displayAlias ?? "")}>Сохранить алиас</button>
    </form>
    {(canAssociate || machine.physicalSource === "owner_confirmed") && <details>
      <summary>Объединение экземпляров</summary>
      <p className="v2-muted">Меняется только группировка в Web UI. Права и задачи остаются за экземплярами.</p>
      {canAssociate && <label>Добавить экземпляр<select aria-label="Добавить экземпляр" value={peer} disabled={busy} onChange={(event) => { setPeer(event.target.value); setConfirmed(false); }}>
        <option value="">Не выбран</option>
        {candidates.map((item) => <option key={item.id} value={item.id}>{item.name} · {item.primaryTarget}</option>)}
      </select></label>}
      <label><input type="checkbox" checked={confirmed} disabled={busy} onChange={(event) => setConfirmed(event.target.checked)} /> Подтверждаю изменение группировки</label>
      {canAssociate && <button type="button" className="v2-button" disabled={busy || !confirmed || !peer} onClick={() => void save({ action: "associate", peer_machine_id: peer, confirmed: true })}>Объединить экземпляры</button>}
      {machine.physicalSource === "owner_confirmed" && <button type="button" className="v2-button" disabled={busy || !confirmed} onClick={() => void save({ action: "disassociate", confirmed: true })}>Расформировать группу</button>}
    </details>}
    {error && <p role="alert">{error}</p>}
  </section>;
}
