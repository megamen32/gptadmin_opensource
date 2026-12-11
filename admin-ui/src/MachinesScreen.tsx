import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import { adminMcpAttachRequest, getFilesystemRoots, getMachinesOverview, getProfileToolCatalog, putFilesystemRoots, readServerResourceJob, sampleServerResources, type ProfileToolCatalog, type ResourceSampleResult } from "./api";
import AttachMcpPanel from "./AttachMcpPanel";
import V2Dialog from "./V2Dialog";
import { filterMachineMcps, machineStatusLabel, machineToolCount, mergeMachineMcps, parseMachineMcpInventory, parseMachineOverview, resourceGauges, runningMachineJobs, type MachineMcpInventory, type MachineOverview, type ResourceGauge } from "./machineData";
import { formatTimestamp } from "./ui/format";
import "./MachinesScreen.css";

type InventoryState = { machineId: string; loading: boolean; data: MachineMcpInventory | null; error: string | null };
type ResourceState = { busy: boolean; result: ResourceSampleResult | null; error: string | null };
type AddSource = "choose" | "catalog" | "url" | "stdio";

function delay(milliseconds: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    const abort = () => { window.clearTimeout(timer); reject(new DOMException("Aborted", "AbortError")); };
    const timer = window.setTimeout(() => { signal.removeEventListener("abort", abort); resolve(); }, milliseconds);
    signal.addEventListener("abort", abort, { once: true });
    if (signal.aborted) abort();
  });
}

function Gauge({ gauge }: { gauge: ResourceGauge }) {
  return <article className="v2-machine-gauge" aria-label={`${gauge.label}: ${gauge.value}`}>
    <svg width="64" height="64" viewBox="0 0 36 36" aria-hidden="true">
      <circle cx="18" cy="18" r="15.9" fill="none" stroke="#E8E8ED" strokeWidth="3.6" />
      {gauge.percent !== null && <circle cx="18" cy="18" r="15.9" fill="none" stroke={gauge.percent > 75 ? "#FF9F0A" : "#0071E3"} strokeWidth="3.6" strokeDasharray={`${gauge.percent} 100`} strokeLinecap="round" transform="rotate(-90 18 18)" />}
    </svg>
    <div><span className="v2-machine-gauge-label">{gauge.label}</span><strong className={gauge.percent === null ? "is-unavailable" : ""}>{gauge.value}</strong>{gauge.detail && <small>{gauge.detail}</small>}</div>
  </article>;
}

function MachineFileRoots({ machine }: { machine: string }) {
  const [roots, setRoots] = useState<string[] | null>(null);
  const [draft, setDraft] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);

  useEffect(() => {
    const controller = new AbortController();
    setRoots(null);
    setError(null);
    void getFilesystemRoots().then((body) => {
      if (!controller.signal.aborted) setRoots(body[machine] ?? []);
    }).catch(() => {
      if (!controller.signal.aborted) setError("Одобренные директории: нет данных. Не удалось прочитать текущий список.");
    });
    return () => controller.abort();
  }, [machine]);

  const save = async (next: string[]) => {
    setBusy(true);
    setError(null);
    setNotice(null);
    try {
      await putFilesystemRoots(machine, next);
      setRoots(next);
      setNotice("Список одобренных директорий обновлён.");
    } catch {
      setError("Не удалось сохранить одобренные директории. Проверьте путь и повторите.");
    } finally { setBusy(false); }
  };

  const add = async () => {
    const clean = draft.trim();
    if (!clean) return;
    if (!clean.startsWith("/") || clean.includes("//")) {
      setError("Путь должен быть абсолютным и без лишних слэшей.");
      return;
    }
    if (roots?.includes(clean)) { setDraft(""); return; }
    setDraft("");
    await save([...(roots ?? []), clean]);
  };

  return <section className="v2-machine-running" aria-labelledby="machine-roots-title">
    <div className="v2-machine-section-heading"><h2 id="machine-roots-title">Рабочие директории для файлов</h2></div>
    <p className="v2-muted">Одобренные пути разрешают передачу файлов (file_share и fleet_transfer) в эти директории этой машины. Изоляция профилей и проверка символических ссылок сохраняются.</p>
    {error && <p className="v2-notice" role="status">{error}</p>}
    {notice && !error && <p className="v2-muted" role="status">{notice}</p>}
    {roots === null && <p className="v2-muted" role="status">Читаем одобренные директории…</p>}
    {roots !== null && <>
      {roots.length === 0 && <p className="v2-muted">Пока ничего не одобрено: передача файлов работает только в служебные директории машины.</p>}
      {roots.length > 0 && <ul className="v2-machine-roots" aria-label="Одобренные директории">
        {roots.map((root) => <li key={root}>
          <code>{root}</code>
          <button type="button" className="v2-text-button" disabled={busy}
            onClick={() => { void save(roots.filter((item) => item !== root)); }}>Убрать</button>
        </li>)}
      </ul>}
      <div className="v2-machine-roots-add">
        <input aria-label="Новая одобренная директория" placeholder="/абсолютный/путь/к/директории"
          value={draft} disabled={busy}
          onChange={(event) => setDraft(event.target.value)}
          onKeyDown={(event) => { if (event.key === "Enter") { event.preventDefault(); void add(); } }} />
        <button type="button" className="v2-button" disabled={busy || !draft.trim()} onClick={() => { void add(); }}>Одобрить</button>
      </div>
    </>}
  </section>;
}

export default function MachinesScreen() {
  const [overview, setOverview] = useState<MachineOverview | null>(null);
  const [overviewLoading, setOverviewLoading] = useState(true);
  const [overviewError, setOverviewError] = useState<string | null>(null);
  const [selected, setSelected] = useState("");
  const [revision, setRevision] = useState(0);
  const [inventoryRevision, setInventoryRevision] = useState(0);
  const [inventory, setInventory] = useState<InventoryState | null>(null);
  const [catalog, setCatalog] = useState<ProfileToolCatalog | null>(null);
  const [query, setQuery] = useState("");
  const [resources, setResources] = useState<Record<string, ResourceState>>({});
  const resourceRequests = useRef(new Map<string, AbortController>());
  const tabRefs = useRef(new Map<string, HTMLButtonElement>());
  const [add, setAdd] = useState<{ target: string; source: AddSource } | null>(null);
  const [attachBusy, setAttachBusy] = useState(false);

  useEffect(() => {
    const controller = new AbortController();
    setOverviewLoading(true);
    setOverviewError(null);
    void getMachinesOverview(controller.signal).then((body) => {
      const next = parseMachineOverview(body);
      if (controller.signal.aborted) return;
      setOverview(next);
      setSelected((current) => next.machines.some((machine) => machine.id === current) ? current : next.machines[0]?.id ?? "");
    }).catch(() => {
      if (!controller.signal.aborted) setOverviewError("Не удалось обновить машины и задачи. Нет данных о текущем состоянии.");
    }).finally(() => { if (!controller.signal.aborted) setOverviewLoading(false); });
    // The catalog is only a cached read; it never probes every MCP on a host.
    void getProfileToolCatalog().then((next) => { if (!controller.signal.aborted) setCatalog(next); }).catch(() => { if (!controller.signal.aborted) setCatalog(null); });
    return () => controller.abort();
  }, [revision]);

  useEffect(() => {
    if (!selected) return;
    const controller = new AbortController();
    setInventory({ machineId: selected, loading: true, data: null, error: null });
    void adminMcpAttachRequest<unknown>({ target: selected, action: "list" }, controller.signal).then((body) => {
      const data = parseMachineMcpInventory(body, selected);
      if (!controller.signal.aborted) setInventory({ machineId: selected, loading: false, data, error: null });
    }).catch(() => {
      if (!controller.signal.aborted) setInventory({ machineId: selected, loading: false, data: null, error: "Актуальный список MCP: нет данных. Показаны известные записи реестра." });
    });
    return () => controller.abort();
  }, [selected, revision, inventoryRevision]);

  useEffect(() => {
    const requests = resourceRequests.current;
    return () => { for (const controller of requests.values()) controller.abort(); requests.clear(); };
  }, []);

  const sampleResources = async () => {
    if (!selected || resourceRequests.current.has(selected)) return;
    const target = selected;
    const controller = new AbortController();
    resourceRequests.current.set(target, controller);
    const previous = resources[target]?.result ?? null;
    setResources((current) => ({ ...current, [target]: { busy: true, result: previous, error: null } }));
    try {
      let result = previous?.status === "pending" ? previous : await sampleServerResources(target, controller.signal);
      if (!controller.signal.aborted) setResources((current) => ({ ...current, [target]: { busy: true, result, error: null } }));
      for (let attempt = 0; result.status === "pending" && attempt < 8; attempt += 1) {
        await delay(400, controller.signal);
        result = await readServerResourceJob(result.job_id, target, controller.signal);
      }
      if (!controller.signal.aborted) setResources((current) => ({ ...current, [target]: { busy: false, result, error: null } }));
    } catch {
      if (!controller.signal.aborted) setResources((current) => ({ ...current, [target]: { busy: false, result: current[target]?.result ?? previous, error: "Ресурсы: нет данных. Не удалось получить результат измерения." } }));
    } finally { resourceRequests.current.delete(target); }
  };

  const machines = overview?.machines ?? [];
  const machine = machines.find((item) => item.id === selected);
  const scopedInventory = inventory?.machineId === selected ? inventory : null;
  const mcps = mergeMachineMcps(selected, machines, overview?.registered ?? [], scopedInventory?.data ?? null);
  const shownMcps = filterMachineMcps(mcps, query, catalog);
  const resource = resources[selected];
  const summary = resource?.result && resource.result.status !== "pending" ? resource.result : null;
  const running = runningMachineJobs(overviewError ? null : overview?.jobs ?? null, selected, machines, [...mcps, ...(overview?.registered ?? [])]);
  const selectTab = (next: string) => { setSelected(next); setQuery(""); };
  const tabKey = (event: KeyboardEvent<HTMLButtonElement>, index: number) => {
    const next = event.key === "ArrowRight" ? (index + 1) % machines.length : event.key === "ArrowLeft" ? (index - 1 + machines.length) % machines.length : event.key === "Home" ? 0 : event.key === "End" ? machines.length - 1 : -1;
    if (next < 0) return;
    event.preventDefault();
    selectTab(machines[next].id);
    tabRefs.current.get(machines[next].id)?.focus();
  };
  const closeAdd = () => { if (!attachBusy) { setAdd(null); setInventoryRevision((value) => value + 1); } };

  return <div className="v2-page v2-machines-page">
    <header className="v2-page-header"><h1>Машины и MCP</h1><button type="button" className="v2-button" disabled={overviewLoading} onClick={() => setRevision((value) => value + 1)}>{overviewLoading ? "Обновляем…" : "Обновить"}</button></header>
    {overviewError && <div className="v2-error" role="alert">{overviewError}</div>}
    {overviewLoading && !overview && <div className="v2-loading" role="status">Загружаем машины…</div>}
    {!overviewLoading && machines.length === 0 && <div className="v2-card v2-empty">{overview ? "Машины пока не подключены." : "нет данных"}</div>}
    {machines.length > 0 && <>
      <div className="v2-machine-tabs" role="tablist" aria-label="Машина">{machines.map((item, index) => <button key={item.id} id={`machine-tab-${encodeURIComponent(item.id)}`} ref={(element) => { if (element) tabRefs.current.set(item.id, element); else tabRefs.current.delete(item.id); }} type="button" role="tab" aria-selected={selected === item.id} aria-controls="machine-panel" tabIndex={selected === item.id ? 0 : -1} onClick={() => selectTab(item.id)} onKeyDown={(event) => tabKey(event, index)} title={machineStatusLabel(item.status)}><span className={`v2-machine-dot is-${item.status === "online" ? "online" : "offline"}`} aria-hidden="true" />{item.name}<span className="v2-visually-hidden"> · {machineStatusLabel(item.status)}</span></button>)}</div>
      {machine && <div id="machine-panel" role="tabpanel" aria-labelledby={`machine-tab-${encodeURIComponent(machine.id)}`}>
        <div className="v2-machine-resource-heading"><span className="v2-muted">{machineStatusLabel(machine.status)}{summary?.sampled_at ? ` · Измерено ${formatTimestamp(summary.sampled_at)}` : ""}</span><button type="button" className="v2-text-button" disabled={resource?.busy || machine.status !== "online"} onClick={() => void sampleResources()}>{resource?.busy ? "Измеряем…" : resource?.result?.status === "pending" ? "Проверить измерение" : summary ? "Обновить измерение" : "Измерить ресурсы"}</button></div>
        <section className="v2-machine-gauges" aria-label="Ресурсы машины" aria-busy={resource?.busy ?? false}>{resourceGauges(summary).map((gauge) => <Gauge key={gauge.label} gauge={gauge} />)}</section>
        {resource?.result?.status === "pending" && !resource.busy && <p className="v2-muted" role="status">Измерение ещё выполняется. Проверка продолжит ту же задачу.</p>}
        {resource?.error && <p className="v2-notice" role="status">{resource.error}</p>}
        <section className="v2-machine-running" aria-labelledby="machine-running-title">
          <div className="v2-machine-section-heading"><h2 id="machine-running-title">Сейчас выполняется</h2><a href={`#jobs?server_id=${encodeURIComponent(selected)}`} className="v2-text-button">Все задачи</a></div>
          {running && running.length > 0 ? <>{running.map((job) => <article key={job.id} className="v2-machine-job"><span className="v2-machine-job-mark" aria-hidden="true">⌘</span><div className="v2-machine-job-copy"><strong>{job.tool}</strong><span>Клиент: нет данных · Длительность: нет данных</span>{job.createdAt !== undefined && <span>Создано {formatTimestamp(job.createdAt)}</span>}</div><a className="v2-text-button" href={`#jobs?server_id=${encodeURIComponent(selected)}&job_id=${encodeURIComponent(job.id)}`} aria-label={`Открыть задачу ${job.tool}`}>Открыть</a></article>)}<p className="v2-machine-running-note">Остановка: нет данных</p></> : <div className="v2-machine-no-jobs">нет данных{running !== null && <span>В доступном снимке нет выполняющихся задач.</span>}</div>}
        </section>
        <MachineFileRoots machine={selected} />
        <section className="v2-machine-mcps" aria-labelledby="machine-mcps-title">
          <div className="v2-machine-section-heading"><h2 id="machine-mcps-title">MCP на этой машине{mcps.length > 0 || scopedInventory?.data?.complete ? ` · ${mcps.length}` : ""}</h2><label className="v2-search"><span className="v2-visually-hidden">Поиск MCP и инструментов</span><input type="search" value={query} onChange={(event) => setQuery(event.target.value)} placeholder="Поиск MCP" /></label></div>
          {scopedInventory?.loading && <p className="v2-muted" role="status">Обновляем MCP…</p>}
          {scopedInventory?.error && <p className="v2-notice" role="status">{scopedInventory.error}</p>}
          {scopedInventory?.data && !scopedInventory.data.complete && <p className="v2-muted">Полнота списка: нет данных</p>}
          {!scopedInventory?.loading && shownMcps.length === 0 && <p className="v2-muted">{query.trim() ? "Ничего не найдено" : scopedInventory?.data?.complete ? "MCP пока не добавлены" : "нет данных"}</p>}
          <div className="v2-machine-mcp-grid">{shownMcps.map((mcp) => {
            const tools = machineToolCount(mcp, catalog);
            return <article key={mcp.target} className={`v2-machine-mcp-card${mcp.status === "awaiting_approval" ? " is-pending" : ""}`} aria-label={`${mcp.name} · ${machineStatusLabel(mcp.status)}`}>
              <div className="v2-machine-mcp-title"><span className="v2-machine-mcp-icon" aria-hidden="true">{mcp.name.charAt(0).toLocaleUpperCase("ru-RU")}</span><strong title={mcp.name}>{mcp.name}</strong><span className={`v2-machine-dot is-${mcp.status === "online" ? "online" : mcp.status === "awaiting_approval" ? "pending" : "offline"}`} aria-hidden="true" /></div>
              <span className="v2-machine-mcp-state">{machineStatusLabel(mcp.status)}{mcp.transport ? ` · ${mcp.transport}` : ""}</span>
              {tools && <div className="v2-machine-tool-squares" aria-hidden="true">{Array.from({ length: Math.min(tools.count, 12) }, (_, index) => <i key={index} />)}</div>}
              <span className="v2-machine-mcp-meta">{tools ? `${tools.truncated ? "≥ " : ""}${tools.count} инстр.${tools.cached ? " · из кэша" : ""}` : "Инструменты: нет данных"}</span>
              {mcp.status === "awaiting_approval" && <><span className="v2-machine-mcp-meta">Одобрение: нет данных</span><a className="v2-text-button" href="#security">Запросы подтверждения</a></>}
            </article>;
          })}<button type="button" className="v2-machine-add" onClick={() => { setAttachBusy(false); setAdd({ target: selected, source: "choose" }); }}><span aria-hidden="true">＋</span> Добавить MCP</button></div>
        </section>
      </div>}
    </>}
    {add && <V2Dialog title="Добавить MCP" onClose={closeAdd} busy={attachBusy}><div className="v2-machine-attach">
      {add.source === "choose" || add.source === "catalog" ? <><div className="v2-machine-add-sources"><button type="button" aria-pressed={add.source === "catalog"} onClick={() => setAdd({ ...add, source: "catalog" })}><span aria-hidden="true">▦</span><strong>Из каталога</strong><small>нет данных</small></button><button type="button" onClick={() => setAdd({ ...add, source: "stdio" })}><span aria-hidden="true">⌘</span><strong>Команда stdio</strong><small>Программа и аргументы</small></button><button type="button" onClick={() => setAdd({ ...add, source: "url" })}><span aria-hidden="true">↗</span><strong>URL HTTP</strong><small>По адресу</small></button></div>{add.source === "catalog" && <div className="v2-empty" role="status">Каталог MCP: нет данных</div>}</> : <AttachMcpPanel current={add.target} initialSource={add.source} onBusyChange={setAttachBusy} />}
    </div></V2Dialog>}
  </div>;
}
