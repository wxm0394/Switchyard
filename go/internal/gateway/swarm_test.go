package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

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
type swarmUpstreamHandler struct {
	mu       sync.Mutex
	calls    map[string]int // model -> call count
	perModel map[string]string
}

func (h *swarmUpstreamHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req map[string]interface{}
	_ = json.NewDecoder(r.Body).Decode(&req)
	model, _ := req["model"].(string)
	h.mu.Lock()
	h.calls[model]++
	resp, ok := h.perModel[model]
	h.mu.Unlock()
	if !ok {
		w.WriteHeader(500)
		_, _ = w.Write([]byte(`{"error":{"message":"unknown model"}}`))
		return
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
	// Aggregator must NOT have been called.
	handler.mu.Lock()
	aggCalls := handler.calls["agg-model"]
	handler.mu.Unlock()
	if aggCalls != 0 {
		t.Fatalf("aggregator called %d times, want 0 (no valid proposals)", aggCalls)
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
	// Must NOT have the swarm header (bypassed).
	if rec.Header().Get("x-gateway-swarm") == "on" {
		t.Fatalf("swarm header must NOT be set when tools are present")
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
	// The key assertion is that swarm was NOT triggered.
	if rec.Header().Get("x-gateway-swarm") == "on" {
		t.Fatalf("swarm header must NOT be set when image is present")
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

	// Swarm must NOT have been triggered (anthropic bypass).
	if rec.Header().Get("x-gateway-swarm") == "on" {
		t.Fatalf("swarm header must NOT be set for anthropic format")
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