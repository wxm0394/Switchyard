package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
	"github.com/wxm0394/bridge-contracts"
)

const (
	defaultOffersRegistryURL = "https://wxm0394.github.io/WoolRadar/data/offers.json"
	offersPlanMaxBodyBytes   = 4 * 1024 * 1024 // 4 MiB hard cap for offers.json payloads
)

// Offer Registry wire types are generated in bridge-contracts. These aliases
// keep the gateway's existing internal call sites on the generated boundary.
type OfferRegistryDocument = contracts.OfferRegistryDocument
type OfferRecord = contracts.OfferRecord
type OfferQuota = contracts.OfferQuota
type OfferEligibility = contracts.OfferEligibility
type OfferVerification = contracts.OfferVerification
type OfferSwitchyardHint = contracts.SwitchyardHint

// OfferPlanRequest configures a dry-run route plan against an Offer Registry document.
type OfferPlanRequest struct {
	Document            *OfferRegistryDocument `json:"document,omitempty"`
	SourcePath          string                 `json:"source_path,omitempty"`
	SourceURL           string                 `json:"source_url,omitempty"`
	ProviderKeyBindings map[string]string      `json:"provider_key_bindings,omitempty"`
	Providers           []string               `json:"providers,omitempty"`
	IncludeNoop         bool                   `json:"include_noop,omitempty"`
	IncludeSkipNoKey    *bool                  `json:"include_skip_no_key,omitempty"`
}

type OfferRouteDraft struct {
	Name              string   `json:"name"`
	ModelID           string   `json:"model_id"`
	UpstreamModel     string   `json:"upstream_model"`
	BaseURL           string   `json:"base_url"`
	ProviderType      string   `json:"provider_type"`
	TaskRole          string   `json:"task_role"`
	MaxContext        int      `json:"max_context"`
	SupportsVision    bool     `json:"supports_vision"`
	SupportsTools     bool     `json:"supports_tools"`
	SupportsJSONMode  bool     `json:"supports_json_mode"`
	SupportsStreaming bool     `json:"supports_streaming"`
	PrivacyTier       string   `json:"privacy_tier"`
	SuggestedAliases  []string `json:"suggested_aliases,omitempty"`
}

type OfferPoolSuggestion struct {
	Alias         string `json:"alias"`
	Exists        bool   `json:"exists"`
	Position      string `json:"position"`
	Reason        string `json:"reason"`
	AlreadyMember bool   `json:"already_member"`
}

type OfferPlanAction struct {
	Action            string                `json:"action"` // add | update | retire | skip_no_key | noop
	OfferID           string                `json:"offer_id"`
	ProviderID        string                `json:"provider_id"`
	ProviderName      string                `json:"provider_name"`
	ModelID           string                `json:"model_id"`
	BaseURL           string                `json:"base_url"`
	APIFormat         string                `json:"api_format"`
	LifecycleState    string                `json:"lifecycle_state"`
	TermsRisk         string                `json:"terms_risk"`
	ClaimURL          string                `json:"claim_url,omitempty"`
	KeyEnvHint        string                `json:"key_env_hint,omitempty"`
	ProviderKeyID     string                `json:"provider_key_id,omitempty"`
	ProviderKeyName   string                `json:"provider_key_name,omitempty"`
	KeyState          string                `json:"key_state,omitempty"`
	KeyMask           string                `json:"key_mask,omitempty"`
	ExistingRouteID   string                `json:"existing_route_id,omitempty"`
	ExistingRouteName string                `json:"existing_route_name,omitempty"`
	ProposedRoute     *OfferRouteDraft      `json:"proposed_route,omitempty"`
	PoolSuggestions   []OfferPoolSuggestion `json:"pool_suggestions"`
	Changes           []string              `json:"changes,omitempty"`
	Reason            string                `json:"reason"`
}

type OfferPlanSummary struct {
	TotalOffers int `json:"total_offers"`
	Evaluated   int `json:"evaluated"`
	Add         int `json:"add"`
	Update      int `json:"update"`
	Retire      int `json:"retire"`
	SkipNoKey   int `json:"skip_no_key"`
	Noop        int `json:"noop"`
}

type OfferImportPlan struct {
	DryRun        bool              `json:"dry_run"`
	SchemaVersion string            `json:"schema_version"`
	Source        string            `json:"source"`
	GeneratedAt   string            `json:"generated_at"`
	PlannedAt     string            `json:"planned_at"`
	Summary       OfferPlanSummary  `json:"summary"`
	Actions       []OfferPlanAction `json:"actions"`
}

func normalizeBaseURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(strings.ToLower(raw)), "/")
}

func offerProviderType(o OfferRecord) string {
	if o.Switchyard != nil && strings.TrimSpace(o.Switchyard.ProviderType) != "" {
		return strings.ToLower(strings.TrimSpace(o.Switchyard.ProviderType))
	}
	switch strings.ToLower(strings.TrimSpace(o.APIFormat)) {
	case "anthropic_messages":
		return "anthropic"
	case "gemini_native":
		return "gemini"
	default:
		return "openai"
	}
}

func offerRoutePrefix(o OfferRecord) string {
	if o.Switchyard != nil && strings.TrimSpace(o.Switchyard.RoutePrefix) != "" {
		return strings.TrimSpace(o.Switchyard.RoutePrefix)
	}
	return strings.TrimSpace(o.ProviderID)
}

func offerPrivacyTier(termsRisk string) string {
	switch strings.ToLower(strings.TrimSpace(termsRisk)) {
	case "high", "medium":
		return "public"
	default:
		return "standard"
	}
}

func isOfferTerminalLifecycle(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "dead", "provider_withdrawn", "exhausted", "expired":
		return true
	default:
		return false
	}
}

func matchLocalProviderKey(
	offer OfferRecord,
	keys []scheduler.ProviderKey,
	bindings map[string]string,
) *scheduler.ProviderKey {
	if len(keys) == 0 {
		return nil
	}
	if bindings != nil {
		if boundID := strings.TrimSpace(bindings[offer.ProviderID]); boundID != "" {
			for i := range keys {
				if keys[i].ID == boundID {
					return &keys[i]
				}
			}
			return nil
		}
	}

	// Exact binding only: explicit provider_key_bindings (above) or a unique
	// exact base_url match. Never match by key-name substrings: a key named
	// e.g. "Kaggle GPU (Qwen3.6)" must not bind aliyun_qwen offers.
	offerBase := normalizeBaseURL(offer.BaseURL)
	if offerBase != "" && !strings.Contains(offerBase, "{") {
		var match *scheduler.ProviderKey
		for i := range keys {
			if normalizeBaseURL(keys[i].BaseURL) == offerBase {
				if match != nil {
					return nil // ambiguous: multiple keys share this base_url
				}
				match = &keys[i]
			}
		}
		return match
	}
	return nil
}

func matchExistingRoute(
	offer OfferRecord,
	matchedKey *scheduler.ProviderKey,
	routes []scheduler.Route,
) *scheduler.Route {
	wantModel := strings.TrimSpace(offer.ModelID)
	wantBase := normalizeBaseURL(offer.BaseURL)
	wantRouteModelID := offerRoutePrefix(offer) + "/" + wantModel

	// 1. Strongest match: same ProviderKeyID + same UpstreamModel
	if matchedKey != nil {
		for i := range routes {
			rt := &routes[i]
			if rt.ProviderKeyID == matchedKey.ID && strings.EqualFold(strings.TrimSpace(rt.UpstreamModel), wantModel) {
				return rt
			}
		}
	}

	// 2. Normalized BaseURL + UpstreamModel
	if wantBase != "" && !strings.Contains(wantBase, "{") {
		for i := range routes {
			rt := &routes[i]
			if normalizeBaseURL(rt.BaseURL) == wantBase && strings.EqualFold(strings.TrimSpace(rt.UpstreamModel), wantModel) {
				return rt
			}
		}
	}

	// 3. Conventional Switchyard route ModelID ("<prefix>/<model_id>")
	for i := range routes {
		rt := &routes[i]
		if strings.EqualFold(strings.TrimSpace(rt.ModelID), wantRouteModelID) {
			return rt
		}
	}
	return nil
}

func isDedicatedOfferAlias(alias string) bool {
	alias = strings.ToLower(strings.TrimSpace(alias))
	switch alias {
	case "pi", "lnr", "kaggle-gpu", "ceo", "lowend", "midend", "云算力":
		return true
	default:
		return false
	}
}

func offerPoolSuggestions(offer OfferRecord, aliases []store.Alias) ([]OfferPoolSuggestion, string) {
	if offer.Switchyard == nil || len(offer.Switchyard.SuggestedAliases) == 0 {
		return []OfferPoolSuggestion{}, ""
	}
	byName := make(map[string]store.Alias, len(aliases))
	for _, a := range aliases {
		byName[strings.ToLower(strings.TrimSpace(a.Alias))] = a
	}
	modelID := offerRoutePrefix(offer) + "/" + offer.ModelID
	status := strings.TrimSpace(offer.Verification.Status)
	lifecycle := strings.TrimSpace(offer.LifecycleState)
	suggestions := make([]OfferPoolSuggestion, 0, len(offer.Switchyard.SuggestedAliases))
	skipped := make([]string, 0)
	for _, raw := range offer.Switchyard.SuggestedAliases {
		aliasName := strings.TrimSpace(raw)
		if aliasName == "" {
			continue
		}
		if isDedicatedOfferAlias(aliasName) {
			skipped = append(skipped, fmt.Sprintf("%s (dedicated line; not a pool mount)", aliasName))
			continue
		}
		a, exists := byName[strings.ToLower(aliasName)]
		member := exists && containsModel(a.TargetModels, modelID)
		reason := fmt.Sprintf("offer verification.status=%s, lifecycle_state=%s; append at tail", status, lifecycle)
		if exists {
			if member {
				reason += "; already a member"
			} else {
				reason += "; existing pool"
			}
		} else {
			reason += "; pool will be created only after apply confirmation"
		}
		suggestions = append(suggestions, OfferPoolSuggestion{Alias: aliasName, Exists: exists, Position: "tail", Reason: reason, AlreadyMember: member})
	}
	return suggestions, strings.Join(skipped, ", ")
}

// PlanOfferImport computes a pure, read-only dry-run route diff from an OfferRegistryDocument
// against the gateway's live ProviderKeys and Routes. No store mutations are performed.
func (g *Gateway) PlanOfferImport(doc OfferRegistryDocument, req OfferPlanRequest) (*OfferImportPlan, error) {
	if err := validateOffersDocumentVersion(doc.SchemaVersion); err != nil {
		return nil, err
	}

	keys, err := g.Store.ListKeys()
	if err != nil {
		return nil, fmt.Errorf("list provider keys: %w", err)
	}
	routes, err := g.Store.ListRoutes()
	if err != nil {
		return nil, fmt.Errorf("list routes: %w", err)
	}
	aliases, err := g.Store.ListAliases()
	if err != nil {
		return nil, fmt.Errorf("list aliases: %w", err)
	}

	providerFilter := map[string]bool{}
	for _, p := range req.Providers {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
			providerFilter[p] = true
		}
	}
	includeSkipNoKey := true
	if req.IncludeSkipNoKey != nil {
		includeSkipNoKey = *req.IncludeSkipNoKey
	}

	summary := OfferPlanSummary{TotalOffers: len(doc.Offers)}
	actions := make([]OfferPlanAction, 0, len(doc.Offers))

	for _, offer := range doc.Offers {
		if len(providerFilter) > 0 && !providerFilter[strings.ToLower(offer.ProviderID)] {
			continue
		}
		summary.Evaluated++

		matchedKey := matchLocalProviderKey(offer, keys, req.ProviderKeyBindings)
		existingRoute := matchExistingRoute(offer, matchedKey, routes)

		act := OfferPlanAction{
			OfferID:        offer.OfferID,
			ProviderID:     offer.ProviderID,
			ProviderName:   offer.ProviderName,
			ModelID:        offer.ModelID,
			BaseURL:        offer.BaseURL,
			APIFormat:      offer.APIFormat,
			LifecycleState: offer.LifecycleState,
			TermsRisk:      offer.TermsRisk,
			ClaimURL:       offer.ClaimURL,
		}
		if offer.Switchyard != nil {
			act.KeyEnvHint = offer.Switchyard.KeyEnvHint
		}
		if matchedKey != nil {
			act.ProviderKeyID = matchedKey.ID
			act.ProviderKeyName = matchedKey.Name
			act.KeyState = matchedKey.KeyState
			act.KeyMask = matchedKey.KeyMask
		}
		if existingRoute != nil {
			act.ExistingRouteID = existingRoute.ID
			act.ExistingRouteName = existingRoute.Name
		}
		act.PoolSuggestions, _ = offerPoolSuggestions(offer, aliases)

		// Case 1: Offer is dead / withdrawn / exhausted / expired
		if isOfferTerminalLifecycle(offer.LifecycleState) {
			if existingRoute != nil && existingRoute.Enabled {
				act.Action = "retire"
				reason := fmt.Sprintf("offer lifecycle is %s", offer.LifecycleState)
				if strings.TrimSpace(offer.LifecycleReason) != "" {
					reason += ": " + strings.TrimSpace(offer.LifecycleReason)
				}
				act.Reason = reason
				if _, skipped := offerPoolSuggestions(offer, aliases); skipped != "" {
					act.Reason += "; skipped dedicated aliases: " + skipped
				}
				summary.Retire++
				actions = append(actions, act)
			} else {
				act.Action = "noop"
				act.Reason = fmt.Sprintf("offer is %s and no active local route is enabled", offer.LifecycleState)
				summary.Noop++
				if req.IncludeNoop {
					actions = append(actions, act)
				}
			}
			continue
		}

		// Case 2: Offer is active/degraded, but no configured local ProviderKey is bound
		if matchedKey == nil || matchedKey.KeyState == "unconfigured" || matchedKey.EncryptedKey == "" {
			act.Action = "skip_no_key"
			if matchedKey == nil {
				act.Reason = fmt.Sprintf("no local provider key matched for %s; claim key locally before onboarding", offer.ProviderID)
			} else {
				act.Reason = fmt.Sprintf("matched local key %q is unconfigured", matchedKey.Name)
			}
			if _, skipped := offerPoolSuggestions(offer, aliases); skipped != "" {
				act.Reason += "; skipped dedicated aliases: " + skipped
			}
			summary.SkipNoKey++
			if includeSkipNoKey {
				actions = append(actions, act)
			}
			continue
		}

		meta := inferModelMeta(offer.ModelID)
		pType := offerProviderType(offer)
		prefix := offerRoutePrefix(offer)
		draft := &OfferRouteDraft{
			Name:              prefix + "/" + offer.ModelID,
			ModelID:           prefix + "/" + offer.ModelID,
			UpstreamModel:     offer.ModelID,
			BaseURL:           offer.BaseURL,
			ProviderType:      pType,
			TaskRole:          meta.TaskRole,
			MaxContext:        meta.MaxContext,
			SupportsVision:    meta.SupportsVision,
			SupportsTools:     meta.SupportsTools,
			SupportsJSONMode:  meta.SupportsJSONMode,
			SupportsStreaming: meta.SupportsStreaming,
			PrivacyTier:       offerPrivacyTier(offer.TermsRisk),
		}
		if offer.Switchyard != nil && len(offer.Switchyard.SuggestedAliases) > 0 {
			draft.SuggestedAliases = append([]string(nil), offer.Switchyard.SuggestedAliases...)
		}

		// Case 3: Existing route matched -> check for drift
		if existingRoute != nil {
			var diffs []string
			if !strings.Contains(offer.BaseURL, "{") && normalizeBaseURL(existingRoute.BaseURL) != normalizeBaseURL(offer.BaseURL) {
				diffs = append(diffs, fmt.Sprintf("base_url: %s -> %s", existingRoute.BaseURL, offer.BaseURL))
			}
			if !existingRoute.Enabled {
				diffs = append(diffs, "enabled: false -> true")
			}
			if existingRoute.ProviderType != "" && !strings.EqualFold(existingRoute.ProviderType, pType) {
				diffs = append(diffs, fmt.Sprintf("provider_type: %s -> %s", existingRoute.ProviderType, pType))
			}

			if len(diffs) > 0 {
				act.Action = "update"
				act.ProposedRoute = draft
				act.Changes = diffs
				act.Reason = "route config drifted from offer registry: " + strings.Join(diffs, "; ")
				if _, skipped := offerPoolSuggestions(offer, aliases); skipped != "" {
					act.Reason += "; skipped dedicated aliases: " + skipped
				}
				summary.Update++
				actions = append(actions, act)
			} else {
				act.Action = "noop"
				act.Reason = fmt.Sprintf("route %q already matches offer", existingRoute.ModelID)
				summary.Noop++
				if req.IncludeNoop {
					actions = append(actions, act)
				}
			}
			continue
		}

		// Case 4: Active offer with local key and no existing route -> propose add
		act.Action = "add"
		act.ProposedRoute = draft
		act.Reason = fmt.Sprintf("new active offer for bound key %q (%s)", matchedKey.Name, offer.Quota.Summary)
		if _, skipped := offerPoolSuggestions(offer, aliases); skipped != "" {
			act.Reason += "; skipped dedicated aliases: " + skipped
		}
		summary.Add++
		actions = append(actions, act)
	}

	// Deterministic action order: retire -> add -> update -> skip_no_key -> noop
	actionOrder := map[string]int{
		"retire":      0,
		"add":         1,
		"update":      2,
		"skip_no_key": 3,
		"noop":        4,
	}
	sort.SliceStable(actions, func(i, j int) bool {
		if actionOrder[actions[i].Action] != actionOrder[actions[j].Action] {
			return actionOrder[actions[i].Action] < actionOrder[actions[j].Action]
		}
		if actions[i].ProviderID != actions[j].ProviderID {
			return actions[i].ProviderID < actions[j].ProviderID
		}
		return actions[i].ModelID < actions[j].ModelID
	})

	return &OfferImportPlan{
		DryRun:        true,
		SchemaVersion: doc.SchemaVersion,
		Source:        doc.Source,
		GeneratedAt:   doc.GeneratedAt,
		PlannedAt:     time.Now().UTC().Format(time.RFC3339),
		Summary:       summary,
		Actions:       actions,
	}, nil
}

func validateOffersDocumentVersion(version string) error {
	version = strings.TrimSpace(version)
	parts := strings.SplitN(version, ".", 2)
	if len(parts) == 0 || parts[0] != "0" {
		return fmt.Errorf("unsupported offers schema major version in %q (supported major version is 0)", version)
	}
	if version != contracts.SchemaVersion {
		return fmt.Errorf("unsupported offers schema_version %q (expected %q)", version, contracts.SchemaVersion)
	}
	return nil
}

func parseOfferRegistryDocument(raw []byte, source string) (OfferRegistryDocument, error) {
	var envelope struct {
		SchemaVersion string `json:"schema_version"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return OfferRegistryDocument{}, fmt.Errorf("parse %s offers json: %w", source, err)
	}
	if err := validateOffersDocumentVersion(envelope.SchemaVersion); err != nil {
		return OfferRegistryDocument{}, err
	}
	var doc OfferRegistryDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return OfferRegistryDocument{}, fmt.Errorf("parse %s offers json: %w", source, err)
	}
	return doc, nil
}

func (g *Gateway) loadOfferRegistryDoc(ctx context.Context, req OfferPlanRequest) (OfferRegistryDocument, error) {
	if req.Document != nil {
		if err := validateOffersDocumentVersion(req.Document.SchemaVersion); err != nil {
			return OfferRegistryDocument{}, err
		}
		return *req.Document, nil
	}
	if p := strings.TrimSpace(req.SourcePath); p != "" {
		raw, err := os.ReadFile(p)
		if err != nil {
			return OfferRegistryDocument{}, fmt.Errorf("read source_path: %w", err)
		}
		if int64(len(raw)) > offersPlanMaxBodyBytes {
			return OfferRegistryDocument{}, &byteBudgetError{Resource: "offers_file", Limit: offersPlanMaxBodyBytes}
		}
		return parseOfferRegistryDocument(raw, "offers file")
	}

	targetURL := strings.TrimSpace(req.SourceURL)
	if targetURL == "" {
		targetURL = strings.TrimSpace(os.Getenv("SWITCHYARD_OFFERS_URL"))
	}
	if targetURL == "" {
		targetURL = defaultOffersRegistryURL
	}
	parsed, err := url.Parse(targetURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return OfferRegistryDocument{}, fmt.Errorf("invalid source_url %q", targetURL)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return OfferRegistryDocument{}, err
	}
	httpReq.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(httpReq)
	if err != nil {
		return OfferRegistryDocument{}, fmt.Errorf("fetch offers url: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return OfferRegistryDocument{}, fmt.Errorf("fetch offers url returned HTTP %d", resp.StatusCode)
	}
	raw, err := readBounded(resp.Body, offersPlanMaxBodyBytes, "offers_remote_body")
	if err != nil {
		return OfferRegistryDocument{}, err
	}
	return parseOfferRegistryDocument(raw, "remote offers")
}

// FetchOffers loads and validates the configured Offer Registry feed through
// the generated bridge contract boundary.
func (g *Gateway) FetchOffers(ctx context.Context) (*contracts.OfferRegistryDocument, error) {
	doc, err := g.loadOfferRegistryDoc(ctx, OfferPlanRequest{})
	if err != nil {
		return nil, err
	}
	if err := validateOffersDocumentVersion(doc.SchemaVersion); err != nil {
		return nil, err
	}
	return &doc, nil
}

// EmitLifecycle implements BridgePort with a background delivery context.
func (g *Gateway) EmitLifecycle(ev contracts.LifecycleEvent) {
	_, _ = g.EmitLifecycleEvent(context.Background(), ev)
}

// handleOffersPlan serves GET/POST /api/gateway/offers/plan as a strict dry-run
// Offer Registry -> Switchyard route diff planner (never mutates routes or keys).
func (g *Gateway) handleOffersPlan(w http.ResponseWriter, r *http.Request) {
	var req OfferPlanRequest
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		req.SourceURL = q.Get("source_url")
		req.SourcePath = q.Get("source_path")
		req.IncludeNoop = q.Get("include_noop") == "1" || q.Get("include_noop") == "true"
		if raw := strings.TrimSpace(q.Get("providers")); raw != "" {
			for _, p := range strings.Split(raw, ",") {
				if p = strings.TrimSpace(p); p != "" {
					req.Providers = append(req.Providers, p)
				}
			}
		}
	case http.MethodPost:
		bodyBytes, err := readBounded(r.Body, offersPlanMaxBodyBytes, "offers_plan_body")
		if err != nil {
			var bErr *byteBudgetError
			if errors.As(err, &bErr) {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]interface{}{
					"error": bErr.Error(),
				})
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
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method not allowed"})
		return
	}

	doc, err := g.loadOfferRegistryDoc(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	plan, err := g.PlanOfferImport(doc, req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, plan)
}
