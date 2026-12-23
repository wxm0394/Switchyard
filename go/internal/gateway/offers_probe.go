package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// OfferProbeRequest runs key-pinned inference probes over active offers without
// creating routes. It reuses the offers/plan exact key binding
// (matchLocalProviderKey: unique exact base_url only, never name substrings)
// and mirrors WoolRadar's classifyInferenceProbeResponse verdicts, so the
// gateway — the only place provider keys exist — can produce the verified /
// failed / untestable evidence WoolRadar's catalog-only probe cannot.
type OfferProbeRequest struct {
	OfferPlanRequest
	OfferIDs  []string `json:"offer_ids,omitempty"`
	TimeoutMs int      `json:"timeout_ms,omitempty"`
}

type OfferProbeResult struct {
	OfferID        string `json:"offer_id"`
	ProviderID     string `json:"provider_id"`
	ModelID        string `json:"model_id"`
	ProbedAt       string `json:"probed_at"`
	Mode           string `json:"mode"` // key_pinned | untestable
	InferenceOK    *bool  `json:"inference_ok"`
	IdentityOK     *bool  `json:"identity_ok"`
	HTTPStatus     *int   `json:"http_status"`
	LatencyMs      *int64 `json:"latency_ms"`
	SuggestedState string `json:"suggested_state,omitempty"`
	FailureClass   string `json:"failure_class"`
	Reason         string `json:"reason"`
	BoundKeyName   string `json:"bound_key_name,omitempty"`
}

type OfferProbeReport struct {
	ProbedAt        string             `json:"probed_at"`
	Count           int                `json:"count"`
	VerifiedCount   int                `json:"verified_count"`
	FailedCount     int                `json:"failed_count"`
	UntestableCount int                `json:"untestable_count"`
	Results         []OfferProbeResult `json:"results"`
}

var (
	offerProbeDeadRe  = regexp.MustCompile(`(?i)\b(model[_ -]?not[_ -]?found|not[_ -]?found|decommissioned|deprecated|discontinued|withdrawn|no longer available|does not exist|invalid model|retired)\b`)
	offerProbeQuotaRe = regexp.MustCompile(`(?i)\b(insufficient[_ -]?quota|quota[_ -]?exceeded|billing|credit balance|out of credits)\b`)
	offerProbeRateRe  = regexp.MustCompile(`(?i)\b(rate[_ -]?limit|too many requests|throttl)\b`)
	offerProbeUserID  = regexp.MustCompile(`"user_id"\s*:\s*"[^"]*"`)
)

func boolPtr(b bool) *bool { return &b }

// classifyOfferInference mirrors WoolRadar src/data/offerProbe.ts
// classifyInferenceProbeResponse, plus a failure_class for aggregation.
func classifyOfferInference(status int, body, modelID, apiFormat string) (ok bool, identity *bool, suggested, failureClass, reason string) {
	snippet := offerProbeUserID.ReplaceAllString(strings.Join(strings.Fields(body), " "), `"user_id":"<redacted>"`)
	if len(snippet) > 300 {
		snippet = snippet[:300]
	}
	if status == http.StatusOK {
		var parsed map[string]interface{}
		if err := json.Unmarshal([]byte(body), &parsed); err != nil {
			return false, boolPtr(false), "degraded", "format_error", "HTTP 200 but non-JSON response body"
		}
		if apiFormat == "gemini_native" {
			text := ""
			if cands, _ := parsed["candidates"].([]interface{}); len(cands) > 0 {
				if content, _ := cands[0].(map[string]interface{})["content"].(map[string]interface{}); content != nil {
					if parts, _ := content["parts"].([]interface{}); len(parts) > 0 {
						text, _ = parts[0].(map[string]interface{})["text"].(string)
					}
				}
			}
			if strings.TrimSpace(text) != "" {
				return true, boolPtr(true), "active", "verified", "HTTP 200 key-pinned Gemini native probe OK"
			}
			return false, boolPtr(false), "degraded", "empty_reply", "HTTP 200 but empty Gemini candidates response"
		}
		choices, _ := parsed["choices"].([]interface{})
		reply := ""
		if len(choices) > 0 {
			if msg, _ := choices[0].(map[string]interface{})["message"].(map[string]interface{}); msg != nil {
				reply, _ = msg["content"].(string)
				if strings.TrimSpace(reply) == "" {
					reply, _ = msg["reasoning_content"].(string)
				}
				if strings.TrimSpace(reply) == "" {
					if tc, _ := msg["tool_calls"].([]interface{}); len(tc) > 0 {
						reply = "<tool_call>"
					}
				}
			}
		}
		reply = strings.TrimSpace(reply)
		if len(choices) == 0 || reply == "" {
			return false, boolPtr(false), "degraded", "empty_reply", "HTTP 200 but empty chat completion choices"
		}
		if offerProbeDeadRe.MatchString(reply) && len(reply) < 160 {
			return false, boolPtr(false), "dead", "identity_mismatch", "Identity/availability mismatch in 200 reply: " + reply[:min(100, len(reply))]
		}
		returned, _ := parsed["model"].(string)
		if strings.TrimSpace(returned) == "" {
			returned = modelID
		}
		return true, boolPtr(true), "active", "verified", fmt.Sprintf("HTTP 200 key-pinned probe OK (model=%s)", returned)
	}
	switch {
	case status == http.StatusGone:
		return false, nil, "dead", "model_gone", "HTTP 410 Gone: " + snippet
	case status == http.StatusNotFound || (status == http.StatusBadRequest && offerProbeDeadRe.MatchString(body)):
		return false, nil, "provider_withdrawn", "model_withdrawn", fmt.Sprintf("HTTP %d: %s", status, snippet)
	case status == http.StatusPaymentRequired || offerProbeQuotaRe.MatchString(body):
		return false, nil, "exhausted", "quota_exhausted", fmt.Sprintf("HTTP %d: quota exhausted", status)
	case status == http.StatusTooManyRequests || offerProbeRateRe.MatchString(body):
		return false, nil, "degraded", "rate_limited", fmt.Sprintf("HTTP %d: rate limited", status)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return false, nil, "", "credentials_rejected", fmt.Sprintf("HTTP %d: probe credentials rejected (offer status unchanged)", status)
	default:
		return false, nil, "degraded", "upstream_error", fmt.Sprintf("HTTP %d: %s", status, snippet)
	}
}

// probeOfferInferenceOnce sends one minimal inference request. maxTokens starts
// at 16 (WoolRadar parity); callers retry empty replies larger because thinking
// models can burn 16 tokens before emitting content.
func probeOfferInferenceOnce(ctx context.Context, offer OfferRecord, apiKey string, timeout time.Duration, maxTokens int, withTools bool) (int, int64, string, error) {
	base := strings.TrimRight(strings.TrimSpace(offer.BaseURL), "/")
	headers := map[string]string{"Content-Type": "application/json"}
	var targetURL string
	var payload map[string]interface{}
	switch offer.APIFormat {
	case "gemini_native":
		targetURL = geminiEndpointURL(base, offer.ModelID, false)
		headers["x-goog-api-key"] = apiKey
		payload = map[string]interface{}{
			"contents":         []map[string]interface{}{{"role": "user", "parts": []map[string]interface{}{{"text": "Reply with OK only."}}}},
			"generationConfig": map[string]interface{}{"maxOutputTokens": maxTokens, "temperature": 0},
		}
	case "anthropic_messages":
		targetURL = base + "/messages"
		headers["x-api-key"] = apiKey
		headers["anthropic-version"] = "2023-06-01"
		payload = map[string]interface{}{
			"model": offer.ModelID, "max_tokens": maxTokens,
			"messages": []map[string]interface{}{{"role": "user", "content": "Reply with OK only."}},
		}
	default:
		targetURL = base + "/chat/completions"
		headers["Authorization"] = "Bearer " + apiKey
		payload = map[string]interface{}{
			"model": offer.ModelID, "max_tokens": maxTokens, "temperature": 0,
			"messages": []map[string]interface{}{{"role": "user", "content": "Reply with OK only."}},
		}
		if withTools {
			payload["tools"] = []map[string]interface{}{{
				"type": "function",
				"function": map[string]interface{}{
					"name": "ping", "description": "ping",
					"parameters": map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
				},
			}}
			payload["tool_choice"] = "auto"
		}
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return 0, 0, "", err
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, targetURL, bytes.NewReader(rawBody))
	if err != nil {
		return 0, 0, "", err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	start := time.Now()
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return 0, latency, "", err
	}
	defer resp.Body.Close()
	respBytes, _ := readBounded(resp.Body, offerPreflightMaxRespBytes, "offer_probe_resp")
	return resp.StatusCode, latency, string(respBytes), nil
}

// ProbeOffers runs inference probes over active offers. No routes are created
// and no lifecycle events are emitted; this is evidence collection only.
func (g *Gateway) ProbeOffers(ctx context.Context, doc OfferRegistryDocument, req OfferProbeRequest) (*OfferProbeReport, error) {
	keys, err := g.Store.ListKeys()
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, id := range req.OfferIDs {
		if id = strings.TrimSpace(id); id != "" {
			want[id] = true
		}
	}
	timeout := clampPreflightTimeout(req.TimeoutMs)
	if timeout < 20*time.Second {
		timeout = 20 * time.Second
	}
	report := &OfferProbeReport{ProbedAt: time.Now().UTC().Format(time.RFC3339)}
	for _, offer := range doc.Offers {
		if !strings.EqualFold(strings.TrimSpace(offer.LifecycleState), "active") {
			continue
		}
		if len(want) > 0 && !want[offer.OfferID] {
			continue
		}
		rec := OfferProbeResult{
			OfferID: offer.OfferID, ProviderID: offer.ProviderID, ModelID: offer.ModelID,
			ProbedAt: time.Now().UTC().Format(time.RFC3339), Mode: "key_pinned",
		}
		untestable := func(class, reason string) {
			rec.Mode = "untestable"
			rec.FailureClass = class
			rec.Reason = reason
			report.UntestableCount++
			report.Results = append(report.Results, rec)
		}
		if strings.Contains(offer.BaseURL, "{") {
			untestable("untestable_templated_base_url", "base_url contains placeholder; no exact key binding possible")
			continue
		}
		matched := matchLocalProviderKey(offer, keys, req.ProviderKeyBindings)
		if matched == nil {
			untestable("untestable_no_key", "no provider key with unique exact base_url in Switchyard")
			continue
		}
		rec.BoundKeyName = matched.Name
		apiKey, err := g.resolveOfferKeySecret(matched.ID)
		if err != nil {
			untestable("untestable_key_decrypt_failed", "key decrypt failed: "+err.Error())
			continue
		}
		status, latency, body, probeErr := probeOfferInferenceOnce(ctx, offer, apiKey, timeout, 16, false)
		var ok bool
		var identity *bool
		var suggested, failureClass, reason string
		if probeErr != nil {
			ok, suggested, failureClass = false, "degraded", "network_timeout"
			reason = "Network/timeout error during key-pinned probe: " + probeErr.Error()
		} else {
			ok, identity, suggested, failureClass, reason = classifyOfferInference(status, body, offer.ModelID, offer.APIFormat)
			if failureClass == "empty_reply" {
				status, latency, body, probeErr = probeOfferInferenceOnce(ctx, offer, apiKey, 60*time.Second, 512, false)
				if probeErr == nil {
					ok, identity, suggested, failureClass, reason = classifyOfferInference(status, body, offer.ModelID, offer.APIFormat)
					reason += " (after max_tokens=512 retry)"
				}
			} else if status == http.StatusBadRequest && strings.Contains(reason, "tools") {
				status, latency, body, probeErr = probeOfferInferenceOnce(ctx, offer, apiKey, 60*time.Second, 64, true)
				if probeErr == nil {
					ok, identity, suggested, failureClass, reason = classifyOfferInference(status, body, offer.ModelID, offer.APIFormat)
					reason += " (after tools-array retry)"
				}
			}
		}
		rec.InferenceOK = boolPtr(ok)
		rec.IdentityOK = identity
		if status != 0 {
			rec.HTTPStatus = &status
		}
		rec.LatencyMs = &latency
		rec.SuggestedState = suggested
		rec.FailureClass = failureClass
		rec.Reason = reason
		if ok {
			report.VerifiedCount++
		}
		if suggested == "dead" || suggested == "provider_withdrawn" {
			report.FailedCount++
		}
		report.Results = append(report.Results, rec)
	}
	if report.Results == nil {
		report.Results = []OfferProbeResult{}
	}
	report.Count = len(report.Results)
	return report, nil
}

func (g *Gateway) handleOffersProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method not allowed"})
		return
	}
	var req OfferProbeRequest
	bodyBytes, err := readBounded(r.Body, offersPlanMaxBodyBytes, "offers_probe_body")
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
	report, err := g.ProbeOffers(r.Context(), doc, req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, report)
}
