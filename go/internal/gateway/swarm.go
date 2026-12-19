package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/wxm0394/Multi-Armed-Bandit/bridge"
	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
	"github.com/wxm0394/Switchyard/internal/upstream"
	"github.com/wxm0394/Switchyard/internal/validator"
)

const (
	swarmProposalTimeoutMs = 15000 // per-proposal timeout cap (15s)
	swarmMaxTokensCap      = 8192
)

// Package-level timeouts (var so tests can tighten them without sleeping).
var (
	swarmProposalDeadline = 18 * time.Second
	swarmGraceWindow      = 2500 * time.Millisecond
	swarmTotalDeadline    = 120 * time.Second
)

// swarmSubCall records the outcome of one proposer, aggregator, or racer call.
type swarmSubCall struct {
	cand          scheduler.Candidate
	status        int
	body          []byte
	usage         int // billed tokens (total_tokens)
	promptTok     int
	completionTok int
	hasUsageSplit bool
	latencyMs     int
	ttft          time.Duration
	ttftMs        int
	streamed      bool
	role          string // e.g. "swarm:proposer:<model> (200)"
	valid         bool
}

// newSwarmGroupID generates a cryptographically random group ID for one
// swarm or race request.
func newSwarmGroupID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return fmt.Sprintf("swarm-%x", b)
}

// swarmDirectBody builds a request body from the client's original body
// without modifying messages or max_tokens. Used when degrading from 0 valid
// proposals directly to an aggregator, or in race mode.
func swarmDirectBody(origBody []byte, stream bool) ([]byte, error) {
	reqBody := map[string]interface{}{}
	if err := json.Unmarshal(origBody, &reqBody); err != nil {
		return nil, err
	}
	reqBody["stream"] = stream
	delete(reqBody, "tools")
	delete(reqBody, "tool_choice")
	return json.Marshal(reqBody)
}

// swarmProposalBody builds the request body for one proposer call. It
// starts from the client's original body, forces stream=false, strips
// tools/tool_choice defensively, and clamps max_tokens to 8192.
func swarmProposalBody(origBody []byte, raw map[string]interface{}) ([]byte, error) {
	reqBody := map[string]interface{}{}
	if err := json.Unmarshal(origBody, &reqBody); err != nil {
		return nil, err
	}
	reqBody["stream"] = false
	delete(reqBody, "tools")
	delete(reqBody, "tool_choice")
	// Clamp max_tokens to 8192.
	if mt, ok := reqBody["max_tokens"].(float64); ok {
		v := int(mt)
		if v > swarmMaxTokensCap {
			reqBody["max_tokens"] = swarmMaxTokensCap
		}
	} else {
		reqBody["max_tokens"] = swarmMaxTokensCap
	}
	return json.Marshal(reqBody)
}

// swarmAggregatorBody builds the aggregation request body: the original
// messages with the synthesis prompt merged into the trailing user turn
// (when it is a plain-string user message) to avoid consecutive user turns
// that many upstream chat templates handle poorly.
func swarmAggregatorBody(origBody []byte, raw map[string]interface{}, proposals []string, stream bool) ([]byte, error) {
	reqBody := map[string]interface{}{}
	if err := json.Unmarshal(origBody, &reqBody); err != nil {
		return nil, err
	}
	reqBody["stream"] = stream
	delete(reqBody, "tools")
	delete(reqBody, "tool_choice")
	// Keep the client's max_tokens as-is (do not set if absent).
	var parts []string
	for i, p := range proposals {
		parts = append(parts, fmt.Sprintf("--- 参考回答 %d ---\n%s", i+1, p))
	}
	prompt := "以下是多个模型对上面问题的独立回答，仅供参考，其中可能有错误或遗漏：\n\n" +
		strings.Join(parts, "\n\n") +
		"\n\n请吸收其中正确的部分、纠正错误，给出你自己的最终答案。不要提及这些参考回答，不要解释你的综合过程，直接给出最终答案本身。"

	msgs, ok := reqBody["messages"].([]interface{})
	if !ok {
		msgs = []interface{}{}
	}
	merged := false
	if len(msgs) > 0 {
		if last, ok := msgs[len(msgs)-1].(map[string]interface{}); ok && last["role"] == "user" {
			if origContent, ok := last["content"].(string); ok {
				cloned := make(map[string]interface{}, len(last))
				for k, v := range last {
					cloned[k] = v
				}
				cloned["content"] = origContent + "\n\n" + prompt
				msgs[len(msgs)-1] = cloned
				merged = true
			}
		}
	}
	if !merged {
		msgs = append(msgs, map[string]interface{}{"role": "user", "content": prompt})
	}
	reqBody["messages"] = msgs
	return json.Marshal(reqBody)
}

// swarmAggregatorCollapsed detects degenerate short/truncated aggregations
// (e.g. returning "Sun" when proposals are full multi-sentence explanations).
// Short factual questions whose proposals are already short (< 60 runes median)
// are never flagged.
func swarmAggregatorCollapsed(aggContent string, proposals []string) bool {
	if len(proposals) == 0 {
		return false
	}
	lens := make([]int, 0, len(proposals))
	for _, p := range proposals {
		lens = append(lens, utf8.RuneCountInString(strings.TrimSpace(p)))
	}
	sort.Ints(lens)
	minLen := lens[0]
	medianLen := lens[len(lens)/2]
	if medianLen < 60 {
		return false
	}
	aggLen := utf8.RuneCountInString(strings.TrimSpace(aggContent))
	if aggLen < 15 || float64(aggLen) < float64(minLen)*0.15 {
		return true
	}
	return false
}

// swarmProposalTimeout computes the per-proposer timeout: min(tier timeout, 15s).
func swarmProposalTimeout(cand scheduler.Candidate) int {
	tier := upstream.TimeoutTierFor(cand.Route.ID, cand.Route.Name, cand.Route.ModelID, cand.Route.UpstreamModel, cand.Route.BaseURL, cand.Route.TaskRole, false)
	if tier.TimeoutMs < swarmProposalTimeoutMs {
		return tier.TimeoutMs
	}
	return swarmProposalTimeoutMs
}

// swarmProposalContent extracts the choices[0].message.content from a
// non-streaming upstream response body. Returns ok=false when the body
// is not a valid 200 response with non-empty content.
func swarmProposalContent(body []byte) (string, bool) {
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", false
	}
	if len(parsed.Choices) == 0 {
		return "", false
	}
	content := strings.TrimSpace(parsed.Choices[0].Message.Content)
	if content == "" {
		return "", false
	}
	return content, true
}

// swarmUsageFromBody extracts prompt/completion/total token counts from a
// non-streaming upstream response body.
func swarmUsageFromBody(body []byte) (prompt, completion, total int) {
	var parsed struct {
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &parsed) != nil || parsed.Usage == nil {
		return 0, 0, 0
	}
	tot := parsed.Usage.TotalTokens
	if tot <= 0 && (parsed.Usage.PromptTokens > 0 || parsed.Usage.CompletionTokens > 0) {
		tot = parsed.Usage.PromptTokens + parsed.Usage.CompletionTokens
	}
	return parsed.Usage.PromptTokens, parsed.Usage.CompletionTokens, tot
}

// swarmCallOne executes a single upstream call with a custom request body
// and a cancellable context. Always uses stream=false. When ctx is cancelled
// by the caller (e.g. grace window elapsed or race winner found), returns
// (0, nil, 0, nil) with ctx.Err() != nil so callers do not penalize healthy
// cancelled siblings as upstream failures.
func (g *Gateway) swarmCallOne(ctx context.Context, cand scheduler.Candidate, reqBodyBytes []byte, timeoutMs int) (int, []byte, int, *upstream.Error) {
	key, err := g.decrypt(cand.Key.EncryptedKey)
	if err != nil {
		return 0, nil, 0, &upstream.Error{Category: upstream.CategoryAuthInvalid, Message: "stored key could not be decrypted"}
	}
	nativeGemini := isNativeGeminiProvider(cand.Route.ProviderType) || isNativeGeminiProvider(cand.Key.ProviderType)
	var fwd []byte
	var url string
	if nativeGemini {
		var convErr error
		fwd, convErr = openAIToGeminiRequest(reqBodyBytes)
		if convErr != nil {
			return 400, nil, 0, &upstream.Error{Category: upstream.CategoryBadRequest, Message: convErr.Error()}
		}
		url = geminiEndpointURL(cand.Route.BaseURL, cand.Route.UpstreamModel, false)
	} else {
		reqBody := map[string]interface{}{}
		_ = json.Unmarshal(reqBodyBytes, &reqBody)
		reqBody["model"] = cand.Route.UpstreamModel
		delete(reqBody, "metadata")
		delete(reqBody, "thinking_budget_tokens")
		fwd, _ = json.Marshal(reqBody)
		base := strings.TrimRight(cand.Route.BaseURL, "/")
		url = base + "/chat/completions"
		if strings.HasSuffix(base, "/chat/completions") {
			url = base
		}
	}
	if timeoutMs <= 0 {
		timeoutMs = 1000
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, "POST", url, bytes.NewReader(fwd))
	if err != nil {
		return 0, nil, 0, &upstream.Error{Category: upstream.CategoryServerError, Message: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	if nativeGemini {
		req.Header.Set("x-goog-api-key", key)
	} else {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	g.keyPacer().RecordDispatch(cand.Key.ID, cand.Key.RPMLimit, time.Now())
	client := &http.Client{Transport: sharedUpstreamTransport}
	resp, err := client.Do(req)
	if err == nil && resp != nil {
		g.ObserveUpstreamRateLimitHeaders(cand.Key.ID, resp.Header)
	}
	if err != nil {
		// Distinguish deliberate parent-context cancellation (race winner /
		// grace-window stop / client disconnect) from an actual upstream timeout.
		if errors.Is(ctx.Err(), context.Canceled) {
			return 0, nil, 0, nil
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return 0, nil, 0, &upstream.Error{Category: upstream.CategoryTimeout, Message: err.Error()}
		}
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			return 0, nil, 0, &upstream.Error{Category: upstream.CategoryTimeout, Message: err.Error()}
		}
		return 0, nil, 0, &upstream.Error{Category: upstream.CategoryServerError, Message: err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBodyBytes()))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var parsed struct {
			Error struct {
				Param string `json:"param"`
				Code  string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &parsed)
		uerr := upstream.Normalize(resp.StatusCode, string(body), resp.Header, strings.ToLower(parsed.Error.Param), strings.ToLower(parsed.Error.Code))
		return resp.StatusCode, nil, 0, uerr
	}
	if nativeGemini {
		oaiBody, tot, convErr := geminiToOpenAIResponse(body, cand.Route.UpstreamModel)
		if convErr != nil {
			return resp.StatusCode, nil, 0, &upstream.Error{Category: upstream.CategoryServerError, Message: convErr.Error()}
		}
		return resp.StatusCode, oaiBody, tot, nil
	}
	_, _, billed := swarmUsageFromBody(body)
	return resp.StatusCode, body, billed, nil
}

// dedupCandidatesByKey prevents a single fan-out from hitting the same
// provider key multiple times when multiple distinct keys are available
// (avoiding self-inflicted 429 cooldowns on thin pools). When all candidates
// share a single key (e.g. a single proxy/aggregator key), multiple distinct
// models are preserved up to max.
func dedupCandidatesByKey(cands []scheduler.Candidate, max int) []scheduler.Candidate {
	if len(cands) == 0 || max <= 0 {
		return nil
	}
	distinctKeys := map[string]bool{}
	for _, c := range cands {
		distinctKeys[c.Key.ID] = true
	}
	if len(distinctKeys) <= 1 {
		if len(cands) > max {
			return cands[:max]
		}
		return cands
	}
	seenKey := map[string]bool{}
	out := make([]scheduler.Candidate, 0, max)
	for _, c := range cands {
		if seenKey[c.Key.ID] {
			continue
		}
		seenKey[c.Key.ID] = true
		out = append(out, c)
		if len(out) >= max {
			break
		}
	}
	return out
}

// swarmGroupCandidatesByModel groups healthy candidates by ModelID while
// preserving their scored order within each model, so multi-route / multi-key
// models can fail over across routes instead of overwriting each other.
func swarmGroupCandidatesByModel(cands []scheduler.Candidate) map[string][]scheduler.Candidate {
	out := map[string][]scheduler.Candidate{}
	for _, c := range cands {
		out[c.Route.ModelID] = append(out[c.Route.ModelID], c)
	}
	return out
}

// orderAggregatorsWithAffinity flattens aggregator candidates in configured
// model order and, when the session has a sticky aggregator route that is
// currently healthy and unpaced, promotes it to index 0 so multi-turn
// conversations stay on the same aggregator voice and hit prefix cache.
func (g *Gateway) orderAggregatorsWithAffinity(
	cls scheduler.Classification,
	modelOrder []string,
	byModel map[string][]scheduler.Candidate,
) ([]scheduler.Candidate, bool) {
	var ordered []scheduler.Candidate
	for _, modelID := range modelOrder {
		ordered = append(ordered, byModel[modelID]...)
	}
	if !cls.IsExplicitSession || len(ordered) <= 1 {
		return ordered, false
	}
	affRouteID, _, ok, _ := g.Store.GetAffinity(cls.SessionKey + ":agg")
	if !ok || affRouteID == "" {
		return ordered, false
	}
	now := time.Now()
	pacer := g.keyPacer()
	for i := range ordered {
		if ordered[i].Route.ID == affRouteID {
			if wait, _ := pacer.Check(ordered[i].Key.ID, ordered[i].Key.RPMLimit, now); wait > 0 {
				return ordered, false
			}
			aff := ordered[i]
			aff.IsSticky = true
			copy(ordered[1:i+1], ordered[0:i])
			ordered[0] = aff
			return ordered, true
		}
	}
	return ordered, false
}

// trySwarmAggregators attempts configured aggregators in config order (with
// session affinity promotion when healthy and unpaced), respecting
// swarmTotalDeadline. When proposals is non-empty, it validates against
// collapsed short answers.
func (g *Gateway) trySwarmAggregators(
	ctx context.Context,
	alias store.Alias,
	reqBody []byte,
	proposals []string,
	rolePrefix string,
	rfType string,
	cls scheduler.Classification,
	enabledRoutes []scheduler.Route,
	keys map[string]scheduler.ProviderKey,
	cfg scheduler.SchedulerConfig,
	start time.Time,
) *swarmSubCall {
	aggregatorCands, _ := g.selectCandidates(cls, "", alias.AggregatorModels, enabledRoutes, keys, cfg)
	aggregatorByModel := swarmGroupCandidatesByModel(aggregatorCands)
	ordered, _ := g.orderAggregatorsWithAffinity(cls, alias.AggregatorModels, aggregatorByModel)

	for _, ac := range ordered {
		rem := swarmTotalDeadline - time.Since(start)
		if rem <= 0 {
			return nil
		}
		if ctx.Err() != nil {
			return nil
		}
		sc := g.tryOneAggregator(ctx, ac, reqBody, proposals, rolePrefix, rfType, cls, rem)
		if sc != nil {
			return sc
		}
	}
	return nil
}

// trySwarmAggregatorsStream executes the aggregator stage using two-phase
// commit-on-first-content live SSE streaming (callUpstreamStream). Before the
// first content/tool_call chunk arrives, any error or empty stream fails over
// cleanly to the next aggregator candidate. Once committed, chunks flush live
// to w with real TTFT and the 20s idle watchdog. Returns (subCall, clientAborted).
func (g *Gateway) trySwarmAggregatorsStream(
	ctx context.Context,
	w http.ResponseWriter,
	alias store.Alias,
	reqBody []byte,
	displayModel string,
	rolePrefix string,
	cls scheduler.Classification,
	enabledRoutes []scheduler.Route,
	keys map[string]scheduler.ProviderKey,
	cfg scheduler.SchedulerConfig,
	start time.Time,
) (*swarmSubCall, bool) {
	aggregatorCands, _ := g.selectCandidates(cls, "", alias.AggregatorModels, enabledRoutes, keys, cfg)
	aggregatorByModel := swarmGroupCandidatesByModel(aggregatorCands)
	ordered, stickyHit := g.orderAggregatorsWithAffinity(cls, alias.AggregatorModels, aggregatorByModel)
	if cls.IsExplicitSession {
		if stickyHit {
			w.Header().Set("x-gateway-session-sticky", "hit")
		} else {
			w.Header().Set("x-gateway-session-sticky", "miss")
		}
	}

	for _, ac := range ordered {
		rem := swarmTotalDeadline - time.Since(start)
		if rem <= 0 || ctx.Err() != nil {
			return nil, false
		}
		sc, aborted := g.tryOneAggregatorStream(ctx, w, ac, reqBody, displayModel, rolePrefix, cls, rem)
		if aborted {
			return nil, true
		}
		if sc != nil {
			return sc, false
		}
	}
	return nil, false
}

func (g *Gateway) tryOneAggregatorStream(
	ctx context.Context,
	w http.ResponseWriter,
	ac scheduler.Candidate,
	reqBody []byte,
	displayModel string,
	rolePrefix string,
	cls scheduler.Classification,
	remaining time.Duration,
) (*swarmSubCall, bool) {
	if ac.Route.CircuitState == "half_open" {
		if !g.acquireHalfOpen(ac.Route.ID) {
			return nil, false
		}
		defer g.releaseHalfOpen(ac.Route.ID)
	}
	tier := upstream.TimeoutTierFor(ac.Route.ID, ac.Route.Name, ac.Route.ModelID, ac.Route.UpstreamModel, ac.Route.BaseURL, ac.Route.TaskRole, true)
	timeoutMs := tier.TimeoutMs
	if remMs := int(remaining.Milliseconds()); remMs < timeoutMs {
		timeoutMs = remMs
	}
	if timeoutMs <= 0 {
		return nil, false
	}
	g.keyPacer().RecordDispatch(ac.Key.ID, ac.Key.RPMLimit, time.Now())
	callStart := time.Now()
	sr := g.callUpstreamStream(ctx, w, ac, reqBody, "openai", displayModel, cls.EstimatedTokens, timeoutMs, streamIdleChunkTimeout)
	latencyMs := int(time.Since(callStart).Milliseconds())
	sizeClass := scheduler.SizeClassOf(cls.EstimatedTokens)
	if !sr.committed {
		if sr.clientAborted {
			return nil, true
		}
		if sr.emptyStream {
			_ = g.Store.RecordFailure(ac.Route.ID, ac.Key.ID, "fail_empty_content", "Streaming aggregator response carried no assistant content or tool_calls", latencyMs, false)
			g.observe(ac, sizeClass, bridge.CategoryEmptyStream, time.Since(callStart), true)
			return nil, false
		}
		if sr.upstreamErr != nil {
			g.applyFailure(ac, sr.upstreamErr, sr.statusCode, latencyMs)
			g.observe(ac, sizeClass, string(sr.upstreamErr.Category), time.Since(callStart), true)
		}
		return nil, false
	}
	return &swarmSubCall{
		cand:          ac,
		status:        200,
		usage:         sr.totalTokens,
		promptTok:     sr.promptTokens,
		completionTok: sr.completionTokens,
		hasUsageSplit: sr.hasUsageSplit,
		latencyMs:     latencyMs,
		ttft:          sr.ttft,
		ttftMs:        sr.ttftMs,
		streamed:      true,
		role:          fmt.Sprintf("%s:%s (200 stream)", rolePrefix, ac.Route.ModelID),
		valid:         true,
	}, false
}

// tryOneAggregator executes a single aggregator candidate attempt, releasing
// any half-open probe lock immediately when the attempt finishes (never
// deferred to the outer loop).
func (g *Gateway) tryOneAggregator(
	ctx context.Context,
	ac scheduler.Candidate,
	reqBody []byte,
	proposals []string,
	rolePrefix string,
	rfType string,
	cls scheduler.Classification,
	remaining time.Duration,
) *swarmSubCall {
	if ac.Route.CircuitState == "half_open" {
		if !g.acquireHalfOpen(ac.Route.ID) {
			return nil
		}
		defer g.releaseHalfOpen(ac.Route.ID)
	}
	tier := upstream.TimeoutTierFor(ac.Route.ID, ac.Route.Name, ac.Route.ModelID, ac.Route.UpstreamModel, ac.Route.BaseURL, ac.Route.TaskRole, false)
	timeoutMs := tier.TimeoutMs
	if remMs := int(remaining.Milliseconds()); remMs < timeoutMs {
		timeoutMs = remMs
	}
	if timeoutMs <= 0 {
		return nil
	}
	callStart := time.Now()
	status, respBody, usage, upstreamErr := g.swarmCallOne(ctx, ac, reqBody, timeoutMs)
	latencyMs := int(time.Since(callStart).Milliseconds())
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil
	}
	if upstreamErr != nil {
		g.applyFailure(ac, upstreamErr, status, latencyMs)
		g.observe(ac, scheduler.SizeClassOf(cls.EstimatedTokens), string(upstreamErr.Category), time.Since(callStart), false)
		return nil
	}
	vr := validator.Validate(respBody, nil, rfType)
	if !vr.Valid {
		_ = g.Store.RecordFailure(ac.Route.ID, ac.Key.ID, vr.Code, vr.Reason, latencyMs, false)
		g.observe(ac, scheduler.SizeClassOf(cls.EstimatedTokens), "validator_fail", time.Since(callStart), false)
		return nil
	}
	// Guard against degenerate collapsed aggregations (e.g. single-word "Sun"
	// when proposals were full explanations).
	if len(proposals) > 0 {
		if content, ok := swarmProposalContent(respBody); !ok || swarmAggregatorCollapsed(content, proposals) {
			_ = g.Store.RecordFailure(ac.Route.ID, ac.Key.ID, "fail_collapsed_aggregation", "aggregator output collapsed relative to proposals", latencyMs, false)
			g.observe(ac, scheduler.SizeClassOf(cls.EstimatedTokens), "validator_fail", time.Since(callStart), false)
			return nil
		}
	}
	pT, cT, tot := swarmUsageFromBody(respBody)
	if usage <= 0 {
		usage = tot
	}
	return &swarmSubCall{
		cand:          ac,
		status:        status,
		body:          respBody,
		usage:         usage,
		promptTok:     pT,
		completionTok: cT,
		latencyMs:     latencyMs,
		role:          fmt.Sprintf("%s:%s (200)", rolePrefix, ac.Route.ModelID),
		valid:         true,
	}
}

// serveSwarm handles a request that resolved to a swarm-mode alias. It
// fans out to healthy proposers in parallel (with a short grace window after
// the first valid proposal to prevent tail-latency stalls), then asks an
// aggregator to synthesise the final answer. If 0 proposals succeed, it
// degrades to calling the aggregator directly with the original prompt
// before returning 503.
func (g *Gateway) serveSwarm(w http.ResponseWriter, r *http.Request, raw map[string]interface{}, bodyBytes []byte, token *store.ClientToken, displayModel string, cls scheduler.Classification, alias store.Alias, routes []scheduler.Route, keys map[string]scheduler.ProviderKey, cfg scheduler.SchedulerConfig) {
	start := time.Now()
	groupID := newSwarmGroupID()
	w.Header().Set("x-gateway-swarm", "on")

	enabledRoutes := []scheduler.Route{}
	for _, rt := range routes {
		if rt.Enabled && rt.RouteState != "disabled" {
			enabledRoutes = append(enabledRoutes, rt)
		}
	}

	rfType := ""
	if rf, ok := raw["response_format"].(map[string]interface{}); ok {
		if t, ok := rf["type"].(string); ok {
			rfType = t
		}
	}

	// ---- Proposer selection ----
	maxProposers := alias.SwarmMaxProposers
	if maxProposers <= 0 {
		maxProposers = 5
	}
	proposerCands, _ := g.selectCandidates(cls, "", alias.TargetModels, enabledRoutes, keys, cfg)
	proposerCands = g.filterUnpacedCandidates(proposerCands, time.Now())
	proposerCands = dedupCandidatesByKey(proposerCands, maxProposers)

	var validProposals []swarmSubCall
	if len(proposerCands) > 0 {
		// Build the proposer request body once (all proposers share the same body).
		proposalBody, err := swarmProposalBody(bodyBytes, raw)
		if err != nil {
			g.chatError(w, "openai", 400, "failed to build proposal body: "+err.Error(), "invalid_request_error", "bad_request")
			return
		}

		// ---- Parallel proposal fan-out with grace-window early stop ----
		type proposalResult struct {
			idx     int
			subCall swarmSubCall
		}
		resultCh := make(chan proposalResult, len(proposerCands))
		var wg sync.WaitGroup
		propCtx, propCancel := context.WithTimeout(r.Context(), swarmProposalDeadline)

		for i, cand := range proposerCands {
			wg.Add(1)
			go func(idx int, c scheduler.Candidate) {
				defer wg.Done()
				// Half-open probe lock: skip if can't acquire.
				if c.Route.CircuitState == "half_open" {
					if !g.acquireHalfOpen(c.Route.ID) {
						return
					}
					defer g.releaseHalfOpen(c.Route.ID)
				}
				timeoutMs := swarmProposalTimeout(c)
				callStart := time.Now()
				status, respBody, usage, upstreamErr := g.swarmCallOne(propCtx, c, proposalBody, timeoutMs)
				latencyMs := int(time.Since(callStart).Milliseconds())
				// Cancelled because grace window elapsed or client disconnected:
				// do not record a failure against a healthy route.
				if errors.Is(propCtx.Err(), context.Canceled) {
					return
				}
				sc := swarmSubCall{
					cand:      c,
					status:    status,
					body:      respBody,
					usage:     usage,
					latencyMs: latencyMs,
					role:      fmt.Sprintf("swarm:proposer:%s (200)", c.Route.ModelID),
				}
				if upstreamErr != nil {
					g.applyFailure(c, upstreamErr, status, latencyMs)
					g.observe(c, scheduler.SizeClassOf(cls.EstimatedTokens), string(upstreamErr.Category), time.Since(callStart), false)
					sc.role = fmt.Sprintf("swarm:proposer:%s (%d %s)", c.Route.ModelID, status, upstreamErr.Category)
					resultCh <- proposalResult{idx: idx, subCall: sc}
					return
				}
				// Check validity: HTTP 200 and choices[0].message.content non-empty.
				if _, ok := swarmProposalContent(respBody); !ok {
					_ = g.Store.RecordFailure(c.Route.ID, c.Key.ID, "fail_empty_content", "swarm proposal had no content", latencyMs, false)
					g.observe(c, scheduler.SizeClassOf(cls.EstimatedTokens), "fail_empty_content", time.Since(callStart), false)
					sc.role = fmt.Sprintf("swarm:proposer:%s (fail_empty_content)", c.Route.ModelID)
					sc.status = 502
					resultCh <- proposalResult{idx: idx, subCall: sc}
					return
				}
				sc.valid = true
				sc.promptTok, sc.completionTok, sc.usage = swarmUsageFromBody(respBody)
				sc.role = fmt.Sprintf("swarm:proposer:%s (200)", c.Route.ModelID)
				resultCh <- proposalResult{idx: idx, subCall: sc}
			}(i, cand)
		}

		go func() {
			wg.Wait()
			close(resultCh)
		}()

		var graceTimer *time.Timer
		var graceCh <-chan time.Time
	collectProposals:
		for {
			select {
			case pr, ok := <-resultCh:
				if !ok {
					break collectProposals
				}
				if pr.subCall.valid {
					validProposals = append(validProposals, pr.subCall)
					// Start the short grace window once the first valid proposal
					// arrives so a slow straggler cannot stall the whole request.
					if len(validProposals) == 1 && len(proposerCands) > 1 && swarmGraceWindow > 0 {
						graceTimer = time.NewTimer(swarmGraceWindow)
						graceCh = graceTimer.C
					}
				}
			case <-graceCh:
				break collectProposals
			case <-propCtx.Done():
				break collectProposals
			}
		}
		if graceTimer != nil {
			graceTimer.Stop()
		}
		// Cancel any remaining slow proposers immediately.
		propCancel()
	}

	stream := false
	if s, ok := raw["stream"].(bool); ok {
		stream = s
	}

	// ---- Degradation ladder ----
	if len(validProposals) == 0 {
		// c. No valid proposals -> degrade to calling an aggregator directly
		// with the original prompt before giving up with 503.
		if stream {
			if directBody, err := swarmDirectBody(bodyBytes, true); err == nil {
				w.Header().Set("x-gateway-swarm", "fallback-aggregator")
				aggRes, aborted := g.trySwarmAggregatorsStream(r.Context(), w, alias, directBody, displayModel, "swarm:fallback-aggregator", cls, enabledRoutes, keys, cfg, start)
				if aborted {
					return
				}
				if aggRes != nil {
					g.recordSwarmAuditAndMetrics(raw, token, cls, nil, aggRes, groupID)
					return
				}
				w.Header().Set("x-gateway-swarm", "on")
			}
		} else if directBody, err := swarmDirectBody(bodyBytes, false); err == nil {
			if aggRes := g.trySwarmAggregators(r.Context(), alias, directBody, nil, "swarm:fallback-aggregator", rfType, cls, enabledRoutes, keys, cfg, start); aggRes != nil {
				w.Header().Set("x-gateway-swarm", "fallback-aggregator")
				g.finalizeSwarm(w, r, raw, token, displayModel, cls, aggRes.body, nil, aggRes, groupID, start)
				return
			}
		}
		g.chatError(w, "openai", 503, fmt.Sprintf("没有可用或健康的候选模型。当前任务需求: [%s], 私密需求: [%v], 需要图片支持: [%s]。请在控制台添加对应可用模型或检查 API Key 状态。", cls.TaskType, cls.IsPrivate, swarmImgLabel(cls)), "no_healthy_route", "no_route_available")
		return
	}

	if len(validProposals) == 1 {
		// b. Exactly one valid proposal -> return it directly (skip aggregation).
		g.finalizeSwarm(w, r, raw, token, displayModel, cls, validProposals[0].body, validProposals, nil, groupID, start)
		return
	}

	// a. Two or more valid proposals -> aggregate.
	var proposalContents []string
	for _, vp := range validProposals {
		content, _ := swarmProposalContent(vp.body)
		proposalContents = append(proposalContents, content)
	}

	if stream {
		if aggBody, err := swarmAggregatorBody(bodyBytes, raw, proposalContents, true); err == nil {
			aggRes, aborted := g.trySwarmAggregatorsStream(r.Context(), w, alias, aggBody, displayModel, "swarm:aggregator", cls, enabledRoutes, keys, cfg, start)
			if aborted {
				return
			}
			if aggRes != nil {
				g.recordSwarmAuditAndMetrics(raw, token, cls, validProposals, aggRes, groupID)
				return
			}
		}
	} else {
		if aggBody, err := swarmAggregatorBody(bodyBytes, raw, proposalContents, false); err == nil {
			if aggregatorResult := g.trySwarmAggregators(r.Context(), alias, aggBody, proposalContents, "swarm:aggregator", rfType, cls, enabledRoutes, keys, cfg, start); aggregatorResult != nil {
				g.finalizeSwarm(w, r, raw, token, displayModel, cls, aggregatorResult.body, validProposals, aggregatorResult, groupID, start)
				return
			}
		}
	}

	// d. All aggregators failed or collapsed -> return the first valid proposal, status 200.
	g.finalizeSwarm(w, r, raw, token, displayModel, cls, validProposals[0].body, validProposals, nil, groupID, start)
}

// recordSwarmAuditAndMetrics sums usage across successful sub-calls, writes
// audit rows (including real TTFTMs for streamed aggregators), updates
// metrics/pacer/bandit, and persists aggregator session affinity.
func (g *Gateway) recordSwarmAuditAndMetrics(raw map[string]interface{}, token *store.ClientToken, cls scheduler.Classification, proposals []swarmSubCall, aggregator *swarmSubCall, groupID string) (totalPrompt, totalCompletion, totalBilled int) {
	var allSubCalls []swarmSubCall
	for _, p := range proposals {
		if p.valid {
			allSubCalls = append(allSubCalls, p)
			totalPrompt += p.promptTok
			totalCompletion += p.completionTok
			totalBilled += p.usage
		}
	}
	if aggregator != nil {
		allSubCalls = append(allSubCalls, *aggregator)
		totalPrompt += aggregator.promptTok
		totalCompletion += aggregator.completionTok
		totalBilled += aggregator.usage
	}

	rawModel := strings.TrimSpace(stringVal(raw["model"]))
	msgs := parseMessages(raw["messages"])
	tokenIncrement := 0
	for _, sc := range allSubCalls {
		var costUSD *float64
		if sc.hasUsageSplit {
			if v, found := CostFor(sc.cand.Route.ModelID, int64(sc.promptTok), int64(sc.completionTok)); found {
				costUSD = &v
			}
		} else if p, c, ok := parseUsageSplit(sc.body, false); ok {
			if v, found := CostFor(sc.cand.Route.ModelID, int64(p), int64(c)); found {
				costUSD = &v
			}
		}
		billed := sc.usage
		usageSource := "upstream"
		if billed <= 0 {
			billed = cls.EstimatedTokens
			usageSource = "estimate"
		}
		tokenIncrement += billed
		chainJSON, _ := json.Marshal([]string{sc.role})
		var ttftPtr *int
		validatorRes := "pass"
		if sc.streamed {
			v := sc.ttftMs
			ttftPtr = &v
			validatorRes = "unverified"
		}
		_ = g.Store.AddAudit(store.AuditRow{
			RequestID: newRequestID(), Timestamp: time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00"),
			SessionKey: cls.SessionKey, ClientTokenID: token.ID, ClientTokenName: token.Name,
			DetectedTaskType: cls.TaskType, IsPrivate: cls.IsPrivate,
			SelectedProviderKeyID: sc.cand.Key.ID, SelectedRouteID: sc.cand.Route.ID, SelectedModelID: sc.cand.Route.ModelID,
			FailoverChainJSON: string(chainJSON), EstimatedTokens: cls.EstimatedTokens, BilledTokens: billed, CostUSD: costUSD,
			UsageSource: usageSource, LatencyMs: sc.latencyMs, TTFTMs: ttftPtr, StatusCode: 200, ValidatorResult: validatorRes,
			PreviewPrompt: previewPrompt(msgs), RequestedModel: rawModel, SwarmGroupID: groupID,
		})
		_ = g.Store.RecordSuccess(sc.cand.Route.ID, sc.cand.Key.ID, billed, 0, sc.latencyMs)
		if sc.streamed && sc.ttft > 0 {
			g.observe(sc.cand, scheduler.SizeClassOf(cls.EstimatedTokens), "ok", sc.ttft, false)
		} else {
			g.observe(sc.cand, scheduler.SizeClassOf(cls.EstimatedTokens), "ok", time.Duration(sc.latencyMs)*time.Millisecond, sc.streamed)
		}
		_ = g.Store.ResetKey429(sc.cand.Key.ID)
		g.keyPacer().RecordSuccess(sc.cand.Key.ID)
	}

	if aggregator != nil && cls.IsExplicitSession {
		_ = g.Store.SetAffinity(cls.SessionKey+":agg", aggregator.cand.Route.ID, aggregator.cand.Key.ID, 1800)
	}
	_ = g.Store.IncrementTokenUsage(token.ID, tokenIncrement)
	return totalPrompt, totalCompletion, totalBilled
}

// finalizeSwarm writes the final buffered response, sums usage across all
// sub-calls, writes audit rows, and records success/failure metrics.
func (g *Gateway) finalizeSwarm(w http.ResponseWriter, r *http.Request, raw map[string]interface{}, token *store.ClientToken, displayModel string, cls scheduler.Classification, respBody []byte, proposals []swarmSubCall, aggregator *swarmSubCall, groupID string, start time.Time) {
	totalPrompt, totalCompletion, totalBilled := g.recordSwarmAuditAndMetrics(raw, token, cls, proposals, aggregator, groupID)

	// Replace the response body's usage with the summed totals.
	respBody = swarmReplaceUsage(respBody, totalPrompt, totalCompletion, totalBilled)

	// Write the final response. When the client requested streaming
	// (raw["stream"] == true), synthesize an SSE replay from the final
	// non-streaming body (used when only 1 proposal succeeded or all
	// streaming aggregators failed before commit).
	stream := false
	if s, ok := raw["stream"].(bool); ok {
		stream = s
	}
	if stream {
		respBody = swarmSynthesizeSSE(respBody, displayModel, totalPrompt, totalCompletion, totalBilled)
	}
	g.chatSuccess(w, "openai", respBody, stream, displayModel, cls.EstimatedTokens)
}

// swarmImgLabel returns the Chinese label for cls.HasImage, matching the
// format used by the single-route 503 message.
func swarmImgLabel(cls scheduler.Classification) string {
	if cls.HasImage {
		return "是"
	}
	return "否"
}

// swarmReplaceUsage rewrites the usage block of a non-streaming upstream
// response body with the summed prompt/completion/total token counts from
// all swarm sub-calls.
func swarmReplaceUsage(body []byte, prompt, completion, total int) []byte {
	var parsed map[string]interface{}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return body
	}
	parsed["usage"] = map[string]interface{}{
		"prompt_tokens":     prompt,
		"completion_tokens": completion,
		"total_tokens":      total,
	}
	out, err := json.Marshal(parsed)
	if err != nil {
		return body
	}
	return out
}

// swarmSynthesizeSSE converts a non-streaming chat completion body into an
// OpenAI-compatible SSE stream replay: one content chunk (with role, model,
// created, and finish_reason "stop"), one usage chunk, and a properly
// terminated [DONE] sentinel.
func swarmSynthesizeSSE(body []byte, displayModel string, prompt, completion, total int) []byte {
	var parsed struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Created int64  `json:"created"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return body
	}
	content := ""
	if len(parsed.Choices) > 0 {
		content = parsed.Choices[0].Message.Content
	}
	id := parsed.ID
	if id == "" {
		id = "chatcmpl-swarm"
	}
	model := displayModel
	if model == "" {
		model = parsed.Model
	}
	created := parsed.Created
	if created == 0 {
		created = time.Now().Unix()
	}
	// Chunk 1: content delta with role and finish_reason "stop".
	chunk1 := map[string]interface{}{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []map[string]interface{}{
			{
				"index":         0,
				"delta":         map[string]interface{}{"role": "assistant", "content": content},
				"finish_reason": "stop",
			},
		},
	}
	chunk1Bytes, _ := json.Marshal(chunk1)
	// Chunk 2: usage chunk.
	chunk2 := map[string]interface{}{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []map[string]interface{}{},
		"usage": map[string]interface{}{
			"prompt_tokens":     prompt,
			"completion_tokens": completion,
			"total_tokens":      total,
		},
	}
	chunk2Bytes, _ := json.Marshal(chunk2)
	var sb strings.Builder
	sb.WriteString("data: ")
	sb.Write(chunk1Bytes)
	sb.WriteString("\n\ndata: ")
	sb.Write(chunk2Bytes)
	sb.WriteString("\n\ndata: [DONE]\n\n")
	return []byte(sb.String())
}
