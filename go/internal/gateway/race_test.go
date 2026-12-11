package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

func setupRaceAlias(mem *store.MemStore) {
	_ = mem.UpsertAlias(store.Alias{
		ID: "a-race", Alias: "race-lowend",
		TargetModels:      []string{"prop-a", "prop-b"},
		Mode:              "race",
		SwarmMaxProposers: 3,
	})
}

func TestRaceReturnsFastestAndCancelsSlow(t *testing.T) {
	var slowCancelled atomic.Bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		model, _ := req["model"].(string)
		if model == "prop-a" {
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
				slowCancelled.Store(true)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(swarmChatResponse("Fast winner "+model, 75)))
	}))
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")
	setupRaceAlias(mem)

	start := time.Now()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"race-lowend","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)
	elapsed := time.Since(start)

	if rec.Code != 200 {
		t.Fatalf("race status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	if elapsed > 1*time.Second {
		t.Fatalf("race should return as soon as fastest wins, took %v", elapsed)
	}
	if rec.Header().Get("x-gateway-race") != "on" {
		t.Fatalf("x-gateway-race = %q, want 'on'", rec.Header().Get("x-gateway-race"))
	}
	if rec.Header().Get("x-gateway-race-winner") != "prop-b" {
		t.Fatalf("x-gateway-race-winner = %q, want 'prop-b'", rec.Header().Get("x-gateway-race-winner"))
	}
	if !strings.Contains(rec.Body.String(), "Fast winner prop-b") {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
	// Verify slow sibling was cancelled and NOT penalized as a failure.
	time.Sleep(40 * time.Millisecond)
	if !slowCancelled.Load() {
		t.Fatalf("expected slow racer request to be cancelled")
	}
	m, _ := mem.GetMetrics("r-prop-a")
	if m.FailureCount != 0 {
		t.Fatalf("cancelled losing racer must not be penalized, FailureCount = %d", m.FailureCount)
	}
	logs, _ := mem.ListAudit(20, 0)
	if len(logs) != 1 || logs[0].SelectedModelID != "prop-b" {
		t.Fatalf("expected 1 audit row for winner prop-b, got %+v", logs)
	}
}

func TestRaceSkipsInvalidAndPicksNextValid(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		model, _ := req["model"].(string)
		if model == "prop-a" {
			// Fast invalid empty response.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"id":"x","choices":[{"message":{"content":""},"finish_reason":"stop"}]}`))
			return
		}
		time.Sleep(30 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(swarmChatResponse("Valid backup answer", 88)))
	}))
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")
	setupRaceAlias(mem)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"race-lowend","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("race status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Valid backup answer") {
		t.Fatalf("expected valid backup answer, got: %s", rec.Body.String())
	}
}

func TestRaceAllFailReturns503(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls:    map[string]int{},
		perModel: map[string]string{}, // all return 500
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")
	setupRaceAlias(mem)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"race-lowend","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 503 {
		t.Fatalf("race status %d, want 503", rec.Code)
	}
}

func TestRaceStreamingAndBypassTools(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"prop-a": swarmChatResponse("Race stream answer", 60),
			"prop-b": swarmChatResponse("Race stream answer B", 60),
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")
	setupRaceAlias(mem)

	// Streaming response
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"race-lowend","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("race stream: code=%d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if !strings.HasSuffix(rec.Body.String(), "data: [DONE]\n\n") {
		t.Fatalf("race stream missing proper [DONE], got: %q", rec.Body.String())
	}

	// Tools bypass
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"race-lowend","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":{}}}]}`))
	req2.Header.Set("Authorization", "Bearer sk-portal-test")
	rec2 := httptest.NewRecorder()
	gw.HandleChat(rec2, req2)
	if rec2.Header().Get("x-gateway-race") != "bypass-tools" {
		t.Fatalf("x-gateway-race = %q, want 'bypass-tools'", rec2.Header().Get("x-gateway-race"))
	}
}


func TestRaceFallbackAggregatorWhenAllRacersFail(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"agg-model": swarmChatResponse("Fallback aggregator saved race", 140),
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")
	_ = mem.UpsertAlias(store.Alias{
		ID: "a-race", Alias: "race-lowend",
		TargetModels:      []string{"prop-a", "prop-b"},
		Mode:              "race",
		AggregatorModels:  []string{"agg-model"},
		SwarmMaxProposers: 3,
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"race-lowend","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("race fallback status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("x-gateway-race") != "fallback-aggregator" {
		t.Fatalf("x-gateway-race = %q, want 'fallback-aggregator'", rec.Header().Get("x-gateway-race"))
	}
	if rec.Header().Get("x-gateway-race-winner") != "agg-model" {
		t.Fatalf("x-gateway-race-winner = %q, want 'agg-model'", rec.Header().Get("x-gateway-race-winner"))
	}
	if !strings.Contains(rec.Body.String(), "Fallback aggregator saved race") {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
	logs, _ := mem.ListAudit(20, 0)
	if len(logs) != 1 || logs[0].SelectedModelID != "agg-model" {
		t.Fatalf("expected 1 audit row for agg-model, got %+v", logs)
	}
}

func TestRaceStaggeredHedgeSavesCallsOnFastFirst(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"prop-a": swarmChatResponse("Fast first answer", 60),
			"prop-b": swarmChatResponse("Should not be called", 60),
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")
	_ = mem.UpsertAlias(store.Alias{
		ID: "a-race", Alias: "race-lowend",
		TargetModels:      []string{"prop-a", "prop-b"},
		Mode:              "race",
		SwarmMaxProposers: 3,
		RaceHedgeDelayMs:  500,
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"race-lowend","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	handler.mu.Lock()
	totalCalls := handler.calls["prop-a"] + handler.calls["prop-b"]
	handler.mu.Unlock()
	if totalCalls != 1 {
		t.Fatalf("staggered hedge on fast first must only call 1 model, got %d calls (%v)", totalCalls, handler.calls)
	}
}

func TestRaceStaggeredHedgeLaunchesSecondOnSlowFirst(t *testing.T) {
	var firstCancelled atomic.Bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		model, _ := req["model"].(string)
		if model == "prop-a" {
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
				firstCancelled.Store(true)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(swarmChatResponse("Hedged winner "+model, 70)))
	}))
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")
	// Give prop-a slightly higher reliability so it is guaranteed to be candidate 0.
	routes, _ := mem.ListRoutes()
	for _, rt := range routes {
		if rt.ModelID == "prop-b" {
			rt.ReliabilityScore = 90
			_ = mem.UpsertRoute(rt)
		}
	}
	_ = mem.UpsertAlias(store.Alias{
		ID: "a-race", Alias: "race-lowend",
		TargetModels:      []string{"prop-a", "prop-b"},
		Mode:              "race",
		SwarmMaxProposers: 3,
		RaceHedgeDelayMs:  50,
	})

	start := time.Now()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"race-lowend","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)
	elapsed := time.Since(start)

	if rec.Code != 200 {
		t.Fatalf("status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	if elapsed > 1*time.Second {
		t.Fatalf("hedged race should complete quickly after 50ms hedge delay, took %v", elapsed)
	}
	if rec.Header().Get("x-gateway-race-winner") != "prop-b" {
		t.Fatalf("winner = %q, want 'prop-b'", rec.Header().Get("x-gateway-race-winner"))
	}
	time.Sleep(40 * time.Millisecond)
	if !firstCancelled.Load() {
		t.Fatalf("expected slow first candidate to be cancelled after hedge won")
	}
	m, _ := mem.GetMetrics("r-prop-a")
	if m.FailureCount != 0 {
		t.Fatalf("cancelled slow candidate must not be penalized, FailureCount = %d", m.FailureCount)
	}
}

func TestRaceStaggeredHedgeFastFailDoesNotWaitForDelay(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			// prop-a absent -> instant 500; prop-b succeeds.
			"prop-b": swarmChatResponse("Immediate second after fast fail", 70),
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()
	gw, mem := swarmTestGateway(t, up.URL+"/v1")
	routes, _ := mem.ListRoutes()
	for _, rt := range routes {
		if rt.ModelID == "prop-b" {
			rt.ReliabilityScore = 90
			_ = mem.UpsertRoute(rt)
		}
	}
	_ = mem.UpsertAlias(store.Alias{
		ID: "a-race", Alias: "race-lowend",
		TargetModels:      []string{"prop-a", "prop-b"},
		Mode:              "race",
		SwarmMaxProposers: 3,
		RaceHedgeDelayMs:  5000, // 5s hedge delay
	})

	start := time.Now()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"race-lowend","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)
	elapsed := time.Since(start)

	if rec.Code != 200 {
		t.Fatalf("status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	if elapsed > 1*time.Second {
		t.Fatalf("fast failure should trigger next candidate immediately without waiting 5s hedgeDelay, took %v", elapsed)
	}
	if !strings.Contains(rec.Body.String(), "Immediate second after fast fail") {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
}

func TestDedupCandidatesByKey(t *testing.T) {
	// Multi-key pool: should pick at most 1 candidate per distinct ProviderKeyID.
	multi := []scheduler.Candidate{
		{Route: scheduler.Route{ID: "r1", ModelID: "cohere-1"}, Key: scheduler.ProviderKey{ID: "k-cohere"}},
		{Route: scheduler.Route{ID: "r2", ModelID: "cohere-2"}, Key: scheduler.ProviderKey{ID: "k-cohere"}},
		{Route: scheduler.Route{ID: "r3", ModelID: "qiniu-1"}, Key: scheduler.ProviderKey{ID: "k-qiniu"}},
		{Route: scheduler.Route{ID: "r4", ModelID: "qiniu-2"}, Key: scheduler.ProviderKey{ID: "k-qiniu"}},
	}
	got := dedupCandidatesByKey(multi, 5)
	if len(got) != 2 || got[0].Route.ModelID != "cohere-1" || got[1].Route.ModelID != "qiniu-1" {
		t.Fatalf("multi-key dedup = %+v, want [cohere-1, qiniu-1]", got)
	}

	// Single-key pool (e.g. single aggregator/proxy key): preserves multiple models up to max.
	single := []scheduler.Candidate{
		{Route: scheduler.Route{ID: "r1", ModelID: "m1"}, Key: scheduler.ProviderKey{ID: "k1"}},
		{Route: scheduler.Route{ID: "r2", ModelID: "m2"}, Key: scheduler.ProviderKey{ID: "k1"}},
		{Route: scheduler.Route{ID: "r3", ModelID: "m3"}, Key: scheduler.ProviderKey{ID: "k1"}},
	}
	gotSingle := dedupCandidatesByKey(single, 2)
	if len(gotSingle) != 2 {
		t.Fatalf("single-key dedup len = %d, want 2", len(gotSingle))
	}
}

func TestAdminRaceHedgeDelayValidation(t *testing.T) {
	gw, _ := swarmTestGateway(t, "http://example.invalid/v1")

	// Invalid negative hedgeDelay → 400.
	req := httptest.NewRequest(http.MethodPost, "/api/gateway/aliases",
		strings.NewReader(`{"alias":"bad-hedge","targetModels":["prop-a"],"mode":"race","raceHedgeDelayMs":-1}`))
	rec := httptest.NewRecorder()
	gw.handleAliases(rec, req)
	if rec.Code != 400 {
		t.Fatalf("negative raceHedgeDelayMs: status %d, want 400", rec.Code)
	}

	// Valid hedgeDelay + optional aggregatorModels → 200.
	req2 := httptest.NewRequest(http.MethodPost, "/api/gateway/aliases",
		strings.NewReader(`{"alias":"good-hedge","targetModels":["prop-a","prop-b"],"mode":"race","aggregatorModels":["agg-model"],"raceHedgeDelayMs":1500}`))
	rec2 := httptest.NewRecorder()
	gw.handleAliases(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("valid race alias: status %d, want 200, body: %s", rec2.Code, rec2.Body.String())
	}
	var resp map[string]interface{}
	_ = json.Unmarshal(rec2.Body.Bytes(), &resp)
	if int(resp["raceHedgeDelayMs"].(float64)) != 1500 {
		t.Fatalf("raceHedgeDelayMs = %v, want 1500", resp["raceHedgeDelayMs"])
	}
}
