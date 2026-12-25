import { parseCompactTask, parseCompactTaskPage, type CompactTask, type CompactTaskFilters, type CompactTaskPage } from "./compactTasks";
export const INSTRUCTION_LIMIT = 16 * 1024;

const instructionSetsEndpoint = "/admin/api/instruction-sets";
const accessProfilesEndpoint = "/admin/api/access-profiles";
const clientsEndpoint = "/admin/api/clients";

export type InstructionSet = {
  id: string;
  content: string;
  version: string;
  updated_at: string | null;
};

export type AccessMode = "full" | "readonly";

export type ExternalWorkspaceRef = {
  machine_id: string;
  workspace_path: string;
  startup_document: string;
  shell_target: string;
};

export type AccessProfile = {
  instruction_set_id?: string;
  approval_mode?: string;
  id: string;
  name: string;
  access_mode: AccessMode;
  allowed_targets: string[];
  allowed_tools: string[];
  root_tools?: string[] | null;
  tool_rules?: unknown;
  target_identities?: unknown;
  approved_fleet?: unknown;
  target_group?: unknown;
  target_folders?: unknown;
  inspect_all_files?: unknown;
  read_roots?: string[];
  write_roots?: string[];
  external_workspace_refs: ExternalWorkspaceRef[];
  version: number;
  updated_at: string | null;
};

export type ProfileToolCatalog = {
  sources: { target: string; name: string; status: string; cache_status: string; tools: { name: string }[] }[];
  truncated: boolean;
  root_tools_supported?: boolean;
  default_root_tools: string[];
  eligible_default_root_tools: string[];
};

export async function getProfileToolCatalog(): Promise<ProfileToolCatalog> {
  const response = await request(`${accessProfilesEndpoint}?tool_tree=1`);
  const body = asRecord(await responseJSON(response), "Некорректный каталог инструментов.");
  if (!Array.isArray(body.sources) || typeof body.truncated !== "boolean") throw new ApiError(502, "Некорректный каталог инструментов.");
  const sources = body.sources.map((entry) => {
    const source = asRecord(entry, "Некорректный источник инструментов.");
    if (typeof source.target !== "string" || typeof source.name !== "string" || typeof source.status !== "string" || typeof source.cache_status !== "string" || !Array.isArray(source.tools)) throw new ApiError(502, "Некорректный источник инструментов.");
    const tools = source.tools.map((entry: unknown) => {
      const tool = asRecord(entry, "Некорректный инструмент.");
      if (typeof tool.name !== "string") throw new ApiError(502, "Некорректный инструмент.");
      return { name: tool.name };
    });
    return { target: source.target, name: source.name, status: source.status, cache_status: source.cache_status, tools };
  });
  return { sources, truncated: body.truncated, ...(typeof body.root_tools_supported === "boolean" ? { root_tools_supported: body.root_tools_supported } : {}), default_root_tools: parseStringList(body.default_root_tools, "default_root_tools"), eligible_default_root_tools: parseStringList(body.eligible_default_root_tools, "eligible_default_root_tools") };
}

export async function getRuntimeOverview(signal: AbortSignal): Promise<Record<string, unknown>> {
  const response = await request("/admin/api/overview?limit=1", { signal, cache: "no-store" });
  return asRecord(await responseJSON(response), "Нет данных о версиях.");
}

/** Canonical read-only machine projection; old nodes retain their legacy view. */
export async function getMachinesOverview(signal?: AbortSignal): Promise<Record<string, unknown>> {
  let response: Response;
  try { response = await request("/admin/api/machines", { signal, cache: "no-store" }); }
  catch (error) {
    if (!(error instanceof ApiError) || ![404, 405].includes(error.status)) throw error;
    response = await request("/admin/api/overview?limit=160", { signal, cache: "no-store" });
  }
  return asRecord(await responseJSON(response), "Некорректное состояние машин.");
}

/** Existing activity/jobs inventory; started_at is distinct from created_at. */
export async function getOverviewJobs(signal?: AbortSignal): Promise<Record<string, unknown>> {
  const response = await request("/admin/api/jobs?view=compact&bucket=active&limit=200", { signal, cache: "no-store" });
  return asRecord(await responseJSON(response), "Некорректный список задач.");
}

export type ResourceState = "available" | "partial" | "unavailable";

export type ResourceComponent = {
  status: ResourceState;
  error?: string;
};

export type CpuResource = ResourceComponent & {
  cores?: number;
  utilization_percent?: number;
  sample_interval_ms?: number;
};

export type MemoryResource = ResourceComponent & {
  total_bytes?: number;
  available_bytes?: number;
  used_bytes?: number;
};

export type RootFilesystemResource = ResourceComponent & {
  mount?: string;
  total_bytes?: number;
  used_bytes?: number;
  free_bytes?: number;
};

export type ServerResourceSummary = {
  server_id: string;
  status: ResourceState;
  sampled_at: string | null;
  node_status?: string;
  last_seen?: string | number | null;
  error?: string;
  cpu: CpuResource;
  memory: MemoryResource;
  root_filesystem: RootFilesystemResource;
};

export type PendingResourceSample = {
  server_id: string;
  status: "pending";
  job_id: string;
};

export type ResourceSampleResult = ServerResourceSummary | PendingResourceSample;

export type HistoricalJobSummary = {
  job_id: string;
  task_id?: string;
  server_id: string;
  server?: string;
  status?: string;
  tool_name?: string;
  command?: string;
  arguments_preview?: string;
  result_preview?: string;
  error_preview?: string;
  created_at?: number | string;
};

export type ProxyRouteAction = "enable" | "disable" | "reconcile" | "probe";

export type ProxyRouteProfile = {
  schema: "gptadmin.proxy-route/v1";
  id: "relay02-server44-de-http";
  consumer: "relay02";
  exit: "node-44-de-http";
  listener: { bind_address: "127.0.0.1"; port: 24836 };
  ssh_identity_ref: "ssh-config:relay02";
  desired_state: "enabled" | "disabled";
};

export type ProxyRouteState = {
  profile: ProxyRouteProfile;
  runtime: {
    profile_saved: boolean;
    service_state: "active" | "inactive" | "failed" | "unknown";
    listener_state: "listening" | "closed" | "unknown";
    last_probe: {
      state: string;
      checked_at: string | null;
      direct_exit_ip: string | null;
      proxy_exit_ip: string | null;
      server44_path_verified: boolean | null;
      server44_path_reason?: string | null;
    } | null;
  };
};

export type ProxyRouteScreenProps = {
  load: () => Promise<ProxyRouteState>;
  save: (profile: ProxyRouteProfile) => Promise<ProxyRouteState>;
  action: (action: ProxyRouteAction) => Promise<ProxyRouteState>;
};

export type ClientInventoryItem = {
  disabled_tools?: string[];
  bootstrap_label?: string;
  oauth_binding_id?: string;
  capabilities?: ClientAccessCapabilities;
  credentials_count?: number;
  last_seen_at?: number | null;
  last_seen_coverage?: string;
  role?: string;
  binding_revision?: number;
  id: string;
  client_id: string;
  token_kind: string;
  status: string;
  access_mode: AccessMode | null;
  profile_id: string | null;
  scope: string | null;
  redirect_uris: string[];
  issued_at: number | null;
  created_at: number | null;
  expires_at: number | null;
  revoked_at: number | null;
};

export type BindingResponse = {
  profile_id: string;
  client_id?: string;
  token_id?: string;
};

export type TokenResponse = {
  token_id: string;
  access_token: string;
  client_id?: string;
  access_mode?: AccessMode;
  token_type?: string;
  mcp_url?: string;
  replaced_token_id?: string;
};

export type OAuthRotationResponse = {
  ok: boolean;
  restart_required: boolean;
  message: string;
};

export type VirtualMCP = {
  id: "network-proxy" | "webhooks";
  name: string;
  enabled: boolean;
  mcp_path: string;
  actions_path: string;
};

export type IssueTokenRequest = {
  role?: string;
  profile_id?: string;
  client_id: string;
  ttl_days: number;
  access_mode: AccessMode;
};

export type ClientMutationResponse = {
  ok: boolean;
  revoked?: boolean;
  unbound?: boolean;
  token_id?: string;
  client_id?: string;
  profile_id?: string;
};

export class ApiError extends Error {
  readonly status: number;

  constructor(status: number, message: string) {
    super(message);
    this.name = "ApiError";
    this.status = status;
  }
}

function asRecord(body: unknown, message: string): Record<string, unknown> {
  if (typeof body !== "object" || body === null) {
    throw new ApiError(502, message);
  }
  return body as Record<string, unknown>;
}

function parseInstruction(body: unknown): InstructionSet {
  const value = asRecord(body, "Сервер вернул некорректный профиль инструкций.");

  if (
    typeof value.id !== "string" ||
    typeof value.content !== "string" ||
    typeof value.version !== "string" ||
    (typeof value.updated_at !== "string" && value.updated_at !== null && value.updated_at !== undefined)
  ) {
    throw new ApiError(502, "Сервер вернул неполный профиль инструкций.");
  }

  return {
    id: value.id,
    content: value.content,
    version: value.version,
    updated_at: typeof value.updated_at === "string" ? value.updated_at : null,
  };
}

function parseStringList(value: unknown, field: string): string[] {
  if (value === undefined || value === null) return [];
  if (!Array.isArray(value) || value.some((item) => typeof item !== "string")) {
    throw new ApiError(502, `Сервер вернул некорректное поле ${field}.`);
  }
  return value;
}

function parseOptionalStringList(value: unknown, field: string): string[] | undefined {
  if (value === undefined) return undefined;
  if (!Array.isArray(value) || value.some((item) => typeof item !== "string")) {
    throw new ApiError(502, `Сервер вернул некорректное поле ${field}.`);
  }
  return value;
}

function parseResourceState(value: unknown, field: string): ResourceState {
  if (value !== "available" && value !== "partial" && value !== "unavailable") {
    throw new ApiError(502, `Сервер вернул некорректное поле ${field}.`);
  }
  return value;
}

function optionalNumber(value: Record<string, unknown>, field: string): number | undefined {
  const item = value[field];
  if (item === undefined) return undefined;
  if (typeof item !== "number" || !Number.isFinite(item)) {
    throw new ApiError(502, `Сервер вернул некорректное поле ${field}.`);
  }
  return item;
}

function parseResourceComponent(value: unknown, name: string): Record<string, unknown> & ResourceComponent {
  const record = asRecord(value, `Сервер вернул некорректный блок ${name}.`);
  const status = parseResourceState(record.status, `${name}.status`);
  if (record.error !== undefined && typeof record.error !== "string") {
    throw new ApiError(502, `Сервер вернул некорректное поле ${name}.error.`);
  }
  return { ...record, status, ...(typeof record.error === "string" ? { error: record.error } : {}) };
}

function findResourcePayload(body: unknown, expectedServerId: string): ResourceSampleResult {
  const queue: unknown[] = [body];
  const seen = new Set<object>();
  for (let depth = 0; queue.length && depth < 20; depth += 1) {
    const current = queue.shift();
    if (typeof current !== "object" || current === null || seen.has(current)) continue;
    seen.add(current);
    const record = current as Record<string, unknown>;
    if (["pending", "queued", "queued_offline", "running", "dispatching"].includes(String(record.status)) && typeof record.job_id === "string" && record.job_id) {
      const serverId = typeof record.server_id === "string" ? record.server_id : expectedServerId;
      if (serverId !== expectedServerId) throw new ApiError(502, "Hub вернул задачу метрик для другого узла.");
      return { server_id: serverId, status: "pending", job_id: record.job_id };
    }
    if (record.cpu !== undefined && record.memory !== undefined && record.root_filesystem !== undefined) {
      const serverId = typeof record.server_id === "string" ? record.server_id : expectedServerId;
      if (serverId !== expectedServerId) throw new ApiError(502, "Hub вернул метрики для другого узла.");
      if (record.sampled_at !== null && typeof record.sampled_at !== "string") {
        throw new ApiError(502, "Сервер вернул некорректное время измерения ресурсов.");
      }
      if (record.node_status !== undefined && typeof record.node_status !== "string") {
        throw new ApiError(502, "Сервер вернул некорректный статус узла.");
      }
      if (record.last_seen !== undefined && record.last_seen !== null && typeof record.last_seen !== "string" && typeof record.last_seen !== "number") {
        throw new ApiError(502, "Сервер вернул некорректное время последнего ответа узла.");
      }
      if (record.error !== undefined && typeof record.error !== "string") {
        throw new ApiError(502, "Сервер вернул некорректную ошибку измерения ресурсов.");
      }
      const cpu = parseResourceComponent(record.cpu, "cpu");
      const memory = parseResourceComponent(record.memory, "memory");
      const rootFilesystem = parseResourceComponent(record.root_filesystem, "root_filesystem");
      return {
        server_id: serverId,
        status: parseResourceState(record.status, "status"),
        sampled_at: record.sampled_at as string | null,
        ...(typeof record.node_status === "string" ? { node_status: record.node_status } : {}),
        ...(typeof record.last_seen === "string" || typeof record.last_seen === "number" ? { last_seen: record.last_seen } : {}),
        ...(typeof record.error === "string" ? { error: record.error } : {}),
        cpu: {
          status: cpu.status,
          ...(typeof cpu.error === "string" ? { error: cpu.error } : {}),
          ...(optionalNumber(cpu, "cores") !== undefined ? { cores: optionalNumber(cpu, "cores") } : {}),
          ...(optionalNumber(cpu, "utilization_percent") !== undefined ? { utilization_percent: optionalNumber(cpu, "utilization_percent") } : {}),
          ...(optionalNumber(cpu, "sample_interval_ms") !== undefined ? { sample_interval_ms: optionalNumber(cpu, "sample_interval_ms") } : {}),
        },
        memory: {
          status: memory.status,
          ...(typeof memory.error === "string" ? { error: memory.error } : {}),
          ...(optionalNumber(memory, "total_bytes") !== undefined ? { total_bytes: optionalNumber(memory, "total_bytes") } : {}),
          ...(optionalNumber(memory, "available_bytes") !== undefined ? { available_bytes: optionalNumber(memory, "available_bytes") } : {}),
          ...(optionalNumber(memory, "used_bytes") !== undefined ? { used_bytes: optionalNumber(memory, "used_bytes") } : {}),
        },
        root_filesystem: {
          status: rootFilesystem.status,
          ...(typeof rootFilesystem.error === "string" ? { error: rootFilesystem.error } : {}),
          ...(typeof rootFilesystem.mount === "string" ? { mount: rootFilesystem.mount } : {}),
          ...(optionalNumber(rootFilesystem, "total_bytes") !== undefined ? { total_bytes: optionalNumber(rootFilesystem, "total_bytes") } : {}),
          ...(optionalNumber(rootFilesystem, "used_bytes") !== undefined ? { used_bytes: optionalNumber(rootFilesystem, "used_bytes") } : {}),
          ...(optionalNumber(rootFilesystem, "free_bytes") !== undefined ? { free_bytes: optionalNumber(rootFilesystem, "free_bytes") } : {}),
        },
      };
    }
    for (const key of ["structuredContent", "response", "result", "data"]) {
      if (record[key] !== undefined) queue.push(record[key]);
    }
    if (Array.isArray(record.content)) {
      for (const item of record.content) {
        if (typeof item === "object" && item !== null && typeof (item as Record<string, unknown>).text === "string") {
          try { queue.push(JSON.parse((item as { text: string }).text)); } catch { /* Non-JSON MCP text is not a resource summary. */ }
        }
      }
    }
  }
  throw new ApiError(502, "Hub не вернул данные измерения ресурсов.");
}

function parseHistoricalJobs(body: unknown, expectedServerId: string): HistoricalJobSummary | null {
  const value = asRecord(body, "Сервер вернул некорректную историю задач.");
  if (!Array.isArray(value.recent)) throw new ApiError(502, "Сервер вернул неполную историю задач.");
  if (value.recent.length === 0) return null;
  const job = asRecord(value.recent[0], "Сервер вернул некорректную задачу.");
  if (typeof job.job_id !== "string" || typeof job.server_id !== "string" || job.server_id !== expectedServerId) {
    throw new ApiError(502, "Hub вернул последнюю задачу для другого узла.");
  }
  return {
    job_id: job.job_id,
    server_id: job.server_id,
    ...(typeof job.task_id === "string" ? { task_id: job.task_id } : {}),
    ...(typeof job.server === "string" ? { server: job.server } : {}),
    ...(typeof job.status === "string" ? { status: job.status } : {}),
    ...(typeof job.tool_name === "string" ? { tool_name: job.tool_name } : {}),
    ...(typeof job.command === "string" ? { command: job.command } : {}),
    ...(typeof job.arguments_preview === "string" ? { arguments_preview: job.arguments_preview } : {}),
    ...(typeof job.result_preview === "string" ? { result_preview: job.result_preview } : {}),
    ...(typeof job.error_preview === "string" ? { error_preview: job.error_preview } : {}),
    ...(typeof job.created_at === "string" || typeof job.created_at === "number" ? { created_at: job.created_at } : {}),
  };
}

function parseProxyRouteState(body: unknown): ProxyRouteState {
  const value = asRecord(body, "Hub вернул некорректное состояние proxy-маршрута.");
  const profile = asRecord(value.profile, "Hub вернул некорректный профиль proxy-маршрута.");
  const listener = asRecord(profile.listener, "Hub вернул некорректный listener proxy-маршрута.");
  if (
    profile.schema !== "gptadmin.proxy-route/v1" ||
    profile.id !== "relay02-server44-de-http" ||
    profile.consumer !== "relay02" ||
    profile.exit !== "node-44-de-http" ||
    listener.bind_address !== "127.0.0.1" ||
    listener.port !== 24836 ||
    profile.ssh_identity_ref !== "ssh-config:relay02" ||
    (profile.desired_state !== "enabled" && profile.desired_state !== "disabled")
  ) {
    throw new ApiError(502, "Hub вернул proxy profile вне разрешённой конфигурации.");
  }
  const runtime = asRecord(value.runtime, "Hub вернул неполное состояние proxy-маршрута.");
  if (
    typeof runtime.profile_saved !== "boolean" ||
    !["active", "inactive", "failed", "unknown"].includes(String(runtime.service_state)) ||
    !["listening", "closed", "unknown"].includes(String(runtime.listener_state))
  ) {
    throw new ApiError(502, "Hub вернул некорректный статус proxy-маршрута.");
  }
  let lastProbe: ProxyRouteState["runtime"]["last_probe"] = null;
  if (runtime.last_probe !== null && runtime.last_probe !== undefined) {
    const probe = asRecord(runtime.last_probe, "Hub вернул некорректный результат proxy-проверки.");
    if (
      typeof probe.state !== "string" ||
      (probe.checked_at !== null && typeof probe.checked_at !== "string") ||
      (probe.direct_exit_ip !== null && typeof probe.direct_exit_ip !== "string") ||
      (probe.proxy_exit_ip !== null && typeof probe.proxy_exit_ip !== "string") ||
      (probe.server44_path_verified !== null && typeof probe.server44_path_verified !== "boolean") ||
      (probe.server44_path_reason !== undefined && probe.server44_path_reason !== null && typeof probe.server44_path_reason !== "string")
    ) {
      throw new ApiError(502, "Hub вернул некорректные поля proxy-проверки.");
    }
    lastProbe = {
      state: probe.state,
      checked_at: probe.checked_at as string | null,
      direct_exit_ip: probe.direct_exit_ip as string | null,
      proxy_exit_ip: probe.proxy_exit_ip as string | null,
      server44_path_verified: probe.server44_path_verified as boolean | null,
      ...(probe.server44_path_reason === undefined ? {} : { server44_path_reason: probe.server44_path_reason as string | null }),
    };
  }
  return {
    profile: {
      schema: "gptadmin.proxy-route/v1",
      id: "relay02-server44-de-http",
      consumer: "relay02",
      exit: "node-44-de-http",
      listener: { bind_address: "127.0.0.1", port: 24836 },
      ssh_identity_ref: "ssh-config:relay02",
      desired_state: profile.desired_state,
    },
    runtime: {
      profile_saved: runtime.profile_saved,
      service_state: runtime.service_state as ProxyRouteState["runtime"]["service_state"],
      listener_state: runtime.listener_state as ProxyRouteState["runtime"]["listener_state"],
      last_probe: lastProbe,
    },
  };
}

function parseExternalWorkspaceRefs(value: unknown): ExternalWorkspaceRef[] {
  if (value === undefined || value === null) return [];
  if (!Array.isArray(value)) {
    throw new ApiError(502, "Сервер вернул некорректные ссылки рабочих пространств.");
  }
  return value.map((item) => {
    const ref = asRecord(item, "Сервер вернул некорректную ссылку рабочего пространства.");
    if (
      typeof ref.machine_id !== "string" ||
      typeof ref.workspace_path !== "string" ||
      typeof ref.startup_document !== "string" ||
      typeof ref.shell_target !== "string"
    ) {
      throw new ApiError(502, "Сервер вернул неполную ссылку рабочего пространства.");
    }
    return {
      machine_id: ref.machine_id,
      workspace_path: ref.workspace_path,
      startup_document: ref.startup_document,
      shell_target: ref.shell_target,
    };
  });
}

function parseAccessProfile(body: unknown): AccessProfile {
  const value = asRecord(body, "Сервер вернул некорректный профиль доступа.");
  if (typeof value.id !== "string" || (value.access_mode !== "full" && value.access_mode !== "readonly")) {
    throw new ApiError(502, "Сервер вернул неполный профиль доступа.");
  }
  if (value.version !== undefined && typeof value.version !== "number") {
    throw new ApiError(502, "Сервер вернул некорректную версию профиля доступа.");
  }
  return {
    id: value.id,
    name: typeof value.name === "string" ? value.name : value.id,
    access_mode: value.access_mode,
    instruction_set_id: typeof value.instruction_set_id === "string" ? value.instruction_set_id : "default",
    approval_mode: typeof value.approval_mode === "string" ? value.approval_mode : value.access_mode === "readonly" ? "read_only" : "bounded_autonomous",
    allowed_targets: parseStringList(value.allowed_targets, "allowed_targets"),
    allowed_tools: parseStringList(value.allowed_tools, "allowed_tools"),
    ...(value.root_tools === undefined ? {} : { root_tools: value.root_tools === null ? null : parseStringList(value.root_tools, "root_tools") }),
    ...Object.fromEntries(["tool_rules", "target_identities", "approved_fleet", "target_group", "target_folders", "inspect_all_files"].filter((key) => value[key] !== undefined).map((key) => [key, value[key]])),
    ...(value.read_roots === undefined ? {} : { read_roots: parseOptionalStringList(value.read_roots, "read_roots")! }),
    ...(value.write_roots === undefined ? {} : { write_roots: parseOptionalStringList(value.write_roots, "write_roots")! }),
    external_workspace_refs: parseExternalWorkspaceRefs(value.workspace_refs ?? value.external_workspace_refs),
    version: typeof value.version === "number" ? value.version : 0,
    updated_at: typeof value.updated_at === "string" ? value.updated_at : null,
  };
}

function parseProfileEnvelope(body: unknown): AccessProfile[] {
  const value = asRecord(body, "Сервер вернул некорректный список профилей доступа.");
  if (!Array.isArray(value.profiles)) {
    throw new ApiError(502, "Сервер вернул неполный список профилей доступа.");
  }
  return value.profiles.map(parseAccessProfile);
}

function parseClient(body: unknown): ClientInventoryItem {
  const value = asRecord(body, "Сервер вернул некорректную запись клиента.");
  if ("access_token" in value || "client_secret" in value) {
    throw new ApiError(502, "Сервер вернул секрет в инвентаре клиентов.");
  }
  if (typeof value.id !== "string" || typeof value.client_id !== "string") {
    throw new ApiError(502, "Сервер вернул неполную запись клиента.");
  }
  const tokenKind = value.token_kind === undefined
    ? value.id === "legacy-ctl" || value.client_id === "legacy-ctl" ? "legacy_ctl" : "managed_jwt"
    : value.token_kind;
  if (typeof tokenKind !== "string") throw new ApiError(502, "Сервер вернул некорректный тип клиента.");
  // OAuth registrations do not carry a Shell/MCP access policy. Older Hub
  // builds serialized that absence as an empty string; treat it like the
  // contract's null value so one legacy record cannot break the whole client
  // inventory screen.
  const accessMode = value.access_mode === undefined || value.access_mode === null || (tokenKind === "oauth" && value.access_mode === "")
    ? null
    : value.access_mode;
  if (accessMode !== null && accessMode !== "full" && accessMode !== "readonly") {
    throw new ApiError(502, "Сервер вернул некорректный режим доступа клиента.");
  }
  const numeric = (field: string): number | null => {
    const item = value[field];
    if (item === undefined || item === null) return null;
    if (typeof item !== "number") throw new ApiError(502, `Сервер вернул некорректное поле ${field}.`);
    return item;
  };
  const optionalString = (field: string): string | null => {
    const item = value[field];
    if (item === undefined || item === null) return null;
    if (typeof item !== "string") throw new ApiError(502, `Сервер вернул некорректное поле ${field}.`);
    return item;
  };
  const revokedAt = numeric("revoked_at");
  if (value.binding_revision !== undefined && (typeof value.binding_revision !== "number" || !Number.isSafeInteger(value.binding_revision) || value.binding_revision < 0)) {
    throw new ApiError(502, "Сервер вернул некорректную версию привязки.");
  }
  const status = value.status === undefined
    ? !(revokedAt && revokedAt > 0) ? tokenKind === "oauth" ? "registered" : tokenKind === "legacy_ctl" ? "legacy" : "active" : "revoked"
    : value.status;
  if (typeof status !== "string") throw new ApiError(502, "Сервер вернул некорректный статус клиента.");
  return {
    ...(typeof value.role === "string" ? { role: value.role } : {}),
    ...(value.capabilities === undefined ? {} : { capabilities: parseClientAccessCapabilities(value.capabilities) }),
    ...(typeof value.credentials_count === "number" ? { credentials_count: value.credentials_count } : {}),
    ...(value.last_seen_at === undefined ? {} : { last_seen_at: numeric("last_seen_at") }),
    ...(typeof value.last_seen_coverage === "string" ? { last_seen_coverage: value.last_seen_coverage } : {}),
    ...(value.binding_revision === undefined ? {} : { binding_revision: numeric("binding_revision") ?? undefined }),
    ...(typeof value.bootstrap_label === "string" ? { bootstrap_label: value.bootstrap_label } : {}),
    ...(value.disabled_tools === undefined ? {} : { disabled_tools: parseStringList(value.disabled_tools, "disabled_tools") }),
    ...(typeof value.oauth_binding_id === "string" ? { oauth_binding_id: value.oauth_binding_id } : {}),
    id: value.id,
    client_id: value.client_id,
    token_kind: tokenKind,
    status,
    access_mode: accessMode,
    profile_id: optionalString("profile_id"),
    scope: optionalString("scope"),
    redirect_uris: parseStringList(value.redirect_uris, "redirect_uris"),
    issued_at: numeric("issued_at"),
    created_at: numeric("created_at"),
    expires_at: numeric("expires_at"),
    revoked_at: revokedAt,
  };
}

function parseClientEnvelope(body: unknown): ClientInventoryItem[] {
  const value = asRecord(body, "Сервер вернул некорректный список клиентов.");
  if (!Array.isArray(value.clients)) {
    throw new ApiError(502, "Сервер вернул неполный список клиентов.");
  }
  return value.clients.map(parseClient);
}

function parseVirtualMCPs(body: unknown): VirtualMCP[] {
  const value = asRecord(body, "Сервер вернул некорректный список виртуальных MCP.");
  if (!Array.isArray(value.virtual_mcps)) throw new ApiError(502, "Сервер вернул неполный список виртуальных MCP.");
  return value.virtual_mcps.map((item) => {
    const mcp = asRecord(item, "Сервер вернул некорректный виртуальный MCP.");
    if ((mcp.id !== "network-proxy" && mcp.id !== "webhooks") || typeof mcp.name !== "string" || typeof mcp.enabled !== "boolean" || typeof mcp.mcp_path !== "string" || typeof mcp.actions_path !== "string") {
      throw new ApiError(502, "Сервер вернул неполный виртуальный MCP.");
    }
    return { id: mcp.id, name: mcp.name, enabled: mcp.enabled, mcp_path: mcp.mcp_path, actions_path: mcp.actions_path };
  });
}

function parseBinding(body: unknown): BindingResponse {
  const value = asRecord(body, "Сервер вернул некорректную привязку клиента.");
  if (typeof value.profile_id !== "string" || (value.client_id !== undefined && typeof value.client_id !== "string") || (value.token_id !== undefined && typeof value.token_id !== "string")) {
    throw new ApiError(502, "Сервер вернул неполную привязку клиента.");
  }
  return { profile_id: value.profile_id, ...(typeof value.client_id === "string" ? { client_id: value.client_id } : {}), ...(typeof value.token_id === "string" ? { token_id: value.token_id } : {}) };
}

function parseClientMutation(body: unknown): ClientMutationResponse {
  const value = asRecord(body, "Сервер вернул некорректный результат операции с клиентом.");
  if (typeof value.ok !== "boolean") throw new ApiError(502, "Сервер вернул неполный результат операции с клиентом.");
  return {
    ok: value.ok,
    revoked: typeof value.revoked === "boolean" ? value.revoked : undefined,
    unbound: typeof value.unbound === "boolean" ? value.unbound : undefined,
    token_id: typeof value.token_id === "string" ? value.token_id : undefined,
    client_id: typeof value.client_id === "string" ? value.client_id : undefined,
    profile_id: typeof value.profile_id === "string" ? value.profile_id : undefined,
  };
}

function parseToken(body: unknown): TokenResponse {
  const value = asRecord(body, "Сервер вернул некорректный токен.");
  if (typeof value.token_id !== "string" || typeof value.access_token !== "string") {
    throw new ApiError(502, "Сервер не вернул токен для одноразового отображения.");
  }
  if (value.access_mode !== undefined && value.access_mode !== "full" && value.access_mode !== "readonly") {
    throw new ApiError(502, "Сервер вернул некорректный режим доступа токена.");
  }
  return {
    token_id: value.token_id,
    access_token: value.access_token,
    client_id: typeof value.client_id === "string" ? value.client_id : undefined,
    access_mode: value.access_mode,
    token_type: typeof value.token_type === "string" ? value.token_type : undefined,
    mcp_url: typeof value.mcp_url === "string" ? value.mcp_url : undefined,
    replaced_token_id: typeof value.replaced_token_id === "string" ? value.replaced_token_id : undefined,
  };
}

function parseOAuthRotation(body: unknown): OAuthRotationResponse {
  const value = asRecord(body, "Сервер вернул некорректный результат ротации OAuth.");
  if (typeof value.ok !== "boolean" || typeof value.restart_required !== "boolean" || typeof value.message !== "string") {
    throw new ApiError(502, "Сервер вернул неполный результат ротации OAuth.");
  }
  return { ok: value.ok, restart_required: value.restart_required, message: value.message };
}

async function request(path: string, init?: RequestInit): Promise<Response> {
  const response = await fetch(path, {
    ...init,
    credentials: "same-origin",
    headers: { Accept: "application/json", ...init?.headers },
  });
  if (!response.ok) {
    let message = "Запрос к Hub не выполнен.";
    try {
      const body: unknown = await response.clone().json();
      if (typeof body === "object" && body !== null && "detail" in body) {
        const detail = (body as { detail?: unknown }).detail;
        if (typeof detail === "string" && detail.trim()) message = detail;
      }
    } catch {
      // Keep the generic message when the error body is absent or not JSON.
    }
    throw new ApiError(response.status, message);
  }
  return response;
}

async function responseJSON(response: Response): Promise<unknown> {
  try {
    return await response.json();
  } catch {
    throw new ApiError(502, "Сервер вернул некорректный JSON.");
  }
}

function responseETag(response: Response): string {
  const etag = response.headers.get("ETag");
  if (!etag) {
    throw new ApiError(502, "Сервер не вернул версию профиля.");
  }
  return etag;
}

export function validInstructionId(id: string): boolean {
  return !!id && id === id.trim() && id !== "." && id !== ".." && !/[/\\%]/.test(id) && new TextEncoder().encode(id).length <= 256;
}

export async function listInstructionIds(): Promise<string[]> {
  const body = asRecord(await responseJSON(await request(instructionSetsEndpoint)), "Не удалось прочитать список наборов.");
  if (!Array.isArray(body.instruction_sets)) throw new ApiError(502, "Нет списка наборов инструкций.");
  return body.instruction_sets.map(item => parseInstruction(item).id);
}

export async function requestInstructionSet(id: string, edit?: { content: string; etag: string }) {
  if (!validInstructionId(id)) throw new ApiError(400, "Недопустимое имя набора.");
  const response = await request(`${instructionSetsEndpoint}/${encodeURIComponent(id)}`, edit && {
    method: "PUT",
    headers: { "Content-Type": "application/json", "If-Match": edit.etag },
    body: JSON.stringify({ content: edit.content }),
  });
  const value = parseInstruction(await responseJSON(response));
  if (value.id !== id) throw new ApiError(502, "Сервер вернул другой набор инструкций.");
  return { value, etag: responseETag(response) };
}

export async function getAccessProfiles(signal?: AbortSignal): Promise<AccessProfile[]> {
  const response = await request(accessProfilesEndpoint, { cache: "no-store", signal });
  return parseProfileEnvelope(await responseJSON(response));
}

export type PairConfirmation = {
  peer: string;
  target: string;
  words: [string, string, string];
  tools: string[];
  expires_ms: number;
  now_ms: number;
};

export async function getPairConfirmation(signal: AbortSignal): Promise<PairConfirmation | null> {
  const response = await request("/admin/api/direct-mcp/pair-confirmation", { signal, cache: "no-store" });
  if (response.status === 204) return null;
  const pair = await responseJSON(response) as PairConfirmation;
  const label = (value: unknown): value is string => typeof value === "string" && value.trim() !== "";
  if (!pair || !label(pair.peer) || !label(pair.target) || !Array.isArray(pair.words) || pair.words.length !== 3 ||
      !pair.words.every(word => label(word) && !/\s/u.test(word)) || !Array.isArray(pair.tools) || !pair.tools.every(label) ||
      !Number.isSafeInteger(pair.now_ms) || !Number.isSafeInteger(pair.expires_ms) || !Number.isFinite(new Date(pair.expires_ms).valueOf())) {
    throw new ApiError(502, "Некорректные данные сверки.");
  }
  return pair.expires_ms > pair.now_ms ? pair : null;
}

const grepMeshBrowserEndpoint = "/admin/api/plugins/grepmesh-browser";

export async function getGrepMeshBrowserEnrollment() {
  const data = await responseJSON(await request(grepMeshBrowserEndpoint)) as {
    subject: string; profiles: unknown[]; connection_id: string; profile_id: string;
  };
  return { ...data, profiles: data.profiles.map(parseAccessProfile) };
}

export async function enableGrepMeshBrowser(subject: string, profile: AccessProfile): Promise<void> {
  await responseJSON(await request(grepMeshBrowserEndpoint, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ subject, profile_id: profile.id, profile_version: profile.version }),
  }));
}

export async function getAccessProfile(id: string): Promise<{ value: AccessProfile; etag: string }> {
  const response = await request(`${accessProfilesEndpoint}/${encodeURIComponent(id)}`, { cache: "no-store" });
  return { value: parseAccessProfile(await responseJSON(response)), etag: responseETag(response) };
}

function profileIfMatchETag(etag: string, version: number): string {
  // The live reverse proxy can weaken the profile version ETag. The Hub uses
  // that numeric version as its strong If-Match compare token, so restore the
  // strong form only when the weak tag exactly matches the profile we loaded.
  const weakVersion = /^W\/"(\d+)"$/.exec(etag);
  return weakVersion?.[1] === String(version) ? `"${version}"` : etag;
}

export async function putAccessProfile(profile: AccessProfile, etag: string): Promise<{ value: AccessProfile; etag: string }> {
  const response = await request(`${accessProfilesEndpoint}/${encodeURIComponent(profile.id)}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json", "If-Match": profileIfMatchETag(etag, profile.version) },
    body: JSON.stringify({
      id: profile.id,
      name: profile.name,
      access_mode: profile.access_mode,
      allowed_targets: profile.allowed_targets,
      allowed_tools: profile.allowed_tools,
      ...(profile.root_tools === undefined ? {} : { root_tools: profile.root_tools }),
      ...Object.fromEntries(["tool_rules", "target_identities", "approved_fleet", "target_group", "target_folders", "inspect_all_files"].filter((key) => profile[key as keyof AccessProfile] !== undefined).map((key) => [key, profile[key as keyof AccessProfile]])),
      ...(profile.read_roots === undefined ? {} : { read_roots: profile.read_roots }),
      ...(profile.write_roots === undefined ? {} : { write_roots: profile.write_roots }),
      workspace_refs: profile.external_workspace_refs.filter((ref) => ref.machine_id.trim() || ref.workspace_path.trim() || ref.shell_target.trim()),
      instruction_set_id: profile.instruction_set_id ?? "default",
      approval_mode: profile.approval_mode ?? (profile.access_mode === "readonly" ? "read_only" : "bounded_autonomous"),
    }),
  });
  return { value: parseAccessProfile(await responseJSON(response)), etag: responseETag(response) };
}

export async function getClients(signal?: AbortSignal): Promise<ClientInventoryItem[]> {
  const response = await request(clientsEndpoint, { cache: "no-store", signal });
  return parseClientEnvelope(await responseJSON(response));
}

export async function putClientBinding(id: string, profileId: string, profileVersion: number, bindingRevision: number): Promise<BindingResponse> {
  const response = await request(`/admin/api/client-bindings/${encodeURIComponent(id)}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ profile_id: profileId, profile_version: profileVersion, binding_revision: bindingRevision, confirm: true }),
  });
  return parseBinding(await responseJSON(response));
}

export async function deleteClientBinding(id: string, bindingRevision: number): Promise<ClientMutationResponse> {
  const response = await request(`/admin/api/client-bindings/${encodeURIComponent(id)}`, { method: "DELETE", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ binding_revision: bindingRevision, confirm: true }) });
  return parseClientMutation(await responseJSON(response));
}

export async function revokeMcpToken(id: string): Promise<ClientMutationResponse> {
  const response = await request(`${clientsEndpoint}/${encodeURIComponent(id)}`, { method: "DELETE" });
  return parseClientMutation(await responseJSON(response));
}

export const deleteClient = revokeMcpToken;

export async function issueMcpToken(input: IssueTokenRequest): Promise<TokenResponse> {
  const response = await request("/admin/api/mcp/issue-token", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
  return parseToken(await responseJSON(response));
}

export async function rotateMcpToken(id: string): Promise<TokenResponse> {
  const response = await request(`/admin/api/mcp/tokens/${encodeURIComponent(id)}/rotate`, { method: "POST" });
  return parseToken(await responseJSON(response));
}

export async function rotateOAuth(): Promise<OAuthRotationResponse> {
  const response = await request("/admin/api/auth/rotate-oauth", { method: "POST" });
  return parseOAuthRotation(await responseJSON(response));
}

export async function getVirtualMCPs(): Promise<VirtualMCP[]> {
  const response = await request("/admin/api/virtual-mcps");
  return parseVirtualMCPs(await responseJSON(response));
}

export async function sampleServerResources(serverId: string, signal?: AbortSignal): Promise<ResourceSampleResult> {
  const response = await request("/admin/api/servers/resources", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ server_id: serverId }),
    signal,
  });
  return findResourcePayload(await responseJSON(response), serverId);
}

/** Read the canonical MCP Tasks ledger via the authenticated admin session.
 * Browser cookies are never forwarded to /mcp or turned into a bearer token. */
export async function getTaskReceipt(taskId: string, signal?: AbortSignal): Promise<Record<string, unknown>> {
  if (!/^[a-zA-Z0-9._-]{1,256}$/.test(taskId)) throw new ApiError(400, "Некорректный идентификатор задачи.");
  const response = await request(`/admin/api/tasks/${encodeURIComponent(taskId)}`, { signal });
  const task = asRecord(await responseJSON(response), "Hub вернул некорректную задачу MCP.");
  if (task.taskId !== taskId || task.resultType !== "complete") throw new ApiError(502, "Неверный ответ MCP Tasks.");
  return task;
}

export async function readServerResourceJob(jobId: string, serverId: string, signal?: AbortSignal): Promise<ResourceSampleResult> {
  const task = await getTaskReceipt(jobId, signal);
  if (task.status === "working" || task.status === "input_required") {
    return { server_id: serverId, status: "pending", job_id: jobId };
  }
  if (task.status !== "completed") throw new ApiError(502, "Измерение ресурсов завершилось без результата.");
  return findResourcePayload(task, serverId);
}

export async function getLatestJobForServer(serverId: string, signal?: AbortSignal): Promise<HistoricalJobSummary | null> {
  const query = new URLSearchParams({ server_id: serverId, limit: "1" });
  const response = await request(`/admin/api/jobs?${query.toString()}`, { signal });
  return parseHistoricalJobs(await responseJSON(response), serverId);
}

export async function loadProxyRoute(): Promise<ProxyRouteState> {
  const response = await request("/admin/api/proxy-route");
  return parseProxyRouteState(await responseJSON(response));
}

export async function saveProxyRoute(profile: ProxyRouteProfile): Promise<ProxyRouteState> {
  const response = await request("/admin/api/proxy-route", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ profile }),
  });
  return parseProxyRouteState(await responseJSON(response));
}

export async function actOnProxyRoute(action: ProxyRouteAction): Promise<ProxyRouteState> {
  const response = await request(`/admin/api/proxy-route/${action}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({}),
  });
  return parseProxyRouteState(await responseJSON(response));
}

export async function setVirtualMCP(id: VirtualMCP["id"], enabled: boolean): Promise<VirtualMCP> {
  const response = await request(`/admin/api/virtual-mcps/${encodeURIComponent(id)}`, {
    method: "PUT",
    body: JSON.stringify({ enabled }),
  });
  const value = asRecord(await responseJSON(response), "Сервер вернул некорректный ответ виртуального MCP.");
  if (value.id !== id || value.enabled !== enabled) throw new ApiError(502, "Сервер не подтвердил изменение виртуального MCP.");
  return { id, name: id, enabled, mcp_path: `/server/${id}/mcp`, actions_path: `/server/${id}/actions/openapi.yaml` };
}

export type HubSettings = Record<string, unknown> & { stale_mcp_retention_days: number };
export type HubSettingDefinition = { key: string; type: string; category: string; title: string; description: string; default: unknown; minimum?: number; maximum?: number; unit?: string; options?: string[]; restart_required: boolean; secret: boolean; advanced: boolean; dangerous: boolean; read_only: boolean; order: number; visible_when?: unknown };
export type HubSettingsSchema = { version: number; settings: HubSettingDefinition[] };

export async function getHubSettings(): Promise<{ settings: HubSettings; schema: HubSettingsSchema; revision: number }> {
  const response = await request("/admin/api/settings");
  const value = asRecord(await responseJSON(response), "Сервер вернул некорректные настройки Hub.");
  const settings = asRecord(value.settings, "Сервер вернул неполные настройки Hub.");
  if (typeof settings.stale_mcp_retention_days !== "number") throw new ApiError(502, "Нет stale_mcp_retention_days.");
  if (typeof value.revision !== "number" || !Number.isInteger(value.revision) || value.revision < 0) throw new ApiError(502, "Сервер не вернул revision Hub settings.");
  const schema = asRecord(value.schema, "Сервер не вернул schema Hub settings.") as HubSettingsSchema;
  return { settings: settings as HubSettings, schema, revision: value.revision };
}

function parseSettingsRevision(value: unknown): number {
  const candidate = typeof value === "number" ? value : asRecord(value, "Сервер не вернул revision Hub settings.").revision;
  if (typeof candidate !== "number" || !Number.isInteger(candidate) || candidate < 0) {
    throw new ApiError(502, "Сервер вернул некорректную revision Hub settings.");
  }
  return candidate;
}

export async function setHubSettings(settingsPatch: Record<string, unknown>, expectedRevision: number): Promise<{ settings: HubSettings; revision: number }> {
  const response = await request("/admin/api/settings", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ settings: settingsPatch, expected_revision: expectedRevision }),
  });
  const value = asRecord(await responseJSON(response), "Сервер не подтвердил настройки Hub.");
  const settings = asRecord(value.settings, "Сервер вернул неполные настройки Hub.");
  return { settings: settings as HubSettings, revision: parseSettingsRevision(value.revision) };
}

export type SettingsRevision = { revision: number; time: string; actor: string; source: string; changes: Record<string, unknown>; values: Record<string, unknown> };
export type CleanupPolicy = { protected: boolean; never_delete: boolean; retention_days?: number };
export type CleanupCandidate = { agent_id: string; name: string; kind: string; status: string; last_seen: number; age_days: number; retention_days: number; eligible: boolean; reason: string; policy: CleanupPolicy };
export type AgentTombstone = { agent_id: string; name: string; kind: string; last_seen: number; deleted_at: number; delete_reason: string; policy: CleanupPolicy };

export async function getSettingsHistory(): Promise<{ revision: number; history: SettingsRevision[] }> {
  const response = await request("/admin/api/settings/history");
  const value = asRecord(await responseJSON(response), "Сервер вернул некорректную историю Hub settings.");
  return { revision: Number(value.revision || 0), history: Array.isArray(value.history) ? value.history as SettingsRevision[] : [] };
}
export async function rollbackHubSettings(revision: number, expectedRevision: number): Promise<HubSettings> {
  const response = await request("/admin/api/settings/rollback", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ revision, expected_revision: expectedRevision }),
  });
  const value = asRecord(await responseJSON(response), "Сервер не подтвердил rollback Hub settings.");
  return asRecord(value.settings, "Сервер вернул неполные настройки после rollback.") as HubSettings;
}
export async function getRegistryMaintenance(): Promise<{ candidates: CleanupCandidate[]; eligible_count: number; total_stale: number }> {
  const response = await request("/admin/api/registry-maintenance");
  const value = asRecord(await responseJSON(response), "Сервер вернул некорректный cleanup preview.");
  return { candidates: Array.isArray(value.candidates) ? value.candidates as CleanupCandidate[] : [], eligible_count: Number(value.eligible_count || 0), total_stale: Number(value.total_stale || 0) };
}
export async function runRegistryCleanup(): Promise<string[]> {
  const response = await request("/admin/api/registry-maintenance", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ action: "cleanup" }) });
  const value = asRecord(await responseJSON(response), "Сервер не подтвердил cleanup.");
  return Array.isArray(value.removed) ? value.removed as string[] : [];
}
export async function setAgentCleanupPolicy(agentId: string, policy: Partial<CleanupPolicy>): Promise<CleanupPolicy> {
  const response = await request("/admin/api/registry-maintenance", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ action: "policy_set", agent_id: agentId, ...policy }) });
  const value = asRecord(await responseJSON(response), "Сервер не подтвердил policy.");
  return asRecord(value.policy, "Сервер вернул некорректную policy.") as CleanupPolicy;
}
export async function getAgentTombstones(): Promise<AgentTombstone[]> {
  const response = await request("/admin/api/registry-maintenance", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ action: "tombstones" }) });
  const value = asRecord(await responseJSON(response), "Сервер вернул некорректные tombstones.");
  return Array.isArray(value.tombstones) ? value.tombstones as AgentTombstone[] : [];
}

export async function getHubDiagnose(): Promise<Record<string, unknown>> {
  const response = await request("/admin/api/diagnose");
  return asRecord(await responseJSON(response), "Сервер вернул некорректную диагностику Hub.");
}
export async function getHandoverStatus(): Promise<Record<string, unknown>> {
  const response = await request("/admin/api/handover");
  return asRecord(await responseJSON(response), "Сервер вернул некорректный handover status.");
}
export async function startHubHandover(): Promise<Record<string, unknown>> {
  const response = await request("/admin/api/handover", { method: "POST" });
  return asRecord(await responseJSON(response), "Сервер не подтвердил handover.");
}

export function byteLength(value: string): number {
  return new TextEncoder().encode(value).byteLength;
}

export async function getStoredMcpToken(id: string): Promise<TokenResponse> {
  const response = await request(`/admin/api/mcp/tokens/${encodeURIComponent(id)}/value`);
  const value = asRecord(await responseJSON(response), "Не удалось получить токен.");
  if (typeof value.token_id !== "string" || typeof value.access_token !== "string") throw new ApiError(502, "Сервер вернул неполный токен.");
  return { token_id: value.token_id, access_token: value.access_token, client_id: typeof value.client_id === "string" ? value.client_id : undefined, mcp_url: typeof value.mcp_url === "string" ? value.mcp_url : undefined };
}
export async function setClientRole(id: string, role: string): Promise<void> {
  await request(`/admin/api/client-roles/${encodeURIComponent(id)}`, { method: "PUT", headers: { "Content-Type": "application/json" }, body: JSON.stringify({role}) });
}

export async function setClientTool(id: string, tool: string, enabled: boolean): Promise<string[]> {
  const response = await request(`/admin/api/client-tools/${encodeURIComponent(id)}`, { method: "PUT", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ tool, enabled }) });
  return parseStringList(asRecord(await responseJSON(response), "Сервер вернул некорректный ответ.").disabled_tools, "disabled_tools");
}

export type BootstrapLink = {
  id: string;
  label: string;
  profile_id: string;
  client_id: string;
  token_id: string;
  created_at: number;
  expires_at: number;
  revoked_at: number;
  status: "active" | "expired" | "revoked";
};

export type CreateBootstrapLinkRequest = {
  label: string;
  profile_id: string;
  ttl_days: number;
};

export type CreatedBootstrapLink = {
  link: BootstrapLink;
  url: string;
  prompt: string;
  download_url: string;
};

const bootstrapLinksEndpoint = "/admin/api/bootstrap-links";

function parseBootstrapLink(body: unknown): BootstrapLink {
  const value = asRecord(body, "Сервер вернул некорректную запись временной ссылки.");
  for (const key of ["id", "label", "profile_id", "client_id", "token_id"]) {
    if (typeof value[key] !== "string" || !value[key]) throw new ApiError(502, "Сервер вернул неполную запись временной ссылки.");
  }
  for (const key of ["created_at", "expires_at", "revoked_at"]) {
    if (typeof value[key] !== "number" || !Number.isFinite(value[key]) || value[key] < 0) throw new ApiError(502, "Сервер вернул некорректный срок временной ссылки.");
  }
  if (!["active", "expired", "revoked"].includes(String(value.status))) throw new ApiError(502, "Сервер вернул неизвестное состояние временной ссылки.");
  return {
    id: value.id as string,
    label: value.label as string,
    profile_id: value.profile_id as string,
    client_id: value.client_id as string,
    token_id: value.token_id as string,
    created_at: value.created_at as number,
    expires_at: value.expires_at as number,
    revoked_at: value.revoked_at as number,
    status: value.status as BootstrapLink["status"],
  };
}

function parseBootstrapURL(value: unknown): string {
  if (typeof value !== "string") throw new ApiError(502, "Сервер не вернул ссылку подключения.");
  try {
    const url = new URL(value);
    if (url.username || url.password || (url.protocol !== "https:" && !(url.protocol === "http:" && url.origin === window.location.origin))) throw new Error("invalid scheme");
    return value;
  } catch {
    throw new ApiError(502, "Сервер вернул некорректную ссылку подключения.");
  }
}

export async function getBootstrapLinks(): Promise<BootstrapLink[]> {
  const body = asRecord(await responseJSON(await request(bootstrapLinksEndpoint, { cache: "no-store" })), "Сервер вернул некорректный список временных ссылок.");
  if (!Array.isArray(body.items)) throw new ApiError(502, "Сервер вернул неполный список временных ссылок.");
  return body.items.map(parseBootstrapLink);
}

export async function createBootstrapLink(input: CreateBootstrapLinkRequest): Promise<CreatedBootstrapLink> {
  const body = asRecord(await responseJSON(await request(bootstrapLinksEndpoint, {
    method: "POST",
    cache: "no-store",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  })), "Сервер вернул некорректное подключение.");
  if (typeof body.prompt !== "string" || !body.prompt.trim()) throw new ApiError(502, "Сервер не вернул сообщение для агента.");
  return {
    link: parseBootstrapLink(body.link),
    url: parseBootstrapURL(body.url),
    prompt: body.prompt,
    download_url: parseBootstrapURL(body.download_url),
  };
}

export async function revokeBootstrapLink(id: string): Promise<void> {
  const body = asRecord(await responseJSON(await request(`${bootstrapLinksEndpoint}/${encodeURIComponent(id)}`, { method: "DELETE", cache: "no-store" })), "Сервер не подтвердил отзыв ссылки.");
  if (body.ok !== true) throw new ApiError(502, "Сервер не подтвердил отзыв ссылки.");
}
export type McpAttachMachine = { target: string; name: string; state: string; reachable: boolean; local: boolean };

export async function adminMcpAttachRequest<T>(payload: object, signal?: AbortSignal): Promise<T> {
  const response = await fetch("/admin/api/mcp/manage", {
    method: "POST", credentials: "same-origin", signal,
    headers: { "Content-Type": "application/json" }, body: JSON.stringify(payload),
  });
  // The attach surface never displays raw downstream error bodies.
  if (!response.ok) throw new Error(String(response.status));
  return await response.json() as T;
}

export type AccessInventoryTarget = {
  server_id: string;
  name?: string;
  parent_server_id?: string;
  status?: string;
};

export type AccessInventory = {
  machines: McpAttachMachine[];
  targets: AccessInventoryTarget[];
  complete: boolean;
  projection?: Record<string, unknown>;
};

// Both operations already back the MCP management screen. This adds typed
// readers, not new backend endpoints or an alternative discovery protocol.
export async function getAccessInventory(signal?: AbortSignal): Promise<AccessInventory> {
  try {
    const response = await request("/admin/api/machines", { signal, cache: "no-store" });
    const body = asRecord(await responseJSON(response), "Нет данных о машинах.");
    if (body.schema !== "gptadmin.machines/v1" || !Array.isArray(body.machines) || !Array.isArray(body.targets)) throw new ApiError(502, "Некорректный общий список машин.");
    const targets = body.targets.map((item): AccessInventoryTarget => {
      const row = asRecord(item, "Некорректная цель доступа.");
      if (typeof row.server_id !== "string" || !row.server_id.trim()) throw new ApiError(502, "У цели нет идентификатора.");
      return { server_id: row.server_id, ...(typeof row.name === "string" ? { name: row.name } : {}), ...(typeof row.status === "string" ? { status: row.status } : {}), ...(typeof row.parent_server_id === "string" ? { parent_server_id: row.parent_server_id } : {}) };
    });
    const coverage = asRecord(body.coverage, "Нет данных о полноте списка.");
    return { machines: [], targets, projection: body, complete: coverage.complete === true && coverage.target_catalog_complete === true };
  } catch (error) {
    if (!(error instanceof ApiError) || ![404, 405].includes(error.status)) throw error;
  }
  const [machineBody, inventoryBody] = await Promise.all([
    adminMcpAttachRequest<unknown>({ action: "attach_targets" }, signal),
    adminMcpAttachRequest<unknown>({ target: "hub", action: "list" }, signal),
  ]);
  const machines = asRecord(machineBody, "Нет данных о машинах.");
  const envelope = asRecord(inventoryBody, "Нет данных о целях доступа.");
  if (envelope.ok === false) throw new ApiError(502, "Не удалось получить цели доступа.");
  const inventory = envelope.response === undefined ? envelope : asRecord(envelope.response, "Нет данных о целях доступа.");
  if (!Array.isArray(machines.machines) || !Array.isArray(inventory.servers)) {
    throw new ApiError(502, "Сервер не вернул полный каталог доступа.");
  }
  const parsedMachines = machines.machines.map((item): McpAttachMachine => {
    const row = asRecord(item, "Некорректная запись машины.");
    if (typeof row.target !== "string" || !row.target.startsWith("shell:") || typeof row.name !== "string") {
      throw new ApiError(502, "Некорректная запись машины.");
    }
    return { target: row.target, name: row.name, state: typeof row.state === "string" ? row.state : "unknown", reachable: row.reachable === true, local: row.local === true };
  });
  let identifiable = true;
  const targets = inventory.servers.flatMap((item): AccessInventoryTarget[] => {
    const row = asRecord(item, "Некорректная цель доступа.");
    if (typeof row.server_id !== "string" || !row.server_id.trim()) { identifiable = false; return []; }
    return [{ server_id: row.server_id, ...(typeof row.name === "string" ? { name: row.name } : {}), ...(typeof row.parent_server_id === "string" ? { parent_server_id: row.parent_server_id } : {}), ...(typeof row.status === "string" ? { status: row.status } : {}) }];
  });
  return { machines: parsedMachines, targets, complete: inventory.complete === true && identifiable };
}

export type AccessAuditEvent = { time: string; name: string; fields: Record<string, unknown> };
export type AccessAuditPage = { events: AccessAuditEvent[]; total: number | null; total_exact?: boolean };

export async function getAccessAudit(since: number, offset = 0, signal?: AbortSignal): Promise<AccessAuditPage> {
  const query = new URLSearchParams({ limit: "500", offset: String(offset), recent: "1", since: String(since), name: "tool_policy_decision" });
  const response = await request(`/admin/api/audit?${query}`, { signal, cache: "no-store" });
  const body = asRecord(await responseJSON(response), "Нет данных об отказах.");
  if (!Array.isArray(body.events)) throw new ApiError(502, "Сервер не вернул журнал отказов.");
  const events = body.events.map((item): AccessAuditEvent => {
    const event = asRecord(item, "Некорректная запись журнала.");
    if (typeof event.time !== "string" || typeof event.name !== "string") throw new ApiError(502, "Некорректная запись журнала.");
    if (Array.isArray(event.fields)) throw new ApiError(502, "Некорректные поля журнала.");
    return { time: event.time, name: event.name, fields: event.fields === undefined ? {} : asRecord(event.fields, "Некорректные поля журнала.") };
  });
  return { events, total: typeof body.total === "number" && Number.isFinite(body.total) && body.total >= 0 ? body.total : null, total_exact: body.total_exact === true && body.coverage !== null && typeof body.coverage === "object" && (body.coverage as Record<string, unknown>).complete === true };
}

export type MachineDisplayAction = { action: "rename"; alias: string }
  | { action: "associate"; peer_machine_id: string; confirmed: true }
  | { action: "disassociate"; confirmed: true };

export async function putMachineDisplay(revision: number, machineId: string, action: MachineDisplayAction): Promise<void> {
  const response = await request("/admin/api/machine-display", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ ...action, machine_id: machineId, revision }),
  });
  await responseJSON(response);
}

export type FilesystemRoots = Record<string, string[]>;

export async function getFilesystemRoots(): Promise<FilesystemRoots> {
  const response = await request("/admin/api/filesystem-roots", { cache: "no-store" });
  const body = asRecord(await responseJSON(response), "Некорректный список одобренных директорий.");
  const machines = asRecord(body.machines ?? {}, "Некорректный список одобренных директорий.");
  const roots: FilesystemRoots = {};
  for (const [machine, values] of Object.entries(machines)) {
    roots[machine] = Array.isArray(values) ? values.filter((value): value is string => typeof value === "string") : [];
  }
  return roots;
}

export async function putFilesystemRoots(machine: string, roots: string[]): Promise<void> {
  const response = await request(`/admin/api/filesystem-roots/${encodeURIComponent(machine)}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ roots }),
  });
  await responseJSON(response);
}

export type ClientAccessCapabilities = {
  atomic_access: boolean;
  allowed_levels: string[];
  available_profiles: { id: string; version: number }[];
  editable_constraints: string[];
  requires_reconnect: boolean;
  unavailable_reasons: Record<string, string>;
  can_revoke_connection: boolean;
  can_rename_connection?: boolean;
  revocation_scope: string;
  running_operations: string;
};
export type ClientAccessState = {
  client_id: string; kind: string; role: string; profile_id: string;
  profile_version: number; binding_revision: number; access_mode: AccessMode; state: string; alias?: string;
};
export type ClientAccessConstraints = {
  allowed_targets?: string[];
  read_roots?: string[] | null;
  write_roots?: string[] | null;
};
export type ClientAccessRequest = {
  request_key: string; binding_revision: number; confirm: true;
  level?: string; profile_id?: string; profile_version?: number; alias?: string; expected_alias?: string;
  constraints?: ClientAccessConstraints; undo_of?: string; preset_targets?: string[];
};
export type ClientAccessOperation = {
  operation_id: string; request_key: string; client_id: string; outcome: "applied";
  access: ClientAccessState; previous_access: ClientAccessState; current_access: ClientAccessState;
  profile: AccessProfile | null; applied_at: number; replayed: boolean;
};
export type ConnectionPage = {
  clients: ClientInventoryItem[]; total: number; total_exact: true; snapshot: string; next_cursor: string | null;
};
function parseClientAccessCapabilities(body: unknown): ClientAccessCapabilities {
  const value = asRecord(body, "Сервер не сообщил возможности подключения.");
  if (typeof value.atomic_access !== "boolean" || typeof value.can_revoke_connection !== "boolean" || typeof value.requires_reconnect !== "boolean" || !Array.isArray(value.available_profiles)) throw new ApiError(502, "Неполные возможности подключения.");
  const reasons = asRecord(value.unavailable_reasons, "Некорректные причины недоступности действий.");
  if (Object.values(reasons).some((item) => typeof item !== "string")) throw new ApiError(502, "Некорректные причины недоступности действий.");
  return {
    atomic_access: value.atomic_access,
    allowed_levels: parseStringList(value.allowed_levels, "allowed_levels"),
    editable_constraints: parseStringList(value.editable_constraints, "editable_constraints"),
    available_profiles: value.available_profiles.map((item) => {
      const row = asRecord(item, "Некорректный доступный профиль.");
      if (typeof row.id !== "string" || !Number.isSafeInteger(row.version) || Number(row.version) < 1) throw new ApiError(502, "Некорректная версия доступного профиля.");
      return { id: row.id, version: Number(row.version) };
    }),
    requires_reconnect: value.requires_reconnect,
    unavailable_reasons: reasons as Record<string, string>,
    can_revoke_connection: value.can_revoke_connection,
    can_rename_connection: value.can_rename_connection === true,
    revocation_scope: typeof value.revocation_scope === "string" ? value.revocation_scope : "",
    running_operations: typeof value.running_operations === "string" ? value.running_operations : "",
  };
}
function parseClientAccessState(body: unknown): ClientAccessState {
  const value = asRecord(body, "Сервер не подтвердил сохранённый доступ.");
  if (["client_id", "kind", "role", "profile_id", "state"].some((key) => typeof value[key] !== "string") ||
      !Number.isSafeInteger(value.binding_revision) || Number(value.binding_revision) < 0 ||
      !Number.isSafeInteger(value.profile_version) || Number(value.profile_version) < 0 ||
      (value.access_mode !== "full" && value.access_mode !== "readonly")) throw new ApiError(502, "Некорректная ревизия сохранённого доступа.");
  return value as ClientAccessState;
}
function parseClientAccessOperation(body: unknown): ClientAccessOperation {
  const value = asRecord(body, "Сервер не подтвердил результат операции.");
  if (value.ok !== true || value.outcome !== "applied" || typeof value.operation_id !== "string" || typeof value.request_key !== "string" || typeof value.client_id !== "string" || typeof value.applied_at !== "number" || typeof value.replayed !== "boolean") throw new ApiError(502, "Сервер вернул неполный результат операции.");
  const access = parseClientAccessState(value.access);
  const previous = parseClientAccessState(value.previous_access);
  const current = parseClientAccessState(value.current_access);
  if ([access, previous, current].some((item) => item.client_id !== value.client_id)) throw new ApiError(502, "Результат относится к другому подключению.");
  return { operation_id: value.operation_id, request_key: value.request_key, client_id: value.client_id, outcome: "applied", access, previous_access: previous, current_access: current, profile: value.profile == null ? null : parseAccessProfile(value.profile), applied_at: value.applied_at, replayed: value.replayed };
}
export async function getClientAccess(id: string): Promise<{ access: ClientAccessState; capabilities: ClientAccessCapabilities }> {
  const response = await request(`/admin/api/client-access/${encodeURIComponent(id)}`, { cache: "no-store" });
  const body = asRecord(await responseJSON(response), "Сервер не сообщил доступ подключения.");
  const access = parseClientAccessState(body.access);
  if (access.client_id !== id) throw new ApiError(502, "Сервер вернул другое подключение.");
  return { access, capabilities: parseClientAccessCapabilities(body.capabilities) };
}
export async function putClientAccess(id: string, input: ClientAccessRequest): Promise<ClientAccessOperation> {
  const response = await request(`/admin/api/client-access/${encodeURIComponent(id)}`, { method: "PUT", headers: { "Content-Type": "application/json" }, body: JSON.stringify(input) });
  return parseClientAccessOperation(await responseJSON(response));
}
export async function getClientAccessOperation(id: string, key: string): Promise<ClientAccessOperation> {
  const query = new URLSearchParams({ request_key: key });
  const response = await request(`/admin/api/client-access/${encodeURIComponent(id)}?${query}`, { cache: "no-store" });
  return parseClientAccessOperation(await responseJSON(response));
}
export async function revokeConnectionAccess(id: string, input: ClientAccessRequest): Promise<ClientAccessOperation> {
  const response = await request(`${clientsEndpoint}/${encodeURIComponent(id)}`, { method: "DELETE", headers: { "Content-Type": "application/json" }, body: JSON.stringify(input) });
  return parseClientAccessOperation(await responseJSON(response));
}
export async function getConnectionPage(options: { state?: "active" | "inactive" | "all"; query?: string; cursor?: string; limit?: number; signal?: AbortSignal } = {}): Promise<ConnectionPage> {
  const query = new URLSearchParams({ view: "connections", state: options.state ?? "active", limit: String(options.limit ?? 100) });
  if (options.query) query.set("q", options.query);
  if (options.cursor) query.set("cursor", options.cursor);
  const response = await request(`${clientsEndpoint}?${query}`, { cache: "no-store", signal: options.signal });
  return parseConnectionPage(await responseJSON(response));
}
function parseConnectionPage(value: unknown): ConnectionPage {
  const body = asRecord(value, "Некорректная страница подключений.");
  if (!Array.isArray(body.clients) || !Number.isSafeInteger(body.total) || Number(body.total) < 0 || body.total_exact !== true || typeof body.snapshot !== "string" || (body.next_cursor !== undefined && typeof body.next_cursor !== "string")) throw new ApiError(502, "Сервер не подтвердил полноту страницы подключений.");
  return { clients: body.clients.map(parseClient), total: Number(body.total), total_exact: true, snapshot: body.snapshot, next_cursor: typeof body.next_cursor === "string" ? body.next_cursor : null };
}

export async function getConnectionCredentialsPage(clientId: string, options: { cursor?: string; limit?: number; signal?: AbortSignal } = {}): Promise<ConnectionPage> {
  const query = new URLSearchParams({ view: "credentials", client_id: clientId, limit: String(options.limit ?? 100) });
  if (options.cursor) query.set("cursor", options.cursor);
  const response = await request(`${clientsEndpoint}?` + query, { cache: "no-store", signal: options.signal });
  return parseConnectionPage(await responseJSON(response));
}

/** Metadata only. The original task receipt is fetched separately and on demand. */
export async function getCompactTasks(filters: CompactTaskFilters = {}, signal?: AbortSignal): Promise<CompactTaskPage> {
  const query = new URLSearchParams({ view: "compact", limit: String(filters.limit ?? 50) });
  for (const key of ["client_id", "machine_id", "pid", "target", "status", "bucket", "task_id", "cursor"] as const) {
    const value = filters[key]; if (value) query.set(key, value);
  }
  return parseCompactTaskPage(await responseJSON(await request(`/admin/api/jobs?${query}`, { signal, cache: "no-store" })));
}
export async function cancelCompactTask(taskId: string, revision: number): Promise<CompactTask> {
  if (!/^[a-zA-Z0-9._-]{1,256}$/.test(taskId) || !Number.isInteger(revision) || revision < 1) throw new ApiError(400, "Нет актуальной версии задачи.");
  const response = await request(`/admin/api/tasks/${encodeURIComponent(taskId)}/cancel`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ expected_revision: revision, confirm: true }) });
  const result = parseCompactTask(await responseJSON(response));
  if (result.task_id !== taskId) throw new ApiError(502, "Не подтверждена остановка исходной задачи. Обновите её состояние.");
  return result;
}

/** Deterministic owner workflow: the server derives the path from the original receipt. */
export async function postTaskOutput(taskId: string, input: import("./taskOutput").TaskOutputInput, signal?: AbortSignal): Promise<Record<string, unknown>> {
  if (!/^[a-zA-Z0-9._-]{1,256}$/.test(taskId)) throw new ApiError(400, "Некорректный идентификатор задачи.");
  const response = await request("/admin/api/tasks/" + encodeURIComponent(taskId) + "/output", {
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(input), signal, cache: "no-store",
  });
  return asRecord(await responseJSON(response), "Нет подтверждённого результата чтения.");
}
