package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
	"github.com/wxm0394/Switchyard/internal/upstream"
	"github.com/wxm0394/Switchyard/internal/validator"
)

const raceDefaultMaxRacers = 3

func newRaceGroupID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return fmt.Sprintf("race-%x", b)
}

// serveRace handles a request that resolved to a race-mode alias.
// It fans out in parallel to up to maxRacers healthy candidates and returns
// the first response that passes validator.Validate, immediately cancelling
// all remaining in-flight sibling calls without penalising them as failures.
func (g *Gateway) serveRace(w http.ResponseWriter, r *http.Request, raw map[string]interface{}, bodyBytes []byte, token *store.ClientToken, displayModel string, cls scheduler.Classification, alias store.Alias, routes []scheduler.Route, keys map[string]scheduler.ProviderKey, cfg scheduler.SchedulerConfig) {
	groupID := newRaceGroupID()
	w.Header().Set("x-gateway-race", "on")

	enabledRoutes := []scheduler.Route{}
	for _, rt := range routes {
		if rt.Enabled && rt.RouteState != "disabled" {
			enabledRoutes = append(enabledRoutes, rt)
		}
	}

	maxRacers := alias.SwarmMaxProposers
	if maxRacers <= 0 {
		maxRacers = raceDefaultMaxRacers
	}
	cands, _ := g.selectCandidates(cls, "", alias.TargetModels, enabledRoutes, keys, cfg)
	if len(cands) > maxRacers {
		cands = cands[:maxRacers]
	}
	if len(cands) == 0 {
		g.chatError(w, "openai", 503, fmt.Sprintf("没有可用或健康的候选模型。当前任务需求: [%s], 私密需求: [%v], 需要图片支持: [%s]。请在控制台添加对应可用模型或检查 API Key 状态。", cls.TaskType, cls.IsPrivate, swarmImgLabel(cls)), "no_healthy_route", "no_route_available")
		return
	}

	raceBody, err := swarmDirectBody(bodyBytes)
	if err != nil {
		g.chatError(w, "openai", 400, "failed to build race body: "+err.Error(), "invalid_request_error", "bad_request")
		return
	}

	rfType := ""
	if rf, ok := raw["response_format"].(map[string]interface{}); ok {
		if t, ok := rf["type"].(string); ok {
			rfType = t
		}
	}

	raceCtx, cancel := context.WithTimeout(r.Context(), swarmProposalDeadline)
	defer cancel()

	resultCh := make(chan swarmSubCall, len(cands))
	var wg sync.WaitGroup

	for _, cand := range cands {
		wg.Add(1)
		go func(c scheduler.Candidate) {
			defer wg.Done()
			if c.Route.CircuitState == "half_open" {
				if !g.acquireHalfOpen(c.Route.ID) {
					return
				}
				defer g.releaseHalfOpen(c.Route.ID)
			}
			tier := upstream.TimeoutTierFor(c.Route.ID, c.Route.Name, c.Route.ModelID, c.Route.UpstreamModel, c.Route.BaseURL, c.Route.TaskRole, false)
			timeoutMs := tier.TimeoutMs
			if maxMs := int(swarmProposalDeadline.Milliseconds()); maxMs > 0 && maxMs < timeoutMs {
				timeoutMs = maxMs
			}
			callStart := time.Now()
			status, respBody, usage, upstreamErr := g.swarmCallOne(raceCtx, c, raceBody, timeoutMs)
			latencyMs := int(time.Since(callStart).Milliseconds())
			// Cancelled because another racer already won or the client
			// disconnected: never penalise a cancelled healthy sibling.
			if errors.Is(raceCtx.Err(), context.Canceled) {
				return
			}
			if upstreamErr != nil {
				g.applyFailure(c, upstreamErr, status, latencyMs)
				g.observe(c, scheduler.SizeClassOf(cls.EstimatedTokens), string(upstreamErr.Category), time.Since(callStart), false)
				return
			}
			vr := validator.Validate(respBody, nil, rfType)
			if !vr.Valid {
				_ = g.Store.RecordFailure(c.Route.ID, c.Key.ID, vr.Code, vr.Reason, latencyMs, false)
				g.observe(c, scheduler.SizeClassOf(cls.EstimatedTokens), "validator_fail", time.Since(callStart), false)
				return
			}
			pT, cT, tot := swarmUsageFromBody(respBody)
			if usage <= 0 {
				usage = tot
			}
			resultCh <- swarmSubCall{
				cand:          c,
				status:        status,
				body:          respBody,
				usage:         usage,
				promptTok:     pT,
				completionTok: cT,
				latencyMs:     latencyMs,
				role:          fmt.Sprintf("race:winner:%s (200)", c.Route.ModelID),
				valid:         true,
			}
		}(cand)
	}

	go func() {
		wg.Wait()
		close(resultCh)
	}()

	var winner *swarmSubCall
	select {
	case res, ok := <-resultCh:
		if ok && res.valid {
			winner = &res
			// Cancel all slower in-flight racers immediately.
			cancel()
		}
	case <-raceCtx.Done():
	}

	if winner == nil {
		g.chatError(w, "openai", 503, fmt.Sprintf("没有可用或健康的候选模型。当前任务需求: [%s], 私密需求: [%v], 需要图片支持: [%s]。请在控制台添加对应可用模型或检查 API Key 状态。", cls.TaskType, cls.IsPrivate, swarmImgLabel(cls)), "no_healthy_route", "no_route_available")
		return
	}

	w.Header().Set("x-gateway-race-winner", winner.cand.Route.ModelID)

	// Record audit, metrics, and token usage for the winning call.
	rawModel := strings.TrimSpace(stringVal(raw["model"]))
	msgs := parseMessages(raw["messages"])
	var costUSD *float64
	if p, c, ok := parseUsageSplit(winner.body, false); ok {
		if v, found := CostFor(winner.cand.Route.ModelID, int64(p), int64(c)); found {
			costUSD = &v
		}
	}
	billed := winner.usage
	usageSource := "upstream"
	if billed <= 0 {
		billed = cls.EstimatedTokens
		usageSource = "estimate"
	}
	chainJSON, _ := json.Marshal([]string{winner.role})
	_ = g.Store.AddAudit(store.AuditRow{
		RequestID: newRequestID(), Timestamp: time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		SessionKey: cls.SessionKey, ClientTokenID: token.ID, ClientTokenName: token.Name,
		DetectedTaskType: cls.TaskType, IsPrivate: cls.IsPrivate,
		SelectedProviderKeyID: winner.cand.Key.ID, SelectedRouteID: winner.cand.Route.ID, SelectedModelID: winner.cand.Route.ModelID,
		FailoverChainJSON: string(chainJSON), EstimatedTokens: cls.EstimatedTokens, BilledTokens: billed, CostUSD: costUSD,
		UsageSource: usageSource, LatencyMs: winner.latencyMs, StatusCode: 200, ValidatorResult: "pass",
		PreviewPrompt: previewPrompt(msgs), RequestedModel: rawModel, SwarmGroupID: groupID,
	})
	_ = g.Store.RecordSuccess(winner.cand.Route.ID, winner.cand.Key.ID, billed, 0, winner.latencyMs)
	g.observe(winner.cand, scheduler.SizeClassOf(cls.EstimatedTokens), "ok", time.Duration(winner.latencyMs)*time.Millisecond, false)
	_ = g.Store.ResetKey429(winner.cand.Key.ID)
	_ = g.Store.IncrementTokenUsage(token.ID, billed)

	respBody := winner.body
	stream := false
	if s, ok := raw["stream"].(bool); ok {
		stream = s
	}
	if stream {
		respBody = swarmSynthesizeSSE(respBody, displayModel, winner.promptTok, winner.completionTok, winner.usage)
	}
	g.chatSuccess(w, "openai", respBody, stream, displayModel, cls.EstimatedTokens)
}
