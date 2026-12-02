package gateway

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
)

// Constants ported from freellmapi/server/src/services/cooldown-probe.ts
// and freellmapi/server/src/services/quota-forecast.ts.
const (
	CooldownMinElapsedFraction = 0.5
	CooldownMinRemaining       = 60 * time.Second
	CooldownDefaultDuration    = 15 * time.Minute
	CooldownMaxProbesPerPass   = 3

	LowBalanceThreshold        = 0.10 // <10% remaining -> warn
	LowBalanceAbsolute         = 20   // <20 remaining on big window -> warn
	LowBalanceAbsoluteMinLimit = 200
	RateWindowMinutes          = 10.0
	MinForecastRequests        = 3
)

// HeaderRateLimitObservation captures live x-ratelimit-* headers sniffed
// from upstream provider responses (freellmapi provider-quota.ts).
type HeaderRateLimitObservation struct {
	KeyID             string `json:"keyId"`
	LimitRequests     *int   `json:"limitRequests,omitempty"`
	RemainingRequests *int   `json:"remainingRequests,omitempty"`
	LimitTokens       *int   `json:"limitTokens,omitempty"`
	RemainingTokens   *int   `json:"remainingTokens,omitempty"`
	ResetAt           string `json:"resetAt,omitempty"`
	ObservedAt        string `json:"observedAt"`
}

// QuotaForecastEntry mirrors freellmapi's QuotaForecastEntry (#1104).
type QuotaForecastEntry struct {
	KeyID                 string   `json:"keyId"`
	ProviderName          string   `json:"providerName"`
	ProviderType          string   `json:"providerType"`
	Metric                string   `json:"metric"` // "tokens" | "requests"
	Used                  *int     `json:"used"`
	Remaining             *int     `json:"remaining"`
	Limit                 *int     `json:"limit"`
	RemainingPct          *float64 `json:"remainingPct"`
	ResetAt               string   `json:"resetAt,omitempty"`
	LowBalance            bool     `json:"lowBalance"`
	RatePerMin            *float64 `json:"ratePerMin"`
	EstimatedExhaustionAt string   `json:"estimatedExhaustionAt,omitempty"`
	Source                string   `json:"source"` // "header" | "local_quota"
}

// CooldownProbeResult reports the outcome of one early-recovery probe pass.
type CooldownProbeResult struct {
	KeyID        string `json:"keyId"`
	ProviderName string `json:"providerName"`
	Recovered    bool   `json:"recovered"`
	Reason       string `json:"reason"`
	ProbedAt     string `json:"probedAt"`
}

type cooldownProbeBackoff struct {
	failures    int
	nextProbeAt time.Time
}

func parseHeaderInt(h http.Header, keys ...string) *int {
	for _, k := range keys {
		raw := strings.TrimSpace(h.Get(k))
		if raw == "" {
			continue
		}
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			return &n
		}
	}
	return nil
}

// ObserveUpstreamRateLimitHeaders sniffs standard x-ratelimit-* headers from
// an upstream response and updates the key's live quota observation.
func (g *Gateway) ObserveUpstreamRateLimitHeaders(keyID string, h http.Header) {
	if keyID == "" || len(h) == 0 {
		return
	}
	limReq := parseHeaderInt(h, "X-Ratelimit-Limit-Requests", "Ratelimit-Limit-Requests", "X-RateLimit-Limit")
	remReq := parseHeaderInt(h, "X-Ratelimit-Remaining-Requests", "Ratelimit-Remaining-Requests", "X-RateLimit-Remaining")
	limTok := parseHeaderInt(h, "X-Ratelimit-Limit-Tokens", "Ratelimit-Limit-Tokens")
	remTok := parseHeaderInt(h, "X-Ratelimit-Remaining-Tokens", "Ratelimit-Remaining-Tokens")
	if limReq == nil && remReq == nil && limTok == nil && remTok == nil {
		return
	}
	resetRaw := strings.TrimSpace(h.Get("X-Ratelimit-Reset-Requests"))
	if resetRaw == "" {
		resetRaw = strings.TrimSpace(h.Get("X-Ratelimit-Reset-Tokens"))
	}
	if resetRaw == "" {
		resetRaw = strings.TrimSpace(h.Get("X-RateLimit-Reset"))
	}
	now := time.Now().UTC()
	obs := HeaderRateLimitObservation{
		KeyID:             keyID,
		LimitRequests:     limReq,
		RemainingRequests: remReq,
		LimitTokens:       limTok,
		RemainingTokens:   remTok,
		ResetAt:           resetRaw,
		ObservedAt:        now.Format(time.RFC3339),
	}
	g.forecastMu.Lock()
	if g.headerQuotas == nil {
		g.headerQuotas = map[string]HeaderRateLimitObservation{}
	}
	g.headerQuotas[keyID] = obs
	g.forecastMu.Unlock()
}

// ComputeQuotaForecasts aggregates header observations, local quota counters,
// and recent 10-minute audit activity into freellmapi-style exhaustion forecasts.
func (g *Gateway) ComputeQuotaForecasts(now time.Time) []QuotaForecastEntry {
	keys, _ := g.Store.ListKeys()
	logs, _ := g.Store.ListAudit(200, 0)

	windowCutoff := now.Add(-time.Duration(RateWindowMinutes) * time.Minute)
	recentReqs := map[string]int{}
	recentToks := map[string]int{}
	for _, l := range logs {
		if l.SelectedProviderKeyID == "" {
			continue
		}
		if ts, err := time.Parse(time.RFC3339, l.Timestamp); err == nil {
			if ts.Before(windowCutoff) {
				continue
			}
		}
		recentReqs[l.SelectedProviderKeyID]++
		tok := l.BilledTokens
		if tok <= 0 {
			tok = l.EstimatedTokens
		}
		recentToks[l.SelectedProviderKeyID] += tok
	}

	g.forecastMu.RLock()
	hdrMap := map[string]HeaderRateLimitObservation{}
	for k, v := range g.headerQuotas {
		hdrMap[k] = v
	}
	g.forecastMu.RUnlock()

	utcMidnight := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day()+1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)

	out := []QuotaForecastEntry{}
	for _, k := range keys {
		quota, _ := g.Store.GetQuota(k.ID)
		hdr, hasHdr := hdrMap[k.ID]

		entry := QuotaForecastEntry{
			KeyID:        k.ID,
			ProviderName: k.Name,
			ProviderType: k.ProviderType,
			Metric:       "tokens",
			ResetAt:      utcMidnight,
			Source:       "local_quota",
		}

		// Prefer header observations when available, else local daily token limit.
		if hasHdr && (hdr.RemainingRequests != nil || hdr.RemainingTokens != nil) {
			entry.Source = "header"
			if hdr.ResetAt != "" {
				entry.ResetAt = hdr.ResetAt
			}
			if hdr.RemainingTokens != nil {
				entry.Metric = "tokens"
				rem := *hdr.RemainingTokens
				entry.Remaining = &rem
				if hdr.LimitTokens != nil && *hdr.LimitTokens > 0 {
					lim := *hdr.LimitTokens
					used := lim - rem
					if used < 0 {
						used = 0
					}
					pct := math.Round((float64(rem)/float64(lim))*1000) / 10
					entry.Limit = &lim
					entry.Used = &used
					entry.RemainingPct = &pct
					entry.LowBalance = (float64(rem)/float64(lim)) < LowBalanceThreshold || (lim >= LowBalanceAbsoluteMinLimit && rem < LowBalanceAbsolute)
				}
			} else if hdr.RemainingRequests != nil {
				entry.Metric = "requests"
				rem := *hdr.RemainingRequests
				entry.Remaining = &rem
				if hdr.LimitRequests != nil && *hdr.LimitRequests > 0 {
					lim := *hdr.LimitRequests
					used := lim - rem
					if used < 0 {
						used = 0
					}
					pct := math.Round((float64(rem)/float64(lim))*1000) / 10
					entry.Limit = &lim
					entry.Used = &used
					entry.RemainingPct = &pct
					entry.LowBalance = (float64(rem)/float64(lim)) < LowBalanceThreshold || (lim >= LowBalanceAbsoluteMinLimit && rem < LowBalanceAbsolute)
				}
			}
		} else if quota.DailyTokenLimit != nil && *quota.DailyTokenLimit > 0 {
			lim := *quota.DailyTokenLimit
			used := quota.BilledTokensToday
			rem := lim - used
			if rem < 0 {
				rem = 0
			}
			pct := math.Round((float64(rem)/float64(lim))*1000) / 10
			entry.Limit = &lim
			entry.Used = &used
			entry.Remaining = &rem
			entry.RemainingPct = &pct
			entry.LowBalance = (float64(rem)/float64(lim)) < LowBalanceThreshold || (lim >= LowBalanceAbsoluteMinLimit && rem < LowBalanceAbsolute)
		} else {
			used := quota.BilledTokensToday
			entry.Used = &used
		}

		reqCount := recentReqs[k.ID]
		if reqCount >= MinForecastRequests {
			var rate float64
			if entry.Metric == "requests" {
				rate = float64(reqCount) / RateWindowMinutes
			} else {
				rate = float64(recentToks[k.ID]) / RateWindowMinutes
			}
			roundedRate := math.Round(rate*100) / 100
			entry.RatePerMin = &roundedRate
			if entry.Remaining != nil && *entry.Remaining > 0 && rate > 0 {
				minsLeft := float64(*entry.Remaining) / rate
				if minsLeft > 0 && minsLeft < 60*24*7 {
					exhaustAt := now.UTC().Add(time.Duration(minsLeft * float64(time.Minute)))
					entry.EstimatedExhaustionAt = exhaustAt.Format(time.RFC3339)
				}
			}
		}
		out = append(out, entry)
	}
	return out
}

// ProbeBenchedCooldowns ports freellmapi's cooldown-probe.ts:
// scans keys in "cooldown" state, checks if at least 50% of the cooldown
// has elapsed (or force==true) with >=60s remaining, and probes /models
// to clear the cooldown early when the upstream has recovered.
func (g *Gateway) ProbeBenchedCooldowns(ctx context.Context, now time.Time, force bool) []CooldownProbeResult {
	keys, _ := g.Store.ListKeys()
	routes, _ := g.Store.ListRoutes()

	results := []CooldownProbeResult{}
	probedCount := 0
	client := &http.Client{Timeout: 10 * time.Second}

	for _, k := range keys {
		if probedCount >= CooldownMaxProbesPerPass {
			break
		}
		if k.KeyState != "cooldown" || k.CooldownUntil == "" {
			continue
		}
		until, err := time.Parse(time.RFC3339, k.CooldownUntil)
		if err != nil {
			continue
		}
		remaining := until.Sub(now)
		if remaining <= 0 {
			// Already expired: heal immediately
			_ = g.Store.UpdateKeyState(k.ID, "healthy", "", false)
			results = append(results, CooldownProbeResult{
				KeyID: k.ID, ProviderName: k.Name, Recovered: true,
				Reason: "cooldown already expired", ProbedAt: now.UTC().Format(time.RFC3339),
			})
			continue
		}
		if !force {
			if remaining < CooldownMinRemaining {
				continue
			}
			// Assume standard 15m bench duration when checking 50% elapsed fraction
			if remaining > time.Duration(float64(CooldownDefaultDuration)*(1.0-CooldownMinElapsedFraction)) {
				continue
			}
			g.forecastMu.RLock()
			bo, hasBo := g.probeBackoffs[k.ID]
			g.forecastMu.RUnlock()
			if hasBo && now.Before(bo.nextProbeAt) {
				continue
			}
		}

		baseURL := strings.TrimSpace(k.BaseURL)
		if baseURL == "" {
			for _, rt := range routes {
				if rt.ProviderKeyID == k.ID && strings.TrimSpace(rt.BaseURL) != "" {
					baseURL = strings.TrimSpace(rt.BaseURL)
					break
				}
			}
		}
		if baseURL == "" {
			continue
		}
		if _, err := validateExternalProbeURL(baseURL); err != nil {
			continue
		}
		var apiKey string
		if k.EncryptedKey != "" {
			if dec, err := g.decrypt(k.EncryptedKey); err == nil {
				apiKey = dec
			}
		}

		probedCount++
		modelsURL := strings.TrimRight(baseURL, "/") + "/models"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
		if err != nil {
			continue
		}
		if strings.TrimSpace(apiKey) != "" {
			req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
		}
		resp, err := client.Do(req)
		if err == nil {
			g.ObserveUpstreamRateLimitHeaders(k.ID, resp.Header)
			resp.Body.Close()
		}

		if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			// Early recovery! Clear key cooldown and heal any routes using this key.
			_ = g.Store.UpdateKeyState(k.ID, "healthy", "", false)
			_ = g.Store.ResetKey429(k.ID)
			for _, rt := range routes {
				if rt.ProviderKeyID == k.ID && (rt.RouteState == "cooldown" || rt.CircuitState == "open") {
					_ = g.Store.UpdateRouteState(rt.ID, "healthy", "")
					_ = g.Store.UpdateCircuit(rt.ID, "closed", "", 0, 0)
				}
			}
			g.forecastMu.Lock()
			delete(g.probeBackoffs, k.ID)
			g.forecastMu.Unlock()
			results = append(results, CooldownProbeResult{
				KeyID: k.ID, ProviderName: k.Name, Recovered: true,
				Reason: "GET /models returned 200 OK; cooldown cleared early", ProbedAt: now.UTC().Format(time.RFC3339),
			})
		} else {
			// Failed probe: exponential backoff (2m, 4m, 8m, max 15m), never extend original cooldown
			g.forecastMu.Lock()
			if g.probeBackoffs == nil {
				g.probeBackoffs = map[string]cooldownProbeBackoff{}
			}
			bo := g.probeBackoffs[k.ID]
			bo.failures++
			backoffMins := 2 << (bo.failures - 1)
			if backoffMins > 15 {
				backoffMins = 15
			}
			bo.nextProbeAt = now.Add(time.Duration(backoffMins) * time.Minute)
			g.probeBackoffs[k.ID] = bo
			g.forecastMu.Unlock()

			reason := "probe failed"
			if err != nil {
				reason = err.Error()
			} else if resp != nil {
				reason = "HTTP " + strconv.Itoa(resp.StatusCode)
			}
			results = append(results, CooldownProbeResult{
				KeyID: k.ID, ProviderName: k.Name, Recovered: false,
				Reason: reason, ProbedAt: now.UTC().Format(time.RFC3339),
			})
		}
	}

	g.forecastMu.Lock()
	g.lastCooldownProbes = results
	g.forecastMu.Unlock()
	return results
}

// StartCooldownProbeLoop runs the background cooldown early-recovery scanner
// every 60s when ctx is active (unless COOLDOWN_PROBE_DISABLED=1).
func (g *Gateway) StartCooldownProbeLoop(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case t := <-ticker.C:
				g.ProbeBenchedCooldowns(ctx, t, false)
			}
		}
	}()
}

var _ = scheduler.Route{}
