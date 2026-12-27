package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

const (
	defaultOfferPreflightTimeoutMs = 12000
	minOfferPreflightTimeoutMs     = 1000
	maxOfferPreflightTimeoutMs     = 30000
	offerPreflightMaxRespBytes     = 64 * 1024
)

// OfferApplyRequest is the one-click execute counterpart of the dry-run plan.
// Only "add" actions are executed; update/retire stay manual. OfferIDs, when
// non-empty, restricts execution to those offers.
//
// Preflight pin probing is enabled by default so dead/retired/misconfigured
// upstream models are rejected BEFORE creating a route in SQLite, and terminal
// failures (402/404/410) are immediately emitted as lifecycle events back to
// WoolRadar. Set SkipPreflight=true only for offline/manual overrides.
type OfferApplyRequest struct {
	OfferPlanRequest
	OfferIDs           []string            `json:"offer_ids,omitempty"`
	SkipPreflight      bool                `json:"skip_preflight,omitempty"`
	PreflightTimeoutMs int                 `json:"preflight_timeout_ms,omitempty"`
	MountPools         bool                `json:"mount_pools,omitempty"`
	PoolOverrides      map[string][]string `json:"pool_overrides,omitempty"`
}

type OfferPreflightResult struct {
	OK         bool
	HTTPStatus int
	LatencyMs  int64
	ErrMsg     string
}

type OfferApplyResult struct {
	OfferID             string   `json:"offer_id"`
	ModelID             string   `json:"model_id"`
	RouteID             string   `json:"route_id,omitempty"`
	Status              string   `json:"status"` // created | blocked_dead | skipped
	Reason              string   `json:"reason,omitempty"`
	PreflightHTTPStatus int      `json:"preflight_http_status,omitempty"`
	PreflightLatencyMs  int64    `json:"preflight_latency_ms,omitempty"`
	LifecycleEmitted    bool     `json:"lifecycle_emitted,omitempty"`
	LifecycleEvent      string   `json:"lifecycle_event,omitempty"`
	MountedPools        []string `json:"mounted_pools,omitempty"`
	SkippedPools        []string `json:"skipped_pools,omitempty"`
}

type OfferApplyReport struct {
	AppliedAt string             `json:"applied_at"`
	Preflight bool               `json:"preflight"`
	Created   int                `json:"created"`
	Blocked   int                `json:"blocked"`
	Skipped   int                `json:"skipped"`
	Results   []OfferApplyResult `json:"results"`
	Note      string             `json:"note"`
}

func clampPreflightTimeout(ms int) time.Duration {
	if ms <= 0 {
		return time.Duration(defaultOfferPreflightTimeoutMs) * time.Millisecond
	}
	if ms < minOfferPreflightTimeoutMs {
		ms = minOfferPreflightTimeoutMs
	}
	if ms > maxOfferPreflightTimeoutMs {
		ms = maxOfferPreflightTimeoutMs
	}
	return time.Duration(ms) * time.Millisecond
}

// defaultOfferPreflightProbe runs a minimal 1-token pin request against the
// candidate route using the bound local API key to confirm the model and
// endpoint are actually callable before creating a route.
func defaultOfferPreflightProbe(
	ctx context.Context,
	rt scheduler.Route,
	apiKey string,
	timeout time.Duration,
) OfferPreflightResult {
	base := strings.TrimRight(strings.TrimSpace(rt.BaseURL), "/")
	if base == "" || !strings.HasPrefix(base, "http") || strings.Contains(base, "{") {
		return OfferPreflightResult{
			OK:     false,
			ErrMsg: fmt.Sprintf("invalid or templated base_url %q", rt.BaseURL),
		}
	}

	var targetURL string
	var payload map[string]interface{}
	headers := map[string]string{
		"Content-Type": "application/json",
	}

	providerType := strings.ToLower(strings.TrimSpace(rt.ProviderType))
	switch {
	case providerType == "gemini" && !strings.HasSuffix(strings.ToLower(base), "/openai"):
		targetURL = geminiEndpointURL(base, rt.UpstreamModel, false)
		headers["x-goog-api-key"] = apiKey
		payload = map[string]interface{}{
			"contents": []map[string]interface{}{
				{"parts": []map[string]interface{}{{"text": "ping"}}},
			},
			"generationConfig": map[string]interface{}{
				"maxOutputTokens": 1,
			},
		}
	case providerType == "anthropic":
		targetURL = base + "/messages"
		headers["x-api-key"] = apiKey
		headers["anthropic-version"] = "2023-06-01"
		payload = map[string]interface{}{
			"model":      rt.UpstreamModel,
			"max_tokens": 1,
			"messages": []map[string]interface{}{
				{"role": "user", "content": "ping"},
			},
		}
	default:
		targetURL = base + "/chat/completions"
		headers["Authorization"] = "Bearer " + apiKey
		payload = map[string]interface{}{
			"model":       rt.UpstreamModel,
			"max_tokens":  1,
			"temperature": 0,
			"messages": []map[string]interface{}{
				{"role": "user", "content": "ping"},
			},
		}
	}

	rawBody, err := json.Marshal(payload)
	if err != nil {
		return OfferPreflightResult{OK: false, ErrMsg: err.Error()}
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, targetURL, bytes.NewReader(rawBody))
	if err != nil {
		return OfferPreflightResult{OK: false, ErrMsg: err.Error()}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	start := time.Now()
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return OfferPreflightResult{
			OK:        false,
			LatencyMs: latency,
			ErrMsg:    err.Error(),
		}
	}
	defer resp.Body.Close()

	respBytes, _ := readBounded(resp.Body, offerPreflightMaxRespBytes, "offer_preflight_resp")
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return OfferPreflightResult{
			OK:         true,
			HTTPStatus: resp.StatusCode,
			LatencyMs:  latency,
		}
	}

	snippet := strings.TrimSpace(string(respBytes))
	if len(snippet) > 240 {
		snippet = snippet[:240]
	}
	errMsg := fmt.Sprintf("preflight HTTP %d", resp.StatusCode)
	if snippet != "" {
		errMsg += ": " + snippet
	}
	return OfferPreflightResult{
		OK:         false,
		HTTPStatus: resp.StatusCode,
		LatencyMs:  latency,
		ErrMsg:     errMsg,
	}
}

func (g *Gateway) resolveOfferKeySecret(providerKeyID string) (string, error) {
	keys, err := g.Store.ListKeys()
	if err != nil {
		return "", err
	}
	for _, k := range keys {
		if k.ID != providerKeyID {
			continue
		}
		if k.EncryptedKey == "" {
			return "", errors.New("provider key has empty secret")
		}
		if g.Cfg.Decrypt != nil {
			return g.decrypt(k.EncryptedKey)
		}
		return k.EncryptedKey, nil
	}
	return "", fmt.Errorf("provider key %q not found", providerKeyID)
}

func offerPoolAliases(act OfferPlanAction, req OfferApplyRequest) ([]string, bool) {
	if !req.MountPools {
		return nil, false
	}
	if overrides, ok := req.PoolOverrides[act.OfferID]; ok {
		return append([]string(nil), overrides...), true
	}
	aliases := make([]string, 0, len(act.PoolSuggestions))
	for _, suggestion := range act.PoolSuggestions {
		aliases = append(aliases, suggestion.Alias)
	}
	return aliases, true
}

func mountOfferPools(st store.Store, modelID string, aliases []string) (mounted, skipped []string) {
	for _, raw := range aliases {
		aliasName := strings.TrimSpace(raw)
		if aliasName == "" {
			continue
		}
		if isDedicatedOfferAlias(aliasName) {
			skipped = append(skipped, fmt.Sprintf("%s: dedicated line; offer routes are never mounted", aliasName))
			continue
		}
		alias, err := st.GetAlias(aliasName)
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("%s: lookup failed: %v", aliasName, err))
			continue
		}
		if alias == nil {
			sum := sha256.Sum256([]byte("offer-pool|" + strings.ToLower(aliasName)))
			alias = &store.Alias{
				ID:          "alias-offer-" + hex.EncodeToString(sum[:8]),
				Alias:       aliasName,
				Description: "Pool created by offers apply; explicit offer suggestions",
				Mode:        "single",
			}
		}
		if containsModel(alias.TargetModels, modelID) {
			skipped = append(skipped, fmt.Sprintf("%s: already contains %s", aliasName, modelID))
			continue
		}
		alias.TargetModels = append(alias.TargetModels, modelID)
		if err := st.UpsertAlias(*alias); err != nil {
			skipped = append(skipped, fmt.Sprintf("%s: persist failed: %v", aliasName, err))
			continue
		}
		mounted = append(mounted, fmt.Sprintf("%s: appended %s at tail", aliasName, modelID))
	}
	return mounted, skipped
}

// ApplyOfferAdds recomputes the plan and creates routes for add actions using
// a background context. Prefer ApplyOfferAddsWithContext from HTTP handlers.
func (g *Gateway) ApplyOfferAdds(doc OfferRegistryDocument, req OfferApplyRequest) (*OfferApplyReport, error) {
	return g.ApplyOfferAddsWithContext(context.Background(), doc, req)
}

// ApplyOfferAddsWithContext recomputes the plan, runs a preflight pin probe on
// each candidate route (unless req.SkipPreflight is true), blocks dead routes
// while emitting lifecycle events back to WoolRadar, and persists only verified
// routes. Alias membership remains a manual decision.
func (g *Gateway) ApplyOfferAddsWithContext(ctx context.Context, doc OfferRegistryDocument, req OfferApplyRequest) (*OfferApplyReport, error) {
	planReq := req.OfferPlanRequest
	if req.MountPools {
		planReq.IncludeNoop = true
	}
	plan, err := g.PlanOfferImport(doc, planReq)
	if err != nil {
		return nil, err
	}
	routes, err := g.Store.ListRoutes()
	if err != nil {
		return nil, fmt.Errorf("list routes for pool mounting: %w", err)
	}
	routeByID := make(map[string]scheduler.Route, len(routes))
	for _, route := range routes {
		routeByID[route.ID] = route
	}
	want := map[string]bool{}
	for _, id := range req.OfferIDs {
		if id = strings.TrimSpace(id); id != "" {
			want[id] = true
		}
	}
	preflightEnabled := !req.SkipPreflight
	timeout := clampPreflightTimeout(req.PreflightTimeoutMs)
	note := "preflight pin-probe enabled: only live routes created; pool mounting remains disabled unless mount_pools=true"
	if !preflightEnabled {
		note = "preflight skipped: routes created enabled; pool mounting is explicit and should follow a pin-test"
	}
	report := &OfferApplyReport{
		AppliedAt: time.Now().UTC().Format(time.RFC3339),
		Preflight: preflightEnabled,
		Note:      note,
	}
	for _, act := range plan.Actions {
		if act.Action != "add" && !(req.MountPools && act.Action == "noop" && act.ExistingRouteID != "") {
			continue
		}
		if len(want) > 0 && !want[act.OfferID] {
			continue
		}
		if act.Action == "noop" {
			existing := routeByID[act.ExistingRouteID]
			res := OfferApplyResult{
				OfferID: act.OfferID,
				ModelID: existing.ModelID,
				RouteID: act.ExistingRouteID,
				Status:  "skipped",
				Reason:  "route already exists; evaluated explicit pool decision",
			}
			if aliases, enabled := offerPoolAliases(act, req); enabled {
				if len(aliases) == 0 {
					res.SkippedPools = []string{"explicit pool decision: no pools selected"}
				} else {
					res.MountedPools, res.SkippedPools = mountOfferPools(g.Store, res.ModelID, aliases)
				}
			}
			report.Skipped++
			report.Results = append(report.Results, res)
			continue
		}
		d := act.ProposedRoute
		sum := sha256.Sum256([]byte(act.OfferID + "|" + d.ModelID + "|" + act.ProviderKeyID))
		route := scheduler.Route{
			ID:                "route-offer-" + hex.EncodeToString(sum[:8]),
			Name:              d.Name,
			ProviderKeyID:     act.ProviderKeyID,
			ModelID:           d.ModelID,
			DisplayName:       d.ModelID,
			BaseURL:           d.BaseURL,
			ProviderType:      d.ProviderType,
			UpstreamModel:     d.UpstreamModel,
			TaskRole:          d.TaskRole,
			RouteState:        "healthy",
			CircuitState:      "closed",
			SupportsVision:    d.SupportsVision,
			SupportsTools:     d.SupportsTools,
			SupportsJSONMode:  d.SupportsJSONMode,
			SupportsStreaming: d.SupportsStreaming,
			MaxContext:        d.MaxContext,
			PrivacyTier:       d.PrivacyTier,
			Enabled:           true,
			CreatedAt:         time.Now().UTC().Format(time.RFC3339),
		}
		res := OfferApplyResult{OfferID: act.OfferID, ModelID: d.ModelID}

		if preflightEnabled {
			apiKey, keyErr := g.resolveOfferKeySecret(act.ProviderKeyID)
			if keyErr != nil {
				res.Status = "skipped"
				res.Reason = "preflight key decrypt failed: " + keyErr.Error()
				report.Skipped++
				report.Results = append(report.Results, res)
				continue
			}

			probeRes := defaultOfferPreflightProbe(ctx, route, apiKey, timeout)
			res.PreflightHTTPStatus = probeRes.HTTPStatus
			res.PreflightLatencyMs = probeRes.LatencyMs

			if !probeRes.OK {
				// Emit lifecycle event for classifiable failures (402/404/410/429)
				if delivery, emitted := g.EmitRouteProbeFailure(ctx, route, probeRes.HTTPStatus, probeRes.ErrMsg, false); emitted {
					res.LifecycleEmitted = true
					res.LifecycleEvent = delivery.Event.Event
				}
				if probeRes.HTTPStatus == http.StatusTooManyRequests {
					res.Status = "skipped"
					res.Reason = "preflight rate-limited (HTTP 429); retry later"
					report.Skipped++
				} else {
					res.Status = "blocked_dead"
					res.Reason = probeRes.ErrMsg
					report.Blocked++
				}
				report.Results = append(report.Results, res)
				continue
			}
		}

		res.RouteID = route.ID
		if err := g.Store.UpsertRoute(route); err != nil {
			res.Status = "skipped"
			res.Reason = err.Error()
			report.Skipped++
		} else {
			res.Status = "created"
			report.Created++
			if aliases, enabled := offerPoolAliases(act, req); enabled {
				if len(aliases) == 0 {
					res.SkippedPools = []string{"explicit pool decision: no pools selected"}
				} else {
					res.MountedPools, res.SkippedPools = mountOfferPools(g.Store, route.ModelID, aliases)
				}
			}
		}
		report.Results = append(report.Results, res)
	}
	if report.Results == nil {
		report.Results = []OfferApplyResult{}
	}
	return report, nil
}

func (g *Gateway) handleOffersApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method not allowed"})
		return
	}
	var req OfferApplyRequest
	bodyBytes, err := readBounded(r.Body, offersPlanMaxBodyBytes, "offers_apply_body")
	if err != nil {
		var bErr *byteBudgetError
		if errors.As(err, &bErr) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]interface{}{"error": bErr.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	if len(strings.TrimSpace(string(bodyBytes))) > 0 {
		if err := json.Unmarshal(bodyBytes, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid JSON body: " + err.Error()})
			return
		}
	}
	doc, err := g.loadOfferRegistryDoc(r.Context(), req.OfferPlanRequest)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	report, err := g.ApplyOfferAddsWithContext(r.Context(), doc, req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, report)
}
