import React, { useEffect, useMemo, useState } from 'react';
import {
  Activity,
  ArrowRight,
  BookOpen,
  Check,
  ChevronDown,
  Copy,
  Cpu,
  EyeOff,
  FolderGit2,
  GitBranch,
  KeyRound,
  Layers,
  Lock,
  PanelTop,
  Play,
  Plug,
  Plus,
  RefreshCw,
  Search,
  Server,
  Settings as SettingsIcon,
  ShieldCheck,
  Sparkles,
  Terminal,
  Trash2,
  Zap,
} from 'lucide-react';
import type { AliasMode, BatchJobsResponse, DoctorReport, MCPServerItem, MCPToolSummary, RoutingGroup, SwitchyardState, ViewId } from './types';
import {
  AdminAuthError,
  cleanupOrphanedResources,
  clearAuditLogs,
  createMCPServer,
  deleteMCPServer,
  fetchBatchJobs,
  fetchDoctorReport,
  ingestBatchReport,
  onboardBatchModels,
  patchMCPServer,
  refreshMCPServer,
  runCooldownProbeNow,
  createGatewayAlias,
  createGatewayRoute,
  fetchSwitchyardState,
  getStoredAdminPassword,
  patchGatewayAlias,
  patchGatewayConfig,
  patchGatewayKey,
  patchGatewayRoute,
  previewMaskingLocal,
  refreshKaggleNow,
  resetGatewayKey,
  resetGatewayRoute,
  runCatalogWatchNow,
  verifyRouteTools,
  sendGatewayChat,
  setStoredAdminPassword,
} from './api';

const NAV_SECTIONS: { group: string; items: { id: ViewId; label: string; icon: React.FC<{ className?: string }> }[] }[] = [
  {
    group: 'Work',
    items: [
      { id: 'agents', label: 'Clients', icon: Terminal },
      { id: 'sessions', label: 'Recent requests', icon: FolderGit2 },
    ],
  },
  {
    group: 'Models',
    items: [
      { id: 'providers', label: 'Routes & Keys', icon: KeyRound },
      { id: 'routing', label: 'Aliases', icon: GitBranch },
    ],
  },
  {
    group: 'Insights',
    items: [
      { id: 'gateway', label: 'Gateway', icon: Server },
      { id: 'usage', label: 'Audit & Quota', icon: Activity },
      { id: 'doctor', label: 'Doctor', icon: ShieldCheck },
    ],
  },
  {
    group: 'Extend',
    items: [
      { id: 'mcp', label: 'MCP Gateway', icon: Plug },
      { id: 'batches', label: 'Batch Jobs', icon: Layers },
      { id: 'library', label: 'Presets', icon: BookOpen },
    ],
  },
];

export default function App() {
  const [state, setState] = useState<SwitchyardState | null>(null);
  const [view, setView] = useState<ViewId>('agents');
  const [panelMode, setPanelMode] = useState(false);
  const [copiedText, setCopiedText] = useState<string | null>(null);

  // Agent picker popover state
  const [openPickerAgent, setOpenPickerAgent] = useState<string | null>(null);
  const [modelSearch, setModelSearch] = useState('');

  // Add Provider modal state
  const [showAddProvider, setShowAddProvider] = useState(false);
  const [newProvPreset, setNewProvPreset] = useState('openrouter');
  const [newProvName, setNewProvName] = useState('OpenRouter');
  const [newProvType, setNewProvType] = useState<'openai-compatible' | 'gemini'>('openai-compatible');
  const [newProvUrl, setNewProvUrl] = useState('https://openrouter.ai/api/v1');
  const [newProvKey, setNewProvKey] = useState('');
  const [newProvModels, setNewProvModels] = useState('google/gemini-3-flash-preview, qwen3.6-27b');

  // Batch Jobs (Night Factory) panel state
  const [batchJobs, setBatchJobs] = useState<BatchJobsResponse | null>(null);
  const [batchLoading, setBatchLoading] = useState(false);
  const [batchError, setBatchError] = useState<string | null>(null);
  const [selectedBatchId, setSelectedBatchId] = useState<string | null>(null);
  const [showImportBatch, setShowImportBatch] = useState(false);
  const [importBatchJson, setImportBatchJson] = useState('');
  const [importingBatch, setImportingBatch] = useState(false);

  // Doctor (full-stack self-check) panel state
  const [doctorReport, setDoctorReport] = useState<DoctorReport | null>(null);
  const [doctorLoading, setDoctorLoading] = useState(false);
  const [doctorError, setDoctorError] = useState<string | null>(null);

  const loadDoctor = async (liveProbe = false) => {
    setDoctorLoading(true);
    setDoctorError(null);
    try {
      const data = await fetchDoctorReport(liveProbe);
      setDoctorReport(data);
    } catch (e) {
      setDoctorError(e instanceof Error ? e.message : 'Failed to run doctor check');
    } finally {
      setDoctorLoading(false);
    }
  };

  const loadBatchJobs = async () => {
    setBatchLoading(true);
    setBatchError(null);
    try {
      const data = await fetchBatchJobs();
      setBatchJobs(data);
      if (data.batches.length > 0 && !selectedBatchId) {
        setSelectedBatchId(data.batches[0].batch_id);
      }
    } catch (err) {
      setBatchError(err instanceof Error ? err.message : 'Failed to load batch jobs');
    } finally {
      setBatchLoading(false);
    }
  };

  useEffect(() => {
    if (view === 'batches') {
      void loadBatchJobs();
    }
    if (view === 'doctor' && !doctorReport && !doctorLoading) {
      void loadDoctor(false);
    }
  }, [view]);

  // MCP Gateway panel state
  const [showAddMCP, setShowAddMCP] = useState(false);
  const [newMcpName, setNewMcpName] = useState('');
  const [newMcpUrl, setNewMcpUrl] = useState('');
  const [newMcpPrefix, setNewMcpPrefix] = useState('');
  const [newMcpTimeoutMs, setNewMcpTimeoutMs] = useState('15000');
  const [newMcpHeadersText, setNewMcpHeadersText] = useState('');
  const [savingMcp, setSavingMcp] = useState(false);
  const [syncingMcpId, setSyncingMcpId] = useState<string | null>(null);
  const [mcpDiscoveredTools, setMcpDiscoveredTools] = useState<Record<string, MCPToolSummary[]>>({});
  const [editingMcpId, setEditingMcpId] = useState<string | null>(null);
  const [editMcpName, setEditMcpName] = useState('');
  const [editMcpUrl, setEditMcpUrl] = useState('');
  const [editMcpPrefix, setEditMcpPrefix] = useState('');
  const [editMcpTimeoutMs, setEditMcpTimeoutMs] = useState('15000');
  const [editMcpHeadersText, setEditMcpHeadersText] = useState('');

  // Add / Edit Alias state
  const [showAddGroup, setShowAddGroup] = useState(false);
  const [newGroupName, setNewGroupName] = useState('');
  const [newGroupMode, setNewGroupMode] = useState<AliasMode>('single');
  const [newGroupMembers, setNewGroupMembers] = useState('google/gemini-3-flash-preview, qwen3.6-27b');
  const [newGroupAggregators, setNewGroupAggregators] = useState('');
  const [newGroupMaxProposers, setNewGroupMaxProposers] = useState('4');
  const [newGroupHedgeDelayMs, setNewGroupHedgeDelayMs] = useState('0');
  const [newGroupReasoningEffort, setNewGroupReasoningEffort] = useState('');

  const [editingAliasId, setEditingAliasId] = useState<string | null>(null);
  const [editAliasTargets, setEditAliasTargets] = useState('');
  const [editAliasMode, setEditAliasMode] = useState<AliasMode>('single');
  const [editAliasAggregators, setEditAliasAggregators] = useState('');
  const [editAliasMaxProposers, setEditAliasMaxProposers] = useState('4');
  const [editAliasHedgeDelayMs, setEditAliasHedgeDelayMs] = useState('0');
  const [editAliasReasoningEffort, setEditAliasReasoningEffort] = useState('');
  const [savingAlias, setSavingAlias] = useState(false);

  // Per-key RPM limit inline edit state
  const [editingKeyId, setEditingKeyId] = useState<string | null>(null);
  const [editKeyRpm, setEditKeyRpm] = useState('0');
  const [savingKeyRpm, setSavingKeyRpm] = useState(false);

  // Gateway playground state
  const [gwAgent, setGwAgent] = useState('cline');
  const [gwEndpoint, setGwEndpoint] = useState<'/v1/chat/completions'>('/v1/chat/completions');
  const [gwModel, setGwModel] = useState('coder');
  const [gwPrompt, setGwPrompt] = useState(
    'Debug why token sk-proj-8819203948109283abcdforprod fails for user dev.ops@acme-internal.io on 10.24.18.92'
  );
  const [gwLoading, setGwLoading] = useState(false);
  const [gwResult, setGwResult] = useState<{
    model: string;
    routingNote: string;
    maskedPromptSentToVendor: string;
    unmaskedReplyToAgent: string;
    detections: { kind: string; placeholder: string; previewPrefix: string; length: number }[];
  } | null>(null);

  // Settings live masking preview state
  const [maskTryInput, setMaskTryInput] = useState(
    'export OPENAI_API_KEY=sk-live-51928374659182736455\nContact: security-team@corp-domain.org'
  );
  const [maskTryOutput, setMaskTryOutput] = useState<{
    masked: string;
    detections: { kind: string; placeholder: string; previewPrefix: string; length: number }[];
  } | null>(null);

  const [refreshingQuota, setRefreshingQuota] = useState<string | null>(null);
  const [verifyingRoute, setVerifyingRoute] = useState<string | null>(null);
  const [toolVerifyMsg, setToolVerifyMsg] = useState<Record<string, string>>({});
  const [runningCatalogWatch, setRunningCatalogWatch] = useState(false);
  const [usageTab, setUsageTab] = useState<'allowances' | 'ledger' | 'masking'>('allowances');
  const [apiError, setApiError] = useState<string | null>(null);
  const [authRequired, setAuthRequired] = useState(false);
  const authRequiredRef = React.useRef(false);
  const [adminPwInput, setAdminPwInput] = useState(() => getStoredAdminPassword());

  const loadState = async () => {
    try {
      const data = await fetchSwitchyardState();
      setState(data);
      authRequiredRef.current = false;
      setAuthRequired(false);
      setApiError(null);
    } catch (err) {
      if (err instanceof AdminAuthError) {
        authRequiredRef.current = true;
        setAuthRequired(true);
        setApiError(err.message);
      } else {
        setApiError(err instanceof Error ? err.message : 'Failed to load Switchyard gateway state');
      }
    }
  };

  // Self-scheduling usage poll (restored 2026-12-08; the PR #33-#36 rewrite
  // dropped the old poll and the panel froze after first load): reload
  // every 1000 ms, scheduling the next tick only after the previous
  // request settles. Pauses while the tab is hidden, while the user is
  // typing in an input/textarea, or while awaiting admin login.
  useEffect(() => {
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | null = null;
    const tick = async () => {
      if (cancelled) return;
      const active = document.activeElement;
      const typing = !!active && (active.tagName === 'INPUT' || active.tagName === 'TEXTAREA');
      if (!document.hidden && !typing && !authRequiredRef.current) {
        await loadState();
      }
      if (cancelled) return;
      timer = setTimeout(tick, 1000);
    };
    void tick();
    return () => {
      cancelled = true;
      if (timer) clearTimeout(timer);
    };
  }, []);

  useEffect(() => {
    setMaskTryOutput(previewMaskingLocal(maskTryInput, state?.settings.neverMask || []));
  }, [maskTryInput, state?.settings.neverMask]);

  const allModelSpecs = useMemo(() => {
    if (!state) return [];
    const specs: { spec: string; label: string; category: string }[] = [];
    for (const g of state.groups) {
      specs.push({
        spec: `${g.id}`,
        label: `${g.id} (alias · ${g.routing} · ${g.members.length} models)`,
        category: 'Aliases',
      });
    }
    for (const p of state.providers) {
      for (const m of p.models) {
        specs.push({
          spec: `${p.id}/${m}`,
          label: `${p.id}/${m}`,
          category: p.name,
        });
      }
    }
    return specs;
  }, [state]);

  const copyText = (text: string, label: string) => {
    navigator.clipboard?.writeText(text);
    setCopiedText(label);
    setTimeout(() => setCopiedText(null), 1800);
  };

  const submitAdminPassword = async (e: React.FormEvent) => {
    e.preventDefault();
    setStoredAdminPassword(adminPwInput.trim());
    await loadState();
  };

  const updateAgentModel = async (_agentId: string, model?: string, _effort?: string) => {
    if (!model) return;
    try {
      const isAlias = state?.groups.some((g) => g.id === model) || ['coder', 'fast', 'reasoning', 'vision'].includes(model);
      if (isAlias) {
        await patchGatewayConfig({ dispatchMode: 'auto', pinnedModelId: '' });
      } else {
        const cleanModel = model.includes('/') ? model.split('/').slice(1).join('/') : model;
        await patchGatewayConfig({ dispatchMode: 'pinned', pinnedModelId: cleanModel });
      }
      setOpenPickerAgent(null);
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to update dispatch mode');
    }
  };

  const applyProfile = async (profileId: string) => {
    try {
      if (profileId.startsWith('pinned:')) {
        await patchGatewayConfig({ dispatchMode: 'pinned', pinnedModelId: profileId.slice('pinned:'.length) });
      } else {
        await patchGatewayConfig({ dispatchMode: 'auto', pinnedModelId: '' });
      }
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to apply profile');
    }
  };

  const handleAddProvider = async (e: React.FormEvent) => {
    e.preventDefault();
    try {
      const models = newProvModels
        .split(',')
        .map((s) => s.trim())
        .filter(Boolean);
      if (models.length > 1 && newProvType !== 'gemini') {
        await onboardBatchModels({
          providerName: newProvName || newProvPreset,
          baseUrl: newProvUrl,
          apiKey: newProvKey,
          models: models.map((id) => ({ id })),
        });
      } else {
        const list = models.length > 0 ? models : ['default-model'];
        for (let i = 0; i < list.length; i++) {
          const modelId = list[i];
          await createGatewayRoute({
            provider: newProvName || newProvPreset,
            modelId,
            upstreamModel: modelId,
            baseUrl: newProvUrl,
            rawApiKey: newProvKey,
            providerType: newProvType,
          });
        }
      }
      setShowAddProvider(false);
      setNewProvKey('');
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to onboard provider routes');
    }
  };

  const parseHeaderLines = (raw: string): Record<string, string> | undefined => {
    const trimmed = raw.trim();
    if (!trimmed) return undefined;
    if (trimmed.startsWith('{')) {
      const parsed = JSON.parse(trimmed);
      const out: Record<string, string> = {};
      for (const [k, v] of Object.entries(parsed || {})) {
        if (k.trim() && String(v).trim()) out[k.trim()] = String(v).trim();
      }
      return Object.keys(out).length > 0 ? out : undefined;
    }
    const out: Record<string, string> = {};
    for (const line of trimmed.split('\n')) {
      const idx = line.indexOf(':');
      if (idx <= 0) continue;
      const k = line.slice(0, idx).trim();
      const v = line.slice(idx + 1).trim();
      if (k && v) out[k] = v;
    }
    return Object.keys(out).length > 0 ? out : undefined;
  };

  const handleCreateMCPServer = async (e: React.FormEvent) => {
    e.preventDefault();
    setSavingMcp(true);
    try {
      const headers = parseHeaderLines(newMcpHeadersText);
      await createMCPServer({
        name: newMcpName.trim(),
        url: newMcpUrl.trim(),
        toolPrefix: newMcpPrefix.trim() || undefined,
        timeoutMs: Number(newMcpTimeoutMs) || 15000,
        enabled: true,
        headers,
      });
      setShowAddMCP(false);
      setNewMcpName('');
      setNewMcpUrl('');
      setNewMcpPrefix('');
      setNewMcpTimeoutMs('15000');
      setNewMcpHeadersText('');
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to register MCP server');
    } finally {
      setSavingMcp(false);
    }
  };

  const startEditMCPServer = (srv: MCPServerItem) => {
    setEditingMcpId(srv.id);
    setEditMcpName(srv.name);
    setEditMcpUrl(srv.url);
    setEditMcpPrefix(srv.toolPrefix || '');
    setEditMcpTimeoutMs(String(srv.timeoutMs || 15000));
    setEditMcpHeadersText('');
  };

  const handleSaveEditMCPServer = async (id: string, clearHeaders = false) => {
    setSavingMcp(true);
    try {
      const patch: Parameters<typeof patchMCPServer>[1] = {
        name: editMcpName.trim(),
        url: editMcpUrl.trim(),
        toolPrefix: editMcpPrefix.trim(),
        timeoutMs: Number(editMcpTimeoutMs) || 15000,
      };
      if (clearHeaders) {
        patch.headers = null;
      } else if (editMcpHeadersText.trim()) {
        patch.headers = parseHeaderLines(editMcpHeadersText) ?? null;
      }
      await patchMCPServer(id, patch);
      setEditingMcpId(null);
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to update MCP server');
    } finally {
      setSavingMcp(false);
    }
  };

  const handleToggleMCPServer = async (srv: MCPServerItem) => {
    try {
      await patchMCPServer(srv.id, { enabled: !srv.enabled });
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to toggle MCP server');
    }
  };

  const handleRefreshMCPServer = async (id: string) => {
    setSyncingMcpId(id);
    try {
      const res = await refreshMCPServer(id);
      if (res.tools) {
        setMcpDiscoveredTools((prev) => ({ ...prev, [id]: res.tools || [] }));
      }
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to sync MCP server tools');
      await loadState();
    } finally {
      setSyncingMcpId(null);
    }
  };

  const handleDeleteMCPServer = async (id: string) => {
    try {
      await deleteMCPServer(id);
      setMcpDiscoveredTools((prev) => {
        const next = { ...prev };
        delete next[id];
        return next;
      });
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to delete MCP server');
    }
  };

  const handleClearAuditLogs = async () => {
    try {
      await clearAuditLogs();
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to clear audit logs');
    }
  };

  const handleRunCooldownProbe = async () => {
    setRefreshingQuota('cooldown-probe');
    try {
      await runCooldownProbeNow();
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to run cooldown probe');
    } finally {
      setRefreshingQuota(null);
    }
  };

  const handleCleanupOrphans = async () => {
    if (!state?.diagnostics) return;
    try {
      const routeIds = (state.diagnostics.orphanedRoutes || []).map((r) => r.id);
      const keyIds = (state.diagnostics.orphanedKeys || []).map((k) => k.id);
      await cleanupOrphanedResources(routeIds, keyIds);
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to clean up orphaned resources');
    }
  };

  const handleToggleRoute = async (routeId: string, currentEnabled: boolean) => {
    try {
      await patchGatewayRoute(routeId, { enabled: !currentEnabled });
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to update route');
    }
  };

  const handleResetRoute = async (routeId: string) => {
    try {
      await resetGatewayRoute(routeId);
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to reset route');
    }
  };

  const handleVerifyTools = async (routeId: string, modelId: string, baseUrl: string) => {
    setVerifyingRoute(routeId);
    try {
      const res = await verifyRouteTools(routeId, modelId, baseUrl);
      setToolVerifyMsg((prev) => ({
        ...prev,
        [routeId]: res.supported
          ? `Tools OK (${res.latencyMs}ms${res.roundtripVerified ? ' · roundtrip pass' : ''})`
          : `Tools Fail: ${res.error || 'no tool_calls'}`,
      }));
    } catch (err) {
      setToolVerifyMsg((prev) => ({
        ...prev,
        [routeId]: err instanceof Error ? err.message : 'Verify failed',
      }));
    } finally {
      setVerifyingRoute(null);
    }
  };

  const handleRunCatalogWatch = async () => {
    setRunningCatalogWatch(true);
    try {
      const cw = await runCatalogWatchNow();
      setState((prev) => (prev ? { ...prev, catalogWatch: cw } : prev));
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Catalog watch failed');
    } finally {
      setRunningCatalogWatch(false);
    }
  };

  const handleAddGroup = async (e: React.FormEvent) => {
    e.preventDefault();
    try {
      const members = newGroupMembers
        .split(',')
        .map((s) => s.trim())
        .filter(Boolean);
      const aggregators = newGroupAggregators
        .split(',')
        .map((s) => s.trim())
        .filter(Boolean);
      const maxProposers = Math.max(1, Math.min(10, parseInt(newGroupMaxProposers, 10) || 4));
      const hedgeDelayMs = Math.max(0, Math.min(15000, parseInt(newGroupHedgeDelayMs, 10) || 0));
      await createGatewayAlias({
        alias: newGroupName.trim(),
        targetModels: members,
        description: `${newGroupName.trim()} (${newGroupMode})`,
        mode: newGroupMode,
        aggregatorModels: newGroupMode !== 'single' ? aggregators : [],
        swarmMaxProposers: newGroupMode !== 'single' ? maxProposers : undefined,
        raceHedgeDelayMs: newGroupMode === 'race' ? hedgeDelayMs : undefined,
        reasoningEffort: newGroupReasoningEffort || undefined,
      });
      setShowAddGroup(false);
      setNewGroupName('');
      setNewGroupMode('single');
      setNewGroupAggregators('');
      setNewGroupMaxProposers('4');
      setNewGroupHedgeDelayMs('0');
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to create alias');
    }
  };

  const startEditAlias = (g: RoutingGroup) => {
    if (!g.aliasId) return;
    setEditingAliasId(g.aliasId);
    setEditAliasTargets((g.members || []).join(', '));
    setEditAliasMode(g.mode || 'single');
    setEditAliasAggregators((g.aggregatorModels || []).join(', '));
    setEditAliasMaxProposers(String(g.swarmMaxProposers ?? 4));
    setEditAliasHedgeDelayMs(String(g.raceHedgeDelayMs ?? 0));
    setEditAliasReasoningEffort(g.reasoningEffort || '');
  };

  const handleSaveAlias = async (e: React.FormEvent, aliasId: string) => {
    e.preventDefault();
    setSavingAlias(true);
    try {
      const targetModels = editAliasTargets
        .split(',')
        .map((s) => s.trim())
        .filter(Boolean);
      const aggregatorModels = editAliasAggregators
        .split(',')
        .map((s) => s.trim())
        .filter(Boolean);
      const swarmMaxProposers = Math.max(1, Math.min(10, parseInt(editAliasMaxProposers, 10) || 4));
      const raceHedgeDelayMs = Math.max(0, Math.min(15000, parseInt(editAliasHedgeDelayMs, 10) || 0));
      await patchGatewayAlias(aliasId, {
        targetModels,
        mode: editAliasMode,
        aggregatorModels: editAliasMode !== 'single' ? aggregatorModels : [],
        swarmMaxProposers,
        raceHedgeDelayMs,
        reasoningEffort: editAliasReasoningEffort,
      });
      setEditingAliasId(null);
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to update alias');
    } finally {
      setSavingAlias(false);
    }
  };

  const startEditKeyRpm = (keyId: string, currentRpm?: number) => {
    setEditingKeyId(keyId);
    setEditKeyRpm(String(currentRpm ?? 0));
  };

  const handleSaveKeyRpm = async (e: React.FormEvent, keyId: string) => {
    e.preventDefault();
    setSavingKeyRpm(true);
    try {
      const rpm = Math.max(0, Math.min(10000, parseInt(editKeyRpm, 10) || 0));
      await patchGatewayKey(keyId, { rpmLimit: rpm });
      setEditingKeyId(null);
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to update key RPM limit');
    } finally {
      setSavingKeyRpm(false);
    }
  };

  const handleResetKey = async (keyId: string) => {
    try {
      await resetGatewayKey(keyId);
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to reset provider key');
    }
  };

  const refreshQuota = async (accountId?: string) => {
    setRefreshingQuota(accountId || 'all');
    try {
      if (accountId === 'kaggle') {
        await refreshKaggleNow();
      }
      await loadState();
    } finally {
      setTimeout(() => setRefreshingQuota(null), 400);
    }
  };

  const sendGatewayTest = async (e: React.FormEvent) => {
    e.preventDefault();
    setGwLoading(true);
    setApiError(null);
    try {
      const preview = previewMaskingLocal(gwPrompt, state?.settings.neverMask || []);
      const modelToSend = gwModel.includes('/') ? gwModel.split('/').slice(1).join('/') : gwModel;
      const resp = await sendGatewayChat(modelToSend, gwPrompt);
      setGwResult({
        model: resp.model,
        routingNote: resp.usage
          ? `HTTP 200 · ${resp.usage.total_tokens ?? (resp.usage.prompt_tokens || 0) + (resp.usage.completion_tokens || 0)} tokens`
          : 'HTTP 200 OK',
        maskedPromptSentToVendor: preview.masked,
        unmaskedReplyToAgent: resp.reply,
        detections: preview.detections,
      });
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Gateway chat request failed');
    } finally {
      setGwLoading(false);
    }
  };

  const updateSettings = async (patch: Partial<SwitchyardState['settings']>) => {
    try {
      if (patch.privacyMode) {
        await patchGatewayConfig({ privacyMode: patch.privacyMode });
      }
      await loadState();
    } catch (err) {
      setApiError(err instanceof Error ? err.message : 'Failed to update settings');
    }
  };

  if (authRequired) {
    return (
      <div className="min-h-screen bg-[#0d0e11] text-[#e6e8ee] flex items-center justify-center p-4">
        <form
          onSubmit={submitAdminPassword}
          className="w-full max-w-sm bg-[#13161d] border border-zinc-800 rounded-xl p-6 space-y-4"
        >
          <div className="flex items-center gap-2 text-sm font-semibold text-zinc-100">
            <Lock className="w-4 h-4 text-sky-400" />
            Switchyard Admin Authentication
          </div>
          <p className="text-xs text-zinc-400">
            Enter <code>GATEWAY_ADMIN_PASSWORD</code> to connect to the Go gateway API.
          </p>
          {apiError && <div className="text-xs text-rose-400">{apiError}</div>}
          <input
            type="password"
            value={adminPwInput}
            onChange={(e) => setAdminPwInput(e.target.value)}
            placeholder="Admin password"
            className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-2 text-xs text-zinc-100 focus:outline-none focus:border-sky-500"
            autoFocus
          />
          <button
            type="submit"
            className="w-full text-xs py-2 rounded-lg bg-sky-500 hover:bg-sky-400 text-zinc-950 font-semibold cursor-pointer"
          >
            Unlock Gateway Console
          </button>
        </form>
      </div>
    );
  }

  if (!state) {
    return (
      <div className="min-h-screen bg-[#0d0e11] text-[#e6e8ee] flex items-center justify-center p-4">
        <div className="flex flex-col items-center gap-3 text-sm text-zinc-400">
          <div className="flex items-center gap-3">
            <div className="w-2.5 h-2.5 rounded-full bg-emerald-400 animate-pulse" />
            Connecting to Switchyard Go gateway…
          </div>
          {apiError && <div className="text-xs text-rose-400">{apiError}</div>}
        </div>
      </div>
    );
  }

  // Quick Menu Bar Panel Mode (?mode=panel)
  if (panelMode) {
    return (
      <div className="min-h-screen bg-[#090a0d] text-[#e6e8ee] flex flex-col items-center justify-center p-4">
        <div className="w-full max-w-[420px] bg-[#13151a] border border-zinc-800/90 rounded-2xl shadow-2xl overflow-hidden">
          <div className="px-4 py-3 border-b border-zinc-800/80 flex items-center justify-between bg-[#16181f]">
            <div className="flex items-center gap-2">
              <span className="w-2 h-2 rounded-full bg-emerald-400" />
              <span className="font-semibold text-sm tracking-tight">switchyard</span>
              <span className="text-xs text-zinc-500 font-mono">{state.settings.gatewayAddr}</span>
            </div>
            <button
              onClick={() => setPanelMode(false)}
              className="text-xs px-2.5 py-1 rounded-md bg-zinc-800 hover:bg-zinc-700 text-zinc-200 transition cursor-pointer"
            >
              Open Window
            </button>
          </div>

          <div className="p-3 space-y-3">
            <div className="flex items-center justify-between px-1">
              <span className="text-[11px] font-medium uppercase tracking-wider text-zinc-500">Profile</span>
              <div className="flex gap-1">
                {state.profiles.map((p) => (
                  <button
                    key={p.id}
                    onClick={() => applyProfile(p.id)}
                    className={`text-xs px-2 py-0.5 rounded transition cursor-pointer ${
                      state.settings.activeProfile === p.id
                        ? 'bg-sky-500/20 text-sky-300 border border-sky-500/40'
                        : 'text-zinc-400 hover:bg-zinc-800'
                    }`}
                  >
                    {p.name}
                  </button>
                ))}
              </div>
            </div>

            <div className="space-y-1.5">
              <div className="text-[11px] font-medium uppercase tracking-wider text-zinc-500 px-1">Wired Agents</div>
              {state.agents.map((a) => (
                <div
                  key={a.id}
                  className="flex items-center justify-between px-2.5 py-2 rounded-lg bg-[#181b22] border border-zinc-800/60"
                >
                  <div>
                    <div className="text-xs font-medium text-zinc-200">{a.name}</div>
                    <div className="text-[11px] text-zinc-500 font-mono">{a.configPath}</div>
                  </div>
                  <select
                    value={a.model}
                    onChange={(e) => updateAgentModel(a.id, e.target.value)}
                    className="bg-zinc-900 border border-zinc-700/80 rounded-md px-2 py-1 text-xs font-mono text-sky-300 focus:outline-none"
                  >
                    {allModelSpecs.map((m) => (
                      <option key={m.spec} value={m.spec}>
                        {m.spec}
                      </option>
                    ))}
                  </select>
                </div>
              ))}
            </div>

            <div className="space-y-1.5 pt-1">
              <div className="flex items-center justify-between px-1">
                <span className="text-[11px] font-medium uppercase tracking-wider text-zinc-500">Allowances</span>
                <button
                  onClick={() => refreshQuota()}
                  className="text-[11px] text-zinc-400 hover:text-zinc-200 flex items-center gap-1 cursor-pointer"
                >
                  <RefreshCw className={`w-3 h-3 ${refreshingQuota ? 'animate-spin' : ''}`} />
                  Refresh
                </button>
              </div>
              {state.accounts.map((acc) => (
                <div
                  key={acc.id}
                  className="px-2.5 py-2 rounded-lg bg-[#181b22] border border-zinc-800/60 space-y-1.5"
                >
                  <div className="flex items-center justify-between text-xs">
                    <span className="font-medium text-zinc-200">
                      {acc.provider} · <span className="text-zinc-400 font-normal">{acc.user}</span>
                    </span>
                    <span className="text-[11px] px-1.5 py-0.5 rounded bg-zinc-800 text-zinc-300">{acc.plan}</span>
                  </div>
                  <div className="grid grid-cols-2 gap-2">
                    {acc.windows.map((w) => (
                      <div key={w.label} className="space-y-1">
                        <div className="flex justify-between text-[11px] text-zinc-400">
                          <span>{w.label}</span>
                          <span>
                            {w.usedPercent}% · {w.resetsIn}
                          </span>
                        </div>
                        <div className="h-1.5 rounded-full bg-zinc-800 overflow-hidden">
                          <div
                            className={`h-full rounded-full ${
                              w.usedPercent > 85 ? 'bg-amber-400' : 'bg-sky-400'
                            }`}
                            style={{ width: `${w.usedPercent}%` }}
                          />
                        </div>
                      </div>
                    ))}
                  </div>
                </div>
              ))}
            </div>
          </div>
        </div>
      </div>
    );
  }

  return (
    <div className="min-h-screen bg-[#0d0e11] text-[#e6e8ee] flex">
      {/* Sidebar (#side) */}
      <aside
        id="side"
        className="w-60 shrink-0 bg-[#111318] border-r border-zinc-800/80 flex flex-col justify-between select-none"
      >
        <div className="p-4 space-y-5">
          {/* Brand header */}
          <div className="flex items-center justify-between px-2">
            <div className="flex items-center gap-2.5">
              <div className="w-7 h-7 rounded-lg bg-gradient-to-br from-sky-400 to-indigo-600 flex items-center justify-center text-zinc-950 font-bold text-sm shadow">
                M
              </div>
              <div>
                <div className="font-semibold text-sm leading-none tracking-tight">switchyard</div>
                <div className="text-[11px] text-zinc-500 mt-0.5">Every agent&apos;s model</div>
              </div>
            </div>
            <button
              onClick={() => setPanelMode(true)}
              title="Switch to Menu Bar Quick Panel"
              className="p-1.5 rounded-md text-zinc-400 hover:text-zinc-200 hover:bg-zinc-800/70 transition cursor-pointer"
            >
              <PanelTop className="w-4 h-4" />
            </button>
          </div>

          {/* Grouped navigation (#nav) */}
          <nav id="nav" className="space-y-4">
            {NAV_SECTIONS.map((sec) => (
              <div key={sec.group} className="space-y-1">
                <div className="px-2.5 text-[11px] font-semibold uppercase tracking-wider text-zinc-500">
                  {sec.group}
                </div>
                {sec.items.map((item) => {
                  const Icon = item.icon;
                  const active = view === item.id;
                  return (
                    <button
                      key={item.id}
                      data-view={item.id}
                      onClick={() => setView(item.id)}
                      className={`w-full flex items-center gap-2.5 px-2.5 py-1.5 rounded-lg text-sm font-medium transition cursor-pointer ${
                        active
                          ? 'bg-sky-500/15 text-sky-300 border border-sky-500/30'
                          : 'text-zinc-400 hover:text-zinc-200 hover:bg-zinc-800/50 border border-transparent'
                      }`}
                    >
                      <Icon className="w-4 h-4 shrink-0" />
                      <span>{item.label}</span>
                    </button>
                  );
                })}
              </div>
            ))}
          </nav>
        </div>

        {/* Sidebar Foot (.side-foot) */}
        <div className="p-3 border-t border-zinc-800/80 space-y-2">
          <button
            id="prefs"
            data-view="settings"
            onClick={() => setView('settings')}
            className={`w-full flex items-center justify-between px-2.5 py-1.5 rounded-lg text-sm font-medium transition cursor-pointer ${
              view === 'settings'
                ? 'bg-sky-500/15 text-sky-300 border border-sky-500/30'
                : 'text-zinc-400 hover:text-zinc-200 hover:bg-zinc-800/50 border border-transparent'
            }`}
          >
            <span className="flex items-center gap-2.5">
              <SettingsIcon className="w-4 h-4" />
              Settings
            </span>
            {state.settings.maskingEnabled && (
              <span className="text-[10px] px-1.5 py-0.5 rounded bg-emerald-500/15 text-emerald-300 border border-emerald-500/30">
                Local preview
              </span>
            )}
          </button>

          <div className="px-2.5 py-2 rounded-lg bg-[#161920] border border-zinc-800/70 flex items-center justify-between">
            <div className="flex items-center gap-2 min-w-0">
              <span className="w-2 h-2 rounded-full bg-emerald-400 shrink-0" />
              <div className="truncate">
                <div className="text-[10px] uppercase tracking-wider text-zinc-500">Preview Gateway</div>
                <div className="text-xs font-mono text-zinc-300 truncate">{state.settings.gatewayAddr}</div>
              </div>
            </div>
            <button
              onClick={() => copyText(state.gatewayUrl, 'gw-addr')}
              className="p-1 rounded hover:bg-zinc-800 text-zinc-400 hover:text-zinc-200 cursor-pointer"
              title="Copy Gateway URL"
            >
              {copiedText === 'gw-addr' ? <Check className="w-3.5 h-3.5 text-emerald-400" /> : <Copy className="w-3.5 h-3.5" />}
            </button>
          </div>
        </div>
      </aside>

      {/* Main Content Area */}
      <main className="flex-1 min-w-0 flex flex-col">
        {/* Top Breadcrumb & Context Header */}
        <header className="h-14 border-b border-zinc-800/80 px-6 flex items-center justify-between bg-[#0f1116]/80 backdrop-blur sticky top-0 z-20">
          <div className="flex items-center gap-2 text-sm">
            <span className="text-zinc-500">switchyard</span>
            <span className="text-zinc-600">/</span>
            <span className="font-semibold text-zinc-100 capitalize">{view}</span>
          </div>

          <div className="flex items-center gap-3">
            {/* Profile Switcher */}
            <div className="flex items-center gap-1.5 bg-[#161920] border border-zinc-800 rounded-lg p-1">
              <span className="text-xs text-zinc-400 px-2">Profile:</span>
              {state.profiles.map((prof) => (
                <button
                  key={prof.id}
                  onClick={() => applyProfile(prof.id)}
                  className={`text-xs px-2.5 py-1 rounded-md font-medium transition cursor-pointer ${
                    state.settings.activeProfile === prof.id
                      ? 'bg-sky-500 text-zinc-950 shadow-sm'
                      : 'text-zinc-400 hover:text-zinc-200'
                  }`}
                >
                  {prof.name}
                </button>
              ))}
            </div>

            <button
              onClick={() => setView('gateway')}
              className="text-xs px-3 py-1.5 rounded-lg bg-emerald-500/15 text-emerald-300 border border-emerald-500/30 hover:bg-emerald-500/25 transition flex items-center gap-1.5 cursor-pointer"
            >
              <Play className="w-3.5 h-3.5" />
              Test Gateway Turn
            </button>
          </div>
        </header>

        {/* Page Body */}
        <div className="p-6 max-w-6xl w-full mx-auto space-y-6">
          {apiError && (
            <div className="px-4 py-2.5 rounded-lg bg-rose-950/60 border border-rose-800/80 text-xs text-rose-200 flex items-center justify-between">
              <span>{apiError}</span>
              <button
                onClick={() => setApiError(null)}
                className="text-rose-300 hover:text-white ml-4 cursor-pointer"
              >
                Dismiss
              </button>
            </div>
          )}
          {/* ==================== AGENTS VIEW ==================== */}
          {view === 'agents' && (
            <div className="space-y-6">
              <div className="flex flex-col sm:flex-row sm:items-center justify-between gap-4 bg-[#13161d] border border-zinc-800/80 rounded-xl p-4">
                <div>
                  <h1 className="text-base font-semibold text-zinc-100">
                    Every agent&apos;s model. One place.
                  </h1>
                  <p className="text-xs text-zinc-400 mt-0.5">
                    Pick an alias (coder / fast / reasoning / vision) or direct-pin an exact modelId for any client. Preview data only — this is not live gateway data.
                  </p>
                </div>
                <div className="flex items-center gap-2 shrink-0">
                  <span className="text-xs px-2.5 py-1 rounded-md bg-zinc-800/80 text-zinc-300 font-mono">
                    {state.agents.length} clients (preview)
                  </span>
                </div>
              </div>

              <div className="space-y-2.5">
                {state.agents.map((agent) => {
                  const isOpen = openPickerAgent === agent.id;
                  const filteredSpecs = allModelSpecs.filter(
                    (s) =>
                      !modelSearch ||
                      s.spec.toLowerCase().includes(modelSearch.toLowerCase()) ||
                      s.category.toLowerCase().includes(modelSearch.toLowerCase())
                  );

                  return (
                    <div
                      key={agent.id}
                      className="bg-[#13161d] border border-zinc-800/80 hover:border-zinc-700/80 rounded-xl p-4 transition"
                    >
                      <div className="flex flex-col md:flex-row md:items-center justify-between gap-4">
                        <div className="space-y-1">
                          <div className="flex items-center gap-2.5">
                            <span className="w-2 h-2 rounded-full bg-emerald-400" />
                            <span className="font-semibold text-sm text-zinc-100">{agent.name}</span>
                            <span className="text-[11px] px-2 py-0.5 rounded bg-zinc-800 text-zinc-400 font-mono">
                              v{agent.version}
                            </span>
                            <span className="text-[11px] px-2 py-0.5 rounded bg-zinc-800/60 text-zinc-400">
                              {agent.category}
                            </span>
                          </div>
                          <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-zinc-400">
                            <span className="font-mono text-zinc-500">{agent.configPath}</span>
                            <span>·</span>
                            <span>{agent.protocol}</span>
                            <span>·</span>
                            <span>{agent.activeSessions} recent requests (preview)</span>
                          </div>
                        </div>

                        <div className="flex flex-wrap items-center gap-2.5 relative">
                          {/* Reasoning Effort Selector */}
                          <div className="flex items-center bg-[#0e1015] border border-zinc-800 rounded-lg p-0.5">
                            {(['low', 'medium', 'high', 'xhigh'] as const).map((eff) => (
                              <button
                                key={eff}
                                onClick={() => updateAgentModel(agent.id, undefined, eff)}
                                className={`text-[11px] px-2 py-1 rounded-md font-mono transition cursor-pointer ${
                                  agent.effort === eff
                                    ? 'bg-zinc-800 text-sky-300 font-medium'
                                    : 'text-zinc-500 hover:text-zinc-300'
                                }`}
                              >
                                {eff}
                              </button>
                            ))}
                          </div>

                          {/* Model Picker Button */}
                          <button
                            onClick={() => {
                              setOpenPickerAgent(isOpen ? null : agent.id);
                              setModelSearch('');
                            }}
                            className="flex items-center justify-between gap-2.5 px-3 py-1.5 rounded-lg bg-[#191d26] hover:bg-[#1f2430] border border-sky-500/30 text-sky-300 text-xs font-mono min-w-[230px] cursor-pointer"
                          >
                            <span className="truncate">{agent.model}</span>
                            <ChevronDown className="w-3.5 h-3.5 shrink-0 text-zinc-400" />
                          </button>

                          {/* Searchable Model Picker Popover */}
                          {isOpen && (
                            <div className="absolute right-0 top-11 w-80 bg-[#161922] border border-zinc-700 rounded-xl shadow-2xl p-2 z-30 space-y-2">
                              <div className="relative">
                                <Search className="w-3.5 h-3.5 text-zinc-500 absolute left-2.5 top-2.5" />
                                <input
                                  type="text"
                                  value={modelSearch}
                                  onChange={(e) => setModelSearch(e.target.value)}
                                  placeholder="Search provider/model or alias/…"
                                  autoFocus
                                  className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg pl-8 pr-3 py-1.5 text-xs text-zinc-200 focus:outline-none focus:border-sky-500"
                                />
                              </div>
                              <div className="max-h-60 overflow-y-auto space-y-1 pr-1">
                                {filteredSpecs.map((item) => (
                                  <button
                                    key={item.spec}
                                    onClick={() => updateAgentModel(agent.id, item.spec)}
                                    className={`w-full text-left px-2.5 py-1.5 rounded-lg text-xs font-mono flex items-center justify-between transition cursor-pointer ${
                                      agent.model === item.spec
                                        ? 'bg-sky-500/20 text-sky-300'
                                        : 'text-zinc-300 hover:bg-zinc-800/80'
                                    }`}
                                  >
                                    <span className="truncate">{item.spec}</span>
                                    <span className="text-[10px] text-zinc-500 font-sans ml-2 shrink-0">
                                      {item.category}
                                    </span>
                                  </button>
                                ))}
                              </div>
                            </div>
                          )}
                        </div>
                      </div>

                      {/* Agent Shortlist Pills */}
                      <div className="mt-3 pt-2.5 border-t border-zinc-800/50 flex items-center gap-1.5 flex-wrap">
                        <span className="text-[11px] text-zinc-500 mr-1">Shortlist:</span>
                        {agent.shortlist.map((spec) => (
                          <button
                            key={spec}
                            onClick={() => updateAgentModel(agent.id, spec)}
                            className={`text-[11px] font-mono px-2 py-0.5 rounded-md transition cursor-pointer ${
                              agent.model === spec
                                ? 'bg-sky-500/15 text-sky-300 border border-sky-500/30'
                                : 'bg-zinc-800/50 text-zinc-400 hover:text-zinc-200'
                            }`}
                          >
                            {spec}
                          </button>
                        ))}
                      </div>
                    </div>
                  );
                })}
              </div>
            </div>
          )}

          {/* ==================== PROVIDERS VIEW ==================== */}
          {view === 'providers' && (
            <div className="space-y-6">
              <div className="flex items-center justify-between">
                <div>
                  <h1 className="text-base font-semibold text-zinc-100">Routes &amp; Keys (Layer 3)</h1>
                  <p className="text-xs text-zinc-400 mt-0.5">
                    Layer-3 routes and provider keys. Keys are shown masked only, never plaintext. Route state, circuit state and key state below are preview values, not live gateway state.
                  </p>
                </div>
                <button
                  onClick={() => setShowAddProvider(!showAddProvider)}
                  className="text-xs px-3 py-1.5 rounded-lg bg-sky-500 hover:bg-sky-400 text-zinc-950 font-semibold flex items-center gap-1.5 transition cursor-pointer"
                >
                  <Plus className="w-3.5 h-3.5" />
                  Add provider
                </button>
              </div>

              {showAddProvider && (
                <form
                  onSubmit={handleAddProvider}
                  className="bg-[#151821] border border-sky-500/40 rounded-xl p-4 space-y-4"
                >
                  <div className="flex items-center justify-between gap-2 flex-wrap">
                    <span className="text-sm font-semibold text-zinc-100">Add Provider Preset or Custom Endpoint</span>
                    <div className="flex items-center gap-2">
                      <button
                        type="button"
                        onClick={() => {
                          setNewProvPreset('google-gemini');
                          setNewProvName('Google AI Studio');
                          setNewProvType('gemini');
                          setNewProvUrl('https://generativelanguage.googleapis.com/v1beta');
                          setNewProvModels('gemini-2.5-pro, gemini-2.5-flash');
                        }}
                        className="text-[11px] px-2.5 py-1 rounded-md bg-emerald-500/15 border border-emerald-500/30 text-emerald-300 hover:bg-emerald-500/25 cursor-pointer"
                      >
                        Quick-fill Native Gemini
                      </button>
                      <button
                        type="button"
                        onClick={() => setShowAddProvider(false)}
                        className="text-xs text-zinc-400 hover:text-zinc-200 cursor-pointer"
                      >
                        Cancel
                      </button>
                    </div>
                  </div>
                  <div className="grid grid-cols-1 md:grid-cols-2 gap-3">
                    <div>
                      <label className="block text-xs text-zinc-400 mb-1">Preset / ID</label>
                      <input
                        value={newProvPreset}
                        onChange={(e) => setNewProvPreset(e.target.value)}
                        className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs font-mono text-zinc-200"
                        required
                      />
                    </div>
                    <div>
                      <label className="block text-xs text-zinc-400 mb-1">Display Name</label>
                      <input
                        value={newProvName}
                        onChange={(e) => setNewProvName(e.target.value)}
                        className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs text-zinc-200"
                        required
                      />
                    </div>
                    <div>
                      <label className="block text-xs text-zinc-400 mb-1">Base URL</label>
                      <input
                        value={newProvUrl}
                        onChange={(e) => setNewProvUrl(e.target.value)}
                        className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs font-mono text-zinc-200"
                      />
                    </div>
                    <div>
                      <label className="block text-xs text-zinc-400 mb-1">API Key</label>
                      <input
                        type="password"
                        value={newProvKey}
                        onChange={(e) => setNewProvKey(e.target.value)}
                        placeholder="sk-…"
                        className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs font-mono text-zinc-200"
                      />
                    </div>
                    <div>
                      <label className="block text-xs text-zinc-400 mb-1">Provider Protocol</label>
                      <select
                        value={newProvType}
                        onChange={(e) => setNewProvType(e.target.value as 'openai-compatible' | 'gemini')}
                        className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs font-mono text-zinc-200"
                      >
                        <option value="openai-compatible">openai-compatible (/chat/completions)</option>
                        <option value="gemini">gemini (Native Google Gemini v1beta REST/SSE)</option>
                      </select>
                    </div>
                    <div>
                      <label className="block text-xs text-zinc-400 mb-1">Models (comma-separated)</label>
                      <input
                        value={newProvModels}
                        onChange={(e) => setNewProvModels(e.target.value)}
                        className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs font-mono text-zinc-200"
                      />
                    </div>
                  </div>
                  <div className="flex justify-end">
                    <button
                      type="submit"
                      className="text-xs px-4 py-1.5 rounded-lg bg-sky-500 text-zinc-950 font-semibold cursor-pointer"
                    >
                      Save Provider
                    </button>
                  </div>
                </form>
              )}

              {/* Provider Keys & Per-Key Pacing Section */}
              <div className="space-y-3">
                <div className="flex items-center justify-between">
                  <h2 className="text-xs font-semibold uppercase tracking-wider text-zinc-400">
                    Provider Keys &amp; Per-Key Pacing ({state.accounts.length})
                  </h2>
                  <button
                    onClick={() => refreshQuota()}
                    className="text-xs text-sky-400 hover:text-sky-300 flex items-center gap-1.5 cursor-pointer"
                  >
                    <RefreshCw className={`w-3.5 h-3.5 ${refreshingQuota ? 'animate-spin' : ''}`} />
                    Refresh keys
                  </button>
                </div>
                <div className="grid grid-cols-1 md:grid-cols-3 gap-3">
                  {state.accounts.map((acc) => {
                    const pacing = acc.pacing;
                    const isEditingRpm = editingKeyId === acc.id;
                    return (
                      <div
                        key={acc.id}
                        className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 space-y-3"
                      >
                        <div className="flex items-center justify-between gap-2">
                          <div className="min-w-0">
                            <div className="text-xs font-semibold text-zinc-200 uppercase tracking-wide truncate">
                              {acc.provider}
                            </div>
                            <div className="text-xs text-zinc-400 font-mono truncate">{acc.user}</div>
                          </div>
                          <span className="text-[11px] px-2 py-0.5 rounded bg-sky-500/15 text-sky-300 border border-sky-500/30 font-medium shrink-0">
                            {acc.plan}
                          </span>
                        </div>

                        {/* Live Per-Key Pacing Status */}
                        <div className="flex flex-wrap items-center justify-between gap-1.5 text-[11px] font-mono">
                          {pacing?.paced ? (
                            <span className="px-2 py-0.5 rounded bg-rose-500/15 text-rose-300 border border-rose-500/30">
                              PACED · wait {(pacing.waitMs / 1000).toFixed(1)}s{pacing.reason ? ` (${pacing.reason})` : ''}
                            </span>
                          ) : pacing && pacing.adaptiveGapMs > 0 ? (
                            <span className="px-2 py-0.5 rounded bg-amber-500/15 text-amber-300 border border-amber-500/30">
                              AIMD gap {(pacing.adaptiveGapMs / 1000).toFixed(1)}s
                            </span>
                          ) : (
                            <span className="px-2 py-0.5 rounded bg-emerald-500/10 text-emerald-300 border border-emerald-500/25">
                              Pacing: OK
                            </span>
                          )}
                          <span className="text-zinc-400">
                            RPM: <span className="text-zinc-200">{acc.rpmLimit && acc.rpmLimit > 0 ? acc.rpmLimit : 'auto'}</span>
                          </span>
                        </div>

                        <div className="space-y-2">
                          {acc.windows.map((w) => (
                            <div key={w.label} className="space-y-1">
                              <div className="flex justify-between text-xs">
                                <span className="text-zinc-400">{w.label}</span>
                                <span className="font-mono text-zinc-300">
                                  {w.usedPercent}% · {w.resetsIn}
                                </span>
                              </div>
                              <div className="h-1.5 rounded-full bg-zinc-800 overflow-hidden">
                                <div
                                  className={`h-full rounded-full transition-all ${
                                    w.usedPercent >= 85 ? 'bg-amber-400' : 'bg-emerald-400'
                                  }`}
                                  style={{ width: `${w.usedPercent}%` }}
                                />
                              </div>
                            </div>
                          ))}
                        </div>

                        {isEditingRpm ? (
                          <form
                            onSubmit={(e) => handleSaveKeyRpm(e, acc.id)}
                            className="pt-2 border-t border-zinc-800/60 flex items-center gap-1.5"
                          >
                            <input
                              type="number"
                              min={0}
                              max={10000}
                              value={editKeyRpm}
                              onChange={(e) => setEditKeyRpm(e.target.value)}
                              placeholder="0 = unlimited"
                              className="w-24 bg-[#0e1015] border border-zinc-700 rounded px-2 py-1 text-xs font-mono text-zinc-200"
                            />
                            <span className="text-[11px] text-zinc-500">RPM</span>
                            <button
                              type="submit"
                              disabled={savingKeyRpm}
                              className="ml-auto text-[11px] px-2 py-1 rounded bg-sky-500 hover:bg-sky-400 text-zinc-950 font-semibold cursor-pointer"
                            >
                              {savingKeyRpm ? 'Saving…' : 'Save'}
                            </button>
                            <button
                              type="button"
                              onClick={() => setEditingKeyId(null)}
                              className="text-[11px] px-2 py-1 rounded bg-zinc-800 text-zinc-300 cursor-pointer"
                            >
                              Cancel
                            </button>
                          </form>
                        ) : (
                          <div className="pt-2 border-t border-zinc-800/60 flex items-center justify-between gap-2 text-[11px]">
                            <span className="text-zinc-400 truncate">
                              {acc.credits ? <span className="text-zinc-300 font-mono">{acc.credits}</span> : 'Active key'}
                            </span>
                            <div className="flex items-center gap-1.5 shrink-0">
                              <button
                                onClick={() => startEditKeyRpm(acc.id, acc.rpmLimit)}
                                className="px-2 py-0.5 rounded bg-zinc-800 hover:bg-zinc-700 text-zinc-200 cursor-pointer"
                              >
                                Set RPM
                              </button>
                              <button
                                onClick={() => handleResetKey(acc.id)}
                                className="px-2 py-0.5 rounded bg-zinc-800 hover:bg-zinc-700 text-zinc-300 cursor-pointer"
                                title="Reset key cooldown and AIMD pacer"
                              >
                                Reset
                              </button>
                            </div>
                          </div>
                        )}
                      </div>
                    );
                  })}
                </div>
              </div>

              {/* Providers List */}
              <div className="space-y-3">
                <div className="flex items-center justify-between">
                  <h2 className="text-xs font-semibold uppercase tracking-wider text-zinc-400">
                    Configured Routes ({state.providers.length})
                  </h2>
                  <div className="flex items-center gap-2">
                    <button
                      onClick={handleRunCooldownProbe}
                      disabled={refreshingQuota === 'cooldown-probe'}
                      className="text-xs px-3 py-1 rounded-lg bg-emerald-500/15 hover:bg-emerald-500/25 text-emerald-300 border border-emerald-500/30 flex items-center gap-1.5 cursor-pointer"
                    >
                      <Zap className="w-3.5 h-3.5" />
                      {refreshingQuota === 'cooldown-probe' ? 'Probing Cooldowns…' : 'Probe Cooldown Recovery'}
                    </button>
                    <button
                      onClick={handleRunCatalogWatch}
                      disabled={runningCatalogWatch}
                      className="text-xs px-3 py-1 rounded-lg bg-zinc-800 hover:bg-zinc-700 text-zinc-200 flex items-center gap-1.5 cursor-pointer"
                    >
                      <RefreshCw className={`w-3.5 h-3.5 ${runningCatalogWatch ? 'animate-spin' : ''}`} />
                      {runningCatalogWatch ? 'Scanning Catalogs…' : 'Run Catalog Watch'}
                    </button>
                  </div>
                </div>
                {state.catalogWatch && (
                  <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-3.5 space-y-2 text-xs">
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <span className="font-semibold text-zinc-200">
                        Catalog Watch ({state.catalogWatch.status}) · Checked {state.catalogWatch.totalProvidersChecked || 0} provider(s), {state.catalogWatch.totalModelsDiscovered || 0} model(s)
                      </span>
                      {state.catalogWatch.lastCheckAt && (
                        <span className="font-mono text-[11px] text-zinc-500">
                          Last check: {state.catalogWatch.lastCheckAt}
                        </span>
                      )}
                    </div>
                    {state.catalogWatch.suggestions && state.catalogWatch.suggestions.length > 0 && (
                      <div className="flex flex-wrap gap-1.5">
                        {state.catalogWatch.suggestions.slice(0, 6).map((s, idx) => (
                          <span
                            key={idx}
                            title={s.detail}
                            className="text-[11px] font-mono px-2 py-0.5 rounded bg-zinc-800/80 text-zinc-300"
                          >
                            {s.kind === 'unconfigured_route' ? `+ ${s.modelId}` : s.title}
                          </span>
                        ))}
                      </div>
                    )}
                  </div>
                )}
                <div className="grid grid-cols-1 md:grid-cols-2 gap-3">
                  {state.providers.map((p) => (
                    <div
                      key={p.id}
                      className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 space-y-3 flex flex-col justify-between"
                    >
                      <div className="space-y-2">
                        <div className="flex items-start justify-between gap-2">
                          <div>
                            <div className="flex items-center gap-2">
                              <span className="font-semibold text-sm text-zinc-100">{p.name}</span>
                              <span className="text-[11px] font-mono px-1.5 py-0.5 rounded bg-zinc-800 text-zinc-400">
                                {p.id}
                              </span>
                              <span className="text-[11px] px-1.5 py-0.5 rounded bg-zinc-800/60 text-zinc-400">
                                {p.routing}
                              </span>
                            </div>
                            <div className="text-xs font-mono text-zinc-500 mt-0.5">{p.baseUrl}</div>
                          </div>
                          {p.dailyBudget && (
                            <div className="text-right">
                              <div className="text-[10px] uppercase text-zinc-500">Daily budget (preview)</div>
                              <div className="text-sm font-mono font-semibold text-emerald-400">
                                {p.dailyBudget}
                              </div>
                            </div>
                          )}
                        </div>

                        
                        {p.windows && (
                          <div className="grid grid-cols-3 gap-2 pt-1">
                            {p.windows.map((w) => (
                              <div key={w.window} className="bg-[#0e1015] border border-zinc-800/80 rounded-lg p-2">
                                <div className="text-[10px] text-zinc-500 uppercase">{w.window} limit</div>
                                <div className="text-xs font-mono text-zinc-200 mt-0.5">
                                  {w.used.toFixed(1)} / {w.limit} (budget units, preview)
                                </div>
                                <div className="text-[10px] text-zinc-500">resets {w.resetsIn}</div>
                              </div>
                            ))}
                          </div>
                        )}

                        <div className="flex flex-wrap gap-1.5 pt-1">
                          {p.models.map((m) => (
                            <span
                              key={m}
                              className="text-[11px] font-mono px-2 py-0.5 rounded bg-zinc-800/80 text-zinc-300"
                            >
                              {p.id}/{m}
                            </span>
                          ))}
                        </div>
                      </div>

                      <div className="pt-2.5 border-t border-zinc-800/60 flex items-center justify-between gap-2 text-xs text-zinc-400">
                        <div className="flex items-center gap-2 flex-wrap">
                          {p.keys.map((k) => (
                            <span
                              key={k.name}
                              className={`text-[11px] font-mono px-2 py-0.5 rounded ${
                                k.off
                                  ? 'bg-zinc-900 text-zinc-600 line-through'
                                  : 'bg-zinc-800/70 text-zinc-300'
                              }`}
                            >
                              {k.name}: {k.maskedKey}
                            </span>
                          ))}
                          {p.circuitState && (
                            <span className="text-[11px] font-mono px-2 py-0.5 rounded bg-zinc-800/50 text-zinc-400">
                              {p.routeState || 'healthy'} / {p.circuitState}
                            </span>
                          )}
                        </div>
                        <div className="flex items-center gap-1.5 shrink-0">
                          <button
                            onClick={() => handleVerifyTools(p.id, p.models[0] || '', p.baseUrl)}
                            disabled={verifyingRoute === p.id}
                            className="text-[11px] px-2 py-1 rounded bg-sky-500/15 hover:bg-sky-500/25 text-sky-300 border border-sky-500/30 cursor-pointer"
                          >
                            {verifyingRoute === p.id ? 'Testing…' : 'Verify Tools'}
                          </button>
                          <button
                            onClick={() => handleToggleRoute(p.id, !p.keys[0]?.off)}
                            className="text-[11px] px-2 py-1 rounded bg-zinc-800 hover:bg-zinc-700 text-zinc-200 cursor-pointer"
                          >
                            {p.keys[0]?.off ? 'Enable' : 'Disable'}
                          </button>
                          <button
                            onClick={() => handleResetRoute(p.id)}
                            className="text-[11px] px-2 py-1 rounded bg-zinc-800 hover:bg-zinc-700 text-zinc-300 cursor-pointer"
                          >
                            Reset
                          </button>
                        </div>
                      </div>
                      {toolVerifyMsg[p.id] && (
                        <div className="text-[11px] font-mono px-2.5 py-1 rounded bg-[#0e1015] border border-zinc-800 text-sky-300">
                          {toolVerifyMsg[p.id]}
                        </div>
                      )}
                    </div>
                  ))}
                </div>
              </div>
            </div>
          )}

          {/* ==================== ROUTING VIEW ==================== */}
          {view === 'routing' && (
            <div className="space-y-6">
              <div className="flex items-center justify-between">
                <div>
                  <h1 className="text-base font-semibold text-zinc-100">Aliases &amp; Multi-Armed-Bandit Live Stage</h1>
                  <p className="text-xs text-zinc-400 mt-0.5">
                    Aliases coder / fast / reasoning / vision with ordered targets. Base position weights 4/3/2/1 multiplied by discounted Beta-Bernoulli quality and log-latency factors.
                  </p>
                </div>
                <div className="flex items-center gap-2">
                  <span
                    className={`text-xs font-mono px-2.5 py-1 rounded-lg border ${
                      state.adaptive?.mode === 'on'
                        ? 'bg-emerald-500/15 border-emerald-500/40 text-emerald-300'
                        : state.adaptive?.mode === 'shadow'
                        ? 'bg-amber-500/15 border-amber-500/40 text-amber-300'
                        : 'bg-zinc-800/80 border-zinc-700 text-zinc-400'
                    }`}
                  >
                    MAB: {(state.adaptive?.mode || 'off').toUpperCase()}
                  </span>
                  <button
                    onClick={() => setShowAddGroup(!showAddGroup)}
                    className="text-xs px-3 py-1.5 rounded-lg bg-sky-500 hover:bg-sky-400 text-zinc-950 font-semibold flex items-center gap-1.5 transition cursor-pointer"
                  >
                    <Plus className="w-3.5 h-3.5" />
                    New alias
                  </button>
                </div>
              </div>

              <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 flex flex-col sm:flex-row sm:items-center justify-between gap-3">
                <div className="space-y-1">
                  <div className="flex items-center gap-2 text-xs font-semibold text-zinc-100">
                    <Activity className="w-4 h-4 text-sky-400" />
                    <span>Multi-Armed-Bandit Adaptive Rotation Engine</span>
                    <span className="font-mono text-[11px] px-2 py-0.5 rounded bg-zinc-800 text-sky-300">
                      mode={state.adaptive?.mode || 'off'}
                    </span>
                    <span className="font-mono text-[11px] px-2 py-0.5 rounded bg-zinc-800 text-zinc-300">
                      learned arms={state.adaptive?.arms?.length || 0}
                    </span>
                  </div>
                  <p className="text-xs text-zinc-400">
                    {state.adaptive?.mode === 'on'
                      ? 'Active: dynamic weights (position × qualityMult × latencyMult, clamped to [0.3, 2.0] with 3% probing floor) are actively driving traffic allocation.'
                      : state.adaptive?.mode === 'shadow'
                      ? 'Shadow mode: Bandit learns from upstream outcomes and computes dynamic weights below, while live traffic stays on static 4/3/2/1 weights.'
                      : 'Off: Traffic uses static 4/3/2/1 position weights. Set SWITCHYARD_ADAPTIVE_ROTATION=shadow or on to enable Multi-Armed-Bandit learning.'}
                  </p>
                </div>
              </div>

              {showAddGroup && (
                <form
                  onSubmit={handleAddGroup}
                  className="bg-[#151821] border border-sky-500/40 rounded-xl p-4 space-y-3"
                >
                  <div className="grid grid-cols-1 md:grid-cols-3 gap-3">
                    <div>
                      <label className="block text-xs text-zinc-400 mb-1">Alias Name</label>
                      <input
                        value={newGroupName}
                        onChange={(e) => setNewGroupName(e.target.value)}
                        placeholder="coder / swarm / race"
                        className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs text-zinc-200"
                        required
                      />
                    </div>
                    <div>
                      <label className="block text-xs text-zinc-400 mb-1">Execution Mode</label>
                      <select
                        value={newGroupMode}
                        onChange={(e) => setNewGroupMode(e.target.value as AliasMode)}
                        className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs text-zinc-200"
                      >
                        <option value="single">single (weighted rotation &amp; failover)</option>
                        <option value="swarm">swarm (parallel fan-out + aggregator synthesis)</option>
                        <option value="race">race (hedged fan-out, first valid wins)</option>
                      </select>
                    </div>
                    <div>
                      <label className="block text-xs text-zinc-400 mb-1">Target Models (comma-separated)</label>
                      <input
                        value={newGroupMembers}
                        onChange={(e) => setNewGroupMembers(e.target.value)}
                        className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs font-mono text-zinc-200"
                        required
                      />
                    </div>
                  </div>
                  {newGroupMode !== 'single' && (
                    <div className="grid grid-cols-1 md:grid-cols-3 gap-3 pt-1">
                      <div>
                        <label className="block text-xs text-zinc-400 mb-1">
                          {newGroupMode === 'swarm'
                            ? 'Aggregator Models (required, comma-separated)'
                            : 'Fallback Aggregator Models (optional)'}
                        </label>
                        <input
                          value={newGroupAggregators}
                          onChange={(e) => setNewGroupAggregators(e.target.value)}
                          placeholder="e.g. xing-sonnet, deepseek-v3"
                          className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs font-mono text-zinc-200"
                          required={newGroupMode === 'swarm'}
                        />
                      </div>
                      <div>
                        <label className="block text-xs text-zinc-400 mb-1">Max Proposers (1–10)</label>
                        <input
                          type="number"
                          min={1}
                          max={10}
                          value={newGroupMaxProposers}
                          onChange={(e) => setNewGroupMaxProposers(e.target.value)}
                          className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs font-mono text-zinc-200"
                        />
                      </div>
                      {newGroupMode === 'race' && (
                        <div>
                          <label className="block text-xs text-zinc-400 mb-1">Race Hedge Delay ms (0–15000)</label>
                          <input
                            type="number"
                            min={0}
                            max={15000}
                            step={50}
                            value={newGroupHedgeDelayMs}
                            onChange={(e) => setNewGroupHedgeDelayMs(e.target.value)}
                            className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs font-mono text-zinc-200"
                          />
                        </div>
                      )}
                    </div>
                  )}
                  <div>
                    <label className="block text-xs text-zinc-400 mb-1">
                      Default Reasoning Effort (curbs overthinking unless client overrides)
                    </label>
                    <select
                      value={newGroupReasoningEffort}
                      onChange={(e) => setNewGroupReasoningEffort(e.target.value)}
                      className="w-full md:w-64 bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs font-mono text-zinc-200"
                    >
                      <option value="">Inherit / Unset (model default)</option>
                      <option value="none">none (disable thinking)</option>
                      <option value="minimal">minimal</option>
                      <option value="low">low (recommended for coder)</option>
                      <option value="medium">medium</option>
                      <option value="high">high (deep reasoning)</option>
                    </select>
                  </div>
                  <div className="flex justify-end gap-2">
                    <button
                      type="button"
                      onClick={() => setShowAddGroup(false)}
                      className="text-xs px-3 py-1.5 rounded-lg bg-zinc-800 text-zinc-300 cursor-pointer"
                    >
                      Cancel
                    </button>
                    <button
                      type="submit"
                      className="text-xs px-4 py-1.5 rounded-lg bg-sky-500 text-zinc-950 font-semibold cursor-pointer"
                    >
                      Create Alias
                    </button>
                  </div>
                </form>
              )}

              {/* Routing Groups Cards */}
              <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
                {state.groups.map((g) => {
                  const aliasMode = g.mode || 'single';
                  const isEditing = !!g.aliasId && editingAliasId === g.aliasId;
                  return (
                  <div
                    key={g.id}
                    className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 space-y-3"
                  >
                    <div className="flex items-center justify-between gap-2">
                      <div className="flex items-center gap-2 min-w-0">
                        <span className="font-semibold text-sm text-zinc-100 truncate">{g.name}</span>
                        <span className="text-xs font-mono text-sky-300 bg-sky-500/10 border border-sky-500/30 px-2 py-0.5 rounded shrink-0">
                          {g.id}
                        </span>
                      </div>
                      <div className="flex items-center gap-1.5 shrink-0">
                        <span
                          className={`text-xs px-2 py-0.5 rounded font-mono border ${
                            aliasMode === 'swarm'
                              ? 'bg-indigo-500/15 border-indigo-500/40 text-indigo-300'
                              : aliasMode === 'race'
                              ? 'bg-amber-500/15 border-amber-500/40 text-amber-300'
                              : 'bg-zinc-800 border-zinc-700 text-zinc-300'
                          }`}
                        >
                          mode: {aliasMode}
                        </span>
                        {g.reasoningEffort && (
                          <span className="text-xs px-2 py-0.5 rounded font-mono border bg-emerald-500/15 border-emerald-500/40 text-emerald-300">
                            effort: {g.reasoningEffort}
                          </span>
                        )}
                        {g.aliasId && (
                          <button
                            onClick={() => (isEditing ? setEditingAliasId(null) : startEditAlias(g))}
                            className="text-[11px] px-2 py-0.5 rounded bg-zinc-800 hover:bg-zinc-700 text-zinc-200 cursor-pointer"
                          >
                            {isEditing ? 'Close' : 'Edit'}
                          </button>
                        )}
                      </div>
                    </div>

                    {isEditing && g.aliasId && (
                      <form
                        onSubmit={(e) => handleSaveAlias(e, g.aliasId!)}
                        className="bg-[#0e1015] border border-sky-500/40 rounded-lg p-3 space-y-2.5 text-xs"
                      >
                        <div className="grid grid-cols-1 sm:grid-cols-2 gap-2.5">
                          <div>
                            <label className="block text-[11px] text-zinc-400 mb-1">Mode</label>
                            <select
                              value={editAliasMode}
                              onChange={(e) => setEditAliasMode(e.target.value as AliasMode)}
                              className="w-full bg-[#13161d] border border-zinc-700 rounded px-2 py-1 text-xs text-zinc-200"
                            >
                              <option value="single">single</option>
                              <option value="swarm">swarm</option>
                              <option value="race">race</option>
                            </select>
                          </div>
                          <div>
                            <label className="block text-[11px] text-zinc-400 mb-1">Max Proposers (1–10)</label>
                            <input
                              type="number"
                              min={1}
                              max={10}
                              value={editAliasMaxProposers}
                              onChange={(e) => setEditAliasMaxProposers(e.target.value)}
                              className="w-full bg-[#13161d] border border-zinc-700 rounded px-2 py-1 text-xs font-mono text-zinc-200"
                            />
                          </div>
                        </div>
                        <div>
                          <label className="block text-[11px] text-zinc-400 mb-1">Default Reasoning Effort</label>
                          <select
                            value={editAliasReasoningEffort}
                            onChange={(e) => setEditAliasReasoningEffort(e.target.value)}
                            className="w-full bg-[#13161d] border border-zinc-700 rounded px-2 py-1 text-xs font-mono text-zinc-200"
                          >
                            <option value="">Inherit / Unset</option>
                            <option value="none">none</option>
                            <option value="minimal">minimal</option>
                            <option value="low">low</option>
                            <option value="medium">medium</option>
                            <option value="high">high</option>
                          </select>
                        </div>
                        <div>
                          <label className="block text-[11px] text-zinc-400 mb-1">Target Models (comma-separated)</label>
                          <input
                            value={editAliasTargets}
                            onChange={(e) => setEditAliasTargets(e.target.value)}
                            className="w-full bg-[#13161d] border border-zinc-700 rounded px-2 py-1 text-xs font-mono text-zinc-200"
                            required
                          />
                        </div>
                        {editAliasMode !== 'single' && (
                          <div className="grid grid-cols-1 sm:grid-cols-2 gap-2.5">
                            <div>
                              <label className="block text-[11px] text-zinc-400 mb-1">
                                {editAliasMode === 'swarm' ? 'Aggregator Models (required)' : 'Fallback Aggregators (optional)'}
                              </label>
                              <input
                                value={editAliasAggregators}
                                onChange={(e) => setEditAliasAggregators(e.target.value)}
                                className="w-full bg-[#13161d] border border-zinc-700 rounded px-2 py-1 text-xs font-mono text-zinc-200"
                                required={editAliasMode === 'swarm'}
                              />
                            </div>
                            {editAliasMode === 'race' && (
                              <div>
                                <label className="block text-[11px] text-zinc-400 mb-1">Hedge Delay ms (0–15000)</label>
                                <input
                                  type="number"
                                  min={0}
                                  max={15000}
                                  step={50}
                                  value={editAliasHedgeDelayMs}
                                  onChange={(e) => setEditAliasHedgeDelayMs(e.target.value)}
                                  className="w-full bg-[#13161d] border border-zinc-700 rounded px-2 py-1 text-xs font-mono text-zinc-200"
                                />
                              </div>
                            )}
                          </div>
                        )}
                        <div className="flex justify-end gap-2 pt-1">
                          <button
                            type="button"
                            onClick={() => setEditingAliasId(null)}
                            className="px-2.5 py-1 rounded bg-zinc-800 text-zinc-300 cursor-pointer"
                          >
                            Cancel
                          </button>
                          <button
                            type="submit"
                            disabled={savingAlias}
                            className="px-3 py-1 rounded bg-sky-500 hover:bg-sky-400 text-zinc-950 font-semibold cursor-pointer"
                          >
                            {savingAlias ? 'Saving…' : 'Save Alias'}
                          </button>
                        </div>
                      </form>
                    )}

                    {aliasMode !== 'single' && (
                      <div className="flex flex-wrap items-center gap-2 text-[11px] font-mono bg-[#0e1015] border border-zinc-800/80 rounded-lg px-2.5 py-1.5 text-zinc-300">
                        <span>maxProposers={g.swarmMaxProposers ?? 4}</span>
                        {aliasMode === 'race' && <span>· hedgeDelay={g.raceHedgeDelayMs ?? 0}ms</span>}
                        {g.aggregatorModels && g.aggregatorModels.length > 0 && (
                          <span className="text-indigo-300">
                            · {aliasMode === 'swarm' ? 'aggregators' : 'fallback'}: {g.aggregatorModels.join(', ')}
                          </span>
                        )}
                      </div>
                    )}

                    <div className="space-y-1.5">
                      <div className="text-[11px] text-zinc-500 uppercase tracking-wider">Failover Sequence</div>
                      <div className="flex items-center flex-wrap gap-1.5">
                        {g.members.map((m, idx) => (
                          <React.Fragment key={m}>
                            <span className="text-xs font-mono px-2.5 py-1 rounded-lg bg-[#0e1015] border border-zinc-800 text-zinc-200">
                              {idx + 1}. {m}
                            </span>
                            {idx < g.members.length - 1 && <ArrowRight className="w-3.5 h-3.5 text-zinc-600" />}
                          </React.Fragment>
                        ))}
                      </div>
                    </div>

                    {g.adaptiveWeights && g.adaptiveWeights.length > 0 && (
                      <div className="pt-2.5 border-t border-zinc-800/60 space-y-2">
                        <div className="flex items-center justify-between text-[11px] text-zinc-400">
                          <span className="uppercase tracking-wider font-semibold">
                            MAB Dynamic Weights ({state.adaptive?.mode === 'on' ? 'Live Active' : state.adaptive?.mode === 'shadow' ? 'Shadow Computed' : 'Static Baseline'})
                          </span>
                          <span className="font-mono text-zinc-500">pos × mult = dynW (share)</span>
                        </div>
                        <div className="space-y-1.5">
                          {g.adaptiveWeights.map((w) => {
                            const staticPct = Math.round((w.staticShare || 0) * 100);
                            const adaptivePct = Math.round((w.adaptiveShare || 0) * 100);
                            const effPct = Math.round((w.effectiveShare || 0) * 100);
                            return (
                              <div
                                key={w.routeId}
                                className="bg-[#0e1015] border border-zinc-800/80 rounded-lg p-2.5 space-y-1.5 text-xs"
                              >
                                <div className="flex items-center justify-between gap-2">
                                  <div className="flex items-center gap-2 min-w-0">
                                    <span className="font-mono text-zinc-200 truncate">{w.modelId}</span>
                                    {w.privateOnly && (
                                      <span className="text-[10px] font-mono px-1.5 py-0.5 rounded bg-zinc-800 text-amber-300">
                                        frozen/private
                                      </span>
                                    )}
                                  </div>
                                  <div className="font-mono text-[11px] text-zinc-300 shrink-0">
                                    pos {w.positionWeight.toFixed(1)} × {w.multiplier.toFixed(2)} ={' '}
                                    <span className="text-sky-300 font-semibold">{w.dynamicWeight.toFixed(2)}</span>{' '}
                                    <span className="text-emerald-400">({adaptivePct}% vs {staticPct}% static)</span>
                                  </div>
                                </div>
                                <div className="w-full h-1.5 bg-zinc-900 rounded-full overflow-hidden flex">
                                  <div
                                    className="bg-sky-500 h-full transition-all"
                                    style={{ width: `${Math.min(100, Math.max(3, effPct))}%` }}
                                  />
                                </div>
                                <div className="flex items-center justify-between text-[11px] font-mono text-zinc-500">
                                  <span>
                                    quality={(w.quality * 100).toFixed(1)}% (opt {(w.optimistic * 100).toFixed(1)}%)
                                  </span>
                                  <span>
                                    qMult={w.qualityMult.toFixed(2)} · latMult={w.latencyMult.toFixed(2)}
                                  </span>
                                </div>
                              </div>
                            );
                          })}
                        </div>
                      </div>
                    )}

                    {g.rules.length > 0 && (
                      <div className="pt-2 border-t border-zinc-800/60 space-y-1">
                        <div className="text-[11px] text-zinc-500">Pool Health &amp; Verification</div>
                        {g.rules.map((r, i) => (
                          <div key={i} className="text-xs text-zinc-400 flex items-center gap-1.5">
                            <Sparkles className="w-3.5 h-3.5 text-amber-400 shrink-0" />
                            <span>
                              Alias <span className="text-zinc-200">{r.intent || r.agents?.join(', ')}</span> →{' '}
                              <code className="text-sky-300 font-mono">{r.use}</code>
                            </span>
                          </div>
                        ))}
                      </div>
                    )}
                  </div>
                  );
                })}
              </div>

              {/* Recent Routed Decisions */}
              <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 space-y-3">
                <h2 className="text-xs font-semibold uppercase tracking-wider text-zinc-400">
                  Recent Gateway Routing Decisions
                </h2>
                <div className="space-y-2">
                  {state.usage.slice(0, 6).map((u) => (
                    <div
                      key={u.route_id}
                      className="flex flex-col sm:flex-row sm:items-center justify-between gap-2 px-3 py-2 rounded-lg bg-[#0e1015] border border-zinc-800/70 text-xs"
                    >
                      <div className="flex items-center gap-2 flex-wrap">
                        <span
                          className={`w-2 h-2 rounded-full ${
                            u.status === 200 ? 'bg-emerald-400' : 'bg-amber-400'
                          }`}
                        />
                        <span className="font-semibold text-zinc-200">{u.agent}</span>
                        <span className="text-zinc-500">asked</span>
                        <code className="font-mono text-sky-300">{u.req}</code>
                        <ArrowRight className="w-3.5 h-3.5 text-zinc-600" />
                        <code className="font-mono text-emerald-300">
                          {u.provider}/{u.served}
                        </code>
                        {u.providerAccount && (
                          <span className="text-[11px] text-zinc-400 font-mono">({u.providerAccount})</span>
                        )}
                        {u.providerKeyName && (
                          <span className="text-[11px] text-zinc-400 font-mono">[key: {u.providerKeyName}]</span>
                        )}
                      </div>
                      <div className="flex items-center gap-3 text-zinc-400 font-mono text-[11px]">
                        <span>{u.ep}</span>
                        {u.tps > 0 && <span>{u.tps.toFixed(1)} tok/s</span>}
                        <span className={u.status === 200 ? 'text-emerald-400' : 'text-amber-400'}>
                          HTTP {u.status}
                        </span>
                      </div>
                    </div>
                  ))}
                </div>
              </div>
            </div>
          )}

          {/* ==================== GATEWAY VIEW ==================== */}
          {view === 'gateway' && (
            <div className="space-y-6">
              <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 space-y-3">
                <div className="flex items-center justify-between">
                  <div>
                    <h1 className="text-base font-semibold text-zinc-100">
                      Railways Playground (preview) ({state.gatewayUrl})
                    </h1>
                    <p className="text-xs text-zinc-400 mt-0.5">
                      OpenAI Chat only: POST /v1/chat/completions. Railways does not implement /v1/messages or /v1/responses. Privacy is routing only (currently OFF on the real gateway); content is forwarded verbatim there.
                    </p>
                  </div>
                  <button
                    onClick={() =>
                      copyText(
                        'export OPENAI_BASE_URL=' + state.gatewayUrl + '/v1 OPENAI_API_KEY=<redacted>',
                        'env-export'
                      )
                    }
                    className="text-xs px-3 py-1.5 rounded-lg bg-zinc-800 hover:bg-zinc-700 text-zinc-200 flex items-center gap-1.5 cursor-pointer shrink-0"
                  >
                    {copiedText === 'env-export' ? (
                      <>
                        <Check className="w-3.5 h-3.5 text-emerald-400" /> Copied env exports
                      </>
                    ) : (
                      <>
                        <Copy className="w-3.5 h-3.5" /> Copy shell exports
                      </>
                    )}
                  </button>
                </div>

                <pre className="bg-[#0b0d12] border border-zinc-800/80 rounded-lg p-3 text-xs font-mono text-zinc-300 overflow-x-auto">
                  {'export OPENAI_BASE_URL=' + state.gatewayUrl + '/v1     OPENAI_API_KEY=<redacted>'}
                </pre>
              </div>

              {/* Interactive Gateway Turn Simulator */}
              <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-5 space-y-4">
                <div className="flex items-center justify-between">
                  <div>
                    <h2 className="text-sm font-semibold text-zinc-100 flex items-center gap-2">
                      <Zap className="w-4 h-4 text-sky-400" />
                      Interactive Gateway Turn (preview)
                    </h2>
                    <p className="text-xs text-zinc-400 mt-0.5">
                      Send a preview HTTP POST to <code className="text-sky-300">{gwEndpoint}</code> on this preview server to test alias routing. Masking below is a local preview only, not Railways server privacy.
                    </p>
                  </div>
                </div>

                <form onSubmit={sendGatewayTest} className="space-y-3">
                  <div className="grid grid-cols-1 md:grid-cols-3 gap-3">
                    <div>
                      <label className="block text-xs text-zinc-400 mb-1">Calling Agent</label>
                      <select
                        value={gwAgent}
                        onChange={(e) => setGwAgent(e.target.value)}
                        className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs text-zinc-200"
                      >
                        {state.agents.map((a) => (
                          <option key={a.id} value={a.id}>
                            {a.name} ({a.id})
                          </option>
                        ))}
                      </select>
                    </div>
                    <div>
                      <label className="block text-xs text-zinc-400 mb-1">Gateway Endpoint</label>
                      <select
                        value={gwEndpoint}
                        onChange={(e) => setGwEndpoint(e.target.value as any)}
                        className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs font-mono text-zinc-200"
                      >
                        <option value="/v1/chat/completions">POST /v1/chat/completions (OpenAI Chat)</option>
                      </select>
                    </div>
                    <div>
                      <label className="block text-xs text-zinc-400 mb-1">Requested Alias or ModelId</label>
                      <select
                        value={gwModel}
                        onChange={(e) => setGwModel(e.target.value)}
                        className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs font-mono text-sky-300"
                      >
                        {allModelSpecs.map((m) => (
                          <option key={m.spec} value={m.spec}>
                            {m.spec}
                          </option>
                        ))}
                      </select>
                    </div>
                  </div>

                  <div>
                    <label className="block text-xs text-zinc-400 mb-1">
                      Agent Prompt (preview: placeholder masking below is local only, not Railways server behaviour)
                    </label>
                    <textarea
                      rows={2}
                      value={gwPrompt}
                      onChange={(e) => setGwPrompt(e.target.value)}
                      className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg p-3 text-xs font-mono text-zinc-200 focus:outline-none focus:border-sky-500"
                    />
                  </div>

                  <div className="flex justify-end">
                    <button
                      type="submit"
                      disabled={gwLoading}
                      className="text-xs px-4 py-2 rounded-lg bg-sky-500 hover:bg-sky-400 text-zinc-950 font-semibold flex items-center gap-1.5 cursor-pointer"
                    >
                      <Play className="w-3.5 h-3.5" />
                      {gwLoading ? 'Routing through gateway…' : 'Send Request Through Gateway'}
                    </button>
                  </div>
                </form>

                {gwResult && (
                  <div className="mt-4 pt-4 border-t border-zinc-800 space-y-3">
                    <div className="flex flex-wrap items-center justify-between gap-2 text-xs">
                      <span className="text-emerald-400 font-medium">
                        ● Routed to <code className="font-mono">{gwResult.model}</code> — {gwResult.routingNote}
                      </span>
                      <span className="text-zinc-400">
                        {gwResult.detections.length} secret(s) masked in this local preview only (real Railways forwards verbatim; privacy is routing only, currently OFF)
                      </span>
                    </div>
                    <div className="grid grid-cols-1 md:grid-cols-2 gap-3">
                      <div className="bg-[#0b0d12] border border-zinc-800 rounded-lg p-3 space-y-1">
                        <div className="text-[11px] font-semibold uppercase text-amber-400">
                          What this preview shows as masked (local preview only)
                        </div>
                        <div className="text-xs font-mono text-zinc-300 break-all">
                          {gwResult.maskedPromptSentToVendor}
                        </div>
                      </div>
                      <div className="bg-[#0b0d12] border border-zinc-800 rounded-lg p-3 space-y-1">
                        <div className="text-[11px] font-semibold uppercase text-emerald-400">
                          What Local Agent Received Back (Restored)
                        </div>
                        <div className="text-xs font-mono text-zinc-300 break-all">
                          {gwResult.unmaskedReplyToAgent}
                        </div>
                      </div>
                    </div>
                  </div>
                )}
              </div>
            </div>
          )}

          {/* ==================== USAGE VIEW ==================== */}
          {view === 'usage' && (
            <div className="space-y-6">
              <div className="flex flex-col sm:flex-row sm:items-center justify-between gap-3">
                <div>
                  <h1 className="text-base font-semibold text-zinc-100">Audit, Quotas &amp; Masking Preview</h1>
                  <p className="text-xs text-zinc-400 mt-0.5">
                    Preview audit ledger: billed tokens are upstream usage, not money. Cache read is always 0 — Railways has no prompt caching. The real gateway audit keeps only the latest 200 rows.
                  </p>
                </div>
                <div className="flex bg-[#14171f] border border-zinc-800 rounded-lg p-1 self-start">
                  {(
                    [
                      ['allowances', 'Allowances & Quotas'],
                      ['ledger', 'Request Ledger'],
                      ['masking', `Masking preview (${state.masking.total7d.toLocaleString()})`],
                    ] as const
                  ).map(([id, label]) => (
                    <button
                      key={id}
                      onClick={() => setUsageTab(id)}
                      className={`text-xs px-3 py-1 rounded-md font-medium transition cursor-pointer ${
                        usageTab === id ? 'bg-sky-500 text-zinc-950' : 'text-zinc-400 hover:text-zinc-200'
                      }`}
                    >
                      {label}
                    </button>
                  ))}
                </div>
              </div>

              {/* KPI Summary Row */}
              <div className="grid grid-cols-2 md:grid-cols-4 gap-3">
                <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4">
                  <div className="text-[11px] uppercase tracking-wider text-zinc-500">All-Time Requests</div>
                  <div className="text-xl font-semibold text-zinc-100 mt-1 font-mono">
                    {(state.costSummary?.total_requests ?? state.usage.length).toLocaleString()}
                  </div>
                  <div className="text-[11px] text-emerald-400 mt-0.5">Live audit &amp; history ledger</div>
                </div>
                <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4">
                  <div className="text-[11px] uppercase tracking-wider text-zinc-500">Market-Ref Saved (All-Time)</div>
                  <div className="text-xl font-semibold text-emerald-400 mt-1 font-mono">
                    ${(state.costSummary?.total_cost_usd ?? 0).toFixed(2)}
                  </div>
                  <div className="text-[11px] text-zinc-400 mt-0.5">
                    {state.costSummary?.note || 'LiteLLM market reference value'}
                  </div>
                </div>
                <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4">
                  <div className="text-[11px] uppercase tracking-wider text-zinc-500">All-Time Billed Tokens</div>
                  <div className="text-xl font-semibold text-sky-400 mt-1 font-mono">
                    {(state.costSummary?.total_tokens ?? state.usage.reduce((acc, u) => acc + (u.billedTokens || 0), 0)).toLocaleString()}
                  </div>
                  <div className="text-[11px] text-zinc-400 mt-0.5">Upstream usage tokens</div>
                </div>
                <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 flex flex-col justify-between">
                  <div>
                    <div className="text-[11px] uppercase tracking-wider text-zinc-500">Diagnostics &amp; Ledger</div>
                    <div className="text-sm font-semibold text-zinc-200 mt-1 font-mono">
                      {state.diagnostics?.cleanupChecklist?.length || 0} cleanup item(s)
                    </div>
                  </div>
                  <div className="flex items-center gap-2 mt-2">
                    <button
                      onClick={handleClearAuditLogs}
                      className="text-[11px] px-2.5 py-1 rounded bg-rose-500/15 hover:bg-rose-500/25 text-rose-300 border border-rose-500/30 cursor-pointer"
                    >
                      Clear Audit Logs
                    </button>
                    {(state.diagnostics?.cleanupChecklist?.length || 0) > 0 && (
                      <button
                        onClick={handleCleanupOrphans}
                        className="text-[11px] px-2.5 py-1 rounded bg-amber-500/15 hover:bg-amber-500/25 text-amber-300 border border-amber-500/30 cursor-pointer"
                      >
                        Clean Orphans
                      </button>
                    )}
                  </div>
                </div>
              </div>

              {state.quotaForecasts && state.quotaForecasts.length > 0 && (
                <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 space-y-2.5">
                  <div className="flex items-center justify-between">
                    <span className="text-xs font-semibold uppercase tracking-wider text-zinc-400">
                      Real-Time Quota Exhaustion Forecast (x-ratelimit headers + 10m consumption rate)
                    </span>
                    <span className="text-[11px] font-mono text-zinc-500">
                      Low-balance threshold: &lt;10% or &lt;20 req
                    </span>
                  </div>
                  <div className="grid grid-cols-1 md:grid-cols-3 gap-2.5">
                    {state.quotaForecasts.map((qf) => (
                      <div
                        key={qf.keyId}
                        className={`rounded-lg p-3 border text-xs space-y-1 ${
                          qf.lowBalance
                            ? 'bg-rose-950/30 border-rose-800/70 text-rose-200'
                            : 'bg-[#0e1015] border-zinc-800/80 text-zinc-300'
                        }`}
                      >
                        <div className="flex items-center justify-between font-semibold">
                          <span>{qf.providerName}</span>
                          <span className="font-mono text-[11px] px-1.5 py-0.5 rounded bg-zinc-800 text-zinc-300">
                            {qf.source} · {qf.metric}
                          </span>
                        </div>
                        <div className="font-mono text-[11px] text-zinc-400">
                          {qf.remaining != null && qf.limit != null
                            ? `Remaining: ${qf.remaining.toLocaleString()} / ${qf.limit.toLocaleString()} (${qf.remainingPct ?? 100}%)`
                            : `Used today: ${(qf.used ?? 0).toLocaleString()}`}
                        </div>
                        <div className="font-mono text-[11px] text-sky-300">
                          {qf.ratePerMin != null ? `Rate: ${qf.ratePerMin}/min` : 'Rate: idle (<3 req / 10m)'}
                          {qf.estimatedExhaustionAt ? ` · Exhausts ~${qf.estimatedExhaustionAt.slice(11, 19)} UTC` : ''}
                        </div>
                      </div>
                    ))}
                  </div>
                </div>
              )}

              {usageTab === 'allowances' && (
                <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
                  {state.accounts.map((acc) => (
                    <div
                      key={acc.id}
                      className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 space-y-3"
                    >
                      <div className="flex items-center justify-between">
                        <div>
                          <div className="text-sm font-semibold text-zinc-100">{acc.user}</div>
                          <div className="text-xs text-zinc-400">
                            {acc.provider} · {acc.plan}
                          </div>
                        </div>
                        <button
                          onClick={() => refreshQuota(acc.id)}
                          className="p-1.5 rounded-lg bg-zinc-800/80 hover:bg-zinc-700 text-zinc-300 cursor-pointer"
                          title="Refresh this card"
                        >
                          <RefreshCw
                            className={`w-3.5 h-3.5 ${refreshingQuota === acc.id ? 'animate-spin' : ''}`}
                          />
                        </button>
                      </div>
                      {acc.windows.map((w) => (
                        <div key={w.label} className="space-y-1">
                          <div className="flex justify-between text-xs">
                            <span className="text-zinc-400">{w.label}</span>
                            <span className="font-mono text-zinc-200">
                              {100 - w.usedPercent}% left · resets {w.resetsIn}
                            </span>
                          </div>
                          <div className="h-2 rounded-full bg-zinc-800 overflow-hidden">
                            <div
                              className={`h-full rounded-full ${
                                w.usedPercent > 85 ? 'bg-amber-400' : 'bg-sky-400'
                              }`}
                              style={{ width: `${w.usedPercent}%` }}
                            />
                          </div>
                        </div>
                      ))}
                    </div>
                  ))}
                </div>
              )}

              {usageTab === 'ledger' && (
                <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl overflow-hidden">
                  <table className="w-full text-left border-collapse text-xs">
                    <thead>
                      <tr className="border-b border-zinc-800 text-zinc-400 bg-[#101218]">
                        <th className="py-2.5 px-4">Agent</th>
                        <th className="py-2.5 px-4">Routed Model</th>
                        <th className="py-2.5 px-4">Tokens (In / Out / Billed)</th>
                        <th className="py-2.5 px-4">Speed &amp; TTFT</th>
                        <th className="py-2.5 px-4">Billed tokens</th>
                        <th className="py-2.5 px-4">Status</th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-zinc-800/60 font-mono">
                      {state.usage.map((u) => (
                        <tr key={u.route_id} className="hover:bg-zinc-800/25">
                          <td className="py-2.5 px-4 font-sans font-medium text-zinc-200">{u.agent}</td>
                          <td className="py-2.5 px-4 text-sky-300">
                            {u.provider}/{u.served}
                            {u.swarmGroupId ? (
                              <span
                                title={`Fan-out group: ${u.swarmGroupId}`}
                                className="ml-2 text-[10px] px-1.5 py-0.5 rounded bg-amber-500/15 text-amber-300 border border-amber-500/30"
                              >
                                fan-out
                              </span>
                            ) : null}
                            {u.maskedCount ? (
                              <span className="ml-2 text-[10px] px-1.5 py-0.5 rounded bg-indigo-500/20 text-indigo-300">
                                {u.maskedCount} masked
                              </span>
                            ) : null}
                          </td>
                          <td className="py-2.5 px-4 text-zinc-300">
                            {u.in.toLocaleString()} / {u.out.toLocaleString()}{' '}
                            <span className="text-zinc-500">({u.ms}ms total)</span>
                          </td>
                          <td className="py-2.5 px-4 text-zinc-300">
                            {u.tps > 0 || u.ttft_ms > 0
                              ? `${u.tps > 0 ? `${u.tps.toFixed(1)} tok/s` : '—'} · ${u.ttft_ms > 0 ? `TTFT ${u.ttft_ms}ms` : 'non-stream'}`
                              : '—'}
                          </td>
                          <td className="py-2.5 px-4 text-emerald-400">{(u.billedTokens ?? u.in + u.out).toLocaleString()} tokens</td>
                          <td className="py-2.5 px-4">
                            <span
                              className={`px-1.5 py-0.5 rounded text-[11px] ${
                                u.status === 200
                                  ? 'bg-emerald-500/15 text-emerald-300'
                                  : 'bg-amber-500/15 text-amber-300'
                              }`}
                            >
                              {u.status}
                            </span>
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}

              {usageTab === 'masking' && (
                <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 space-y-4">
                  <div className="flex flex-wrap gap-2">
                    {Object.entries(state.masking.byKind).map(([kind, count]) => (
                      <div
                        key={kind}
                        className="px-3 py-2 rounded-lg bg-[#0e1015] border border-zinc-800 flex items-center gap-2 text-xs"
                      >
                        <ShieldCheck className="w-3.5 h-3.5 text-indigo-400" />
                        <span className="font-mono text-zinc-300">{kind}</span>
                        <span className="font-mono font-semibold text-indigo-300">{count}</span>
                      </div>
                    ))}
                  </div>
                  <div className="space-y-2">
                    {state.masking.records.map((rec) => (
                      <div
                        key={rec.id}
                        className="flex items-center justify-between px-3 py-2 rounded-lg bg-[#0e1015] border border-zinc-800/70 text-xs font-mono"
                      >
                        <div className="flex items-center gap-3">
                          <span className="text-indigo-300">{rec.kind}</span>
                          <span className="text-zinc-500">
                            {rec.agent} → {rec.provider}
                          </span>
                          <span className="text-zinc-400">
                            {rec.previewPrefix} ({rec.length} chars)
                          </span>
                        </div>
                        <div className="flex items-center gap-3">
                          <span className="text-amber-300">{rec.placeholder}</span>
                          <span className="text-zinc-500 font-sans">{rec.timestamp}</span>
                        </div>
                      </div>
                    ))}
                  </div>
                </div>
              )}
            </div>
          )}

          {/* ==================== SESSIONS VIEW ==================== */}
          {view === 'sessions' && (
            <div className="space-y-6">
              <div>
                <h1 className="text-base font-semibold text-zinc-100">Recent requests (audit preview)</h1>
                <p className="text-xs text-zinc-400 mt-0.5">
                  Latest preview audit rows. Railways audit session_key is per-request unique; there is no conversation session grouping. The copy button below copies the request id, not a resume command.
                </p>
              </div>

              <div className="space-y-2.5">
                {state.sessions.map((s) => {
                  const resumeCmd = s.id;
                  return (
                    <div
                      key={s.id}
                      className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 flex flex-col sm:flex-row sm:items-center justify-between gap-3"
                    >
                      <div className="space-y-1">
                        <div className="flex items-center gap-2">
                          <span className="text-xs font-mono px-2 py-0.5 rounded bg-zinc-800 text-sky-300">
                            {s.agent}
                          </span>
                          <span className="font-medium text-sm text-zinc-100">{s.title}</span>
                        </div>
                        <div className="flex items-center gap-3 text-xs text-zinc-400 font-mono">
                          <span>{s.cwd}</span>
                          <span>·</span>
                          <span>{s.model}</span>
                          <span>·</span>
                          <span>{s.turns} turns</span>
                          <span>·</span>
                          <span>{(s.tokens / 1000).toFixed(1)}k tokens</span>
                          <span>·</span>
                          <span>{s.updatedAt}</span>
                        </div>
                      </div>
                      <button
                        onClick={() => copyText(resumeCmd, s.id)}
                        className="text-xs px-3 py-1.5 rounded-lg bg-zinc-800 hover:bg-zinc-700 text-zinc-200 font-mono flex items-center gap-1.5 shrink-0 cursor-pointer"
                      >
                        {copiedText === s.id ? (
                          <>
                            <Check className="w-3.5 h-3.5 text-emerald-400" /> Copied request id
                          </>
                        ) : (
                          <>
                            <Terminal className="w-3.5 h-3.5" /> Copy request id
                          </>
                        )}
                      </button>
                    </div>
                  );
                })}
              </div>
            </div>
          )}

          {/* ==================== MCP GATEWAY VIEW ==================== */}
          {view === 'mcp' && (() => {
            const mcpServers = state.mcpServers || [];
            const mcpEndpoint = `${state.gatewayUrl.replace(/\/+$/, '')}/mcp`;
            const totalCachedTools = mcpServers.reduce((acc, s) => acc + (s.enabled ? s.cachedToolCount || 0 : 0), 0);
            const enabledCount = mcpServers.filter((s) => s.enabled).length;
            const clientSnippet = JSON.stringify(
              {
                mcpServers: {
                  switchyard: {
                    type: 'streamable-http',
                    url: mcpEndpoint,
                    headers: {
                      Authorization: 'Bearer sk-portal-YOUR_TOKEN',
                    },
                  },
                },
              },
              null,
              2
            );
            return (
              <div className="space-y-6">
                <div className="flex items-start justify-between gap-3 flex-wrap">
                  <div>
                    <h1 className="text-base font-semibold text-zinc-100">MCP Gateway (Streamable HTTP)</h1>
                    <p className="text-xs text-zinc-400 mt-0.5">
                      Aggregate multiple upstream MCP servers behind one Switchyard endpoint with client token auth, automatic tool namespacing (<code className="text-sky-300">prefix__tool</code>), and encrypted upstream headers.
                    </p>
                  </div>
                  <button
                    onClick={() => setShowAddMCP(!showAddMCP)}
                    className="flex items-center gap-1.5 text-xs px-3 py-1.5 rounded-lg bg-sky-500 text-zinc-950 font-semibold hover:bg-sky-400 cursor-pointer"
                  >
                    <Plus className="w-3.5 h-3.5" />
                    Add MCP Server
                  </button>
                </div>

                {/* Unified Endpoint & Client Config Banner */}
                <div className="grid grid-cols-1 lg:grid-cols-3 gap-4">
                  <div className="lg:col-span-2 bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 space-y-3">
                    <div className="flex items-center justify-between gap-2 flex-wrap">
                      <div className="flex items-center gap-2">
                        <Plug className="w-4 h-4 text-sky-400" />
                        <span className="text-sm font-semibold text-zinc-100">Unified Client Endpoint</span>
                      </div>
                      <div className="flex items-center gap-2 text-[11px] font-mono">
                        <span className="px-2 py-0.5 rounded bg-emerald-500/15 text-emerald-300 border border-emerald-500/30">
                          {enabledCount}/{mcpServers.length} enabled
                        </span>
                        <span className="px-2 py-0.5 rounded bg-sky-500/15 text-sky-300 border border-sky-500/30">
                          {totalCachedTools} cached tools
                        </span>
                      </div>
                    </div>
                    <div className="flex items-center gap-2">
                      <code className="flex-1 bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-2 text-xs font-mono text-sky-300 truncate">
                        POST {mcpEndpoint}
                      </code>
                      <button
                        onClick={() => copyText(mcpEndpoint, 'mcp-endpoint')}
                        className="px-3 py-2 rounded-lg bg-zinc-800 hover:bg-zinc-700 text-xs text-zinc-200 flex items-center gap-1.5 cursor-pointer shrink-0"
                      >
                        {copiedText === 'mcp-endpoint' ? <Check className="w-3.5 h-3.5 text-emerald-400" /> : <Copy className="w-3.5 h-3.5" />}
                        Copy URL
                      </button>
                    </div>
                    <p className="text-[11px] text-zinc-400">
                      Authenticate MCP clients with any active Switchyard Client Token via <code className="text-zinc-300">Authorization: Bearer sk-portal-*</code> or <code className="text-zinc-300">X-API-Key</code>. Supports JSON-RPC 2.0 over JSON and SSE upstreams.
                    </p>
                  </div>

                  <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 space-y-2">
                    <div className="flex items-center justify-between">
                      <span className="text-xs font-semibold text-zinc-200">Claude / Cursor / Roo Snippet</span>
                      <button
                        onClick={() => copyText(clientSnippet, 'mcp-snippet')}
                        className="text-[11px] text-sky-400 hover:text-sky-300 flex items-center gap-1 cursor-pointer"
                      >
                        {copiedText === 'mcp-snippet' ? <Check className="w-3 h-3 text-emerald-400" /> : <Copy className="w-3 h-3" />}
                        Copy JSON
                      </button>
                    </div>
                    <pre className="bg-[#0e1015] border border-zinc-800 rounded-lg p-2.5 text-[10px] font-mono text-zinc-300 overflow-x-auto leading-relaxed">
                      {clientSnippet}
                    </pre>
                  </div>
                </div>

                {/* Add MCP Server Form */}
                {showAddMCP && (
                  <form
                    onSubmit={handleCreateMCPServer}
                    className="bg-[#151821] border border-sky-500/40 rounded-xl p-4 space-y-4"
                  >
                    <div className="flex items-center justify-between">
                      <span className="text-sm font-semibold text-zinc-100">Register Upstream MCP Server</span>
                      <button
                        type="button"
                        onClick={() => setShowAddMCP(false)}
                        className="text-xs text-zinc-400 hover:text-zinc-200 cursor-pointer"
                      >
                        Cancel
                      </button>
                    </div>
                    <div className="grid grid-cols-1 md:grid-cols-2 gap-3">
                      <div>
                        <label className="block text-xs text-zinc-400 mb-1">Server Name</label>
                        <input
                          value={newMcpName}
                          onChange={(e) => setNewMcpName(e.target.value)}
                          placeholder="GitHub MCP"
                          className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs text-zinc-200"
                          required
                        />
                      </div>
                      <div>
                        <label className="block text-xs text-zinc-400 mb-1">Streamable HTTP URL</label>
                        <input
                          value={newMcpUrl}
                          onChange={(e) => setNewMcpUrl(e.target.value)}
                          placeholder="https://mcp.example.com/mcp"
                          className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs font-mono text-zinc-200"
                          required
                        />
                      </div>
                      <div>
                        <label className="block text-xs text-zinc-400 mb-1">Tool Prefix (optional, defaults to name)</label>
                        <input
                          value={newMcpPrefix}
                          onChange={(e) => setNewMcpPrefix(e.target.value)}
                          placeholder="gh"
                          className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs font-mono text-zinc-200"
                        />
                      </div>
                      <div>
                        <label className="block text-xs text-zinc-400 mb-1">Timeout (ms)</label>
                        <input
                          type="number"
                          min={1000}
                          max={120000}
                          value={newMcpTimeoutMs}
                          onChange={(e) => setNewMcpTimeoutMs(e.target.value)}
                          className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs font-mono text-zinc-200"
                        />
                      </div>
                      <div className="md:col-span-2">
                        <label className="block text-xs text-zinc-400 mb-1">
                          Upstream Auth Headers (optional, encrypted at rest — one <code className="text-zinc-300">Header: Value</code> per line or JSON object)
                        </label>
                        <textarea
                          rows={2}
                          value={newMcpHeadersText}
                          onChange={(e) => setNewMcpHeadersText(e.target.value)}
                          placeholder={'Authorization: Bearer ghp_...\nX-Workspace-Id: team-1'}
                          className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg px-3 py-1.5 text-xs font-mono text-zinc-200"
                        />
                      </div>
                    </div>
                    <div className="flex justify-end">
                      <button
                        type="submit"
                        disabled={savingMcp}
                        className="text-xs px-4 py-1.5 rounded-lg bg-sky-500 text-zinc-950 font-semibold hover:bg-sky-400 disabled:opacity-50 cursor-pointer"
                      >
                        {savingMcp ? 'Saving…' : 'Save MCP Server'}
                      </button>
                    </div>
                  </form>
                )}

                {/* Registered MCP Servers List */}
                {mcpServers.length === 0 ? (
                  <div className="bg-[#13161d] border border-dashed border-zinc-800 rounded-xl p-8 text-center space-y-2">
                    <Plug className="w-6 h-6 text-zinc-500 mx-auto" />
                    <div className="text-sm font-medium text-zinc-300">No upstream MCP servers registered yet</div>
                    <p className="text-xs text-zinc-500 max-w-md mx-auto">
                      Add any Streamable HTTP MCP server above. Switchyard will automatically handshake, cache its tool schema under <code className="text-zinc-300">prefix__tool</code>, and route <code className="text-zinc-300">tools/call</code> requests.
                    </p>
                  </div>
                ) : (
                  <div className="space-y-3">
                    {mcpServers.map((srv) => {
                      const isEditing = editingMcpId === srv.id;
                      const isSyncing = syncingMcpId === srv.id;
                      const discovered = mcpDiscoveredTools[srv.id] || [];
                      return (
                        <div
                          key={srv.id}
                          className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 space-y-3"
                        >
                          <div className="flex items-start justify-between gap-3 flex-wrap">
                            <div className="space-y-1 min-w-0">
                              <div className="flex items-center gap-2 flex-wrap">
                                <span className="text-sm font-semibold text-zinc-100">{srv.name}</span>
                                <span className="text-[11px] font-mono px-2 py-0.5 rounded bg-sky-500/15 text-sky-300 border border-sky-500/30">
                                  {srv.effectivePrefix ? `${srv.effectivePrefix}__*` : 'no-prefix'}
                                </span>
                                <span
                                  className={`text-[11px] px-2 py-0.5 rounded border font-medium ${
                                    srv.enabled
                                      ? 'bg-emerald-500/15 text-emerald-300 border-emerald-500/30'
                                      : 'bg-zinc-800 text-zinc-400 border-zinc-700'
                                  }`}
                                >
                                  {srv.enabled ? 'Enabled' : 'Disabled'}
                                </span>
                                {srv.hasHeaders && (
                                  <span className="text-[11px] px-2 py-0.5 rounded bg-amber-500/10 text-amber-300 border border-amber-500/30 flex items-center gap-1">
                                    <Lock className="w-3 h-3" />
                                    Encrypted headers
                                  </span>
                                )}
                                <span className="text-[11px] font-mono text-zinc-400">
                                  {srv.cachedToolCount} tool(s) · {srv.timeoutMs}ms
                                </span>
                              </div>
                              <div className="text-xs font-mono text-zinc-400 break-all">{srv.url}</div>
                              {srv.lastSyncedAt && (
                                <div className="text-[11px] text-zinc-500">
                                  Last synced: {new Date(srv.lastSyncedAt).toLocaleString()}
                                </div>
                              )}
                            </div>

                            <div className="flex items-center gap-2 shrink-0 flex-wrap">
                              <button
                                onClick={() => handleRefreshMCPServer(srv.id)}
                                disabled={isSyncing}
                                className="text-xs px-2.5 py-1 rounded-lg bg-zinc-800 hover:bg-zinc-700 text-sky-300 flex items-center gap-1.5 cursor-pointer disabled:opacity-50"
                              >
                                <RefreshCw className={`w-3.5 h-3.5 ${isSyncing ? 'animate-spin' : ''}`} />
                                {isSyncing ? 'Syncing…' : 'Sync Tools'}
                              </button>
                              <button
                                onClick={() => (isEditing ? setEditingMcpId(null) : startEditMCPServer(srv))}
                                className="text-xs px-2.5 py-1 rounded-lg bg-zinc-800 hover:bg-zinc-700 text-zinc-200 cursor-pointer"
                              >
                                {isEditing ? 'Close' : 'Edit'}
                              </button>
                              <button
                                onClick={() => handleToggleMCPServer(srv)}
                                className="text-xs px-2.5 py-1 rounded-lg bg-zinc-800 hover:bg-zinc-700 text-zinc-300 cursor-pointer"
                              >
                                {srv.enabled ? 'Disable' : 'Enable'}
                              </button>
                              <button
                                onClick={() => handleDeleteMCPServer(srv.id)}
                                title="Delete MCP server"
                                className="text-xs p-1.5 rounded-lg bg-zinc-800 hover:bg-rose-500/20 text-zinc-400 hover:text-rose-300 cursor-pointer"
                              >
                                <Trash2 className="w-3.5 h-3.5" />
                              </button>
                            </div>
                          </div>

                          {srv.lastError && (
                            <div className="bg-rose-500/10 border border-rose-500/30 rounded-lg px-3 py-2 text-xs font-mono text-rose-300 break-all">
                              Last sync error: {srv.lastError}
                            </div>
                          )}

                          {discovered.length > 0 && (
                            <div className="bg-[#0e1015] border border-zinc-800 rounded-lg p-3 space-y-2">
                              <div className="text-[11px] uppercase tracking-wider text-zinc-500 font-semibold">
                                Discovered Tools ({discovered.length})
                              </div>
                              <div className="grid grid-cols-1 md:grid-cols-2 gap-2">
                                {discovered.map((t) => (
                                  <div
                                    key={t.name}
                                    className="bg-[#13161d] border border-zinc-800/80 rounded-lg px-2.5 py-2 space-y-0.5"
                                  >
                                    <div className="text-xs font-mono text-emerald-300 break-all">
                                      {srv.effectivePrefix ? `${srv.effectivePrefix}__${t.name}` : t.name}
                                    </div>
                                    {t.description && (
                                      <div className="text-[11px] text-zinc-400 line-clamp-2">{t.description}</div>
                                    )}
                                  </div>
                                ))}
                              </div>
                            </div>
                          )}

                          {isEditing && (
                            <div className="bg-[#0e1015] border border-sky-500/30 rounded-lg p-3 space-y-3">
                              <div className="grid grid-cols-1 md:grid-cols-2 gap-2.5">
                                <div>
                                  <label className="block text-[11px] text-zinc-400 mb-1">Server Name</label>
                                  <input
                                    value={editMcpName}
                                    onChange={(e) => setEditMcpName(e.target.value)}
                                    className="w-full bg-[#13161d] border border-zinc-800 rounded px-2.5 py-1.5 text-xs text-zinc-200"
                                  />
                                </div>
                                <div>
                                  <label className="block text-[11px] text-zinc-400 mb-1">Streamable HTTP URL</label>
                                  <input
                                    value={editMcpUrl}
                                    onChange={(e) => setEditMcpUrl(e.target.value)}
                                    className="w-full bg-[#13161d] border border-zinc-800 rounded px-2.5 py-1.5 text-xs font-mono text-zinc-200"
                                  />
                                </div>
                                <div>
                                  <label className="block text-[11px] text-zinc-400 mb-1">Tool Prefix</label>
                                  <input
                                    value={editMcpPrefix}
                                    onChange={(e) => setEditMcpPrefix(e.target.value)}
                                    className="w-full bg-[#13161d] border border-zinc-800 rounded px-2.5 py-1.5 text-xs font-mono text-zinc-200"
                                  />
                                </div>
                                <div>
                                  <label className="block text-[11px] text-zinc-400 mb-1">Timeout (ms)</label>
                                  <input
                                    type="number"
                                    min={1000}
                                    max={120000}
                                    value={editMcpTimeoutMs}
                                    onChange={(e) => setEditMcpTimeoutMs(e.target.value)}
                                    className="w-full bg-[#13161d] border border-zinc-800 rounded px-2.5 py-1.5 text-xs font-mono text-zinc-200"
                                  />
                                </div>
                                <div className="md:col-span-2">
                                  <label className="block text-[11px] text-zinc-400 mb-1">
                                    Replace Auth Headers (leave blank to keep existing encrypted headers)
                                  </label>
                                  <textarea
                                    rows={2}
                                    value={editMcpHeadersText}
                                    onChange={(e) => setEditMcpHeadersText(e.target.value)}
                                    placeholder="Authorization: Bearer ..."
                                    className="w-full bg-[#13161d] border border-zinc-800 rounded px-2.5 py-1.5 text-xs font-mono text-zinc-200"
                                  />
                                </div>
                              </div>
                              <div className="flex items-center justify-between gap-2">
                                {srv.hasHeaders ? (
                                  <button
                                    type="button"
                                    disabled={savingMcp}
                                    onClick={() => handleSaveEditMCPServer(srv.id, true)}
                                    className="text-xs px-2.5 py-1 rounded bg-rose-500/15 text-rose-300 border border-rose-500/30 hover:bg-rose-500/25 cursor-pointer"
                                  >
                                    Clear Stored Headers
                                  </button>
                                ) : (
                                  <span />
                                )}
                                <div className="flex items-center gap-2">
                                  <button
                                    type="button"
                                    onClick={() => setEditingMcpId(null)}
                                    className="text-xs px-3 py-1 rounded bg-zinc-800 text-zinc-300 cursor-pointer"
                                  >
                                    Cancel
                                  </button>
                                  <button
                                    type="button"
                                    disabled={savingMcp}
                                    onClick={() => handleSaveEditMCPServer(srv.id, false)}
                                    className="text-xs px-3 py-1 rounded bg-sky-500 text-zinc-950 font-semibold cursor-pointer"
                                  >
                                    {savingMcp ? 'Saving…' : 'Save Changes'}
                                  </button>
                                </div>
                              </div>
                            </div>
                          )}
                        </div>
                      );
                    })}
                  </div>
                )}
              </div>
            );
          })()}

          {/* ==================== LIBRARY VIEW ==================== */}
          {/* ==================== DOCTOR VIEW ==================== */}
          {view === 'doctor' && (() => {
            const rep = doctorReport;
            const healthColor =
              !rep ? 'border-zinc-800 bg-zinc-900/60 text-zinc-300' :
              rep.health === 'healthy' ? 'border-emerald-500/40 bg-emerald-500/10 text-emerald-300' :
              rep.health === 'degraded' ? 'border-amber-500/40 bg-amber-500/10 text-amber-300' :
              'border-rose-500/40 bg-rose-500/10 text-rose-300';
            const badgeClass = (status: string) => {
              switch (status) {
                case 'pass': return 'bg-emerald-500/15 text-emerald-300 border border-emerald-500/30';
                case 'warn': return 'bg-amber-500/15 text-amber-300 border border-amber-500/30';
                case 'fail': return 'bg-rose-500/15 text-rose-300 border border-rose-500/30';
                default: return 'bg-zinc-800 text-zinc-400 border border-zinc-700';
              }
            };
            return (
              <div className="space-y-6">
                <div className="flex flex-wrap items-center justify-between gap-3">
                  <div>
                    <h2 className="text-xl font-semibold text-zinc-100 flex items-center gap-2">
                      <ShieldCheck className="w-5 h-5 text-emerald-400" />
                      Switchyard Doctor
                    </h2>
                    <p className="text-xs text-zinc-400 mt-1">
                      One-click full-stack diagnostics across SQLite, master-key decryption, tokens, routes, aliases, shields, MCP servers, and live upstream reachability.
                    </p>
                  </div>
                  <div className="flex items-center gap-2">
                    <button
                      onClick={() => void loadDoctor(false)}
                      disabled={doctorLoading}
                      className="inline-flex items-center gap-1.5 rounded-lg border border-zinc-700 bg-zinc-900 px-3 py-1.5 text-xs font-medium text-zinc-200 hover:bg-zinc-800 disabled:opacity-50"
                    >
                      <RefreshCw className={`w-3.5 h-3.5 ${doctorLoading ? 'animate-spin' : ''}`} />
                      Quick Check
                    </button>
                    <button
                      onClick={() => void loadDoctor(true)}
                      disabled={doctorLoading}
                      className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-emerald-500 disabled:opacity-50"
                    >
                      <Zap className="w-3.5 h-3.5" />
                      Deep Live Probe
                    </button>
                  </div>
                </div>

                {doctorError && (
                  <div className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-4 py-3 text-xs text-rose-300">
                    {doctorError}
                  </div>
                )}

                {rep && (
                  <>
                    <div className={`rounded-xl border p-4 flex flex-wrap items-center justify-between gap-4 ${healthColor}`}>
                      <div>
                        <div className="text-xs uppercase tracking-wider opacity-80">Overall Status</div>
                        <div className="text-lg font-semibold mt-0.5 uppercase">
                          {rep.health} {rep.live_probe ? '(Deep Live Probe)' : '(Quick Check)'}
                        </div>
                        <div className="text-[11px] opacity-75 mt-1">
                          Checked at {rep.checked_at} · {rep.duration_ms} ms
                        </div>
                      </div>
                      <div className="grid grid-cols-4 gap-3 text-center">
                        <div className="rounded-lg bg-zinc-950/60 px-3 py-2 border border-zinc-800">
                          <div className="text-[10px] text-zinc-400">PASS</div>
                          <div className="text-base font-semibold text-emerald-400">{rep.summary.pass}</div>
                        </div>
                        <div className="rounded-lg bg-zinc-950/60 px-3 py-2 border border-zinc-800">
                          <div className="text-[10px] text-zinc-400">WARN</div>
                          <div className="text-base font-semibold text-amber-300">{rep.summary.warn}</div>
                        </div>
                        <div className="rounded-lg bg-zinc-950/60 px-3 py-2 border border-zinc-800">
                          <div className="text-[10px] text-zinc-400">FAIL</div>
                          <div className="text-base font-semibold text-rose-400">{rep.summary.fail}</div>
                        </div>
                        <div className="rounded-lg bg-zinc-950/60 px-3 py-2 border border-zinc-800">
                          <div className="text-[10px] text-zinc-400">SKIP</div>
                          <div className="text-base font-semibold text-zinc-400">{rep.summary.skip}</div>
                        </div>
                      </div>
                    </div>

                    {rep.next_steps && rep.next_steps.length > 0 && (
                      <div className="rounded-xl border border-amber-500/30 bg-amber-500/5 p-4 space-y-2">
                        <div className="text-xs font-semibold text-amber-300 uppercase tracking-wider">Recommended Next Steps</div>
                        <ul className="list-disc pl-5 space-y-1 text-xs text-zinc-200">
                          {rep.next_steps.map((step, idx) => (
                            <li key={idx}>{step}</li>
                          ))}
                        </ul>
                      </div>
                    )}

                    <div className="rounded-xl border border-zinc-800 bg-zinc-900/50 overflow-hidden">
                      <table className="w-full text-left text-xs">
                        <thead className="bg-zinc-900/90 text-[11px] uppercase tracking-wider text-zinc-400 border-b border-zinc-800">
                          <tr>
                            <th className="px-4 py-2.5">Check</th>
                            <th className="px-3 py-2.5">Status</th>
                            <th className="px-4 py-2.5">Detail &amp; Hint</th>
                            <th className="px-3 py-2.5 text-right">Latency</th>
                          </tr>
                        </thead>
                        <tbody className="divide-y divide-zinc-800/70">
                          {rep.checks.map((chk) => (
                            <tr key={chk.name} className="hover:bg-zinc-800/30">
                              <td className="px-4 py-3 align-top">
                                <div className="font-mono text-zinc-100">{chk.name}</div>
                                <div className="text-[10px] uppercase text-zinc-500 mt-0.5">{chk.category}</div>
                              </td>
                              <td className="px-3 py-3 align-top">
                                <span className={`inline-block rounded px-2 py-0.5 text-[10px] font-semibold uppercase ${badgeClass(chk.status)}`}>
                                  {chk.status}
                                </span>
                              </td>
                              <td className="px-4 py-3 align-top">
                                <div className="text-zinc-200">{chk.detail}</div>
                                {chk.hint && (
                                  <div className="text-[11px] text-zinc-400 mt-1">Hint: {chk.hint}</div>
                                )}
                              </td>
                              <td className="px-3 py-3 align-top text-right font-mono text-zinc-400">
                                {typeof chk.latency_ms === 'number' ? `${chk.latency_ms} ms` : '—'}
                              </td>
                            </tr>
                          ))}
                        </tbody>
                      </table>
                    </div>
                  </>
                )}
              </div>
            );
          })()}

          {view === 'batches' && (() => {
            const batches = batchJobs?.batches ?? [];
            const activeBatch = batches.find((b) => b.batch_id === selectedBatchId) ?? batches[0] ?? null;
            const totalPassed = batches.reduce((acc, b) => acc + b.completed_tasks, 0);
            const totalFailed = batches.reduce((acc, b) => acc + b.failed_tasks, 0);
            const totalEscalated = batches.reduce((acc, b) => acc + b.escalated_tasks, 0);

            const handleIngest = async () => {
              if (!importBatchJson.trim()) return;
              setImportingBatch(true);
              setBatchError(null);
              try {
                await ingestBatchReport(importBatchJson.trim());
                setImportBatchJson('');
                setShowImportBatch(false);
                await loadBatchJobs();
              } catch (err) {
                setBatchError(err instanceof Error ? err.message : 'Failed to ingest batch report JSON');
              } finally {
                setImportingBatch(false);
              }
            };

            return (
              <div className="space-y-6">
                <div className="flex items-start justify-between gap-3 flex-wrap">
                  <div>
                    <h1 className="text-base font-semibold text-zinc-100">Batch Jobs (Night Factory)</h1>
                    <p className="text-xs text-zinc-400 mt-0.5">
                      Per-batch &amp; per-task attribution from <code className="text-sky-300">X-Batch-Id</code> / <code className="text-sky-300">X-Task-Id</code> merged with GemLatch acceptance gates, isolation branches, and escalation telemetry.
                    </p>
                  </div>
                  <div className="flex items-center gap-2">
                    <button
                      onClick={() => setShowImportBatch((v) => !v)}
                      className="inline-flex items-center gap-1.5 rounded-md border border-zinc-700 bg-zinc-900 px-3 py-1.5 text-xs font-medium text-zinc-200 hover:bg-zinc-800"
                    >
                      <Plus className="h-3.5 w-3.5" />
                      Import Report JSON
                    </button>
                    <button
                      onClick={() => void loadBatchJobs()}
                      disabled={batchLoading}
                      className="inline-flex items-center gap-1.5 rounded-md border border-zinc-700 bg-zinc-900 px-3 py-1.5 text-xs font-medium text-zinc-200 hover:bg-zinc-800 disabled:opacity-50"
                    >
                      <RefreshCw className={`h-3.5 w-3.5 ${batchLoading ? 'animate-spin' : ''}`} />
                      Refresh
                    </button>
                  </div>
                </div>

                {batchError && (
                  <div className="rounded-lg border border-red-500/40 bg-red-500/10 px-3 py-2 text-xs text-red-200">
                    {batchError}
                  </div>
                )}

                {showImportBatch && (
                  <div className="rounded-lg border border-zinc-800 bg-zinc-900/70 p-4 space-y-3">
                    <div className="text-xs font-medium text-zinc-200">
                      Paste a GemLatch <code className="text-sky-300">delegate-batch</code> or <code className="text-sky-300">delegate</code> JSON report to merge with Switchyard live cost logs:
                    </div>
                    <textarea
                      value={importBatchJson}
                      onChange={(e) => setImportBatchJson(e.target.value)}
                      rows={6}
                      placeholder='{"batch_id": "night_20261219", "status": "completed", "items": [...]}'
                      className="w-full rounded-md border border-zinc-700 bg-zinc-950 p-2.5 font-mono text-xs text-zinc-200 focus:border-sky-500 focus:outline-none"
                    />
                    <div className="flex items-center justify-end gap-2">
                      <button
                        onClick={() => setShowImportBatch(false)}
                        className="rounded-md px-3 py-1.5 text-xs text-zinc-400 hover:text-zinc-200"
                      >
                        Cancel
                      </button>
                      <button
                        onClick={() => void handleIngest()}
                        disabled={importingBatch || !importBatchJson.trim()}
                        className="rounded-md bg-sky-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-50"
                      >
                        {importingBatch ? 'Importing...' : 'Ingest & Merge'}
                      </button>
                    </div>
                  </div>
                )}

                <div className="grid grid-cols-2 sm:grid-cols-5 gap-3">
                  <div className="rounded-lg border border-zinc-800 bg-zinc-900/60 p-3">
                    <div className="text-[11px] text-zinc-400">Batches</div>
                    <div className="mt-1 text-lg font-semibold text-zinc-100">{batchJobs?.total_batches ?? 0}</div>
                  </div>
                  <div className="rounded-lg border border-zinc-800 bg-zinc-900/60 p-3">
                    <div className="text-[11px] text-zinc-400">Tasks Passed / Failed</div>
                    <div className="mt-1 text-lg font-semibold">
                      <span className="text-emerald-400">{totalPassed}</span>
                      <span className="text-zinc-500 mx-1">/</span>
                      <span className="text-rose-400">{totalFailed}</span>
                    </div>
                  </div>
                  <div className="rounded-lg border border-zinc-800 bg-zinc-900/60 p-3">
                    <div className="text-[11px] text-zinc-400">Escalated</div>
                    <div className="mt-1 text-lg font-semibold text-amber-300">{totalEscalated}</div>
                  </div>
                  <div className="rounded-lg border border-zinc-800 bg-zinc-900/60 p-3">
                    <div className="text-[11px] text-zinc-400">Total Tokens</div>
                    <div className="mt-1 text-lg font-semibold text-zinc-100">{(batchJobs?.total_tokens ?? 0).toLocaleString()}</div>
                  </div>
                  <div className="rounded-lg border border-zinc-800 bg-zinc-900/60 p-3">
                    <div className="text-[11px] text-zinc-400">Attributed Cost</div>
                    <div className="mt-1 text-lg font-semibold text-emerald-300">${(batchJobs?.total_cost_usd ?? 0).toFixed(4)}</div>
                  </div>
                </div>

                {batches.length === 0 ? (
                  <div className="rounded-lg border border-dashed border-zinc-800 bg-zinc-900/30 p-8 text-center space-y-2">
                    <div className="text-sm font-medium text-zinc-300">No batch jobs recorded yet</div>
                    <p className="text-xs text-zinc-500 max-w-lg mx-auto">
                      Run <code className="text-sky-300">gemlatch delegate --backend api --api-model free_route --isolate</code> or <code className="text-sky-300">gemlatch delegate-batch --backend api</code> against Switchyard, or import a GemLatch report JSON above.
                    </p>
                  </div>
                ) : (
                  <div className="space-y-4">
                    <div className="flex items-center gap-2 flex-wrap">
                      {batches.map((b) => {
                        const selected = activeBatch?.batch_id === b.batch_id;
                        return (
                          <button
                            key={b.batch_id}
                            onClick={() => setSelectedBatchId(b.batch_id)}
                            className={`rounded-md border px-3 py-1.5 text-xs font-medium transition ${
                              selected
                                ? 'border-sky-500/60 bg-sky-500/15 text-sky-200'
                                : 'border-zinc-800 bg-zinc-900/60 text-zinc-400 hover:text-zinc-200'
                            }`}
                          >
                            <span>{b.batch_id}</span>
                            <span className="ml-2 text-[10px] text-zinc-400">
                              {b.completed_tasks}/{b.total_tasks} · ${b.total_cost_usd.toFixed(4)}
                            </span>
                          </button>
                        );
                      })}
                    </div>

                    {activeBatch && (
                      <div className="rounded-lg border border-zinc-800 bg-zinc-900/60 overflow-hidden">
                        <div className="flex items-center justify-between px-4 py-2.5 border-b border-zinc-800 bg-zinc-950/40 text-xs">
                          <div className="flex items-center gap-2">
                            <span className="font-semibold text-zinc-100">{activeBatch.batch_id}</span>
                            <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-[10px] text-zinc-300">{activeBatch.source}</span>
                            <span className="text-zinc-500">{activeBatch.total_requests} reqs · {activeBatch.total_tokens.toLocaleString()} tok</span>
                          </div>
                          <div className="text-zinc-400">{activeBatch.updated_at || ''}</div>
                        </div>
                        <div className="overflow-x-auto">
                          <table className="w-full text-left text-xs">
                            <thead className="border-b border-zinc-800 text-[11px] text-zinc-400 bg-zinc-950/20">
                              <tr>
                                <th className="px-3 py-2 font-medium">Task</th>
                                <th className="px-3 py-2 font-medium">Status / Gate</th>
                                <th className="px-3 py-2 font-medium">Models</th>
                                <th className="px-3 py-2 font-medium">Branch &amp; Diff</th>
                                <th className="px-3 py-2 font-medium text-right">Reqs</th>
                                <th className="px-3 py-2 font-medium text-right">Tokens</th>
                                <th className="px-3 py-2 font-medium text-right">Cost</th>
                              </tr>
                            </thead>
                            <tbody className="divide-y divide-zinc-800/70">
                              {activeBatch.tasks.map((t) => {
                                const ok = t.status === 'completed' || t.exit_code === 0;
                                const failed = t.status === 'failed' || t.status === 'timed_out' || (t.exit_code !== undefined && t.exit_code !== 0);
                                return (
                                  <tr key={t.task_id} className="hover:bg-zinc-800/30 align-top">
                                    <td className="px-3 py-2.5">
                                      <div className="font-mono text-zinc-100">{t.item_id || t.task_id}</div>
                                      {t.item_id && t.item_id !== t.task_id && (
                                        <div className="font-mono text-[10px] text-zinc-500">{t.task_id}</div>
                                      )}
                                      {t.summary && (
                                        <div className="text-[11px] text-zinc-400 mt-0.5 max-w-xs truncate" title={t.summary}>{t.summary}</div>
                                      )}
                                    </td>
                                    <td className="px-3 py-2.5 space-y-1">
                                      <span className={`inline-block rounded px-1.5 py-0.5 text-[10px] font-medium ${
                                        ok
                                          ? 'bg-emerald-500/15 text-emerald-300 border border-emerald-500/30'
                                          : failed
                                          ? 'bg-rose-500/15 text-rose-300 border border-rose-500/30'
                                          : 'bg-sky-500/15 text-sky-300 border border-sky-500/30'
                                      }`}>
                                        {t.status}
                                      </span>
                                      {t.acceptance_passed !== undefined && (
                                        <div className={`text-[10px] ${t.acceptance_passed ? 'text-emerald-400' : 'text-rose-400'}`}>
                                          gate: {t.acceptance_passed ? 'pass' : 'fail'}
                                        </div>
                                      )}
                                    </td>
                                    <td className="px-3 py-2.5">
                                      <div className="flex flex-wrap gap-1">
                                        {(t.models_used || []).map((m) => (
                                          <span key={m} className="rounded bg-zinc-800 px-1.5 py-0.5 font-mono text-[10px] text-zinc-200">{m}</span>
                                        ))}
                                      </div>
                                      {t.escalated_from && (
                                        <div className="text-[10px] text-amber-300 mt-1">
                                          escalated from {t.escalated_from}
                                        </div>
                                      )}
                                    </td>
                                    <td className="px-3 py-2.5">
                                      {t.isolation_branch && (
                                        <div className="font-mono text-[11px] text-sky-300">{t.isolation_branch}</div>
                                      )}
                                      {t.git_diff_stat && (
                                        <div className="font-mono text-[10px] text-zinc-400 mt-0.5 max-w-xs truncate" title={t.git_diff_stat}>{t.git_diff_stat}</div>
                                      )}
                                    </td>
                                    <td className="px-3 py-2.5 text-right font-mono text-zinc-300">{t.requests}</td>
                                    <td className="px-3 py-2.5 text-right font-mono text-zinc-300">{t.tokens.toLocaleString()}</td>
                                    <td className="px-3 py-2.5 text-right font-mono text-emerald-300">${t.cost_usd.toFixed(4)}</td>
                                  </tr>
                                );
                              })}
                            </tbody>
                          </table>
                        </div>
                      </div>
                    )}
                  </div>
                )}
              </div>
            );
          })()}

          {view === 'library' && (
            <div className="space-y-6">
              <div>
                <h1 className="text-base font-semibold text-zinc-100">Presets (provider URLs + Kaggle templates)</h1>
                <p className="text-xs text-zinc-400 mt-0.5">
                  Provider name -&gt; base-URL presets, and Kaggle route templates only. No other vendor route templates. Preview list only; the real preset list lives in the Go backend.
                </p>
              </div>
              <div className="grid grid-cols-1 md:grid-cols-2 gap-3">
                {state.skills.map((sk) => (
                  <div
                    key={sk.name}
                    className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 space-y-2"
                  >
                    <div className="flex items-center justify-between">
                      <span className="font-mono font-semibold text-sm text-sky-300">{sk.name}</span>
                      <span className="text-[11px] font-mono text-zinc-400 bg-zinc-800/80 px-2 py-0.5 rounded">
                        {sk.source.kind === 'github' ? sk.source.repo : sk.source.dir}
                      </span>
                    </div>
                    <p className="text-xs text-zinc-300">{sk.description}</p>
                    <div className="flex items-center gap-1.5 pt-1">
                      <span className="text-[11px] text-zinc-500">Used by:</span>
                      {sk.agents.map((ag) => (
                        <span
                          key={ag}
                          className="text-[11px] font-mono px-1.5 py-0.5 rounded bg-zinc-800 text-zinc-300"
                        >
                          {ag}
                        </span>
                      ))}
                    </div>
                  </div>
                ))}
              </div>
            </div>
          )}

          {/* ==================== SETTINGS VIEW ==================== */}
          {view === 'settings' && (
            <div className="space-y-6">
              <div>
                <h1 className="text-base font-semibold text-zinc-100">Settings &amp; Privacy (Railways routing only)</h1>
                <p className="text-xs text-zinc-400 mt-0.5">
                  Railways privacy is a routing switch, currently OFF in the real gateway — not encryption or redaction, content is forwarded verbatim. Secretary route (preview example): OpenRouter Nemotron Lightning, allowSensitive + privateOnly. Kaggle timer (preview example): Model Proxy key refreshes before 1200s expiry. Masking below is a local preview only.
                </p>
              </div>

              <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
                <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 space-y-3">
                  <div className="flex items-center justify-between">
                    <div className="flex items-center gap-2">
                      <Lock className="w-4 h-4 text-emerald-400" />
                      <span className="text-sm font-semibold text-zinc-100">Local masking preview (not server privacy)</span>
                    </div>
                    <button
                      onClick={() => updateSettings({ maskingEnabled: !state.settings.maskingEnabled })}
                      className={`px-3 py-1 rounded-lg text-xs font-semibold cursor-pointer ${
                        state.settings.maskingEnabled
                          ? 'bg-emerald-500 text-zinc-950'
                          : 'bg-zinc-800 text-zinc-400'
                      }`}
                    >
                      {state.settings.maskingEnabled ? 'Masking Active' : 'Off'}
                    </button>
                  </div>
                  <p className="text-xs text-zinc-400">
                    Swaps API keys, private keys, bearer tokens, emails, and public IPs with deterministic placeholders like <code className="text-sky-300">{`{{API_KEY_k3v9x2mq}}`}</code> before requests leave your machine, and restores them in streamed replies and tool arguments.
                  </p>
                </div>

                <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 space-y-3">
                  <div className="flex items-center justify-between">
                    <div className="flex items-center gap-2">
                      <Cpu className="w-4 h-4 text-sky-400" />
                      <span className="text-sm font-semibold text-zinc-100">Kaggle timer &amp; daily budgets (preview)</span>
                    </div>
                    <button
                      onClick={() =>
                        updateSettings({ discoverSubscriptions: !state.settings.discoverSubscriptions })
                      }
                      className={`px-3 py-1 rounded-lg text-xs font-semibold cursor-pointer ${
                        state.settings.discoverSubscriptions
                          ? 'bg-sky-500 text-zinc-950'
                          : 'bg-zinc-800 text-zinc-400'
                      }`}
                    >
                      {state.settings.discoverSubscriptions ? 'Enabled' : 'Off'}
                    </button>
                  </div>
                  <p className="text-xs text-zinc-400">
                    Kaggle timer status: <code className="text-sky-300 font-mono">{state.settings.kaggleTimerStatus || 'Disabled'}</code>. Refreshes the Model Proxy key before its 2h TTL expiry and keeps the old key on failure.
                  </p>
                </div>
              </div>

              <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 space-y-3">
                <div className="flex items-center justify-between">
                  <div className="flex items-center gap-2">
                    <Activity className="w-4 h-4 text-emerald-400" />
                    <h2 className="text-sm font-semibold text-zinc-100">
                      Multi-Armed-Bandit Learned Arms Snapshot (SWITCHYARD_ADAPTIVE_ROTATION={(state.adaptive?.mode || 'off').toUpperCase()})
                    </h2>
                  </div>
                  <span className="text-xs font-mono text-zinc-400">
                    {state.adaptive?.arms?.length || 0} arm(s) in memory
                  </span>
                </div>
                {state.adaptive?.arms && state.adaptive.arms.length > 0 ? (
                  <div className="grid grid-cols-1 md:grid-cols-2 gap-2.5">
                    {state.adaptive.arms.map((arm, idx) => (
                      <div
                        key={`${arm.routeId}-${arm.bucket || 'all'}-${idx}`}
                        className="bg-[#0e1015] border border-zinc-800 rounded-lg p-2.5 flex items-center justify-between text-xs font-mono"
                      >
                        <div>
                          <span className="text-sky-300 font-semibold">{arm.routeId}</span>
                          <span className="text-zinc-500 ml-2">bucket: {arm.bucket || 'route-level'}</span>
                        </div>
                        <div className="text-zinc-300">
                          S={arm.s.toFixed(2)} · F={arm.f.toFixed(2)}
                          {arm.latencyMs != null ? ` · ~${arm.latencyMs}ms` : ''}
                        </div>
                      </div>
                    ))}
                  </div>
                ) : (
                  <p className="text-xs text-zinc-400">
                    No learned arm evidence recorded yet. When <code>SWITCHYARD_ADAPTIVE_ROTATION</code> is set to <code>shadow</code> or <code>on</code>, per-route discounted successes (S), failures (F), and log-latency means appear here and persist to <code>adaptive_state.json</code>.
                  </p>
                )}
              </div>

              {/* Live "Try it" Masking Sandbox (/api/masking/preview) */}
              <div className="bg-[#13161d] border border-zinc-800/80 rounded-xl p-4 space-y-3">
                <div className="flex items-center gap-2">
                  <EyeOff className="w-4 h-4 text-indigo-400" />
                  <h2 className="text-sm font-semibold text-zinc-100">
                    Try Masking Live (kept in no storage)
                  </h2>
                </div>
                <div className="grid grid-cols-1 md:grid-cols-2 gap-3">
                  <div>
                    <label className="block text-[11px] uppercase text-zinc-500 mb-1">
                      Sample Prompt Text
                    </label>
                    <textarea
                      rows={4}
                      value={maskTryInput}
                      onChange={(e) => setMaskTryInput(e.target.value)}
                      className="w-full bg-[#0e1015] border border-zinc-800 rounded-lg p-3 text-xs font-mono text-zinc-200 focus:outline-none focus:border-sky-500"
                    />
                  </div>
                  <div>
                    <label className="block text-[11px] uppercase text-zinc-500 mb-1">
                      What the Upstream Vendor Receives
                    </label>
                    <div className="w-full min-h-[98px] bg-[#0b0d12] border border-zinc-800 rounded-lg p-3 text-xs font-mono text-amber-300 whitespace-pre-wrap break-all">
                      {maskTryOutput?.masked || maskTryInput}
                    </div>
                  </div>
                </div>
              </div>
            </div>
          )}
        </div>
      </main>
    </div>
  );
}
