import { useEffect, useState } from "react";
import { getMachinesOverview } from "./api";
import { parseMachineOverview, type Machine, type MachineMcp } from "./machineData";

type Slots = Record<string, Record<string, string>>;
const slots = [
  { key: "browser_use", name: "Browser Use", providers: ["bezbrowser"] },
  { key: "computer_use", name: "Computer Use", providers: ["agent-desktop"] },
  { key: "secrets", name: "Secrets", providers: ["builtin", "edge-autofill", "windows-credential-manager", "windows-hello"] },
  { key: "memory", name: "Memory", providers: ["GrepMesh"] },
  { key: "publish", name: "Публикация ссылок", providers: ["bezhook", "cloudflared", "ngrok"] },
];

export default function CapabilityPreferences({ value, onChange, disabled }: { value: unknown; onChange: (value: Slots) => void; disabled: boolean }) {
  const [scope, setScope] = useState("defaults");
  const [machines, setMachines] = useState<Machine[]>([]);
  const [registered, setRegistered] = useState<MachineMcp[]>([]);
  const [inventoryError, setInventoryError] = useState(false);
  useEffect(() => {
    const controller = new AbortController();
    getMachinesOverview(controller.signal).then(result => { const inventory = parseMachineOverview(result); setMachines(inventory.machines); setRegistered(inventory.registered); }).catch(() => { if (!controller.signal.aborted) setInventoryError(true); });
    return () => controller.abort();
  }, []);
  const settings = value && typeof value === "object" && !Array.isArray(value) ? value as Slots : {};
  const group = settings[scope] || {};
  const update = (key: string, choice: string) => onChange({ ...settings, [scope]: { ...group, [key]: choice } });
  const status = (ref: string) => {
    const matches = registered.filter(item => item.ref === ref && (scope === "defaults" || item.parentId === scope));
    if (!matches.length) return "Доступность не проверена";
    if (matches.some(item => item.registered && item.status === "online")) return "Зарегистрирован и в сети; готовность устройства не проверена";
    return matches.some(item => item.registered) ? "Зарегистрирован; доступность не проверена" : "Настроен; регистрация и доступность не проверены";
  };
  return <section className="card auth-card"><h2>Возможности</h2>
    <p>Выбор поставщика и его регистрация не предоставляют доступ: права подключения и разрешённые корни настраиваются отдельно. Готовность протокола не означает доступность устройства. Локальный запрет машины имеет приоритет; настройки машины иначе переопределяют общие.</p>
    <label>Область настроек <select value={scope} onChange={event => setScope(event.target.value)}><option value="defaults">Общие значения</option>{machines.filter(machine => machine.primaryTarget).map(machine => <option key={machine.id} value={machine.primaryTarget}>{machine.name}</option>)}</select></label>
    {inventoryError && <p>Список машин не проверен. Общие значения доступны отдельно.</p>}
    {slots.map(slot => {
      const current = group[slot.key] || (scope === "defaults" ? ({ browser_use: "bezbrowser", computer_use: "agent-desktop", secrets: "builtin", memory: "disabled", publish: "bezhook" } as Record<string, string>)[slot.key] : "inherit");
      const choices = [...slot.providers, ...(slot.key === "memory" && ![...slot.providers, "disabled", "inherit"].includes(current) ? [current] : [])];
      return <div className="client-row" key={slot.key}><strong>{slot.name}</strong><label>Поставщик <select aria-label={`${slot.name} поставщик`} value={current} disabled={disabled} onChange={event => update(slot.key, event.target.value)}>
        {scope !== "defaults" && <option value="inherit">Как в общих настройках</option>}<option value="disabled">Выключено</option>{choices.map(choice => <option key={choice} value={choice}>{choice}</option>)}
      </select></label>{slot.key === "memory" && <label>Другой зарегистрированный MCP <input aria-label="Другой Memory MCP" disabled={disabled} placeholder="Имя регистрации" onBlur={event => { if (event.target.value.trim()) update(slot.key, event.target.value.trim()); }} /></label>}<span>{current === "disabled" ? "Выключено" : current === "inherit" ? "Наследуется; доступность не проверена" : status(current)}</span></div>;
    })}
    {["Cloud OS", "GPT-Approval для macOS", "iPhone MCP"].map(name => <div className="client-row" key={name}><strong>{name}</strong><span>{name === "iPhone MCP" ? "iCTRL: " : ""}регистрация и доступность не проверены</span></div>)}
    <p>Профили полномочий, секретов и инструкций выбираются отдельно в <a href="#clients">подключениях</a>. <a href="#secrets">Управление секретами</a></p>
  </section>;
}
