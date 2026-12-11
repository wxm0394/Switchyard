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
//
// Execution modes controlled by alias.RaceHedgeDelayMs:
//   - 0 (default): parallel race — launches all selected racers at once and
//     returns the first validator-passing response, cancelling slower siblings.
//   - >0 (staggered hedge): launches the first candidate immediately and only
//     launches the next candidate if the in-flight attempt fails fast or
//     exceeds RaceHedgeDelayMs without a valid response, cutting RPM fan-out
//     amplification on thin pools while still hedging tail latency.
//
// Candidate selection deduplicates by ProviderKeyID when multiple keys are
// available so one request never hammers the same upstream key in parallel.
// If all racers fail (or none are healthy) and alias.AggregatorModels is
// configured, serveRace degrades to calling an aggregator directly with the
// original prompt (x-gateway-race: fallback-aggregator) before returning 503.
func (g *Gateway) serveRace(w http.ResponseWriter, r *http.Request, raw map[string]interface{}, bodyBytes []byte, token *store.ClientToken, displayModel string, cls scheduler.Classification, alias store.Alias, routes []scheduler.Route, keys map[string]scheduler.ProviderKey, cfg scheduler.SchedulerConfig) {
	start := time.Now()
	groupID := newRaceGroupID()
	w.Header().Set("x-gateway-race", "on")

	enabledRoutes := []scheduler.Route{}
	for _, rt := range routes {
		if rt.Enabled && rt.RouteState != "disabled" {
			enabledRoutes = append(enabledRoutes, rt)
		}
	}

	raceBody, err := swarmDirectBody(bodyBytes, false)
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

	maxRacers := alias.SwarmMaxProposers
	if maxRacers <= 0 {
		maxRacers = raceDefaultMaxRacers
	}
	cands, _ := g.selectCandidates(cls, "", alias.TargetModels, enabledRoutes, keys, cfg)
	cands = g.filterUnpacedCandidates(cands, time.Now())
	cands = dedupCandidatesByKey(cands, maxRacers)

	var winner *swarmSubCall
	if len(cands) > 0 {
		raceCtx, cancel := context.WithTimeout(r.Context(), swarmProposalDeadline)
		defer cancel()

		resultCh := make(chan swarmSubCall, len(cands))
		var wg sync.WaitGroup

		launch := func(c scheduler.Candidate) {
			wg.Add(1)
			go func(cand scheduler.Candidate) {
				defer wg.Done()
				if cand.Route.CircuitState == "half_open" {
					if !g.acquireHalfOpen(cand.Route.ID) {
						resultCh <- swarmSubCall{cand: cand, valid: false}
						return
					}
					defer g.releaseHalfOpen(cand.Route.ID)
				}
				tier := upstream.TimeoutTierFor(cand.Route.ID, cand.Route.Name, cand.Route.ModelID, cand.Route.UpstreamModel, cand.Route.BaseURL, cand.Route.TaskRole, false)
				timeoutMs := tier.TimeoutMs
				if maxMs := int(swarmProposalDeadline.Milliseconds()); maxMs > 0 && maxMs < timeoutMs {
					timeoutMs = maxMs
				}
				callStart := time.Now()
				status, respBody, usage, upstreamErr := g.swarmCallOne(raceCtx, cand, raceBody, timeoutMs)
				latencyMs := int(time.Since(callStart).Milliseconds())
				// Cancelled because another racer already won or the client
				// disconnected: never penalise a cancelled healthy sibling.
				if errors.Is(raceCtx.Err(), context.Canceled) {
					return
				}
				if upstreamErr != nil {
					g.applyFailure(cand, upstreamErr, status, latencyMs)
					g.observe(cand, scheduler.SizeClassOf(cls.EstimatedTokens), string(upstreamErr.Category), time.Since(callStart), false)
					resultCh <- swarmSubCall{cand: cand, valid: false}
					return
				}
				vr := validator.Validate(respBody, nil, rfType)
				if !vr.Valid {
					_ = g.Store.RecordFailure(cand.Route.ID, cand.Key.ID, vr.Code, vr.Reason, latencyMs, false)
					g.observe(cand, scheduler.SizeClassOf(cls.EstimatedTokens), "validator_fail", time.Since(callStart), false)
					resultCh <- swarmSubCall{cand: cand, valid: false}
					return
				}
				pT, cT, tot := swarmUsageFromBody(respBody)
				if usage <= 0 {
					usage = tot
				}
				resultCh <- swarmSubCall{
					cand:          cand,
					status:        status,
					body:          respBody,
					usage:         usage,
					promptTok:     pT,
					completionTok: cT,
					latencyMs:     latencyMs,
					role:          fmt.Sprintf("race:winner:%s (200)", cand.Route.ModelID),
					valid:         true,
				}
			}(c)
		}

		hedgeDelay := time.Duration(alias.RaceHedgeDelayMs) * time.Millisecond
		nextIdx := 0
		if hedgeDelay <= 0 {
			// Parallel race: launch all candidates immediately.
			for nextIdx < len(cands) {
				launch(cands[nextIdx])
				nextIdx++
			}
		} else {
			// Staggered hedge: start with candidate 0 only.
			launch(cands[0])
			nextIdx = 1
		}

		var hedgeTimer *time.Timer
		var hedgeCh <-chan time.Time
		resetHedgeTimer := func() {
			if hedgeTimer != nil {
				if !hedgeTimer.Stop() {
					select {
					case <-hedgeTimer.C:
					default:
					}
				}
			}
			if hedgeDelay > 0 && nextIdx < len(cands) {
				hedgeTimer = time.NewTimer(hedgeDelay)
				hedgeCh = hedgeTimer.C
			} else {
				hedgeCh = nil
			}
		}
		resetHedgeTimer()

		completed := 0
	raceLoop:
		for completed < len(cands) {
			select {
			case res := <-resultCh:
				completed++
				if res.valid {
					rCopy := res
					winner = &rCopy
					cancel()
					break raceLoop
				}
				// Fast failure during staggered hedge: launch the next
				// candidate immediately without waiting for hedgeDelay.
				if nextIdx < len(cands) {
					launch(cands[nextIdx])
					nextIdx++
					resetHedgeTimer()
				}
			case <-hedgeCh:
				if nextIdx < len(cands) {
					launch(cands[nextIdx])
					nextIdx++
					resetHedgeTimer()
				}
			case <-raceCtx.Done():
				break raceLoop
			}
		}
		if hedgeTimer != nil {
			hedgeTimer.Stop()
		}
		cancel()
	}

	stream := false
	if s, ok := raw["stream"].(bool); ok {
		stream = s
	}

	// Fallback to aggregatorModels when all racers failed (or pool was empty).
	if winner == nil && len(alias.AggregatorModels) > 0 {
		if stream {
			if directStreamBody, err := swarmDirectBody(bodyBytes, true); err == nil {
				w.Header().Set("x-gateway-race", "fallback-aggregator")
				aggRes, aborted := g.trySwarmAggregatorsStream(r.Context(), w, alias, directStreamBody, displayModel, "race:fallback-aggregator", cls, enabledRoutes, keys, cfg, start)
				if aborted {
					return
				}
				if aggRes != nil {
					g.recordSwarmAuditAndMetrics(raw, token, cls, nil, aggRes, groupID)
					return
				}
				w.Header().Set("x-gateway-race", "on")
			}
		} else if aggRes := g.trySwarmAggregators(r.Context(), alias, raceBody, nil, "race:fallback-aggregator", rfType, cls, enabledRoutes, keys, cfg, start); aggRes != nil {
			winner = aggRes
			w.Header().Set("x-gateway-race", "fallback-aggregator")
		}
	}

	if winner == nil {
		g.chatError(w, "openai", 503, fmt.Sprintf("没有可用或健康的候选模型。当前任务需求: [%s], 私密需求: [%v], 需要图片支持: [%s]。请在控制台添加对应可用模型或检查 API Key 状态。", cls.TaskType, cls.IsPrivate, swarmImgLabel(cls)), "no_healthy_route", "no_route_available")
		return
	}

	w.Header().Set("x-gateway-race-winner", winner.cand.Route.ModelID)
	if cls.IsExplicitSession {
		if len(cands) > 0 && cands[0].IsSticky && winner.cand.Route.ID == cands[0].Route.ID {
			w.Header().Set("x-gateway-session-sticky", "hit")
		} else {
			w.Header().Set("x-gateway-session-sticky", "miss")
		}
		_ = g.Store.SetAffinity(cls.SessionKey, winner.cand.Route.ID, winner.cand.Key.ID, 1800)
	}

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
	g.keyPacer().RecordSuccess(winner.cand.Key.ID)
	_ = g.Store.IncrementTokenUsage(token.ID, billed)

	respBody := winner.body
	if stream {
		respBody = swarmSynthesizeSSE(respBody, displayModel, winner.promptTok, winner.completionTok, winner.usage)
	}
	g.chatSuccess(w, "openai", respBody, stream, displayModel, cls.EstimatedTokens)
}
