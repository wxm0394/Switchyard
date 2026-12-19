import type {
  BatchJobsResponse,
  DoctorReport,
  AdaptiveOverviewState,
  AgentItem,
  AliasMode,
  KeyPacingSnapshot,
  CatalogWatchState,
  CostSummaryState,
  GatewayDiagnosticsState,
  QuotaForecastEntry,
  AgentSessionItem,
  MaskingRecord,
  MCPServerItem,
  MCPToolSummary,
  ProviderItem,
  RoutingGroup,
  SubscriptionAccount,
  SwitchyardState,
  UsageCallRecord,
} from './types';

const ADMIN_PW_STORAGE_KEY = 'switchyard_admin_password';

export class AdminAuthError extends Error {
  status: number;
  constructor(message: string, status: number) {
    super(message);
    this.name = 'AdminAuthError';
    this.status = status;
  }
}

export function getStoredAdminPassword(): string {
  try {
    return localStorage.getItem(ADMIN_PW_STORAGE_KEY) || '';
  } catch {
    return '';
  }
}

export function setStoredAdminPassword(pw: string): void {
  try {
    if (pw) {
      localStorage.setItem(ADMIN_PW_STORAGE_KEY, pw);
    } else {
      localStorage.removeItem(ADMIN_PW_STORAGE_KEY);
    }
  } catch {
    // ignore storage errors
  }
}

async function gatewayFetch<T = any>(path: string, init: RequestInit = {}): Promise<T> {
  const headers = new Headers(init.headers);
  if (!headers.has('Content-Type') && init.body) {
    headers.set('Content-Type', 'application/json');
  }
  const pw = getStoredAdminPassword();
  if (pw) {
    headers.set('X-Admin-Password', pw);
  }
  const res = await fetch(path, { ...init, headers });
  if (res.status === 401 || res.status === 403) {
    const errBody = await res.json().catch(() => ({}));
    throw new AdminAuthError(errBody.error || `Admin auth required (${res.status})`, res.status);
  }
  if (!res.ok) {
    const errBody = await res.json().catch(() => ({}));
    throw new Error(errBody.error || `Request failed (${res.status})`);
  }
  return res.json();
}

export interface GoOverviewResponse {
  config: {
    dispatchMode?: 'auto' | 'pinned';
    pinnedModelId?: string;
    privacyMode?: 'off' | 'low' | 'high';
    rateLimitRpm?: number;
  };
  providerKeys: Array<{
    id: string;
    name: string;
    providerType: string;
    keyMask: string;
    keyState: string;
    cooldownUntil: string | null;
    consecutive429: number;
    rpmLimit?: number;
    baseUrl: string;
    createdAt: string;
    counters?: {
      DailyTokenLimit?: number | null;
      BilledTokensToday?: number;
      FallbackTokensToday?: number;
    };
    pacing?: KeyPacingSnapshot;
  }>;
  routes: Array<{
    id: string;
    name: string;
    providerKeyId: string;
    modelId: string;
    displayName: string;
    baseUrl: string;
    providerType: string;
    upstreamModel: string;
    taskRole: string;
    routeState: string;
    circuitState: string;
    supportsVision: boolean;
    supportsTools: boolean;
    supportsJsonMode: boolean;
    maxContext: number;
    allowSensitive: boolean;
    privateOnly: boolean;
    costWeight: number;
    reliabilityScore: number;
    enabled: boolean;
    effectiveState: string;
    verificationStatus: string;
    keyMask: string;
    providerName: string;
    metrics?: {
      LatencyP50?: number;
      LatencyP95?: number;
      SuccessCount?: number;
      FailureCount?: number;
      LastErrorCode?: string;
    };
  }>;
  tokens: Array<{
    id: string;
    name: string;
    token: string;
    createdAt: string;
    lastUsedAt: string | null;
    active: boolean;
    quotaLimit: number | null;
    usedTokens: number;
    requestCount: number;
    note: string;
  }>;
  aliases: Array<{
    id: string;
    alias: string;
    targetModels: string[];
    description: string;
    createdAt: string;
    poolStatus: string;
    missingTargets: string[];
    failedTargets: string[];
    verifiedTargets: string[];
    untestedTargets: string[];
    mode?: AliasMode;
    aggregatorModels?: string[];
    swarmMaxProposers?: number;
    raceHedgeDelayMs?: number;
    reasoningEffort?: string;
  }>;
  logs: Array<{
    RequestID: string;
    Timestamp: string;
    SessionKey: string;
    ClientTokenID: string;
    ClientTokenName: string;
    DetectedTaskType: string;
    IsPrivate: boolean;
    SelectedProviderKeyID: string;
    SelectedRouteID: string;
    SelectedModelID: string;
    EstimatedTokens: number;
    BilledTokens: number;
    CostUSD: number | null;
    UsageSource: string;
    LatencyMs: number;
    TTFTMs?: number | null;
    SwarmGroupID?: string;
    StatusCode: number;
    ValidatorResult: string;
    PreviewPrompt: string;
    RequestedModel: string;
  }>;
  adaptive?: AdaptiveOverviewState;
  catalogWatch?: CatalogWatchState;
  quotaForecasts?: QuotaForecastEntry[];
  stats: {
    totalRequests: number;
    totalTokens: number;
    avgLatencyMs: number;
    activeTokensCount: number;
  };
}

export async function fetchSwitchyardState(): Promise<SwitchyardState> {
  const [overview, kaggleStatus, costSummary, diagnostics, mcpResp] = await Promise.all([
    gatewayFetch<GoOverviewResponse>('/api/gateway/overview?logLimit=200'),
    gatewayFetch<{
      enabled?: boolean;
      keyState?: string | null;
      remainingSeconds?: number | null;
      lastError?: string | null;
      note?: string;
    }>('/api/gateway/kaggle/refresh-status').catch(() => null),
    gatewayFetch<CostSummaryState>('/api/gateway/cost/summary?range=all').catch(() => null),
    gatewayFetch<GatewayDiagnosticsState>('/api/gateway/diagnostics').catch(() => null),
    gatewayFetch<{ servers?: MCPServerItem[] }>('/api/gateway/mcp/servers').catch(() => ({ servers: [] })),
  ]);

  const origin = typeof window !== 'undefined' ? window.location.origin : 'http://127.0.0.1:3000';
  const dispatchMode = overview.config?.dispatchMode === 'pinned' ? 'pinned' : 'auto';
  const pinnedModelId = overview.config?.pinnedModelId || '';
  const activeModel = dispatchMode === 'pinned' && pinnedModelId ? pinnedModelId : 'coder';

  const keyById = new Map((overview.providerKeys || []).map((k) => [k.id, k]));

  const providers: ProviderItem[] = (overview.routes || []).map((rt) => {
    const key = keyById.get(rt.providerKeyId);
    const quota = key?.counters;
    const windows =
      quota?.DailyTokenLimit != null
        ? [
            {
              window: 'daily',
              limit: quota.DailyTokenLimit,
              used: quota.BilledTokensToday || 0,
              remaining: Math.max(0, quota.DailyTokenLimit - (quota.BilledTokensToday || 0)),
              resetsIn: 'UTC 00:00',
            },
          ]
        : undefined;

    return {
      id: rt.id,
      name: rt.displayName || rt.modelId,
      kind: rt.privateOnly ? 'local' : 'relay',
      protocol: rt.providerType || 'openai-compatible',
      baseUrl: rt.baseUrl,
      routing: 'order',
      models: [rt.modelId],
      keys: [
        {
          name: rt.providerName || 'Provider Key',
          maskedKey: rt.keyMask || 'unconfigured',
          off: !rt.enabled,
          requestsToday: rt.metrics?.SuccessCount || 0,
        },
      ],
      upstreamModel: rt.upstreamModel,
      routeState: rt.effectiveState || rt.routeState,
      circuitState: rt.circuitState,
      keyState: key?.keyState,
      maxContext: rt.maxContext,
      supportsVision: rt.supportsVision,
      supportsTools: rt.supportsTools,
      supportsJson: rt.supportsJsonMode,
      windows,
    };
  });

  const accounts: SubscriptionAccount[] = (overview.providerKeys || []).map((k) => {
    const dailyLimit = k.counters?.DailyTokenLimit;
    const billedToday = k.counters?.BilledTokensToday || 0;
    const usedPercent =
      dailyLimit && dailyLimit > 0 ? Math.min(100, Math.round((billedToday / dailyLimit) * 100)) : 0;

    return {
      id: k.id,
      provider: k.providerType || 'openai-compatible',
      user: k.name,
      plan: k.keyMask || 'unconfigured',
      active: k.keyState === 'healthy',
      credits: dailyLimit ? `${billedToday.toLocaleString()} / ${dailyLimit.toLocaleString()} tok` : `${billedToday.toLocaleString()} tok today`,
      rpmLimit: k.rpmLimit ?? 0,
      pacing: k.pacing,
      keyState: k.keyState,
      consecutive429: k.consecutive429,
      windows: [
        {
          label: `Key state: ${k.keyState}`,
          usedPercent,
          resetsIn: k.cooldownUntil ? `Cooldown until ${k.cooldownUntil}` : 'Daily UTC',
          resetAt: k.cooldownUntil || '',
        },
      ],
    };
  });

  const adaptiveState: AdaptiveOverviewState = overview.adaptive || {
    mode: 'off',
    active: false,
    arms: [],
    pools: {},
  };

  const groups: RoutingGroup[] = (overview.aliases || []).map((a) => ({
    id: a.alias,
    aliasId: a.id,
    name: a.description || a.alias,
    routing: 'rotate',
    mode: a.mode || 'single',
    aggregatorModels: a.aggregatorModels || [],
    swarmMaxProposers: a.swarmMaxProposers ?? 4,
    raceHedgeDelayMs: a.raceHedgeDelayMs ?? 0,
    reasoningEffort: a.reasoningEffort || '',
    members: a.targetModels || [],
    adaptiveWeights: adaptiveState.pools?.[a.alias] || [],
    rules: [
      {
        use: `${a.poolStatus} (${a.verifiedTargets?.length || 0} verified, ${a.untestedTargets?.length || 0} untested, ${a.failedTargets?.length || 0} failed)`,
        intent: a.alias,
      },
    ],
  }));

  const agents: AgentItem[] =
    (overview.tokens || []).length > 0
      ? overview.tokens.map((t) => ({
          id: t.id,
          name: t.name,
          category: 'CLI',
          version: t.active ? 'active' : 'disabled',
          installed: true,
          connected: t.active,
          model: activeModel,
          effort: 'high',
          configPath: t.token ? `${t.token.slice(0, 12)}…` : 'Bearer token',
          protocol: 'OpenAI / Anthropic',
          shortlist: groups.map((g) => g.id),
          activeSessions: t.requestCount || 0,
        }))
      : [
          {
            id: 'default-gateway',
            name: 'Default Gateway Client',
            category: 'CLI',
            version: 'open',
            installed: true,
            connected: true,
            model: activeModel,
            effort: 'high',
            configPath: `${origin}/v1`,
            protocol: 'OpenAI / Anthropic',
            shortlist: groups.map((g) => g.id),
            activeSessions: overview.stats?.totalRequests || 0,
          },
        ];

  const usage: UsageCallRecord[] = (overview.logs || []).map((l, idx) => ({
    route_id: idx + 1,
    t: l.Timestamp,
    agent: l.ClientTokenName || 'client',
    provider: l.SelectedProviderKeyID || '-',
    model: l.SelectedModelID || '-',
    req: l.RequestedModel || '-',
    served: l.SelectedModelID || '-',
    in: l.EstimatedTokens || 0,
    out: Math.max(0, (l.BilledTokens || 0) - (l.EstimatedTokens || 0)),
    cache_read: 0,
    ms: l.LatencyMs || 0,
    ttft_ms: l.TTFTMs ?? 0,
    tps: l.LatencyMs > 0 && l.BilledTokens > 0 ? Math.round((l.BilledTokens / l.LatencyMs) * 1000) : 0,
    billedTokens: l.BilledTokens || 0,
    validator: l.ValidatorResult || 'pass',
    costUSD: l.CostUSD ?? undefined,
    status: l.StatusCode || 200,
    ep: '/v1/chat/completions',
    session: l.SessionKey || '-',
    swarmGroupId: l.SwarmGroupID || undefined,
  }));

  const sessionMap = new Map<string, AgentSessionItem>();
  for (const l of overview.logs || []) {
    const sid = l.SessionKey || l.RequestID;
    const existing = sessionMap.get(sid);
    if (!existing) {
      sessionMap.set(sid, {
        id: sid,
        agent: l.ClientTokenName || 'client',
        title: l.PreviewPrompt || l.DetectedTaskType || sid,
        cwd: l.DetectedTaskType || 'general',
        model: l.SelectedModelID || l.RequestedModel || '-',
        turns: 1,
        tokens: l.BilledTokens || l.EstimatedTokens || 0,
        billedTokens: l.BilledTokens || 0,
        costUSD: l.CostUSD ?? undefined,
        updatedAt: l.Timestamp,
      });
    } else {
      existing.turns += 1;
      existing.tokens += l.BilledTokens || l.EstimatedTokens || 0;
      existing.billedTokens = (existing.billedTokens || 0) + (l.BilledTokens || 0);
      if (l.CostUSD != null) {
        existing.costUSD = (existing.costUSD || 0) + l.CostUSD;
      }
    }
  }

  let kaggleTimerDesc = 'Disabled';
  if (kaggleStatus?.enabled) {
    kaggleTimerDesc =
      kaggleStatus.remainingSeconds != null
        ? `Enabled (${Math.round(kaggleStatus.remainingSeconds / 60)}m left)`
        : `Enabled (${kaggleStatus.keyState || 'active'})`;
  } else if (kaggleStatus?.note) {
    kaggleTimerDesc = 'Not configured';
  }

  const profiles = [
    {
      id: 'auto',
      name: 'Auto Alias Routing',
      description: 'Score and rotate Layer 1 aliases (coder / fast / reasoning)',
      agentModels: Object.fromEntries(agents.map((a) => [a.id, 'coder'])),
    },
    ...(overview.routes || []).slice(0, 3).map((rt) => ({
      id: `pinned:${rt.modelId}`,
      name: `Pin: ${rt.modelId}`,
      description: `Direct-pin all traffic to ${rt.displayName || rt.modelId}`,
      agentModels: Object.fromEntries(agents.map((a) => [a.id, rt.modelId])),
    })),
  ];

  const emptyMaskingRecords: MaskingRecord[] = [];

  return {
    version: 'Go Gateway',
    gatewayUrl: origin,
    adaptive: adaptiveState,
    catalogWatch: overview.catalogWatch,
    quotaForecasts: overview.quotaForecasts || [],
    costSummary,
    diagnostics,
    mcpServers: mcpResp?.servers || [],
    profiles,
    agents,
    providers,
    accounts,
    groups,
    usage,
    sessions: Array.from(sessionMap.values()),
    skills: [
      {
        name: 'OpenAI Chat Completions',
        description: 'POST /v1/chat/completions — Streaming & non-streaming with auto-failover and usage tracking.',
        agents: ['Cline', 'Roo Code', 'OpenCode'],
        source: { kind: 'github', repo: 'wxm0394/Switchyard' },
      },
      {
        name: 'Anthropic Messages API',
        description: 'POST /v1/messages & count_tokens — Native Claude Code compatibility layer.',
        agents: ['Claude Code'],
        source: { kind: 'github', repo: 'wxm0394/Switchyard' },
      },
    ],
    masking: {
      total7d: 0,
      byKind: {},
      records: emptyMaskingRecords,
    },
    settings: {
      privacyMode: overview.config?.privacyMode || 'high',
      secretaryRoute: pinnedModelId || undefined,
      kaggleTimerStatus: kaggleTimerDesc,
      maskingEnabled: (overview.config?.privacyMode || 'high') !== 'off',
      maskSecrets: true,
      maskPersonal: true,
      localModelFinder: false,
      neverMask: [],
      redactRouteModel: pinnedModelId || 'coder',
      lanShare: true,
      browserAccess: 'lan',
      discoverSubscriptions: false,
      keepAwake: true,
      activeProfile: dispatchMode === 'pinned' && pinnedModelId ? `pinned:${pinnedModelId}` : 'auto',
      gatewayAddr: origin,
    },
  };
}

export async function patchGatewayConfig(patch: {
  dispatchMode?: 'auto' | 'pinned';
  pinnedModelId?: string;
  privacyMode?: 'off' | 'low' | 'high';
}): Promise<void> {
  await gatewayFetch('/api/gateway/config', {
    method: 'PATCH',
    body: JSON.stringify(patch),
  });
}

export async function createGatewayRoute(payload: {
  provider: string;
  modelId: string;
  upstreamModel?: string;
  baseUrl: string;
  rawApiKey?: string;
  providerType?: string;
}): Promise<void> {
  await gatewayFetch('/api/gateway/routes', {
    method: 'POST',
    body: JSON.stringify(payload),
  });
}

export async function patchGatewayRoute(id: string, patch: { enabled?: boolean }): Promise<void> {
  await gatewayFetch(`/api/gateway/routes/${encodeURIComponent(id)}`, {
    method: 'PATCH',
    body: JSON.stringify(patch),
  });
}

export async function resetGatewayRoute(id: string): Promise<void> {
  await gatewayFetch(`/api/gateway/routes/${encodeURIComponent(id)}/reset`, {
    method: 'POST',
  });
}

export async function resetGatewayKey(id: string): Promise<void> {
  await gatewayFetch(`/api/gateway/keys/${encodeURIComponent(id)}/reset`, {
    method: 'POST',
  });
}

export async function patchGatewayKey(
  id: string,
  patch: {
    name?: string;
    providerType?: string;
    baseUrl?: string;
    rawApiKey?: string;
    rpmLimit?: number;
  }
): Promise<void> {
  await gatewayFetch(`/api/gateway/keys/${encodeURIComponent(id)}`, {
    method: 'PATCH',
    body: JSON.stringify(patch),
  });
}

export async function createGatewayAlias(payload: {
  alias: string;
  targetModels: string[];
  description?: string;
  mode?: AliasMode;
  aggregatorModels?: string[];
  swarmMaxProposers?: number;
  raceHedgeDelayMs?: number;
  reasoningEffort?: string;
}): Promise<void> {
  await gatewayFetch('/api/gateway/aliases', {
    method: 'POST',
    body: JSON.stringify(payload),
  });
}

export async function patchGatewayAlias(
  id: string,
  patch: {
    alias?: string;
    description?: string;
    targetModels?: string[];
    mode?: AliasMode;
    aggregatorModels?: string[];
    swarmMaxProposers?: number;
    raceHedgeDelayMs?: number;
    reasoningEffort?: string;
  }
): Promise<void> {
  await gatewayFetch(`/api/gateway/aliases/${encodeURIComponent(id)}`, {
    method: 'PATCH',
    body: JSON.stringify(patch),
  });
}

export async function refreshKaggleNow(): Promise<{ action?: string; reason?: string } | null> {
  try {
    return await gatewayFetch('/api/gateway/kaggle/refresh', { method: 'POST' });
  } catch {
    return null;
  }
}

export async function sendGatewayChat(model: string, prompt: string): Promise<{
  model: string;
  reply: string;
  usage?: { prompt_tokens?: number; completion_tokens?: number; total_tokens?: number };
}> {
  const res = await fetch('/v1/chat/completions', {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      'X-Session-Id': 'switchyard-playground',
    },
    body: JSON.stringify({
      model,
      messages: [{ role: 'user', content: prompt }],
      stream: false,
    }),
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    throw new Error(data?.error?.message || data?.error || `Gateway returned HTTP ${res.status}`);
  }
  const reply = data?.choices?.[0]?.message?.content ?? JSON.stringify(data);
  return {
    model: data?.model || model,
    reply,
    usage: data?.usage,
  };
}

export function previewMaskingLocal(
  text: string,
  neverMask: string[] = []
): {
  masked: string;
  detections: { kind: string; placeholder: string; previewPrefix: string; length: number }[];
} {
  let masked = text;
  const detections: { kind: string; placeholder: string; previewPrefix: string; length: number }[] = [];
  const patterns: { kind: string; re: RegExp }[] = [
    { kind: 'API_KEY', re: /\bsk-[A-Za-z0-9_-]{12,}\b/g },
    { kind: 'EMAIL', re: /\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}\b/g },
    { kind: 'IPV4', re: /\b(?:\d{1,3}\.){3}\d{1,3}\b/g },
  ];
  let idx = 1;
  for (const { kind, re } of patterns) {
    masked = masked.replace(re, (match) => {
      if (neverMask.includes(match)) return match;
      const placeholder = `[${kind}_${idx++}]`;
      detections.push({
        kind,
        placeholder,
        previewPrefix: match.slice(0, 6) + '…',
        length: match.length,
      });
      return placeholder;
    });
  }
  return { masked, detections };
}

export async function verifyRouteTools(routeId: string, modelId: string, baseUrl: string): Promise<{
  supported: boolean;
  latencyMs: number;
  roundtripVerified?: boolean;
  toolName?: string;
  error?: string;
}> {
  return gatewayFetch(`/api/gateway/routes/${encodeURIComponent(routeId)}/verify-tools`, {
    method: 'POST',
    body: JSON.stringify({ routeId, modelId, baseUrl }),
  });
}

export async function clearAuditLogs(): Promise<void> {
  await gatewayFetch('/api/gateway/logs', { method: 'DELETE' });
}

export async function runCooldownProbeNow(): Promise<{
  probedCount: number;
  recoveredCount: number;
}> {
  return gatewayFetch('/api/gateway/cooldown-probe/run', {
    method: 'POST',
    body: JSON.stringify({ force: true }),
  });
}

export async function cleanupOrphanedResources(deleteRouteIds: string[], deleteKeyIds: string[]): Promise<void> {
  await gatewayFetch('/api/gateway/diagnostics/cleanup', {
    method: 'POST',
    body: JSON.stringify({ deleteRouteIds, deleteKeyIds }),
  });
}

export async function onboardBatchModels(payload: {
  providerName: string;
  baseUrl: string;
  apiKey?: string;
  models: Array<{ id: string }>;
  attachAlias?: string;
}): Promise<void> {
  await gatewayFetch('/api/gateway/onboard', {
    method: 'POST',
    body: JSON.stringify(payload),
  });
}

export async function runCatalogWatchNow(): Promise<CatalogWatchState> {
  return gatewayFetch<CatalogWatchState>('/api/gateway/catalog-watch/run', {
    method: 'POST',
  });
}

export async function createMCPServer(payload: {
  name: string;
  url: string;
  toolPrefix?: string;
  timeoutMs?: number;
  enabled?: boolean;
  headers?: Record<string, string>;
}): Promise<MCPServerItem> {
  return gatewayFetch<MCPServerItem>('/api/gateway/mcp/servers', {
    method: 'POST',
    body: JSON.stringify(payload),
  });
}

export async function patchMCPServer(
  id: string,
  patch: {
    name?: string;
    url?: string;
    toolPrefix?: string;
    timeoutMs?: number;
    enabled?: boolean;
    headers?: Record<string, string> | null;
  }
): Promise<MCPServerItem> {
  return gatewayFetch<MCPServerItem>(`/api/gateway/mcp/servers/${encodeURIComponent(id)}`, {
    method: 'PATCH',
    body: JSON.stringify(patch),
  });
}

export async function deleteMCPServer(id: string): Promise<void> {
  await gatewayFetch(`/api/gateway/mcp/servers/${encodeURIComponent(id)}`, {
    method: 'DELETE',
  });
}

export async function refreshMCPServer(id: string): Promise<{
  ok: boolean;
  server: MCPServerItem;
  toolCount: number;
  tools?: MCPToolSummary[];
  error?: string;
}> {
  return gatewayFetch(`/api/gateway/mcp/servers/${encodeURIComponent(id)}/refresh`, {
    method: 'POST',
  });
}

export async function fetchBatchJobs(): Promise<BatchJobsResponse> {
  return gatewayFetch<BatchJobsResponse>('/api/gateway/batches');
}

export async function ingestBatchReport(reportJson: string): Promise<{ ingested: boolean; batch_id?: string }> {
  return gatewayFetch('/api/gateway/batches/ingest', {
    method: 'POST',
    body: reportJson,
  });
}

export async function fetchDoctorReport(liveProbe = false): Promise<DoctorReport> {
  const qs = liveProbe ? '?probe=1' : '';
  return gatewayFetch<DoctorReport>(`/api/gateway/doctor${qs}`);
}
