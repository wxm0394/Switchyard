export type ViewId =
  | 'agents'
  | 'sessions'
  | 'providers'
  | 'routing'
  | 'gateway'
  | 'usage'
  | 'mcp'
  | 'batches'
  | 'doctor'
  | 'library'
  | 'settings';

export interface AgentItem {
  id: string;
  name: string;
  category: 'CLI' | 'IDE' | 'Desktop';
  version: string;
  installed: boolean;
  connected: boolean;
  model: string;
  effort: 'low' | 'medium' | 'high' | 'xhigh';
  configPath: string;
  protocol: string;
  shortlist: string[];
  activeSessions: number;
}

export interface ProviderKeyItem {
  name: string;
  maskedKey: string;
  off?: boolean;
  requestsToday: number;
}

export interface SubscriptionWindow {
  label: string;
  usedPercent: number;
  resetsIn: string;
  resetAt: string;
}

export interface KeyPacingSnapshot {
  rpmLimit: number;
  adaptiveGapMs: number;
  paced: boolean;
  waitMs: number;
  reason?: string;
}

export interface SubscriptionAccount {
  id: string;
  provider: string;
  user: string;
  plan: string;
  active: boolean;
  credits?: string | null;
  windows: SubscriptionWindow[];
  rpmLimit?: number;
  pacing?: KeyPacingSnapshot;
  keyState?: string;
  consecutive429?: number;
}

export interface ProviderItem {
  id: string;
  name: string;
  kind: 'api' | 'subscription' | 'relay' | 'local';
  protocol: string;
  baseUrl: string;
  routing: 'order' | 'rotate' | 'smart' | 'usage' | 'pace';
  models: string[];
  keys: ProviderKeyItem[];
  upstreamModel?: string;
  routeState?: string;
  circuitState?: string;
  keyState?: string;
  maxContext?: number;
  supportsVision?: boolean;
  supportsTools?: boolean;
  supportsJson?: boolean;
  dailyBudget?: string;
  balanceUSD?: number;
  windows?: { window: string; limit: number; used: number; remaining: number; resetsIn: string }[];
  move?: {
    state: 'plugin' | 'unmoved';
    pluginPkg: string;
  };
}

export interface RoutingRule {
  use: string;
  agents?: string[];
  intent?: string;
}

export interface AdaptiveRouteWeight {
  routeId: string;
  modelId: string;
  displayName?: string;
  privateOnly?: boolean;
  positionWeight: number;
  quality: number;
  optimistic: number;
  qualityMult: number;
  latencyMult: number;
  multiplier: number;
  dynamicWeight: number;
  effectiveWeight: number;
  staticShare: number;
  adaptiveShare: number;
  effectiveShare: number;
}

export interface AdaptiveArmSnapshot {
  routeId: string;
  bucket?: string;
  s: number;
  f: number;
  latMean: number;
  latN: number;
  latencyMs?: number | null;
  updatedAt: string;
}

export interface AdaptiveOverviewState {
  mode: 'off' | 'shadow' | 'on';
  active: boolean;
  arms: AdaptiveArmSnapshot[];
  pools: Record<string, AdaptiveRouteWeight[]>;
}

export type AliasMode = 'single' | 'swarm' | 'race';

export interface RoutingGroup {
  id: string;
  aliasId?: string;
  name: string;
  routing: 'smart' | 'order' | 'rotate' | 'usage' | 'pace';
  mode?: AliasMode;
  aggregatorModels?: string[];
  swarmMaxProposers?: number;
  raceHedgeDelayMs?: number;
  reasoningEffort?: string;
  members: string[];
  rules: RoutingRule[];
  adaptiveWeights?: AdaptiveRouteWeight[];
}

export interface UsageCallRecord {
  route_id: number;
  t: string;
  agent: string;
  provider: string;
  model: string;
  req: string;
  served: string;
  in: number;
  out: number;
  cache_read: number;
  reasoning?: number;
  effort?: string;
  ms: number;
  ttft_ms: number;
  tps: number;
  billedTokens?: number;
  validator?: string;
  costUSD?: number;
  status: number;
  ep: string;
  session: string;
  providerKeyName?: string;
  providerAccount?: string;
  maskedCount?: number;
  swarmGroupId?: string;
  err?: string;
}

export interface AgentSessionItem {
  id: string;
  agent: string;
  title: string;
  cwd: string;
  model: string;
  turns: number;
  tokens: number;
  billedTokens?: number;
  costUSD?: number;
  updatedAt: string;
}

export interface LibrarySkillItem {
  name: string;
  description: string;
  agents: string[];
  source: {
    kind: 'github' | 'folder';
    repo?: string;
    dir?: string;
  };
}

export interface MaskingRecord {
  id: string;
  timestamp: string;
  agent: string;
  provider: string;
  kind: 'API_KEY' | 'EMAIL' | 'PRIVATE_KEY' | 'BEARER_TOKEN' | 'IPV4';
  action: 'Mask' | 'Warn' | 'Block';
  placeholder: string;
  previewPrefix: string;
  length: number;
}

export interface SwitchyardSettings {
  privacyMode: 'off' | 'low' | 'high';
  secretaryRoute?: string;
  kaggleTimerStatus?: string;
  maskingEnabled: boolean;
  maskSecrets: boolean;
  maskPersonal: boolean;
  localModelFinder: boolean;
  neverMask: string[];
  redactRouteModel: string;
  lanShare: boolean;
  browserAccess: 'off' | 'local' | 'lan';
  discoverSubscriptions: boolean;
  keepAwake: boolean;
  activeProfile: string;
  gatewayAddr: string;
}

export interface CatalogWatchVendor {
  id: string;
  brand: string;
  homepage: string;
  baseUrl: string;
  freeNote: string;
  products: string[];
}

export interface CatalogWatchState {
  status: string;
  lastCheckAt?: string;
  totalProvidersChecked: number;
  totalModelsDiscovered: number;
  changes: Array<{
    providerKeyId: string;
    providerName: string;
    baseUrl: string;
    addedModels?: string[];
    removedModels?: string[];
  }>;
  suggestions: Array<{
    kind: string;
    title: string;
    detail: string;
    baseUrl?: string;
    modelId?: string;
  }>;
  freeVendors?: CatalogWatchVendor[];
}

export interface QuotaForecastEntry {
  keyId: string;
  providerName: string;
  providerType: string;
  metric: string;
  used: number | null;
  remaining: number | null;
  limit: number | null;
  remainingPct: number | null;
  resetAt?: string;
  lowBalance: boolean;
  ratePerMin: number | null;
  estimatedExhaustionAt?: string;
  source: string;
}

export interface CostSummaryState {
  range: string;
  total_cost_usd: number;
  total_tokens: number;
  total_requests: number;
  by_model: Array<{
    model_id: string;
    cost_usd: number | null;
    tokens: number;
    requests: number;
    estimated?: boolean;
  }>;
  by_day: Array<{
    date: string;
    cost_usd: number;
    tokens: number;
    requests: number;
  }>;
  by_client: Array<{
    client_token_name: string;
    cost_usd: number;
    tokens: number;
    requests: number;
  }>;
  note: string;
}

export interface GatewayDiagnosticsState {
  routeCount: number;
  keyCount: number;
  aliasCount: number;
  orphanedRoutes: Array<{ id: string; modelId: string; reason: string }>;
  orphanedKeys?: Array<{ id: string; name: string; keyMask: string; reason: string }>;
  staleAliases: Array<{ id: string; alias: string; missingTargets: string[] }>;
  duplicateModelIds?: string[];
  cleanupChecklist: Array<{ kind: string; targetId: string; label: string }>;
}

export interface MCPToolSummary {
  name: string;
  description?: string;
}

export interface MCPServerItem {
  id: string;
  name: string;
  url: string;
  toolPrefix: string;
  effectivePrefix: string;
  enabled: boolean;
  timeoutMs: number;
  hasHeaders: boolean;
  cachedToolCount: number;
  lastSyncedAt: string | null;
  lastError: string | null;
  createdAt: string;
  updatedAt: string;
}

export interface SwitchyardState {
  version: string;
  gatewayUrl: string;
  mcpServers?: MCPServerItem[];
  adaptive?: AdaptiveOverviewState;
  catalogWatch?: CatalogWatchState;
  quotaForecasts?: QuotaForecastEntry[];
  costSummary?: CostSummaryState | null;
  diagnostics?: GatewayDiagnosticsState | null;
  profiles: { id: string; name: string; description: string; agentModels: Record<string, string> }[];
  agents: AgentItem[];
  providers: ProviderItem[];
  accounts: SubscriptionAccount[];
  groups: RoutingGroup[];
  usage: UsageCallRecord[];
  sessions: AgentSessionItem[];
  skills: LibrarySkillItem[];
  masking: {
    total7d: number;
    byKind: Record<string, number>;
    records: MaskingRecord[];
  };
  settings: SwitchyardSettings;
}

export interface BatchJobTask {
  task_id: string;
  item_id?: string;
  status: string;
  exit_code?: number;
  backend?: string;
  models_used: string[];
  escalated_from?: string;
  isolation_branch?: string;
  acceptance_passed?: boolean;
  git_diff_stat?: string;
  summary?: string;
  requests: number;
  tokens: number;
  cost_usd: number;
  latency_ms: number;
  errors: number;
  last_seen?: string;
}

export interface BatchJobSummary {
  batch_id: string;
  status: string;
  source: string;
  updated_at?: string;
  total_tasks: number;
  completed_tasks: number;
  failed_tasks: number;
  escalated_tasks: number;
  total_requests: number;
  total_tokens: number;
  total_cost_usd: number;
  total_latency_ms: number;
  tasks: BatchJobTask[];
}

export interface BatchJobsResponse {
  batches: BatchJobSummary[];
  total_batches: number;
  total_tasks: number;
  total_cost_usd: number;
  total_tokens: number;
  reports_dir?: string;
}

export type DoctorCheckStatus = 'pass' | 'warn' | 'fail' | 'skip';

export interface DoctorCheckItem {
  name: string;
  category: string;
  status: DoctorCheckStatus;
  detail: string;
  hint?: string;
  latency_ms?: number;
}

export interface DoctorSummary {
  pass: number;
  warn: number;
  fail: number;
  skip: number;
  total: number;
}

export interface DoctorReport {
  ok: boolean;
  health: 'healthy' | 'degraded' | 'unhealthy' | string;
  checked_at: string;
  duration_ms: number;
  live_probe: boolean;
  summary: DoctorSummary;
  checks: DoctorCheckItem[];
  next_steps: string[];
}
