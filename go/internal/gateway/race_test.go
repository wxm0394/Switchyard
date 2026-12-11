package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
