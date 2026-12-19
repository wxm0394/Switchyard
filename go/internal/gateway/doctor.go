package gateway

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

type doctorStatus string

const (
	doctorPass doctorStatus = "pass"
	doctorWarn doctorStatus = "warn"
	doctorFail doctorStatus = "fail"
	doctorSkip doctorStatus = "skip"
)

type doctorCheck struct {
	Name      string       `json:"name"`
	Category  string       `json:"category"`
	Status    doctorStatus `json:"status"`
	Detail    string       `json:"detail"`
	Hint      string       `json:"hint,omitempty"`
	LatencyMs int64        `json:"latency_ms,omitempty"`
}

type doctorSummary struct {
	Pass  int `json:"pass"`
	Warn  int `json:"warn"`
	Fail  int `json:"fail"`
	Skip  int `json:"skip"`
	Total int `json:"total"`
}

type doctorReport struct {
	OK         bool          `json:"ok"`
	Health     string        `json:"health"` // healthy | degraded | unhealthy
	CheckedAt  string        `json:"checked_at"`
	DurationMs int64         `json:"duration_ms"`
	LiveProbe  bool          `json:"live_probe"`
	Summary    doctorSummary `json:"summary"`
	Checks     []doctorCheck `json:"checks"`
	NextSteps  []string      `json:"next_steps"`
}

// handleDoctor serves GET /api/gateway/doctor (optional ?probe=1 for live
// network/MCP reachability checks).
func (g *Gateway) handleDoctor(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method not allowed"})
		return
	}
	probeParam := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("probe")))
	liveProbe := probeParam == "1" || probeParam == "true" || probeParam == "yes"
	report := g.runDoctor(r.Context(), liveProbe)
	writeJSON(w, http.StatusOK, report)
}

func (g *Gateway) runDoctor(ctx context.Context, liveProbe bool) doctorReport {
	start := time.Now()
	checks := make([]doctorCheck, 0, 10)

	// 1. Storage & SQLite readability
	t0 := time.Now()
	routes, keys, aliases, cfg, fleetErr := g.loadFleet()
	tokens, tokErr := g.Store.ListTokens()
	mcpServers, mcpErr := g.Store.ListMCPServers()
	dbMs := time.Since(t0).Milliseconds()

	if fleetErr != nil || tokErr != nil || mcpErr != nil {
		var errs []string
		if fleetErr != nil {
			errs = append(errs, "fleet: "+fleetErr.Error())
		}
		if tokErr != nil {
			errs = append(errs, "tokens: "+tokErr.Error())
		}
		if mcpErr != nil {
			errs = append(errs, "mcp: "+mcpErr.Error())
		}
		checks = append(checks, doctorCheck{
			Name:      "storage.sqlite",
			Category:  "storage",
			Status:    doctorFail,
			Detail:    "Store read failed: " + strings.Join(errs, "; "),
			Hint:      "Verify SQLite database path, disk space, and file permissions.",
			LatencyMs: dbMs,
		})
		return finalizeDoctorReport(start, liveProbe, checks)
	}

	checks = append(checks, doctorCheck{
		Name:      "storage.sqlite",
		Category:  "storage",
		Status:    doctorPass,
		Detail:    fmt.Sprintf("Loaded %d keys, %d routes, %d aliases, %d tokens, %d MCP servers (privacy=%s)", len(keys), len(routes), len(aliases), len(tokens), len(mcpServers), scheduler.EffectivePrivacyMode(cfg.PrivacyMode)),
		LatencyMs: dbMs,
	})

	// 2. Encryption / Master Key health (decrypt all provider keys & MCP headers)
	t0 = time.Now()
	var decryptBroken []string
	keyChecked := 0
	for _, k := range keys {
		if strings.TrimSpace(k.EncryptedKey) == "" {
			continue
		}
		keyChecked++
		if _, err := g.decrypt(k.EncryptedKey); err != nil {
			decryptBroken = append(decryptBroken, "key:"+k.Name)
		}
	}
	for _, srv := range mcpServers {
		if strings.TrimSpace(srv.HeadersEncrypted) == "" {
			continue
		}
		keyChecked++
		if _, err := g.decryptMCPHeaders(srv); err != nil {
			decryptBroken = append(decryptBroken, "mcp:"+srv.Name)
		}
	}
	if len(decryptBroken) > 0 {
		checks = append(checks, doctorCheck{
			Name:      "security.master_key",
			Category:  "security",
			Status:    doctorFail,
			Detail:    fmt.Sprintf("Failed to decrypt %d/%d encrypted credentials (%s)", len(decryptBroken), keyChecked, strings.Join(decryptBroken, ", ")),
			Hint:      "Check SWITCHYARD_MASTER_KEY / encryption key consistency or re-save affected provider keys and MCP headers.",
			LatencyMs: time.Since(t0).Milliseconds(),
		})
	} else {
		checks = append(checks, doctorCheck{
			Name:      "security.master_key",
			Category:  "security",
			Status:    doctorPass,
			Detail:    fmt.Sprintf("Verified %d encrypted credentials decrypt cleanly", keyChecked),
			LatencyMs: time.Since(t0).Milliseconds(),
		})
	}

	// 3. Client Tokens & Quota
	activeTokens := 0
	var nearQuota []string
	for _, tok := range tokens {
		if !tok.Active {
			continue
		}
		activeTokens++
		if tok.QuotaLimit != nil && *tok.QuotaLimit > 0 {
			pct := float64(tok.UsedTokens) / float64(*tok.QuotaLimit)
			if pct >= 0.90 {
				nearQuota = append(nearQuota, fmt.Sprintf("%s (%.0f%%)", tok.Name, pct*100))
			}
		}
	}
	switch {
	case activeTokens == 0:
		checks = append(checks, doctorCheck{
			Name:     "auth.client_tokens",
			Category: "auth",
			Status:   doctorWarn,
			Detail:   "No active client tokens configured",
			Hint:     "Create an active sk-portal-* token under Gateway -> Client Tokens to authenticate IDE/CLI clients.",
		})
	case len(nearQuota) > 0:
		checks = append(checks, doctorCheck{
			Name:     "auth.client_tokens",
			Category: "auth",
			Status:   doctorWarn,
			Detail:   fmt.Sprintf("%d active tokens; nearing quota limit: %s", activeTokens, strings.Join(nearQuota, ", ")),
			Hint:     "Increase or reset token quota limits before clients hit HTTP 429.",
		})
	default:
		checks = append(checks, doctorCheck{
			Name:     "auth.client_tokens",
			Category: "auth",
			Status:   doctorPass,
			Detail:   fmt.Sprintf("%d active client token(s) within quota", activeTokens),
		})
	}

	// 4. Provider Keys Health
	keyByID := make(map[string]scheduler.ProviderKey, len(keys))
	healthyKeys, cooldownKeys, invalidKeys, exhaustedKeys := 0, 0, 0, 0
	for _, k := range keys {
		keyByID[k.ID] = k
		switch strings.ToLower(strings.TrimSpace(k.KeyState)) {
		case "healthy", "":
			healthyKeys++
		case "cooldown", "rate_limited":
			cooldownKeys++
		case "exhausted":
			exhaustedKeys++
		default:
			invalidKeys++
		}
	}
	switch {
	case len(keys) == 0:
		checks = append(checks, doctorCheck{
			Name:     "fleet.provider_keys",
			Category: "fleet",
			Status:   doctorWarn,
			Detail:   "No provider API keys configured",
			Hint:     "Add at least one upstream provider key via Onboarding or Keys.",
		})
	case healthyKeys == 0:
		checks = append(checks, doctorCheck{
			Name:     "fleet.provider_keys",
			Category: "fleet",
			Status:   doctorFail,
			Detail:   fmt.Sprintf("0/%d provider keys healthy (cooldown=%d, exhausted=%d, invalid=%d)", len(keys), cooldownKeys, exhaustedKeys, invalidKeys),
			Hint:     "Inspect failing provider keys, refresh exhausted quotas, or run Cooldown Probe.",
		})
	case invalidKeys > 0 || exhaustedKeys > 0 || cooldownKeys > 0:
		checks = append(checks, doctorCheck{
			Name:     "fleet.provider_keys",
			Category: "fleet",
			Status:   doctorWarn,
			Detail:   fmt.Sprintf("%d/%d provider keys healthy (cooldown=%d, exhausted=%d, invalid=%d)", healthyKeys, len(keys), cooldownKeys, exhaustedKeys, invalidKeys),
			Hint:     "Review non-healthy keys in Keys panel or trigger Cooldown Probe to heal recovered keys.",
		})
	default:
		checks = append(checks, doctorCheck{
			Name:     "fleet.provider_keys",
			Category: "fleet",
			Status:   doctorPass,
			Detail:   fmt.Sprintf("All %d provider key(s) healthy", healthyKeys),
		})
	}

	// 5. Routes & Circuit Breakers
	enabledRoutes := make([]scheduler.Route, 0, len(routes))
	enabledByModel := map[string]bool{}
	openCircuits := 0
	var danglingRouteKeys []string
	for _, rt := range routes {
		if !rt.Enabled || rt.RouteState == "disabled" {
			continue
		}
		enabledRoutes = append(enabledRoutes, rt)
		enabledByModel[rt.ModelID] = true
		if strings.EqualFold(rt.CircuitState, "open") {
			openCircuits++
		}
		if rt.ProviderKeyID != "" {
			if _, ok := keyByID[rt.ProviderKeyID]; !ok {
				danglingRouteKeys = append(danglingRouteKeys, rt.ModelID)
			}
		}
	}
	switch {
	case len(enabledRoutes) == 0:
		checks = append(checks, doctorCheck{
			Name:     "fleet.routes",
			Category: "fleet",
			Status:   doctorWarn,
			Detail:   fmt.Sprintf("0/%d routes enabled", len(routes)),
			Hint:     "Enable at least one model route so gateway requests have a valid target.",
		})
	case len(danglingRouteKeys) > 0:
		checks = append(checks, doctorCheck{
			Name:     "fleet.routes",
			Category: "fleet",
			Status:   doctorFail,
			Detail:   fmt.Sprintf("%d enabled route(s) reference missing provider keys: %s", len(danglingRouteKeys), strings.Join(danglingRouteKeys, ", ")),
			Hint:     "Re-bind affected routes to an existing provider key or remove stale routes.",
		})
	case openCircuits > 0:
		checks = append(checks, doctorCheck{
			Name:     "fleet.routes",
			Category: "fleet",
			Status:   doctorWarn,
			Detail:   fmt.Sprintf("%d enabled routes; %d circuit breaker(s) currently OPEN", len(enabledRoutes), openCircuits),
			Hint:     "Check upstream status for open circuits or wait for half-open recovery probe.",
		})
	default:
		checks = append(checks, doctorCheck{
			Name:     "fleet.routes",
			Category: "fleet",
			Status:   doctorPass,
			Detail:   fmt.Sprintf("%d enabled route(s), 0 open circuits, all key bindings valid", len(enabledRoutes)),
		})
	}

	// 6. Alias Pools Integrity
	var brokenAliases []string
	for _, a := range aliases {
		validTargets := 0
		for _, tm := range a.TargetModels {
			if enabledByModel[tm] {
				validTargets++
			}
		}
		if len(a.TargetModels) == 0 || validTargets == 0 {
			brokenAliases = append(brokenAliases, a.Alias)
		}
	}
	if len(brokenAliases) > 0 {
		sort.Strings(brokenAliases)
		checks = append(checks, doctorCheck{
			Name:     "fleet.aliases",
			Category: "fleet",
			Status:   doctorWarn,
			Detail:   fmt.Sprintf("%d/%d alias(es) have 0 enabled target routes: %s", len(brokenAliases), len(aliases), strings.Join(brokenAliases, ", ")),
			Hint:     "Update alias target pools to point to enabled routes or remove unused aliases.",
		})
	} else {
		checks = append(checks, doctorCheck{
			Name:     "fleet.aliases",
			Category: "fleet",
			Status:   doctorPass,
			Detail:   fmt.Sprintf("All %d alias pool(s) resolve to at least one enabled route", len(aliases)),
		})
	}

	// 7. Gateway Shields (Redaction, Compaction, 4-Phase Stream Watchdog)
	mcpRedact := mcpRedactPolicyFromRequest(nil)
	egressRedact := egressRedactPolicyFromRequest(nil)
	mcpCompact := mcpCompactOptionsFromRequest(nil)
	wdCfg := effectiveStreamWatchdogConfig(30000, 0)
	cStats := g.respCache().Stats()
	shieldDetail := fmt.Sprintf(
		"MCP redact=%v, MCP compact=%v (%dB), LLM egress redact=%v, cache=%d entries (%dB, default_ttl=%ds), byte_caps chat=%dB/upstream=%dB, stream watchdog connect=%v / thinking_cap=%v / idle=%v / max_total=%v",
		mcpRedact.Enabled(),
		mcpCompact.Enabled, mcpCompact.MaxBytes,
		egressRedact.Enabled(),
		cStats.Entries, cStats.TotalBytes, cStats.DefaultTTLSec,
		maxChatBodyBytes(), maxUpstreamBodyBytes(),
		wdCfg.ConnectTimeout, wdCfg.MaxThinkingDuration, wdCfg.IdleTimeout, wdCfg.MaxTotalDuration,
	)
	shieldStatus := doctorPass
	shieldHint := ""
	if !mcpRedact.Enabled() {
		shieldStatus = doctorWarn
		shieldHint = "SWITCHYARD_MCP_REDACT is disabled; re-enable it so MCP tool outputs scrub secrets before reaching models."
	} else if !egressRedact.Enabled() && strings.TrimSpace(os.Getenv("SWITCHYARD_EGRESS_REDACT")) == "" {
		shieldHint = "Optional: set SWITCHYARD_EGRESS_REDACT=1 (or send X-Switchyard-Redact: on) to also scrub outbound LLM prompts."
	}
	checks = append(checks, doctorCheck{
		Name:     "gateway.shields",
		Category: "gateway",
		Status:   shieldStatus,
		Detail:   shieldDetail,
		Hint:     shieldHint,
	})

	// 8. MCP Gateway Upstream Servers
	checks = append(checks, g.doctorCheckMCPServers(ctx, mcpServers, liveProbe))

	// 9. Optional Live Upstream Reachability Probe (?probe=1)
	checks = append(checks, g.doctorCheckUpstreamReachability(ctx, enabledRoutes, liveProbe))

	return finalizeDoctorReport(start, liveProbe, checks)
}

func (g *Gateway) doctorCheckMCPServers(ctx context.Context, servers []store.MCPServer, liveProbe bool) doctorCheck {
	t0 := time.Now()
	enabled := make([]store.MCPServer, 0, len(servers))
	for _, s := range servers {
		if s.Enabled && strings.TrimSpace(s.URL) != "" {
			enabled = append(enabled, s)
		}
	}
	if len(enabled) == 0 {
		return doctorCheck{
			Name:     "mcp.servers",
			Category: "mcp",
			Status:   doctorSkip,
			Detail:   "No enabled upstream MCP servers registered",
			Hint:     "Register external Streamable HTTP MCP servers under Extend -> MCP Gateway if needed.",
		}
	}

	if liveProbe {
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		for _, srv := range enabled {
			srv := srv
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = g.syncMCPServerTools(probeCtx, srv)
			}()
		}
		wg.Wait()
	}

	rt := g.mcpRT()
	rt.mu.RLock()
	totalTools := 0
	var failed []string
	unsynced := 0
	for _, srv := range enabled {
		entry := rt.servers[srv.ID]
		if entry == nil {
			unsynced++
			continue
		}
		if entry.lastErr != "" {
			failed = append(failed, fmt.Sprintf("%s (%s)", srv.Name, entry.lastErr))
		} else {
			totalTools += len(entry.tools)
		}
	}
	rt.mu.RUnlock()

	ms := time.Since(t0).Milliseconds()
	switch {
	case len(failed) > 0:
		status := doctorWarn
		if len(failed) == len(enabled) {
			status = doctorFail
		}
		return doctorCheck{
			Name:      "mcp.servers",
			Category:  "mcp",
			Status:    status,
			Detail:    fmt.Sprintf("%d/%d MCP server(s) unhealthy: %s", len(failed), len(enabled), strings.Join(failed, "; ")),
			Hint:      "Verify upstream MCP server URL, auth headers, and availability, then refresh in MCP Gateway.",
			LatencyMs: ms,
		}
	case unsynced > 0 && !liveProbe:
		return doctorCheck{
			Name:      "mcp.servers",
			Category:  "mcp",
			Status:    doctorPass,
			Detail:    fmt.Sprintf("%d enabled MCP server(s) (%d cached tools, %d not yet synced)", len(enabled), totalTools, unsynced),
			Hint:      "Run Deep Live Probe (?probe=1) to verify live MCP handshake and tool discovery.",
			LatencyMs: ms,
		}
	default:
		return doctorCheck{
			Name:      "mcp.servers",
			Category:  "mcp",
			Status:    doctorPass,
			Detail:    fmt.Sprintf("All %d enabled MCP server(s) healthy (%d aggregated tools)", len(enabled), totalTools),
			LatencyMs: ms,
		}
	}
}

func (g *Gateway) doctorCheckUpstreamReachability(ctx context.Context, enabledRoutes []scheduler.Route, liveProbe bool) doctorCheck {
	if !liveProbe {
		return doctorCheck{
			Name:     "fleet.upstream_probe",
			Category: "fleet",
			Status:   doctorSkip,
			Detail:   "Skipped live upstream network probe in quick mode",
			Hint:     "Run Deep Live Probe (?probe=1) to check DNS/TLS/HTTP reachability for enabled provider hosts.",
		}
	}

	// Deduplicate enabled upstream base URLs.
	seen := map[string]bool{}
	targets := make([]string, 0)
	for _, rt := range enabledRoutes {
		base := strings.TrimSpace(rt.BaseURL)
		if base == "" {
			continue
		}
		u, err := url.Parse(base)
		if err != nil || u.Scheme == "" || u.Host == "" {
			continue
		}
		origin := u.Scheme + "://" + u.Host
		if !seen[origin] {
			seen[origin] = true
			targets = append(targets, origin)
		}
	}
	if len(targets) == 0 {
		return doctorCheck{
			Name:     "fleet.upstream_probe",
			Category: "fleet",
			Status:   doctorSkip,
			Detail:   "No enabled upstream base URLs to probe",
		}
	}
	sort.Strings(targets)

	t0 := time.Now()
	probeCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()

	client := &http.Client{
		Transport: sharedUpstreamTransport,
		Timeout:   2 * time.Second,
	}

	var mu sync.Mutex
	var unreachable []string
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup

	for _, origin := range targets {
		origin := origin
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			req, err := http.NewRequestWithContext(probeCtx, http.MethodHead, origin, nil)
			if err != nil {
				mu.Lock()
				unreachable = append(unreachable, origin)
				mu.Unlock()
				return
			}
			resp, err := client.Do(req)
			if err != nil {
				mu.Lock()
				unreachable = append(unreachable, fmt.Sprintf("%s (%v)", origin, err))
				mu.Unlock()
				return
			}
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()

	ms := time.Since(t0).Milliseconds()
	if len(unreachable) > 0 {
		sort.Strings(unreachable)
		status := doctorWarn
		if len(unreachable) == len(targets) {
			status = doctorFail
		}
		return doctorCheck{
			Name:      "fleet.upstream_probe",
			Category:  "fleet",
			Status:    status,
			Detail:    fmt.Sprintf("%d/%d upstream host(s) unreachable: %s", len(unreachable), len(targets), strings.Join(unreachable, "; ")),
			Hint:      "Check outbound network/proxy connectivity or disable dead provider routes.",
			LatencyMs: ms,
		}
	}
	return doctorCheck{
		Name:      "fleet.upstream_probe",
		Category:  "fleet",
		Status:    doctorPass,
		Detail:    fmt.Sprintf("All %d unique upstream provider host(s) reachable", len(targets)),
		LatencyMs: ms,
	}
}

func finalizeDoctorReport(start time.Time, liveProbe bool, checks []doctorCheck) doctorReport {
	var sum doctorSummary
	var failHints []string
	var warnHints []string
	seenHint := map[string]bool{}

	for _, c := range checks {
		sum.Total++
		switch c.Status {
		case doctorPass:
			sum.Pass++
		case doctorWarn:
			sum.Warn++
			if c.Hint != "" && !seenHint[c.Hint] {
				seenHint[c.Hint] = true
				warnHints = append(warnHints, c.Hint)
			}
		case doctorFail:
			sum.Fail++
			if c.Hint != "" && !seenHint[c.Hint] {
				seenHint[c.Hint] = true
				failHints = append(failHints, c.Hint)
			}
		case doctorSkip:
			sum.Skip++
		}
	}

	nextSteps := make([]string, 0, len(failHints)+len(warnHints))
	nextSteps = append(nextSteps, failHints...)
	nextSteps = append(nextSteps, warnHints...)

	health := "healthy"
	if sum.Fail > 0 {
		health = "unhealthy"
	} else if sum.Warn > 0 {
		health = "degraded"
	}

	return doctorReport{
		OK:         sum.Fail == 0,
		Health:     health,
		CheckedAt:  time.Now().UTC().Format(time.RFC3339),
		DurationMs: time.Since(start).Milliseconds(),
		LiveProbe:  liveProbe,
		Summary:    sum,
		Checks:     checks,
		NextSteps:  nextSteps,
	}
}
