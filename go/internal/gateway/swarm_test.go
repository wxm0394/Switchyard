package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxm0394/Switchyard/internal/crypto"
	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

// swarmTestGateway builds a gateway with two proposer routes and one
// aggregator route, all sharing a single upstream test server. The
// upstream handler receives the model name in the request body and can
// vary its response per model. The swarm alias "swarm" targets the two
// proposers and uses the aggregator model for synthesis.
func swarmTestGateway(t *testing.T, upstreamURL string) (*Gateway, *store.MemStore) {
	t.Helper()
	mem := store.NewMemStore()
	keyBytes := make([]byte, 32)
	for i := range keyBytes {
		keyBytes[i] = byte(i + 7)
	}
	enc, err := crypto.Encrypt(keyBytes, "upstream-test-key")
	if err != nil {
		t.Fatal(err)
	}
	_ = mem.UpsertKey(scheduler.ProviderKey{ID: "k1", Name: "Test", ProviderType: "openai-compatible", EncryptedKey: enc, KeyMask: "test••••key", KeyState: "healthy", BaseURL: upstreamURL})
	// Two proposer routes.
	for _, m := range []string{"prop-a", "prop-b"} {
		_ = mem.UpsertRoute(scheduler.Route{
			ID: "r-" + m, Name: "Proposer " + m, ProviderKeyID: "k1",
			ModelID: m, DisplayName: m, BaseURL: upstreamURL, ProviderType: "openai-compatible",
			UpstreamModel: m, TaskRole: "auto", RouteState: "healthy", CircuitState: "closed",
			SupportsVision: false, SupportsTools: true, SupportsJSONMode: true, SupportsStreaming: true,
			MaxContext: 128000, ReliabilityScore: 100, CostWeight: 1, Enabled: true,
		})
	}
	// One aggregator route.
	_ = mem.UpsertRoute(scheduler.Route{
		ID: "r-agg", Name: "Aggregator", ProviderKeyID: "k1",
		ModelID: "agg-model", DisplayName: "agg-model", BaseURL: upstreamURL, ProviderType: "openai-compatible",
		UpstreamModel: "agg-model", TaskRole: "auto", RouteState: "healthy", CircuitState: "closed",
		SupportsVision: false, SupportsTools: true, SupportsJSONMode: true, SupportsStreaming: true,
		MaxContext: 128000, ReliabilityScore: 100, CostWeight: 1, Enabled: true,
	})
	// Swarm alias.
	_ = mem.UpsertAlias(store.Alias{
		ID: "a-swarm", Alias: "swarm",
		TargetModels:      []string{"prop-a", "prop-b"},
		Mode:              "swarm",
		AggregatorModels:  []string{"agg-model"},
		SwarmMaxProposers: 5,
	})
	// Keep the default "coder" alias for bypass tests (single-route fallback).
	_ = mem.UpsertAlias(store.Alias{ID: "a1", Alias: "coder", TargetModels: []string{"prop-a"}})
	_ = mem.UpsertToken(store.ClientToken{ID: "t1", Name: "test", Token: "sk-portal-test", CreatedAt: "2026-01-01T00:00:00Z", Active: true})
	gw := New(mem, Config{MasterKey: keyBytes, Decrypt: func(enc string) (string, error) { return crypto.Decrypt(keyBytes, enc) }})
	return gw, mem
}

// openAIChatResponse builds a minimal non-streaming chat completion body.
func swarmChatResponse(content string, total int) string {
	return `{"id":"chatcmpl-x","choices":[{"message":{"content":"` + content + `"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":` + itoa(total-10) + `,"total_tokens":` + itoa(total) + `}}`
}

func itoa(n int) string {
	if n < 0 {
		n = 0
	}
	b, _ := json.Marshal(n)
	return string(b)
}

// swarmUpstreamHandler is a configurable upstream that varies its
// response based on the model in the request body. The perModel map
// maps model name -> response body. A model not in the map gets a 500.
// lastReqBody captures the most recent request body per model so tests
// can assert on forwarded fields (e.g. clamped max_tokens).
type swarmUpstreamHandler struct {
	mu          sync.Mutex
	calls       map[string]int // model -> call count
	perModel    map[string]string
	lastReqBody map[string]map[string]interface{}
}

func (h *swarmUpstreamHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req map[string]interface{}
	_ = json.NewDecoder(r.Body).Decode(&req)
	model, _ := req["model"].(string)
	h.mu.Lock()
	h.calls[model]++
	if h.lastReqBody == nil {
		h.lastReqBody = map[string]map[string]interface{}{}
	}
	h.lastReqBody[model] = req
	resp, ok := h.perModel[model]
	h.mu.Unlock()
	if !ok {
		w.WriteHeader(500)
		_, _ = w.Write([]byte(`{"error":{"message":"unknown model"}}`))
		return
	}
	if streamReq, _ := req["stream"].(bool); streamReq {
		var parsed struct {
			ID      string `json:"id"`
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
				TotalTokens      int `json:"total_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(resp), &parsed) == nil && len(parsed.Choices) > 0 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			c1, _ := json.Marshal(map[string]interface{}{
				"id": parsed.ID, "object": "chat.completion.chunk", "model": model,
				"choices": []map[string]interface{}{{"index": 0, "delta": map[string]interface{}{"role": "assistant", "content": parsed.Choices[0].Message.Content}, "finish_reason": "stop"}},
			})
			_, _ = w.Write([]byte("data: " + string(c1) + "\n\n"))
			if parsed.Usage != nil {
				c2, _ := json.Marshal(map[string]interface{}{
					"id": parsed.ID, "object": "chat.completion.chunk", "model": model,
					"choices": []map[string]interface{}{},
					"usage":   parsed.Usage,
				})
				_, _ = w.Write([]byte("data: " + string(c2) + "\n\n"))
			}
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	_, _ = w.Write([]byte(resp))
}

// ---- Test 1: Two valid proposals + working aggregator → aggregation ----

func TestSwarmAggregates(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"prop-a":    swarmChatResponse("Answer A", 100),
			"prop-b":    swarmChatResponse("Answer B", 110),
			"agg-model": swarmChatResponse("Synthesized final answer", 200),
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swarm","messages":[{"role":"user","content":"What is 2+2?"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("swarm status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	// The final response must be the aggregator's output.
	if !strings.Contains(rec.Body.String(), "Synthesized final answer") {
		t.Fatalf("swarm body must contain aggregator output, got: %s", rec.Body.String())
	}
	// x-gateway-swarm header must be set.
	if rec.Header().Get("x-gateway-swarm") != "on" {
		t.Fatalf("x-gateway-swarm header must be 'on'")
	}
	// Aggregator must have been called exactly once.
	handler.mu.Lock()
	aggCalls := handler.calls["agg-model"]
	handler.mu.Unlock()
	if aggCalls != 1 {
		t.Fatalf("aggregator called %d times, want 1", aggCalls)
	}
	// Both proposers must have been called.
	handler.mu.Lock()
	aCalls := handler.calls["prop-a"]
	bCalls := handler.calls["prop-b"]
	handler.mu.Unlock()
	if aCalls != 1 || bCalls != 1 {
		t.Fatalf("proposer calls: prop-a=%d prop-b=%d, want 1 each", aCalls, bCalls)
	}
	// Audit rows: 3 (2 proposers + 1 aggregator), all with same SwarmGroupID.
	logs, _ := mem.ListAudit(20, 0)
	if len(logs) != 3 {
		t.Fatalf("audit rows = %d, want 3", len(logs))
	}
	groupID := logs[0].SwarmGroupID
	if groupID == "" {
		t.Fatalf("audit rows must have non-empty SwarmGroupID")
	}
	for i, l := range logs {
		if l.SwarmGroupID != groupID {
			t.Fatalf("audit row %d SwarmGroupID = %q, want %q", i, l.SwarmGroupID, groupID)
		}
		if l.RequestedModel != "swarm" {
			t.Fatalf("audit row %d RequestedModel = %q, want 'swarm'", i, l.RequestedModel)
		}
		if l.StatusCode != 200 {
			t.Fatalf("audit row %d StatusCode = %d, want 200", i, l.StatusCode)
		}
	}
	// Usage in the response body must be the summed total (100+110+200=410).
	var resp struct {
		Usage struct {
			TotalTokens int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}
	if resp.Usage.TotalTokens != 410 {
		t.Fatalf("summed total_tokens = %d, want 410", resp.Usage.TotalTokens)
	}
}

// ---- Test 2: Exactly one valid proposal → return directly ----

func TestSwarmSingleProposal(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"prop-a": swarmChatResponse("Only answer", 80),
			"prop-b": "", // will be handled as empty content below
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")

	// Override prop-b to return empty content (invalid proposal).
	handler.perModel["prop-b"] = `{"id":"x","choices":[{"message":{"content":""},"finish_reason":"stop"}],"usage":{"total_tokens":50}}`

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swarm","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("swarm status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	// Must return prop-a's content directly (no aggregation).
	if !strings.Contains(rec.Body.String(), "Only answer") {
		t.Fatalf("swarm body must contain prop-a output, got: %s", rec.Body.String())
	}
	// Aggregator must NOT have been called.
	handler.mu.Lock()
	aggCalls := handler.calls["agg-model"]
	handler.mu.Unlock()
	if aggCalls != 0 {
		t.Fatalf("aggregator called %d times, want 0 (single proposal)", aggCalls)
	}
	// Only 1 audit row (the valid proposer).
	logs, _ := mem.ListAudit(20, 0)
	if len(logs) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(logs))
	}
	if logs[0].SwarmGroupID == "" {
		t.Fatalf("audit row must have non-empty SwarmGroupID")
	}
}

// ---- Test 3: No valid proposals → 503 ----

func TestSwarmNoValidProposals(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"prop-a": `{"id":"x","choices":[{"message":{"content":""},"finish_reason":"stop"}],"usage":{"total_tokens":50}}`,
			"prop-b": `{"id":"x","choices":[{"message":{"content":""},"finish_reason":"stop"}],"usage":{"total_tokens":50}}`,
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swarm","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 503 {
		t.Fatalf("swarm status %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "no_healthy_route") {
		t.Fatalf("503 body must carry no_healthy_route: %s", rec.Body.String())
	}
	// With 0 valid proposals, swarm degrades to trying the aggregator directly
	// (which also returns 500 here), before returning 503.
	handler.mu.Lock()
	aggCalls := handler.calls["agg-model"]
	handler.mu.Unlock()
	if aggCalls != 1 {
		t.Fatalf("aggregator called %d times, want 1 (direct fallback attempt)", aggCalls)
	}
	// No audit rows (all proposals failed).
	logs, _ := mem.ListAudit(20, 0)
	if len(logs) != 0 {
		t.Fatalf("audit rows = %d, want 0", len(logs))
	}
}

// ---- Test 4: Aggregator failure → return first valid proposal ----

func TestSwarmAggregatorFailure(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"prop-a":    swarmChatResponse("First proposal", 90),
			"prop-b":    swarmChatResponse("Second proposal", 95),
			"agg-model": "", // aggregator returns 500
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")

	// Remove agg-model from perModel so it gets a 500.
	delete(handler.perModel, "agg-model")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swarm","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("swarm status %d, want 200 (fallback to first proposal)", rec.Code)
	}
	// Must return one of the proposals (the first valid one).
	body := rec.Body.String()
	if !strings.Contains(body, "proposal") {
		t.Fatalf("swarm body must contain a proposal output, got: %s", body)
	}
	// Audit rows: 2 (the two valid proposers; aggregator failed so no audit).
	logs, _ := mem.ListAudit(20, 0)
	if len(logs) != 2 {
		t.Fatalf("audit rows = %d, want 2 (proposers only, aggregator failed)", len(logs))
	}
}

// ---- Test 5: Tools present → bypass to single-route ----

func TestSwarmBypassTools(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"prop-a":    swarmChatResponse("Tool answer", 100),
			"prop-b":    swarmChatResponse("Tool answer B", 110),
			"agg-model": swarmChatResponse("Should not appear", 200),
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, _ := swarmTestGateway(t, up.URL+"/v1")

	// Request with tools → must bypass swarm and use single-route.
	body := `{"model":"swarm","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":{}}}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	// Must carry the bypass-tools header (swarm skipped).
	if rec.Header().Get("x-gateway-swarm") != "bypass-tools" {
		t.Fatalf("x-gateway-swarm = %q, want 'bypass-tools' when tools are present", rec.Header().Get("x-gateway-swarm"))
	}
	// Aggregator must NOT have been called.
	handler.mu.Lock()
	aggCalls := handler.calls["agg-model"]
	handler.mu.Unlock()
	if aggCalls != 0 {
		t.Fatalf("aggregator called %d times, want 0 (tools bypass)", aggCalls)
	}
}

// ---- Test 6: Vision/image → bypass to single-route ----

func TestSwarmBypassVision(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"prop-a":    swarmChatResponse("Vision answer", 100),
			"prop-b":    swarmChatResponse("Vision answer B", 110),
			"agg-model": swarmChatResponse("Should not appear", 200),
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, _ := swarmTestGateway(t, up.URL+"/v1")

	// Request with an image_url content part → must bypass swarm.
	body := `{"model":"swarm","messages":[{"role":"user","content":[{"type":"text","text":"describe"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBOR"}}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	// With vision bypass, the request goes to single-route. prop-a doesn't
	// support vision, so it may 503 or succeed depending on HardFilter.
	// The key assertion is that swarm was NOT triggered and the bypass
	// reason is marked in the header.
	if rec.Header().Get("x-gateway-swarm") != "bypass-vision" {
		t.Fatalf("x-gateway-swarm = %q, want 'bypass-vision' when image is present", rec.Header().Get("x-gateway-swarm"))
	}
	handler.mu.Lock()
	aggCalls := handler.calls["agg-model"]
	handler.mu.Unlock()
	if aggCalls != 0 {
		t.Fatalf("aggregator called %d times, want 0 (vision bypass)", aggCalls)
	}
}

// ---- Test 7: Anthropic format → bypass to single-route ----

func TestSwarmBypassAnthropicFormat(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"prop-a":    swarmChatResponse("Anthropic answer", 100),
			"prop-b":    swarmChatResponse("Anthropic answer B", 110),
			"agg-model": swarmChatResponse("Should not appear", 200),
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, _ := swarmTestGateway(t, up.URL+"/v1")

	// Simulate an Anthropic-format request by calling serveChat directly
	// with format="anthropic". The swarm alias "swarm" maps to prop-a/prop-b.
	raw := map[string]interface{}{
		"model":    "swarm",
		"messages": []interface{}{map[string]interface{}{"role": "user", "content": "hi"}},
	}
	bodyBytes, _ := json.Marshal(raw)
	token, _ := gw.Store.GetTokenByValue("sk-portal-test")
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(string(bodyBytes)))
	rec := httptest.NewRecorder()
	gw.serveChat(rec, req, raw, bodyBytes, token, "swarm", "anthropic")

	// Swarm must NOT have been triggered (anthropic bypass) and the
	// bypass reason must be marked in the header.
	if rec.Header().Get("x-gateway-swarm") != "bypass-format" {
		t.Fatalf("x-gateway-swarm = %q, want 'bypass-format' for anthropic format", rec.Header().Get("x-gateway-swarm"))
	}
	handler.mu.Lock()
	aggCalls := handler.calls["agg-model"]
	handler.mu.Unlock()
	if aggCalls != 0 {
		t.Fatalf("aggregator called %d times, want 0 (anthropic bypass)", aggCalls)
	}
}

// ---- Test 8: Pin header → bypass to single-route ----

func TestSwarmBypassPinHeader(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"prop-a":    swarmChatResponse("Pinned answer", 100),
			"prop-b":    swarmChatResponse("Pinned answer B", 110),
			"agg-model": swarmChatResponse("Should not appear", 200),
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, _ := swarmTestGateway(t, up.URL+"/v1")

	// Request with X-Portal-Target-Model pin → must bypass swarm.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swarm","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	req.Header.Set("X-Portal-Target-Model", "prop-a")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	// Must NOT have the swarm header (pin bypass).
	if rec.Header().Get("x-gateway-swarm") == "on" {
		t.Fatalf("swarm header must NOT be set when pin header is present")
	}
	handler.mu.Lock()
	aggCalls := handler.calls["agg-model"]
	handler.mu.Unlock()
	if aggCalls != 0 {
		t.Fatalf("aggregator called %d times, want 0 (pin bypass)", aggCalls)
	}
}

// ---- Test 9: Admin API swarm alias validation ----

func TestSwarmAdminValidation(t *testing.T) {
	gw, _ := swarmTestGateway(t, "http://example.invalid/v1")

	// POST a swarm alias without aggregators → must 400.
	body := `{"alias":"bad-swarm","targetModels":["prop-a"],"mode":"swarm","aggregatorModels":[]}`
	req := httptest.NewRequest(http.MethodPost, "/api/gateway/aliases", strings.NewReader(body))
	rec := httptest.NewRecorder()
	gw.handleAliases(rec, req)
	if rec.Code != 400 {
		t.Fatalf("swarm alias without aggregators: status %d, want 400, body: %s", rec.Code, rec.Body.String())
	}

	// POST a swarm alias with aggregators → must succeed (200).
	body2 := `{"alias":"good-swarm","targetModels":["prop-a","prop-b"],"mode":"swarm","aggregatorModels":["agg-model"]}`
	req2 := httptest.NewRequest(http.MethodPost, "/api/gateway/aliases", strings.NewReader(body2))
	rec2 := httptest.NewRecorder()
	gw.handleAliases(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("swarm alias with aggregators: status %d, want 200, body: %s", rec2.Code, rec2.Body.String())
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}
	if resp["mode"] != "swarm" {
		t.Fatalf("mode = %v, want 'swarm'", resp["mode"])
	}
	agg, _ := resp["aggregatorModels"].([]interface{})
	if len(agg) != 1 || agg[0] != "agg-model" {
		t.Fatalf("aggregatorModels = %v, want [agg-model]", resp["aggregatorModels"])
	}

	// POST a single-mode alias (no aggregators needed) → must succeed.
	body3 := `{"alias":"plain","targetModels":["prop-a"],"mode":"single"}`
	req3 := httptest.NewRequest(http.MethodPost, "/api/gateway/aliases", strings.NewReader(body3))
	rec3 := httptest.NewRecorder()
	gw.handleAliases(rec3, req3)
	if rec3.Code != 200 {
		t.Fatalf("single alias: status %d, want 200, body: %s", rec3.Code, rec3.Body.String())
	}

	// POST an invalid mode → must 400.
	body4 := `{"alias":"bad-mode","targetModels":["prop-a"],"mode":"invalid"}`
	req4 := httptest.NewRequest(http.MethodPost, "/api/gateway/aliases", strings.NewReader(body4))
	rec4 := httptest.NewRecorder()
	gw.handleAliases(rec4, req4)
	if rec4.Code != 400 {
		t.Fatalf("invalid mode: status %d, want 400, body: %s", rec4.Code, rec4.Body.String())
	}
}

// ---- Test 10: stream=true request → synthesized SSE replay ----

func TestSwarmStreamingResponse(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"prop-a":    swarmChatResponse("Stream answer A", 100),
			"prop-b":    swarmChatResponse("Stream answer B", 110),
			"agg-model": swarmChatResponse("Streamed final answer", 200),
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")

	// stream=true request → swarm streams the aggregator response live via SSE.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swarm","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("swarm status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	if rec.Header().Get("X-Gateway-TTFT-Ms") == "" {
		t.Fatalf("expected X-Gateway-TTFT-Ms header for live streamed aggregator")
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Streamed final answer") {
		t.Fatalf("SSE body must contain the aggregator answer, got: %s", body)
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("SSE body must end with [DONE], got: %s", body)
	}
	// Audit rows across the swarm group must sum to 100+110+200=410 billed tokens.
	logs, _ := mem.ListAudit(10, 0)
	summed := 0
	for _, l := range logs {
		summed += l.BilledTokens
	}
	if summed != 410 {
		t.Fatalf("summed audit billed tokens = %d, want 410", summed)
	}
}

// ---- Test 11: first aggregator fails, second succeeds ----

func TestSwarmAggregatorFallback(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"prop-a": swarmChatResponse("Proposal A", 90),
			"prop-b": swarmChatResponse("Proposal B", 95),
			"agg-1":  "", // first aggregator returns 500
			"agg-2":  swarmChatResponse("Fallback aggregator answer", 300),
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")

	// Add two more aggregator routes and point the alias at all three, in order.
	for _, m := range []string{"agg-1", "agg-2"} {
		_ = mem.UpsertRoute(scheduler.Route{
			ID: "r-" + m, Name: "Aggregator " + m, ProviderKeyID: "k1",
			ModelID: m, DisplayName: m, BaseURL: up.URL + "/v1", ProviderType: "openai-compatible",
			UpstreamModel: m, TaskRole: "auto", RouteState: "healthy", CircuitState: "closed",
			SupportsVision: false, SupportsTools: true, SupportsJSONMode: true, SupportsStreaming: true,
			MaxContext: 128000, ReliabilityScore: 100, CostWeight: 1, Enabled: true,
		})
	}
	_ = mem.UpsertAlias(store.Alias{
		ID: "a-swarm", Alias: "swarm",
		TargetModels:      []string{"prop-a", "prop-b"},
		Mode:              "swarm",
		AggregatorModels:  []string{"agg-1", "agg-2"},
		SwarmMaxProposers: 5,
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swarm","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("swarm status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	// Must return the second aggregator's answer.
	if !strings.Contains(rec.Body.String(), "Fallback aggregator answer") {
		t.Fatalf("swarm body must contain the fallback aggregator output, got: %s", rec.Body.String())
	}
	// agg-1 must have been attempted (and failed), agg-2 must have succeeded.
	handler.mu.Lock()
	agg1Calls := handler.calls["agg-1"]
	agg2Calls := handler.calls["agg-2"]
	handler.mu.Unlock()
	if agg1Calls != 1 {
		t.Fatalf("agg-1 called %d times, want 1 (attempted first)", agg1Calls)
	}
	if agg2Calls != 1 {
		t.Fatalf("agg-2 called %d times, want 1", agg2Calls)
	}
	// Audit rows: 2 proposers + 1 successful aggregator (agg-2) = 3.
	logs, _ := mem.ListAudit(20, 0)
	if len(logs) != 3 {
		t.Fatalf("audit rows = %d, want 3 (2 proposers + 1 aggregator)", len(logs))
	}
}

// ---- Test 12: proposer max_tokens clamped to 8192 ----

func TestSwarmMaxTokensClamp(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"prop-a":    swarmChatResponse("Clamped A", 100),
			"prop-b":    swarmChatResponse("Clamped B", 110),
			"agg-model": swarmChatResponse("Clamped final", 200),
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, _ := swarmTestGateway(t, up.URL+"/v1")

	// Client asks for 65536 max_tokens → proposers must receive 8192.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swarm","max_tokens":65536,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("swarm status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	handler.mu.Lock()
	propAReq := handler.lastReqBody["prop-a"]
	propBReq := handler.lastReqBody["prop-b"]
	handler.mu.Unlock()
	if propAReq == nil || propBReq == nil {
		t.Fatalf("proposers must have been called")
	}
	for _, name := range []string{"prop-a", "prop-b"} {
		mt, ok := handler.lastReqBody[name]["max_tokens"].(float64)
		if !ok || int(mt) != 8192 {
			t.Fatalf("%s max_tokens = %v, want 8192", name, handler.lastReqBody[name]["max_tokens"])
		}
	}
}

// ---- Test 13: PATCH partial update keeps other fields ----

func TestSwarmPatchPartialUpdate(t *testing.T) {
	gw, _ := swarmTestGateway(t, "http://example.invalid/v1")

	// Create a swarm alias with two aggregators.
	body := `{"alias":"patch-swarm","targetModels":["prop-a","prop-b"],"mode":"swarm","aggregatorModels":["agg-model"],"swarmMaxProposers":3}`
	req := httptest.NewRequest(http.MethodPost, "/api/gateway/aliases", strings.NewReader(body))
	rec := httptest.NewRecorder()
	gw.handleAliases(rec, req)
	if rec.Code != 200 {
		t.Fatalf("create alias: status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	var created map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	id, _ := created["id"].(string)
	if id == "" {
		t.Fatalf("created alias must have an id")
	}

	// PATCH only aggregatorModels → mode/targetModels/swarmMaxProposers must stay.
	patch := `{"aggregatorModels":["agg-model","agg-2"]}`
	preq := httptest.NewRequest(http.MethodPatch, "/api/gateway/aliases/"+id, strings.NewReader(patch))
	prec := httptest.NewRecorder()
	gw.handleAliasByID(prec, preq)
	if prec.Code != 200 {
		t.Fatalf("patch alias: status %d, want 200, body: %s", prec.Code, prec.Body.String())
	}
	var patched map[string]interface{}
	_ = json.Unmarshal(prec.Body.Bytes(), &patched)
	if patched["mode"] != "swarm" {
		t.Fatalf("patched mode = %v, want 'swarm' (must be preserved)", patched["mode"])
	}
	tm, _ := patched["targetModels"].([]interface{})
	if len(tm) != 2 {
		t.Fatalf("patched targetModels = %v, want 2 entries (must be preserved)", patched["targetModels"])
	}
	if int(patched["swarmMaxProposers"].(float64)) != 3 {
		t.Fatalf("patched swarmMaxProposers = %v, want 3 (must be preserved)", patched["swarmMaxProposers"])
	}
	agg, _ := patched["aggregatorModels"].([]interface{})
	if len(agg) != 2 || agg[0] != "agg-model" || agg[1] != "agg-2" {
		t.Fatalf("patched aggregatorModels = %v, want [agg-model agg-2]", patched["aggregatorModels"])
	}
}


// ---- Test 14: 0 valid proposals + healthy aggregator → direct fallback (no 503) ----

func TestSwarmNoValidProposalsFallbackToAggregator(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"prop-a":    `{"id":"x","choices":[{"message":{"content":""},"finish_reason":"stop"}],"usage":{"total_tokens":50}}`,
			"prop-b":    `{"id":"x","choices":[{"message":{"content":""},"finish_reason":"stop"}],"usage":{"total_tokens":50}}`,
			"agg-model": swarmChatResponse("Direct aggregator answer for SQL", 180),
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swarm","messages":[{"role":"user","content":"Write a SQL query"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status %d, want 200 (fallback to aggregator), body: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("x-gateway-swarm") != "fallback-aggregator" {
		t.Fatalf("x-gateway-swarm = %q, want 'fallback-aggregator'", rec.Header().Get("x-gateway-swarm"))
	}
	if !strings.Contains(rec.Body.String(), "Direct aggregator answer for SQL") {
		t.Fatalf("body must contain direct aggregator answer, got: %s", rec.Body.String())
	}
	logs, _ := mem.ListAudit(20, 0)
	if len(logs) != 1 {
		t.Fatalf("audit rows = %d, want 1 (fallback aggregator only)", len(logs))
	}
}

// ---- Test 15: Collapsed short aggregation ("Sun") → rejected and degraded ----

func TestSwarmAggregatorCollapsedFallback(t *testing.T) {
	longA := "天空呈现蓝色主要是因为瑞利散射现象。太阳光由不同波长的可见光组成，其中蓝光和紫光波长较短，穿过地球大气层时更容易被氮气和氧气分子向各个方向散射，因此我们抬头看到的天空主要是蓝色的。"
	longB := "白天晴朗的天空看起来是蓝色的，源于大气分子对太阳光的瑞利散射效应。短波长的蓝光散射强度远高于长波长的红光，散射后的蓝光布满整个天穹；而人眼对紫光不敏感，所以最终呈现出蓝色。"
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"prop-a":    swarmChatResponse(longA, 120),
			"prop-b":    swarmChatResponse(longB, 130),
			"agg-model": swarmChatResponse("Sun", 30),
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swarm","messages":[{"role":"user","content":"天空为什么是蓝色的？"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	// Must NOT return the collapsed "Sun" answer; must degrade to a valid proposal.
	if strings.Contains(rec.Body.String(), `"content":"Sun"`) {
		t.Fatalf("collapsed aggregator output 'Sun' must be rejected, got: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "瑞利散射") {
		t.Fatalf("expected fallback to valid proposal containing 瑞利散射, got: %s", rec.Body.String())
	}
	// Aggregator request must NOT have consecutive user messages.
	handler.mu.Lock()
	aggReq := handler.lastReqBody["agg-model"]
	handler.mu.Unlock()
	msgs, _ := aggReq["messages"].([]interface{})
	if len(msgs) != 1 {
		t.Fatalf("aggregator messages len = %d, want 1 (merged into trailing user turn)", len(msgs))
	}
	// Audit rows: 2 proposers only (collapsed aggregator not audited as success).
	logs, _ := mem.ListAudit(20, 0)
	if len(logs) != 2 {
		t.Fatalf("audit rows = %d, want 2", len(logs))
	}
}

// ---- Test 16: Grace window early-stop cancels slow straggler without failure penalty ----

func TestSwarmGraceWindowEarlyStop(t *testing.T) {
	origGrace := swarmGraceWindow
	swarmGraceWindow = 60 * time.Millisecond
	defer func() { swarmGraceWindow = origGrace }()

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		model, _ := req["model"].(string)
		if model == "prop-b" {
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(swarmChatResponse("Fast answer from "+model, 90)))
	}))
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")

	start := time.Now()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swarm","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)
	elapsed := time.Since(start)

	if rec.Code != 200 {
		t.Fatalf("status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	if elapsed > 1*time.Second {
		t.Fatalf("grace window should have returned quickly, took %v", elapsed)
	}
	if !strings.Contains(rec.Body.String(), "Fast answer from prop-a") {
		t.Fatalf("expected fast proposal answer, got: %s", rec.Body.String())
	}
	// Give the cancelled goroutine a moment to exit and verify prop-b was NOT penalized.
	time.Sleep(30 * time.Millisecond)
	m, _ := mem.GetMetrics("r-prop-b")
	if m.FailureCount != 0 {
		t.Fatalf("cancelled slow proposer must not be penalized, FailureCount = %d", m.FailureCount)
	}
}

// ---- Test 17: SSE spec compliance + Admin race & maxProposers validation ----

func TestSwarmSSESpecAndAdminBounds(t *testing.T) {
	sse := string(swarmSynthesizeSSE([]byte(swarmChatResponse("hello", 50)), "swarm", 10, 40, 50))
	if !strings.HasSuffix(sse, "data: [DONE]\n\n") {
		t.Fatalf("SSE must end with double newline after [DONE], got %q", sse)
	}
	if !strings.Contains(sse, `"role":"assistant"`) {
		t.Fatalf("SSE content chunk must include role=assistant, got %s", sse)
	}
	if !strings.Contains(sse, `"model":"swarm"`) {
		t.Fatalf("SSE chunks must include displayModel, got %s", sse)
	}

	gw, _ := swarmTestGateway(t, "http://example.invalid/v1")
	// Out-of-bounds swarmMaxProposers → 400.
	req := httptest.NewRequest(http.MethodPost, "/api/gateway/aliases",
		strings.NewReader(`{"alias":"bad-max","targetModels":["prop-a"],"mode":"race","swarmMaxProposers":0}`))
	rec := httptest.NewRecorder()
	gw.handleAliases(rec, req)
	if rec.Code != 400 {
		t.Fatalf("swarmMaxProposers=0: status %d, want 400", rec.Code)
	}

	// Valid mode=race without aggregatorModels → 200.
	req2 := httptest.NewRequest(http.MethodPost, "/api/gateway/aliases",
		strings.NewReader(`{"alias":"fast-race","targetModels":["prop-a","prop-b"],"mode":"race"}`))
	rec2 := httptest.NewRecorder()
	gw.handleAliases(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("mode=race: status %d, want 200, body: %s", rec2.Code, rec2.Body.String())
	}
}
