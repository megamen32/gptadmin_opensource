import { useEffect, useState } from "react";
import { listInstructionIds } from "./api";
import { vault } from "./SecretsScreen";

type Binding = { secret_set: string; instruction_set: string; binding_revision: number; sets?: Record<string, string> };

export default function ConnectionProfiles({ id, disabled, onSaved }: { id: string; disabled: boolean; onSaved: () => void }) {
  const [binding, setBinding] = useState<Binding>();
  const [instructions, setInstructions] = useState<string[]>([]);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    let active = true;
    Promise.all([vault<Binding>("binding", { connection_id: id }), listInstructionIds()]).then(([value, ids]) => {
      if (active) { setBinding(value); setInstructions([...new Set(["default", ...ids])]); }
    }).catch(() => { if (active) setError("Настройки секретов и инструкций недоступны."); });
    return () => { active = false; };
  }, [id]);

  return <section className="v2-card"><h3>Секреты и инструкции</h3>
    {error && <p className="v2-error">{error}</p>}
    {binding && <form onSubmit={async event => {
      event.preventDefault();
      const form = event.currentTarget;
      const secret = form.querySelector<HTMLSelectElement>("[name=secret_set]")!;
      const instruction = form.querySelector<HTMLSelectElement>("[name=instruction_set]")!;
      if (!window.confirm(`Секреты: ${secret.selectedOptions[0].text}. Инструкции: ${instruction.value}. Сохранить без изменения полномочий?`)) return;
      setBusy(true); setError("");
      try {
        await vault("bind", { connection_id: id, binding_revision: binding.binding_revision, secret_set: secret.value, instruction_set: instruction.value, confirm: true });
        onSaved();
      } catch { setError("Изменения не сохранены. Обновите подключения и проверьте выбор."); }
      finally { setBusy(false); }
    }}>
      <label>Набор секретов<select name="secret_set" defaultValue={binding.secret_set} disabled={disabled || busy}>
        {!binding.secret_set && <option value="">Сохранить прежний доступ</option>}
        {binding.secret_set.startsWith("set-") && !binding.sets?.[binding.secret_set] && <option value={binding.secret_set} disabled>Набор удалён — доступ закрыт</option>}
        <option value="none">Без доступа</option><option value="shared">Только общие</option>
        {Object.entries(binding.sets ?? {}).map(([key, name]) => <option key={key} value={key}>{name} + общие</option>)}
        <option value="owner">Owner — все текущие и будущие управляемые секреты</option>
      </select></label>
      <label>Профиль инструкций<select name="instruction_set" defaultValue={binding.instruction_set} disabled={disabled || busy}>
        {instructions.map(key => <option key={key} value={key}>{key}</option>)}
      </select></label>
      <p className="v2-muted">Набор не меняет разрешённые действия. <a href="#secrets">Управление наборами</a></p>
      <button className="v2-button" disabled={disabled || busy}>Сохранить профили</button>
    </form>}
  </section>;
}
