import { useEffect, useRef, useState } from "react";
import {
  ApiError, getAccessAudit, getAccessProfiles, getClients, getMachinesOverview, getOverviewJobs,
  type AccessProfile, type ClientInventoryItem,
} from "./api";
import { machineStatusLabel } from "./machineData";
import { accessLevelForConnection } from "./accessLevels";
import { AccessMutationError, changeAccessLevel, pendingAccessChange, restoreAccess, type AccessSnapshot } from "./accessMutations";
import { canManageConnection } from "./connectionData";
import { logicalConnections, type Connection } from "./connections";
import {
  overviewConnections, overviewDenials, overviewFleet, overviewRunning, unavailableCallMetric,
  type OverviewAudit, type OverviewMetric,
} from "./overviewData";
import "./OverviewV2Screen.css";

const periods = [
  { id: "1h", label: "Час", caption: "за час", duration: 3_600_000 },
  { id: "24h", label: "Сутки", caption: "за сутки", duration: 86_400_000 },
  { id: "7d", label: "Неделя", caption: "за неделю", duration: 604_800_000 },
] as const;
type PeriodId = typeof periods[number]["id"];

type Snapshot = {
  period: PeriodId;
  at: number;
  overview: Record<string, unknown> | null;
  jobs: Record<string, unknown> | null;
  clients: ClientInventoryItem[] | null;
  profiles: AccessProfile[] | null;
  audit: OverviewAudit | null;
  failed: string[];
};

type AccessAction = {
  auditClientId: string;
  connectionId: string;
  clientId: string;
  tokenKind: string;
  label: string;
  summary: string;
  reasons: string[];
  phase: "pending" | "ready" | "applied";
  undo: AccessSnapshot | null;
  expected: AccessSnapshot | null;
  error: string;
  requiresReload: boolean;
  notice: string;
};

function exactConnection(records: ClientInventoryItem[] | null, auditClientId: string | null, expected?: AccessAction | null): Connection | null {
  if (!records || !auditClientId) return null;
  const matches = logicalConnections(records).filter((client) => client.id === auditClientId || client.client_id === auditClientId);
  if (matches.length !== 1) return null;
  const connection = matches[0];
  if (expected && (connection.id !== expected.connectionId || connection.client_id !== expected.clientId || connection.token_kind !== expected.tokenKind)) return null;
  return connection;
}

function ownerProfileExists(profiles: AccessProfile[] | null): boolean {
  const owners = profiles?.filter((profile) => profile.id === "owner-superuser") ?? [];
  return owners.length === 1 && owners[0].access_mode === "full";
}

function updatedClients(records: ClientInventoryItem[], connection: ClientInventoryItem): ClientInventoryItem[] {
  return records.map((record) => (record.token_kind === "oauth" ? record.client_id === connection.id : record.id === connection.id)
    ? { ...record, profile_id: connection.profile_id, role: connection.role, access_mode: connection.access_mode, binding_revision: connection.binding_revision, status: connection.status }
    : record);
}

const number = (value: number) => value.toLocaleString("ru-RU");
function metricValue(metric: OverviewMetric): string {
  return metric.count === null ? "нет данных" : `${metric.partial ? "≥ " : ""}${number(metric.count)}`;
}

function Series({ values, label, bars = false }: { values: number[] | null; label: string; bars?: boolean }) {
  if (!values?.length) return <div className="ov3-chart-empty">Динамика: нет данных</div>;
  const maximum = Math.max(1, ...values);
  const points = values.map((value, index) => `${values.length === 1 ? 100 : index * 200 / (values.length - 1)},${40 - value / maximum * 36}`);
  const path = `M${points.join(" L")}`;
  const width = 200 / values.length;
  return <svg className={`ov3-chart ${bars ? "is-denials" : ""}`} viewBox="0 0 200 44" role="img" aria-label={`${label}: ${values.join(", ")}`}>
    {bars ? values.map((value, index) => <rect key={index} x={index * width + 1} y={40 - value / maximum * 36} width={Math.max(1, width - 4)} height={value / maximum * 36} rx="2" />)
      : <><path d={`${path} L200 44 L0 44Z`} className="ov3-chart-fill" /><path d={path} className="ov3-chart-line" /></>}
  </svg>;
}

function elapsed(milliseconds: number | null): string {
  if (milliseconds === null) return "нет данных";
  const seconds = Math.floor(milliseconds / 1000);
  if (seconds < 1) return "< 1 с";
  if (seconds < 60) return `${seconds} с`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, "0")}`;
  return `${Math.floor(seconds / 3600)} ч ${String(Math.floor(seconds / 60) % 60).padStart(2, "0")} м`;
}

export default function OverviewV2Screen() {
  const [period, setPeriod] = useState<PeriodId>("24h");
  const [revision, setRevision] = useState(0);
  const [snapshot, setSnapshot] = useState<Snapshot | null>(null);
  const [refreshing, setRefreshing] = useState(true);
  const [accessAction, setAccessAction] = useState<AccessAction | null>(null);
  const [mutating, setMutating] = useState(false);
  const [runningClient, setRunningClient] = useState<string | null>(null);
  const mutationLock = useRef(false);
  const accessVersion = useRef(0);
  const actionRef = useRef<AccessAction | null>(null);
  const explicitReload = useRef(false);
  const mounted = useRef(true);
  const preflight = useRef<AbortController | null>(null);
  const selectedPeriod = periods.find((item) => item.id === period)!;

  useEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; preflight.current?.abort(); };
  }, []);

  function recordAction(next: AccessAction | null): void {
    actionRef.current = next;
    if (mounted.current) setAccessAction(next);
  }

  function requestRefresh(): void {
    if (mutationLock.current) return;
    explicitReload.current = true;
    setRevision((value) => value + 1);
  }

  useEffect(() => {
    let active = true;
    let timer: ReturnType<typeof window.setTimeout> | undefined;
    let requestTimeout: ReturnType<typeof window.setTimeout> | undefined;
    let request: AbortController | null = null;
    const refresh = async () => {
      const controller = new AbortController();
      request = controller;
      setRefreshing(true);
      const version = accessVersion.current;
      const reconcile = explicitReload.current;
      const until = Date.now();
      const since = until - selectedPeriod.duration;
      requestTimeout = window.setTimeout(() => controller.abort(), 12_000);
      const [overview, jobs, clients, profiles, audit] = await Promise.allSettled([
        getMachinesOverview(controller.signal), getOverviewJobs(controller.signal), getClients(controller.signal),
        getAccessProfiles(controller.signal), getAccessAudit(Math.floor(since / 1000), 0, controller.signal),
      ]);
      window.clearTimeout(requestTimeout);
      if (!active) return;
      const failed: string[] = [];
      if (overview.status === "rejected") failed.push("машины и MCP");
      if (jobs.status === "rejected") failed.push("задачи");
      if (clients.status === "rejected") failed.push("подключения");
      if (profiles.status === "rejected") failed.push("профили");
      if (audit.status === "rejected") failed.push("отказы");
      const sameAccessVersion = version === accessVersion.current && !mutationLock.current;
      const reconciled = reconcile && sameAccessVersion && clients.status === "fulfilled" && profiles.status === "fulfilled";
      const preserveAccess = !sameAccessVersion;
      setSnapshot((previous) => ({
        period, at: until, failed,
        overview: overview.status === "fulfilled" ? overview.value : null,
        jobs: jobs.status === "fulfilled" ? jobs.value : null,
        clients: preserveAccess ? previous?.clients ?? null : clients.status === "fulfilled" ? clients.value : null,
        profiles: preserveAccess ? previous?.profiles ?? null : profiles.status === "fulfilled" ? profiles.value : null,
        audit: audit.status === "fulfilled" ? { ...audit.value, since, until } : null,
      }));
      if (reconcile) explicitReload.current = false;
      if (reconciled) recordAction(null);
      setRefreshing(false);
      timer = window.setTimeout(() => void refresh(), 15_000);
    };
    void refresh();
    return () => { active = false; request?.abort(); if (timer !== undefined) window.clearTimeout(timer); if (requestTimeout !== undefined) window.clearTimeout(requestTimeout); };
  }, [period, revision, selectedPeriod.duration]);

  const currentAudit = snapshot?.period === period ? snapshot.audit : null;
  const calls = unavailableCallMetric();
  const denials = overviewDenials(currentAudit);
  const fleet = overviewFleet(snapshot?.overview ?? null);
  const connections = overviewConnections(snapshot?.clients ?? null, snapshot?.profiles ?? null);
  const running = overviewRunning(snapshot?.jobs ?? null, snapshot?.overview ?? null, currentAudit, snapshot?.at ?? Date.now());
  const shownRunning = runningClient === null ? running : running?.filter((job) => job.who === runningClient) ?? null;
  const denialClientId = accessAction?.auditClientId ?? denials.clientId;
  const denialConnection = exactConnection(snapshot?.clients ?? null, denialClientId, accessAction);
  const canGrantOwner = denialConnection !== null && canManageConnection(denialConnection) && denialConnection.capabilities?.allowed_levels.includes("owner") && !pendingAccessChange(denialConnection.id)
    && ownerProfileExists(snapshot?.profiles ?? null) && accessLevelForConnection(denialConnection, snapshot?.profiles ?? []) !== "owner";
  const denialSummary = accessAction?.summary ?? (denials.count === null ? "нет данных" : denials.count === 0 ? `Отказов ${selectedPeriod.caption} нет` : `${metricValue(denials)} ${selectedPeriod.caption}${denials.partial ? " · в доступной выборке" : ""}`);
  const denialReasons = accessAction?.reasons ?? denials.reasons;
  const knownMachines = fleet !== null && fleet.unknown === 0;
  const pendingCount = fleet?.pendingMcpCount ?? null;
  const pendingValue = pendingCount === null ? "нет данных" : `${fleet?.pendingMcpPartial ? "≥ " : ""}${number(pendingCount)}`;
  const totalConnections = connections?.total ?? 0;
  const date = new Intl.DateTimeFormat("ru-RU", { weekday: "long", day: "numeric", month: "long" }).format(new Date());
  const snapshotTime = snapshot ? new Intl.DateTimeFormat("ru-RU", { hour: "2-digit", minute: "2-digit", second: "2-digit" }).format(snapshot.at) : null;

  function publishAccess(clients: ClientInventoryItem[], profiles: AccessProfile[]): void {
    if (mounted.current) setSnapshot((previous) => previous ? { ...previous, clients, profiles } : previous);
  }

  function recordFailure(context: AccessAction, error: unknown): void {
    const uncertain = (error instanceof AccessMutationError && error.refreshRequired) || (error instanceof ApiError && [409, 412, 428].includes(error.status));
    recordAction({ ...context, phase: context.undo ? "applied" : "ready", error: error instanceof Error ? error.message : "Не удалось изменить доступ.", requiresReload: context.requiresReload || uncertain });
  }

  async function grantOwner(): Promise<void> {
    if (!denialConnection || !denialClientId || !canGrantOwner || mutationLock.current || actionRef.current?.requiresReload) return;
    const context: AccessAction = {
      auditClientId: denialClientId, connectionId: denialConnection.id, clientId: denialConnection.client_id,
      tokenKind: denialConnection.token_kind, label: denialConnection.label, summary: denialSummary, reasons: denialReasons,
      phase: "pending", undo: null, expected: null, error: "", requiresReload: false, notice: "",
    };
    mutationLock.current = true; accessVersion.current += 1; explicitReload.current = false;
    setMutating(true); recordAction(context);
    const controller = new AbortController(); preflight.current = controller;
    try {
      const [clients, profiles] = await Promise.all([getClients(controller.signal), getAccessProfiles(controller.signal)]);
      if (!mounted.current || controller.signal.aborted) return;
      publishAccess(clients, profiles);
      const fresh = exactConnection(clients, context.auditClientId, context);
      if (!fresh || !canManageConnection(fresh)) throw new Error("Подключение больше недоступно для изменения. Доступ не изменён.");
      if (!ownerProfileExists(profiles)) throw new Error("Готовый профиль «Владелец»: нет данных. Доступ не изменён.");
      if (accessLevelForConnection(fresh, profiles) === "owner") throw new Error("Подключение уже использует уровень «Владелец». Доступ не изменён.");
      if (fresh.binding_revision !== denialConnection.binding_revision || profiles.find((p) => p.id === "owner-superuser")?.version !== snapshot?.profiles?.find((p) => p.id === "owner-superuser")?.version) throw new ApiError(412, "Доступ изменился после загрузки. Обновите состояние и проверьте его.");
      const result = await changeAccessLevel({ connection: fresh, level: "owner", profiles });
      if (!mounted.current) return;
      publishAccess(updatedClients(clients, result.connection), profiles);
      recordAction({ ...context, phase: "applied", undo: result.undo,
        expected: { clientId: result.connection.id, profileId: result.connection.profile_id, role: result.connection.role!, appliedRevision: result.undo.appliedRevision, operationId: result.undo.operationId },
        notice: "✓ Применено" });
    } catch (error) { if (mounted.current && !controller.signal.aborted) recordFailure(context, error); }
    finally { accessVersion.current += 1; mutationLock.current = false; preflight.current = null; if (mounted.current) setMutating(false); }
  }

  async function undoOwner(): Promise<void> {
    const context = actionRef.current;
    if (!context?.undo || !context.expected || context.requiresReload || mutationLock.current) return;
    mutationLock.current = true; accessVersion.current += 1; explicitReload.current = false;
    setMutating(true); recordAction({ ...context, error: "" });
    const controller = new AbortController(); preflight.current = controller;
    try {
      const [clients, profiles] = await Promise.all([getClients(controller.signal), getAccessProfiles(controller.signal)]);
      if (!mounted.current || controller.signal.aborted) return;
      publishAccess(clients, profiles);
      const fresh = exactConnection(clients, context.auditClientId, context);
      if (!fresh || !canManageConnection(fresh) || fresh.profile_id !== context.expected.profileId || fresh.role !== context.expected.role) {
        recordAction({ ...context, error: "Доступ подключения уже изменён. Обновите состояние перед следующим действием.", requiresReload: true });
        return;
      }
      const restored = await restoreAccess(context.undo, fresh);
      if (!mounted.current) return;
      publishAccess(updatedClients(clients, restored), profiles);
      recordAction({ ...context, phase: "ready", undo: null, expected: null, error: "", notice: "Изменение отменено" });
    } catch (error) { if (mounted.current && !controller.signal.aborted) recordFailure(context, error); }
    finally { accessVersion.current += 1; mutationLock.current = false; preflight.current = null; if (mounted.current) setMutating(false); }
  }

  return <div className="v2-page ov3-page">
    <header className="ov3-page-header">
      <div><p className="ov3-date">{date}</p><h1>Обзор</h1></div>
      <div className="ov3-header-controls">
        <div className="ov3-periods" role="group" aria-label="Период">{periods.map((item) => <button key={item.id} type="button" aria-pressed={period === item.id} onClick={() => setPeriod(item.id)}>{item.label}</button>)}</div>
        <button className="v2-text-button ov3-refresh" type="button" disabled={refreshing || mutating} onClick={requestRefresh}>{refreshing ? "Обновляем…" : "Обновить"}</button>
      </div>
    </header>
    <div className="ov3-snapshot-status" aria-live="polite">{snapshotTime ? `Снимок ${snapshotTime}` : "Загрузка данных…"}{snapshot?.failed.length ? <span className="ov3-source-error" role="alert">Нет данных: {snapshot.failed.join(", ")}</span> : null}</div>

    <section className="ov3-summary" aria-label="Главное">
      <article className="ov3-stat" aria-label="Вызовы">
        <span className="ov3-stat-label">Вызовы</span><strong className={`ov3-stat-number ${calls.count === null ? "is-empty" : ""}`}>{metricValue(calls)}</strong>
        <Series values={calls.series} label={`Вызовы по интервалам ${selectedPeriod.caption}`} />
      </article>
      <article className="ov3-stat" aria-label="Отказы в доступе">
        <span className="ov3-stat-label">Отказы в доступе <span className="ov3-stat-period">{selectedPeriod.caption}</span></span>
        <strong className={`ov3-stat-number is-denials ${denials.count === null ? "is-empty" : ""}`}>{metricValue(denials)}</strong>
        {denials.partial && denials.count !== null && <span className="ov3-stat-context">в доступной выборке</span>}
        <Series values={denials.series} bars label={`Отказы по интервалам ${selectedPeriod.caption}`} />
      </article>
      <article className="ov3-stat ov3-fleet-stat" aria-label="Машины в сети">
        <svg className="ov3-fleet-ring" width="76" height="76" viewBox="0 0 36 36" role="img" aria-label={fleet ? `${fleet.online} из ${fleet.total} машин в сети${fleet.unknown ? `, статус неизвестен у ${fleet.unknown}` : ""}` : "Машины в сети: нет данных"}>
          <circle cx="18" cy="18" r="15.9" fill="none" stroke="#E8E8ED" strokeWidth="3.6" />
          {fleet !== null && fleet.total > 0 && <circle cx="18" cy="18" r="15.9" fill="none" stroke="#34C759" strokeWidth="3.6" strokeDasharray={`${fleet.online / fleet.total * 100} 100`} strokeLinecap="round" transform="rotate(-90 18 18)" />}
        </svg>
        <div><span className="ov3-stat-label">Машины в сети</span><strong className={`ov3-stat-number ${fleet === null ? "is-empty" : ""}`}>{fleet ? <>{number(fleet.online)}<span className="ov3-stat-total"> / {number(fleet.total)}</span></> : "нет данных"}</strong>{fleet && !knownMachines && <span className="ov3-stat-context">Статус: нет данных у {fleet.unknown}</span>}</div>
      </article>
      <article className="ov3-stat ov3-connections-stat" aria-label="Подключения по уровню">
        <span className="ov3-stat-label">Подключения по уровню</span>
        {connections ? <><div className="ov3-level-bar" role="img" aria-label={connections.segments.map((segment) => `${segment.label}: ${segment.count}`).join(", ")}>{connections.segments.filter((segment) => segment.count > 0).map((segment) => <span key={segment.id} style={{ width: `${segment.count / Math.max(1, totalConnections) * 100}%`, backgroundColor: segment.color }} />)}</div>
          <div className="ov3-level-legend">{connections.segments.map((segment) => <span key={segment.id}><i style={{ backgroundColor: segment.color }} aria-hidden="true" />{segment.label} <strong>{number(segment.count)}</strong></span>)}</div>
          {totalConnections === 0 && <span className="ov3-stat-context">Активных подключений нет</span>}</>
          : <strong className="ov3-stat-number is-empty">нет данных</strong>}
      </article>
    </section>

    <section className="ov3-card ov3-attention" aria-labelledby="ov3-attention-title">
      <h2 id="ov3-attention-title">Нужно ваше решение</h2>
      <div className="ov3-decision-row" role="group" aria-label="Отказы доступа">
        <span className={`ov3-decision-dot ${(denials.count ?? 0) > 0 ? "is-denial" : "is-unknown"}`} aria-hidden="true" />
        <div className="ov3-decision-copy"><strong>Отказы в доступе</strong><span>{denialSummary}</span>
          {denialClientId && <span>{accessAction?.label ?? denialConnection?.label ?? denialClientId}{(accessAction?.label ?? denialConnection?.label) !== denialClientId ? ` · ${denialClientId}` : ""}</span>}
          {denialReasons.length > 0 && <span className="ov3-denial-reason">{denialReasons.slice(0, 2).join(" · ")}</span>}
          {accessAction?.notice && <span className="ov3-access-notice" role="status">{accessAction.notice}</span>}
          {accessAction?.error && <span className="ov3-access-error" role="alert">{accessAction.error}</span>}
        </div>
        {denialConnection && pendingAccessChange(denialConnection.id) ? <a className="v2-button v2-primary" href={"#clients?client=" + encodeURIComponent(denialConnection.id)}>Проверить операцию</a> : accessAction?.requiresReload ? <button key="access-reload" className="v2-button v2-primary" type="button" disabled={mutating} onClick={requestRefresh}>Обновить состояние</button>
          : accessAction?.phase === "applied" && accessAction.undo ? <button key="access-undo" className="v2-button v2-primary" type="button" disabled={mutating} onClick={() => void undoOwner()}>Отменить</button>
            : canGrantOwner ? <button key="access-grant" className="v2-button v2-primary" type="button" disabled={mutating} onClick={() => void grantOwner()}>{mutating ? "Применяем…" : "Дать уровень «Владелец»"}</button>
              : <a key="access-open" className="v2-button v2-primary" href="#clients">Проверить доступ</a>}
      </div>
      <div className="ov3-decision-row" role="group" aria-label="MCP ждут одобрения">
        <span className={`ov3-decision-dot ${(pendingCount ?? 0) > 0 ? "is-pending" : "is-unknown"}`} aria-hidden="true" />
        <div className="ov3-decision-copy"><strong>MCP ждут одобрения</strong><span>{pendingCount === 0 ? "В реестре нет ожидающих MCP" : `${pendingValue}${pendingCount !== null ? " · в реестре" : ""}`}</span></div>
        <a className="v2-button v2-primary" href="#agents">Открыть MCP</a>
      </div>
      <div className="ov3-decision-row" role="group" aria-label="Старые профили">
        <span className="ov3-decision-dot is-unknown" aria-hidden="true" />
        <div className="ov3-decision-copy"><strong>Старые тестовые профили</strong><span>нет данных</span></div>
        <a className="v2-button v2-primary" href="#profiles">Открыть профили</a>
      </div>
    </section>

    <div className="ov3-detail-grid">
      <section className="ov3-card ov3-machines" aria-labelledby="ov3-machines-title">
        <div className="ov3-section-heading"><h2 id="ov3-machines-title">Машины</h2><span>CPU · MCP в реестре</span></div>
        {fleet?.machines.length ? <div className="ov3-machine-grid">{fleet.machines.map((machine) => <a key={machine.id} href={`#agents?machine_id=${encodeURIComponent(machine.id)}`} className={`ov3-machine-card ${machine.status === "online" ? "" : "is-offline"}`} aria-label={`Машина ${machine.name}: ${machineStatusLabel(machine.status)}`}>
          <div className="ov3-machine-title"><span className={`ov3-machine-dot ${machine.status === "online" ? "is-online" : ""}`} aria-hidden="true" /><strong>{machine.name}</strong></div>
          <div className="ov3-cpu-track" aria-hidden="true">{machine.cpu !== null && <span style={{ width: `${machine.cpu}%`, backgroundColor: machine.cpu > 75 ? "#FF9F0A" : "#0071E3" }} />}</div>
          <span className="ov3-machine-meta">CPU: {machine.cpu === null ? "нет данных" : `${number(machine.cpu)}%`}<br />{machine.mcpCount === null ? "MCP: нет данных" : `${number(machine.mcpCount)} MCP в реестре`}</span>
        </a>)}</div> : <p className="ov3-empty">{fleet === null ? "нет данных" : "Машины пока не подключены"}</p>}
      </section>
      <section className="ov3-card ov3-running" aria-labelledby="ov3-running-title">
        <div className="ov3-section-heading"><h2 id="ov3-running-title">Сейчас выполняется</h2><span>Доступный снимок</span></div>
        {runningClient !== null && <div className="ov3-running-filter"><span>{runningClient}</span><button className="v2-text-button" type="button" onClick={() => setRunningClient(null)}>Все клиенты</button></div>}
        {shownRunning?.length ? <div className="ov3-running-list">{shownRunning.map((job) => {
          const href = job.target ? `#jobs?${new URLSearchParams({ server_id: job.target, job_id: job.id })}` : "#jobs";
          return <div className="ov3-running-row" key={job.id}>
            {job.who ? <button type="button" className="ov3-running-mark" aria-label={`Показать задачи клиента ${job.who}`} aria-pressed={runningClient === job.who} onClick={() => setRunningClient((current) => current === job.who ? null : job.who)}>{job.who.slice(0, 1).toLocaleUpperCase("ru-RU")}</button>
              : <span className="ov3-running-mark" aria-hidden="true">?</span>}
            <a className="ov3-running-link" href={href} aria-label={`Задача ${job.tool}`}><span className="ov3-running-copy"><code title={job.tool}>{job.tool}</code><span>Кто: {job.who ?? "нет данных"}</span><span>Машина: {job.machineName ?? "нет данных"}</span></span>
              <span className="ov3-running-time" aria-label={`Длительность: ${elapsed(job.durationMs)}`}>{elapsed(job.durationMs)}</span></a>
          </div>;
        })}</div> : <p className="ov3-empty">{running === null ? "нет данных" : runningClient !== null ? "В доступном снимке нет задач этого клиента" : "В доступном снимке нет выполняющихся задач"}</p>}
      </section>
    </div>
  </div>;
}
