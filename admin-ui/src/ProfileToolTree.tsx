import { useEffect, useRef, useState } from "react";

type Selection = "none" | "partial" | "all";
type Kind = "allowed" | "root";
export type ToolSource = {
  target: string;
  online: boolean;
  allowed: Selection;
  root: Selection;
  tools: { name: string; allowed: boolean; root: boolean }[];
};

function SourceCheckbox({ label, value, onChange }: { label: string; value: Selection; onChange: (checked: boolean) => void }) {
  const ref = useRef<HTMLInputElement>(null);
  useEffect(() => { if (ref.current) ref.current.indeterminate = value === "partial"; }, [value]);
  return <input ref={ref} type="checkbox" aria-label={label} checked={value === "all"} onChange={(event) => onChange(event.target.checked)} />;
}

export function ProfileToolTree({ sources, onSource, onTool }: {
  sources: ToolSource[];
  onSource: (target: string, kind: Kind, checked: boolean) => void;
  onTool: (target: string, tool: string, kind: Kind, checked: boolean) => void;
}) {
  const [query, setQuery] = useState("");
  const needle = query.trim().toLowerCase();
  return <fieldset className="workspace-fieldset"><legend>Инструменты по источникам</legend>
    <label>Поиск инструментов<input type="search" aria-label="Поиск инструментов" value={query} onChange={(event) => setQuery(event.target.value)} /></label>
    <p className="field-help">Здесь показаны разрешения профиля; роль, режим и правила инструментов могут дополнительно ограничивать доступ. Показ в корне не добавляет прав. Выбор источника включает будущие инструменты.</p>
    {needle && <p className="field-help">Выбор источника действует на все инструменты, включая скрытые поиском.</p>}
    {needle && !sources.some((source) => source.target.toLowerCase().includes(needle) || source.tools.some((tool) => tool.name.toLowerCase().includes(needle))) && <p role="status">Ничего не найдено</p>}
    {sources.map((source) => {
      const targetMatches = source.target.toLowerCase().includes(needle);
      const tools = source.tools.filter((tool) => targetMatches || tool.name.toLowerCase().includes(needle));
      if (needle && !targetMatches && !tools.length) return null;
      return <div role="group" aria-label={source.target} key={source.target} className={`profile-tool-source${source.online ? "" : " profile-tool-offline"}`}>
        <div><strong>{source.target}</strong> {!source.online && <span>{source.tools.length ? "Не в сети · последние известные инструменты" : "Не в сети · нет сохранённых инструментов"}</span>}</div>
        <label><SourceCheckbox label={`Доступ: ${source.target}`} value={source.allowed} onChange={(checked) => onSource(source.target, "allowed", checked)} /> Доступ ко всему источнику</label>{" "}
        <label><SourceCheckbox label={`В корне: ${source.target}`} value={source.root} onChange={(checked) => onSource(source.target, "root", checked)} /> Показывать источник в корне</label>
        {tools.map((tool) => <div className="profile-tool-row" key={tool.name}><span>{tool.name}</span>{" "}
          <label><input type="checkbox" aria-label={`Доступ: ${source.target}/${tool.name}`} checked={tool.allowed} onChange={(event) => onTool(source.target, tool.name, "allowed", event.target.checked)} /> Доступ</label>{" "}
          <label><input type="checkbox" aria-label={`В корне: ${source.target}/${tool.name}`} checked={tool.root} onChange={(event) => onTool(source.target, tool.name, "root", event.target.checked)} /> В корне</label>
        </div>)}
      </div>;
    })}
  </fieldset>;
}
