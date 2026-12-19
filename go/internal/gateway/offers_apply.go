package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
)

// OfferApplyRequest is the one-click execute counterpart of the dry-run plan.
// Only "add" actions are executed; update/retire stay manual. OfferIDs, when
// non-empty, restricts execution to those offers.
type OfferApplyRequest struct {
	OfferPlanRequest
	OfferIDs []string `json:"offer_ids,omitempty"`
}

type OfferApplyResult struct {
	OfferID string `json:"offer_id"`
	ModelID string `json:"model_id"`
	RouteID string `json:"route_id,omitempty"`
	Status  string `json:"status"` // created | skipped
	Reason  string `json:"reason,omitempty"`
}

type OfferApplyReport struct {
	AppliedAt string             `json:"applied_at"`
	Created   int                `json:"created"`
	Skipped   int                `json:"skipped"`
	Results   []OfferApplyResult `json:"results"`
	Note      string             `json:"note"`
}

// ApplyOfferAdds recomputes the plan and creates routes for add actions.
// Routes are created enabled but are NOT added to any alias; alias membership
// stays a manual decision. Re-running is idempotent: created routes match as
// existing on the next plan and are no longer add actions.
func (g *Gateway) ApplyOfferAdds(doc OfferRegistryDocument, req OfferApplyRequest) (*OfferApplyReport, error) {
	plan, err := g.PlanOfferImport(doc, req.OfferPlanRequest)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, id := range req.OfferIDs {
		if id = strings.TrimSpace(id); id != "" {
			want[id] = true
		}
	}
	report := &OfferApplyReport{
		AppliedAt: time.Now().UTC().Format(time.RFC3339),
		Note:      "routes created enabled, not added to any alias; pin-test before mounting",
	}
	for _, act := range plan.Actions {
		if act.Action != "add" || act.ProposedRoute == nil {
			continue
		}
		if len(want) > 0 && !want[act.OfferID] {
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
		res := OfferApplyResult{OfferID: act.OfferID, ModelID: d.ModelID, RouteID: route.ID}
		if err := g.Store.UpsertRoute(route); err != nil {
			res.Status = "skipped"
			res.Reason = err.Error()
			report.Skipped++
		} else {
			res.Status = "created"
			report.Created++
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
	report, err := g.ApplyOfferAdds(doc, req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, report)
}
