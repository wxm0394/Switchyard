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
	g.keyPacer().ObserveHeaderRemaining(keyID, remReq, resetRaw, now)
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

// cooldownProbeDispatcherModel maps a provider key ID to the route model_id
// that serves as that key's dedicated probe ("dispatcher") model. The probe
// sends its minimal chat completion through this model so probe traffic never
// touches a production model: idle routes are used where one exists, else the
// lightest route on the key, and the LNR production line is never a probe
// model. The map picks WHICH route to probe with; the route row in the DB
// supplies the exact upstream model string (see resolveCooldownProbeModel).
var cooldownProbeDispatcherModel = map[string]string{
	"pkey-1792990020820-wagy":   "google/gemini-3.5-flash-lite",           // Kaggle: idle route
	"pkey-1793148878560-1725":   "models/gemini-2.5-flash",                // doorman: idle route
	"pkey-1793250719282-n6nd":   "nemotron-3-nano:30b",                    // LLM7.io: idle route
	"pkey-1793101888930-pdls":   "nvidia/nemotron-3.5-lightning-30b-a3b",  // nvidia: only route
	"pkey-1793157644318-uqt0":   "DeepSeek-V4-Flash",                      // developer.amd: only route
	"pkey-1793199094028-edix":   "nvidia/nemotron-3-ultra-550b-a55b",      // requesty: only route
	"pkey-1793270067738-qvem":   "zai-glm-4.7-flash",                      // Zai: only route
	"pkey-1793257267232-5612":   "qwen2.5-coder-14b",                      // Kaggle GPU: only route
	"pkey-req_1a4c5ce757d981de": "deepseek-v4.1-flash-free",               // 100milionseek: only route
	"pkey-req_8f221d94a6cd3219": "gpt-6-luna",                             // coarena: only route
	"pkey-req_9fdd29093d3308af": "deepseek-v4.1-flash",                    // zro: only route
	"pkey-req_bc218fea358d289b": "lebrel/deepseek-v4.1-flash-uncensored",  // lebrel: only route (paid; a probe costs a few tokens)
	"pkey-req_c974cdd771638016": "ZhipuAI/GLM-5.2",                        // ModelScope: only route
	"pkey-req_49dbb889d790ece3": "nvidia/nemotron-3-ultra-550b-a55b:free", // kilo: only route
	"pkey-1793201840120-4clb":   "command-a-03-2025",                      // cohere: NOT cohere-transcribe-03-2026 (transcribe cannot take chat completions)
	"pkey-1793103556023-40jl":   "nvidia/nemotron-3.5-lightning:free",     // openrouter: NOT openrouter/z-ai/glm-5.3-flash (LNR production line)
	"pkey-req_0877217b88dce46a": "mistralai/codestral-2508",               // xkiro: lighter of the two routes
	"pkey-req_4365283918a76742": "google/gemini-2.5-flash",                // vercel
	"pkey-req_7d256211d14f71fd": "deepseek/deepseek-v4-flash-free",        // orcarouter
	"pkey-req_e926133cf7fa13f1": "z-ai/glm-5.3:free",                      // numes: NOT z-ai/glm-5.3 (that route is disabled)
}

// cooldownProbeExcludedKeys are keys the probe loop never probes. Merkium's
// ganymede-1.1 is too slow for the 60s loop tick (measured first token ~62s,
// total 63-69s per call, past both the tick and the gateway's 45s stream
// timeout); such a key heals only when its cooldown expires.
var cooldownProbeExcludedKeys = map[string]bool{
	"pkey-req_5854ae57cff3cf09": true, // merkium / ganymede-1.1
}

// resolveCooldownProbeModel picks the model to probe a key with: the mapped
// dispatcher route for the key when it exists, else the first enabled route
// on the key. It returns the route's upstream model — what the upstream
// actually expects — which usually equals the model_id, but not always: the
// Zai route's model_id is "zai-glm-4.7-flash" while its upstream model is
// "glm-4.7-flash", and sending the model_id would fail with model-not-found.
// Returns "" when the key has no usable route (caller then skips the probe).
func resolveCooldownProbeModel(keyID string, routes []scheduler.Route) string {
	pick := func(rt scheduler.Route) string {
		if m := strings.TrimSpace(rt.UpstreamModel); m != "" {
			return m
		}
		return strings.TrimSpace(rt.ModelID)
	}
	if want, ok := cooldownProbeDispatcherModel[keyID]; ok {
		for _, rt := range routes {
			if rt.ProviderKeyID == keyID && rt.ModelID == want {
				return pick(rt)
			}
		}
	}
	for _, rt := range routes {
		if rt.ProviderKeyID == keyID && rt.Enabled {
			return pick(rt)
		}
	}
	return ""
}

// ProbeBenchedCooldowns ports freellmapi's cooldown-probe.ts:
// scans keys in "cooldown" state, checks if at least 50% of the cooldown
// has elapsed (or force==true) with >=60s remaining, and probes the key with
// a minimal chat completion through its dispatcher model to clear the
// cooldown early when the upstream has genuinely recovered.
//
// The probe is a real chat completion, not GET /models: a 200 from /models
// only proves the provider's model list is reachable, not that chat quota is
// back, so the old probe falsely recovered still-exhausted keys (which then
// 429'd on real traffic). The probe calls the upstream directly with the
// decrypted key — it never goes through gateway routing, so it cannot trip
// production circuit breakers, shift adaptive weights, or write audit/cost
// rows. Only an HTTP 200 with a non-empty completion counts as recovered;
// 429 / 5xx / timeout / empty completion leave the key in cooldown.
func (g *Gateway) ProbeBenchedCooldowns(ctx context.Context, now time.Time, force bool) []CooldownProbeResult {
	keys, _ := g.Store.ListKeys()
	routes, _ := g.Store.ListRoutes()

	results := []CooldownProbeResult{}
	probedCount := 0
	client := &http.Client{Timeout: 10 * time.Second}

	for _, k := range keys {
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

		// Keys excluded from the probe heal only when their cooldown expires;
		// probing them would always fail (too slow for the loop tick) and must
		// not consume one of the 3 probe slots. The expiry branch above still
		// heals them, via the loop or a manual run. This check sits before
		// the probe-budget break below so an excluded key is always reported
		// as skipped, no matter how many probes already ran this pass.
		if cooldownProbeExcludedKeys[k.ID] {
			results = append(results, CooldownProbeResult{
				KeyID: k.ID, ProviderName: k.Name, Recovered: false,
				Reason:   "skipped: key excluded from cooldown probe (dispatcher model too slow for the loop); heals on cooldown expiry",
				ProbedAt: now.UTC().Format(time.RFC3339),
			})
			continue
		}

		if probedCount >= CooldownMaxProbesPerPass {
			break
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

		// No usable route means no model to probe with; leave in cooldown.
		probeModel := resolveCooldownProbeModel(k.ID, routes)
		if probeModel == "" {
			continue
		}

		probedCount++
		chatURL := strings.TrimRight(baseURL, "/") + "/chat/completions"
		payload := map[string]interface{}{
			"model":      probeModel,
			"stream":     false,
			"max_tokens": 20,
			"messages":   []map[string]interface{}{{"role": "user", "content": "Reply with exactly: ok"}},
		}
		probeResp, _, _, probeHdr, probeErr := doProbeChat(ctx, client, chatURL, apiKey, payload)
		if probeHdr != nil {
			g.ObserveUpstreamRateLimitHeaders(k.ID, probeHdr)
		}
		// Only a 200 with a real, non-empty completion proves chat quota is
		// back. Anything else — 429, 5xx, timeout, invalid JSON, or an empty
		// completion — leaves the key in cooldown.
		recovered := probeErr == nil && probeResp != nil && len(probeResp.Choices) > 0 &&
			strings.TrimSpace(probeContentText(probeResp.Choices[0].Message.Content)) != ""

		if recovered {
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
				Reason: "chat probe returned a valid completion; cooldown cleared early", ProbedAt: now.UTC().Format(time.RFC3339),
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
			if probeErr != nil {
				reason = probeErr.Error()
			} else {
				reason = "chat probe returned no completion"
			}
			if len(reason) > 200 {
				reason = reason[:200]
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

	// Evaluate pool observation (promotion and eviction) during cooldown probe pass
	g.EvaluatePoolObservation(ctx, now, force)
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
