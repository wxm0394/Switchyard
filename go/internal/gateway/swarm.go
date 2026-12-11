package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
	"github.com/wxm0394/Switchyard/internal/upstream"
	"github.com/wxm0394/Switchyard/internal/validator"
)

const (
	swarmProposalTimeoutMs = 30000 // per-proposal timeout cap
	swarmProposalDeadline  = 35 * time.Second
	swarmTotalDeadline     = 120 * time.Second
	swarmMaxTokensCap      = 8192
)

// swarmSubCall records the outcome of one proposer or aggregator call.
type swarmSubCall struct {
	cand          scheduler.Candidate
	status        int
	body          []byte
	usage         int // billed tokens (total_tokens)
	promptTok     int
	completionTok int
	latencyMs     int
	role          string // "swarm:proposer:<model>" or "swarm:aggregator:<model>"
	valid         bool
}

// newSwarmGroupID generates a unique group ID for one swarm request.
func newSwarmGroupID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return fmt.Sprintf("swarm-%x", b)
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
// messages plus a trailing user message that asks the aggregator to
// synthesise a final answer from the proposals.
func swarmAggregatorBody(origBody []byte, raw map[string]interface{}, proposals []string) ([]byte, error) {
	reqBody := map[string]interface{}{}
	if err := json.Unmarshal(origBody, &reqBody); err != nil {
		return nil, err
	}
	reqBody["stream"] = false
	delete(reqBody, "tools")
	delete(reqBody, "tool_choice")
	// Keep the client's max_tokens as-is (do not set if absent).
	// Build the synthesis prompt.
	var parts []string
	for i, p := range proposals {
		parts = append(parts, fmt.Sprintf("--- 参考回答 %d ---\n%s", i+1, p))
	}
	prompt := "以下是多个模型对上面问题的独立回答，仅供参考，其中可能有错误或遗漏：\n\n" +
		strings.Join(parts, "\n\n") +
		"\n\n请吸收其中正确的部分、纠正错误，给出你自己的最终答案。不要提及这些参考回答，不要解释你的综合过程，直接给出最终答案本身。"
	// Append a user message with the synthesis prompt.
	msgs, ok := reqBody["messages"].([]interface{})
	if !ok {
		msgs = []interface{}{}
	}
	msgs = append(msgs, map[string]interface{}{"role": "user", "content": prompt})
	reqBody["messages"] = msgs
	return json.Marshal(reqBody)
}

// swarmProposalTimeout computes the per-proposer timeout: min(tier timeout, 30s).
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
	return parsed.Usage.PromptTokens, parsed.Usage.CompletionTokens, parsed.Usage.TotalTokens
}

// swarmCallOne executes a single upstream call with a custom request body
// (not the client's original body). It mirrors callUpstream but uses the
// provided bodyBytes instead of origBody, and always uses stream=false.
func (g *Gateway) swarmCallOne(cand scheduler.Candidate, reqBodyBytes []byte, timeoutMs int) (int, []byte, int, *upstream.Error) {
	key, err := g.decrypt(cand.Key.EncryptedKey)
	if err != nil {
		return 0, nil, 0, &upstream.Error{Category: upstream.CategoryAuthInvalid, Message: "stored key could not be decrypted"}
	}
	reqBody := map[string]interface{}{}
	_ = json.Unmarshal(reqBodyBytes, &reqBody)
	reqBody["model"] = cand.Route.UpstreamModel
	delete(reqBody, "metadata")
	fwd, _ := json.Marshal(reqBody)
	base := strings.TrimRight(cand.Route.BaseURL, "/")
	url := base + "/chat/completions"
	if strings.HasSuffix(base, "/chat/completions") {
		url = base
	}
	req, err := http.NewRequest("POST", url, bytes.NewReader(fwd))
	if err != nil {
		return 0, nil, 0, &upstream.Error{Category: upstream.CategoryServerError, Message: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	client := &http.Client{Timeout: time.Duration(timeoutMs) * time.Millisecond}
	resp, err := client.Do(req)
	if err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			return 0, nil, 0, &upstream.Error{Category: upstream.CategoryTimeout, Message: err.Error()}
		}
		return 0, nil, 0, &upstream.Error{Category: upstream.CategoryServerError, Message: err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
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
	billed := 0
	var parsed struct {
		Usage *struct {
			TotalTokens int `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Usage != nil {
		billed = parsed.Usage.TotalTokens
	}
	return resp.StatusCode, body, billed, nil
}

// serveSwarm handles a request that resolved to a swarm-mode alias. It
// fans out to healthy proposers in parallel, then asks an aggregator to
// synthesise the final answer. Returns the final response body and the
// list of successful sub-calls for audit/usage accounting.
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

	// ---- Proposer selection ----
	maxProposers := alias.SwarmMaxProposers
	if maxProposers <= 0 {
		maxProposers = 5
	}
	proposerCands, _ := g.selectCandidates(cls, "", alias.TargetModels, enabledRoutes, keys, cfg)
	if len(proposerCands) > maxProposers {
		proposerCands = proposerCands[:maxProposers]
	}
	if len(proposerCands) == 0 {
		g.chatError(w, "openai", 503, fmt.Sprintf("没有可用或健康的候选模型。当前任务需求: [%s], 私密需求: [%v], 需要图片支持: [%s]。请在控制台添加对应可用模型或检查 API Key 状态。", cls.TaskType, cls.IsPrivate, swarmImgLabel(cls)), "no_healthy_route", "no_route_available")
		return
	}

	// Build the proposer request body once (all proposers share the same body).
	proposalBody, err := swarmProposalBody(bodyBytes, raw)
	if err != nil {
		g.chatError(w, "openai", 400, "failed to build proposal body: "+err.Error(), "invalid_request_error", "bad_request")
		return
	}

	// ---- Parallel proposal fan-out ----
	type proposalResult struct {
		idx     int
		subCall swarmSubCall
	}
	resultCh := make(chan proposalResult, len(proposerCands))
	var wg sync.WaitGroup
	proposalCtx := time.After(swarmProposalDeadline)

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
			status, respBody, usage, upstreamErr := g.swarmCallOne(c, proposalBody, timeoutMs)
			latencyMs := int(time.Since(callStart).Milliseconds())
			sc := swarmSubCall{
				cand:      c,
				status:    status,
				body:      respBody,
				usage:     usage,
				latencyMs: latencyMs,
				role:      fmt.Sprintf("swarm:proposer:%s (200)", c.Route.ModelID),
			}
			if upstreamErr != nil {
				// Record failure metric, do not audit.
				g.applyFailure(c, upstreamErr, status, latencyMs)
				g.observe(c, scheduler.SizeClassOf(cls.EstimatedTokens), string(upstreamErr.Category), time.Since(callStart), false)
				sc.role = fmt.Sprintf("swarm:proposer:%s (%d %s)", c.Route.ModelID, status, upstreamErr.Category)
				resultCh <- proposalResult{idx: idx, subCall: sc}
				return
			}
			// Check validity: HTTP 200 and choices[0].message.content non-empty.
			content, ok := swarmProposalContent(respBody)
			if !ok {
				// Invalid proposal: record failure, don't audit.
				_ = g.Store.RecordFailure(c.Route.ID, c.Key.ID, "fail_empty_content", "swarm proposal had no content", latencyMs, false)
				g.observe(c, scheduler.SizeClassOf(cls.EstimatedTokens), "fail_empty_content", time.Since(callStart), false)
				sc.role = fmt.Sprintf("swarm:proposer:%s (fail_empty_content)", c.Route.ModelID)
				sc.status = 502
				resultCh <- proposalResult{idx: idx, subCall: sc}
				return
			}
			// Valid proposal.
			sc.valid = true
			sc.promptTok, sc.completionTok, sc.usage = swarmUsageFromBody(respBody)
			sc.role = fmt.Sprintf("swarm:proposer:%s (200)", c.Route.ModelID)
			_ = content // content is used later in aggregation
			resultCh <- proposalResult{idx: idx, subCall: sc}
		}(i, cand)
	}

	// Wait for all proposals or deadline.
	go func() {
		wg.Wait()
		close(resultCh)
	}()

	var validProposals []swarmSubCall
	var allProposalResults []swarmSubCall
collectProposals:
	for {
		select {
		case pr, ok := <-resultCh:
			if !ok {
				break collectProposals
			}
			allProposalResults = append(allProposalResults, pr.subCall)
			if pr.subCall.valid {
				validProposals = append(validProposals, pr.subCall)
			}
		case <-proposalCtx:
			break collectProposals
		}
	}

	// ---- Degradation ladder ----
	if len(validProposals) == 0 {
		// c. No valid proposals -> 503.
		g.chatError(w, "openai", 503, fmt.Sprintf("没有可用或健康的候选模型。当前任务需求: [%s], 私密需求: [%v], 需要图片支持: [%s]。请在控制台添加对应可用模型或检查 API Key 状态。", cls.TaskType, cls.IsPrivate, swarmImgLabel(cls)), "no_healthy_route", "no_route_available")
		return
	}

	if len(validProposals) == 1 {
		// b. Exactly one valid proposal -> return it directly (skip aggregation).
		g.finalizeSwarm(w, r, raw, token, displayModel, cls, validProposals[0].body, validProposals, nil, groupID, start)
		return
	}

	// a. Two or more valid proposals -> aggregate.
	// Extract proposal contents for the aggregator prompt.
	var proposalContents []string
	for _, vp := range validProposals {
		content, _ := swarmProposalContent(vp.body)
		proposalContents = append(proposalContents, content)
	}

	// ---- Aggregator selection ----
	aggregatorCands, _ := g.selectCandidates(cls, "", alias.AggregatorModels, enabledRoutes, keys, cfg)
	// Build a map for quick lookup by model ID, preserving config order.
	aggregatorByModel := map[string]scheduler.Candidate{}
	for _, ac := range aggregatorCands {
		aggregatorByModel[ac.Route.ModelID] = ac
	}

	// Try aggregators in the configured order (not re-sorted by score).
	rfType := ""
	if rf, ok := raw["response_format"].(map[string]interface{}); ok {
		if t, ok := rf["type"].(string); ok {
			rfType = t
		}
	}

	var aggregatorResult *swarmSubCall
	for _, modelID := range alias.AggregatorModels {
		// Enforce the total 120s deadline: once exceeded, stop trying
		// further aggregators and degrade back to the proposals.
		if time.Since(start) >= swarmTotalDeadline {
			break
		}
		ac, ok := aggregatorByModel[modelID]
		if !ok {
			continue
		}
		// Half-open probe lock.
		if ac.Route.CircuitState == "half_open" {
			if !g.acquireHalfOpen(ac.Route.ID) {
				continue
			}
			defer g.releaseHalfOpen(ac.Route.ID)
		}
		aggBody, err := swarmAggregatorBody(bodyBytes, raw, proposalContents)
		if err != nil {
			continue
		}
		tier := upstream.TimeoutTierFor(ac.Route.ID, ac.Route.Name, ac.Route.ModelID, ac.Route.UpstreamModel, ac.Route.BaseURL, ac.Route.TaskRole, false)
		callStart := time.Now()
		status, respBody, usage, upstreamErr := g.swarmCallOne(ac, aggBody, tier.TimeoutMs)
		latencyMs := int(time.Since(callStart).Milliseconds())
		if upstreamErr != nil {
			g.applyFailure(ac, upstreamErr, status, latencyMs)
			g.observe(ac, scheduler.SizeClassOf(cls.EstimatedTokens), string(upstreamErr.Category), time.Since(callStart), false)
			continue
		}
		// Validate the aggregator response.
		vr := validator.Validate(respBody, nil, rfType)
		if !vr.Valid {
			_ = g.Store.RecordFailure(ac.Route.ID, ac.Key.ID, vr.Code, vr.Reason, latencyMs, false)
			g.observe(ac, scheduler.SizeClassOf(cls.EstimatedTokens), "validator_fail", time.Since(callStart), false)
			continue
		}
		// Aggregator succeeded.
		pT, cT, _ := swarmUsageFromBody(respBody)
		sc := swarmSubCall{
			cand:          ac,
			status:        status,
			body:          respBody,
			usage:         usage,
			promptTok:     pT,
			completionTok: cT,
			latencyMs:     latencyMs,
			role:          fmt.Sprintf("swarm:aggregator:%s (200)", ac.Route.ModelID),
			valid:         true,
		}
		aggregatorResult = &sc
		break
	}

	if aggregatorResult != nil {
		// Aggregation succeeded: return the aggregator's response.
		g.finalizeSwarm(w, r, raw, token, displayModel, cls, aggregatorResult.body, validProposals, aggregatorResult, groupID, start)
		return
	}

	// d. All aggregators failed -> return the first valid proposal, status 200.
	g.finalizeSwarm(w, r, raw, token, displayModel, cls, validProposals[0].body, validProposals, nil, groupID, start)
}

// finalizeSwarm writes the final response, sums usage across all
// sub-calls, writes audit rows, and records success/failure metrics.
func (g *Gateway) finalizeSwarm(w http.ResponseWriter, r *http.Request, raw map[string]interface{}, token *store.ClientToken, displayModel string, cls scheduler.Classification, respBody []byte, proposals []swarmSubCall, aggregator *swarmSubCall, groupID string, start time.Time) {
	// Sum usage across all successful sub-calls.
	var totalPrompt, totalCompletion, totalBilled int
	var allSubCalls []swarmSubCall
	for _, p := range proposals {
		if p.valid {
			allSubCalls = append(allSubCalls, p)
			totalPrompt += p.promptTok
			totalCompletion += p.completionTok
			if p.promptTok > 0 || p.completionTok > 0 {
				totalBilled += p.usage
			} else {
				// No usage split: count total only.
				totalBilled += p.usage
			}
		}
	}
	if aggregator != nil {
		allSubCalls = append(allSubCalls, *aggregator)
		totalPrompt += aggregator.promptTok
		totalCompletion += aggregator.completionTok
		if aggregator.promptTok > 0 || aggregator.completionTok > 0 {
			totalBilled += aggregator.usage
		} else {
			totalBilled += aggregator.usage
		}
	}

	// Replace the response body's usage with the summed totals.
	respBody = swarmReplaceUsage(respBody, totalPrompt, totalCompletion, totalBilled)

	// Write audit rows: one per successful sub-call, all linked by the
	// same swarm_group_id. Each row records its own route/key/model and
	// its own billed tokens; the client's original model is preserved in
	// RequestedModel so the swarm fan-out is visible in the audit trail.
	rawModel := strings.TrimSpace(stringVal(raw["model"]))
	msgs := parseMessages(raw["messages"])
	for _, sc := range allSubCalls {
		// Cost tracking (market reference, never actual spend): price this
		// sub-call from its own usage split. Unknown price or missing
		// usage split => costUSD stays nil (NULL in the audit row).
		var costUSD *float64
		if p, c, ok := parseUsageSplit(sc.body, false); ok {
			if v, found := CostFor(sc.cand.Route.ModelID, int64(p), int64(c)); found {
				costUSD = &v
			}
		}
		chainJSON, _ := json.Marshal([]string{sc.role})
		_ = g.Store.AddAudit(store.AuditRow{
			RequestID: newRequestID(), Timestamp: time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00"),
			SessionKey: cls.SessionKey, ClientTokenID: token.ID, ClientTokenName: token.Name,
			DetectedTaskType: cls.TaskType, IsPrivate: cls.IsPrivate,
			SelectedProviderKeyID: sc.cand.Key.ID, SelectedRouteID: sc.cand.Route.ID, SelectedModelID: sc.cand.Route.ModelID,
			FailoverChainJSON: string(chainJSON), EstimatedTokens: cls.EstimatedTokens, BilledTokens: sc.usage, CostUSD: costUSD,
			UsageSource: "upstream", LatencyMs: sc.latencyMs, StatusCode: 200, ValidatorResult: "pass",
			PreviewPrompt: previewPrompt(msgs), RequestedModel: rawModel, SwarmGroupID: groupID,
		})
		// Record success and reset any 429 cooldown for this sub-call.
		_ = g.Store.RecordSuccess(sc.cand.Route.ID, sc.cand.Key.ID, sc.usage, 0, sc.latencyMs)
		g.observe(sc.cand, scheduler.SizeClassOf(cls.EstimatedTokens), "ok", time.Duration(sc.latencyMs)*time.Millisecond, false)
		_ = g.Store.ResetKey429(sc.cand.Key.ID)
	}

	// Increment the client token's usage once with the summed billed total.
	_ = g.Store.IncrementTokenUsage(token.ID, totalBilled)

	// Write the final response. When the client requested streaming
	// (raw["stream"] == true), synthesize an SSE replay from the final
	// non-streaming body: one content chunk + one usage chunk + [DONE].
	// Otherwise return the non-streaming JSON as before.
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
// all swarm sub-calls. If the body has no usage block, it is left as-is.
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
// SSE stream replay: one content chunk (delta with the full answer,
// finish_reason "stop"), one usage chunk, and a [DONE] sentinel. The
// caller's displayModel is used as the response id prefix.
func swarmSynthesizeSSE(body []byte, displayModel string, prompt, completion, total int) []byte {
	// Extract the content and id from the non-streaming body.
	var parsed struct {
		ID      string `json:"id"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		// If we can't parse, return the original body (non-streaming fallback).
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
	// Chunk 1: content delta with finish_reason "stop".
	chunk1 := map[string]interface{}{
		"id": id, "object": "chat.completion.chunk",
		"choices": []map[string]interface{}{
			{"index": 0, "delta": map[string]interface{}{"content": content}, "finish_reason": "stop"},
		},
	}
	chunk1Bytes, _ := json.Marshal(chunk1)
	// Chunk 2: usage chunk (no choices content, just usage).
	chunk2 := map[string]interface{}{
		"id": id, "object": "chat.completion.chunk",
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
	sb.WriteString("\n\ndata: [DONE]\n")
	return []byte(sb.String())
}
