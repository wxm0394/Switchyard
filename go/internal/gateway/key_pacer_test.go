package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wxm0394/Switchyard/internal/crypto"
	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

func TestKeyPacerGCRABurstAndSpacing(t *testing.T) {
	p := NewKeyPacer()
	t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	// rpmLimit = 10 -> interval = 6s, burst = 2 (burstWindow = 12s).
	if w, _ := p.Check("k1", 10, t0); w != 0 {
		t.Fatalf("initial check wait = %v, want 0", w)
	}
	p.RecordDispatch("k1", 10, t0) // tat = t0 + 6s, allowAt = t0 - 6s -> ready
	if w, _ := p.Check("k1", 10, t0); w != 0 {
		t.Fatalf("after 1st dispatch (within burst=2): wait = %v, want 0", w)
	}
	p.RecordDispatch("k1", 10, t0) // tat = t0 + 12s, allowAt = t0 -> ready for burst slot
	p.RecordDispatch("k1", 10, t0) // tat = t0 + 18s, allowAt = t0 + 6s -> paced!
	w, reason := p.Check("k1", 10, t0)
	if w != 6*time.Second || reason != "rpm_limit" {
		t.Fatalf("after exceeding burst: wait=%v reason=%q, want 6s / rpm_limit", w, reason)
	}
	// Advancing 6s clears the wait.
	if w2, _ := p.Check("k1", 10, t0.Add(6*time.Second)); w2 != 0 {
		t.Fatalf("after 6s elapsed: wait=%v, want 0", w2)
	}
}

func TestKeyPacerAIMDAdaptive429AndRelax(t *testing.T) {
	p := NewKeyPacer()
	t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	// First 429 -> 4s adaptive gap.
	p.RecordRateLimit("k1", t0)
	w, reason := p.Check("k1", 0, t0.Add(1*time.Second))
	if w != 3*time.Second || reason != "adaptive_429" {
		t.Fatalf("after 1st 429 (+1s): wait=%v reason=%q, want 3s / adaptive_429", w, reason)
	}

	// Second 429 -> doubles to 8s.
	p.RecordRateLimit("k1", t0.Add(5*time.Second))
	snap := p.Snapshot("k1", 0, t0.Add(5*time.Second))
	if snap.AdaptiveGapMs != 8000 {
		t.Fatalf("after 2nd 429: AdaptiveGapMs=%d, want 8000", snap.AdaptiveGapMs)
	}

	// Consecutive 429s cap at 30s.
	p.RecordRateLimit("k1", t0.Add(10*time.Second))
	p.RecordRateLimit("k1", t0.Add(15*time.Second))
	p.RecordRateLimit("k1", t0.Add(20*time.Second))
	snap = p.Snapshot("k1", 0, t0.Add(20*time.Second))
	if snap.AdaptiveGapMs != 30000 {
		t.Fatalf("capped AdaptiveGapMs=%d, want 30000", snap.AdaptiveGapMs)
	}

	// Repeated clean successes gradually relax adaptiveGap back to 0.
	for i := 0; i < 40; i++ {
		p.RecordSuccess("k1")
	}
	snap = p.Snapshot("k1", 0, t0.Add(20*time.Second))
	if snap.AdaptiveGapMs != 0 {
		t.Fatalf("after clean successes: AdaptiveGapMs=%d, want 0", snap.AdaptiveGapMs)
	}
}

func TestKeyPacerHeaderRemainingZeroHold(t *testing.T) {
	gw, _ := swarmTestGateway(t, "http://example.invalid/v1")
	h := http.Header{}
	h.Set("X-Ratelimit-Limit-Requests", "20")
	h.Set("X-Ratelimit-Remaining-Requests", "0")
	h.Set("X-Ratelimit-Reset-Requests", "12s")

	gw.ObserveUpstreamRateLimitHeaders("k1", h)
	w, reason := gw.keyPacer().Check("k1", 0, time.Now())
	if w <= 0 || reason != "header_remaining_zero" {
		t.Fatalf("expected header_remaining_zero hold, got wait=%v reason=%q", w, reason)
	}

	// Subsequent header with remaining > 0 clears the hold immediately.
	h.Set("X-Ratelimit-Remaining-Requests", "19")
	gw.ObserveUpstreamRateLimitHeaders("k1", h)
	if w2, _ := gw.keyPacer().Check("k1", 0, time.Now()); w2 != 0 {
		t.Fatalf("expected hold cleared when remaining>0, got wait=%v", w2)
	}
}

func TestKeyPacerSingleRoutePrefersUnpacedKey(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"model-a": swarmChatResponse("Answer from paced A", 50),
			"model-b": swarmChatResponse("Answer from unpaced B", 50),
		},
	}
	up := httptest.NewServer(handler)
	defer up.Close()

	mem := store.NewMemStore()
	keyBytes := make([]byte, 32)
	for i := range keyBytes {
		keyBytes[i] = byte(i + 1)
	}
	enc, _ := crypto.Encrypt(keyBytes, "secret")
	_ = mem.UpsertKey(scheduler.ProviderKey{ID: "k-a", Name: "Cohere", ProviderType: "openai-compatible", EncryptedKey: enc, KeyMask: "a••b", KeyState: "healthy", RPMLimit: 5, BaseURL: up.URL + "/v1"})
	_ = mem.UpsertKey(scheduler.ProviderKey{ID: "k-b", Name: "GLM", ProviderType: "openai-compatible", EncryptedKey: enc, KeyMask: "c••d", KeyState: "healthy", RPMLimit: 0, BaseURL: up.URL + "/v1"})
	_ = mem.UpsertRoute(scheduler.Route{ID: "r-a", Name: "A", ProviderKeyID: "k-a", ModelID: "model-a", UpstreamModel: "model-a", BaseURL: up.URL + "/v1", ProviderType: "openai-compatible", TaskRole: "auto", RouteState: "healthy", CircuitState: "closed", SupportsTools: true, SupportsJSONMode: true, SupportsStreaming: true, MaxContext: 128000, ReliabilityScore: 100, CostWeight: 1, Enabled: true})
	_ = mem.UpsertRoute(scheduler.Route{ID: "r-b", Name: "B", ProviderKeyID: "k-b", ModelID: "model-b", UpstreamModel: "model-b", BaseURL: up.URL + "/v1", ProviderType: "openai-compatible", TaskRole: "auto", RouteState: "healthy", CircuitState: "closed", SupportsTools: true, SupportsJSONMode: true, SupportsStreaming: true, MaxContext: 128000, ReliabilityScore: 95, CostWeight: 1, Enabled: true})
	_ = mem.UpsertAlias(store.Alias{ID: "a-low", Alias: "lowend", TargetModels: []string{"model-a", "model-b"}})
	_ = mem.UpsertToken(store.ClientToken{ID: "t1", Name: "test", Token: "sk-portal-test", CreatedAt: "2026-01-01T00:00:00Z", Active: true})
	gw := New(mem, Config{MasterKey: keyBytes, Decrypt: func(e string) (string, error) { return crypto.Decrypt(keyBytes, e) }})

	// Put k-a into adaptive post-429 pacing so k-b should be preferred immediately.
	gw.keyPacer().RecordRateLimit("k-a", time.Now())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"lowend","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Answer from unpaced B") {
		t.Fatalf("expected unpaced model-b to be chosen ahead of paced model-a, got: %s", rec.Body.String())
	}
	handler.mu.Lock()
	aCalls := handler.calls["model-a"]
	bCalls := handler.calls["model-b"]
	handler.mu.Unlock()
	if aCalls != 0 || bCalls != 1 {
		t.Fatalf("calls: model-a=%d model-b=%d, want 0 and 1", aCalls, bCalls)
	}
}

func TestKeyPacerRaceSkipsPacedAndFallsBackToAggregator(t *testing.T) {
	handler := &swarmUpstreamHandler{
		calls: map[string]int{},
		perModel: map[string]string{
			"prop-a":    swarmChatResponse("Should be skipped", 50),
			"prop-b":    swarmChatResponse("Should be skipped", 50),
			"agg-model": swarmChatResponse("Aggregator fallback when racers paced", 100),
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
	// Pace k1 (shared by prop-a/prop-b) via adaptive 429; put agg-model on unpaced k2.
	keyBytes := gw.Cfg.MasterKey
	enc, _ := crypto.Encrypt(keyBytes, "agg-secret")
	_ = mem.UpsertKey(scheduler.ProviderKey{ID: "k2", Name: "Xing", ProviderType: "openai-compatible", EncryptedKey: enc, KeyMask: "x••y", KeyState: "healthy", BaseURL: up.URL + "/v1"})
	_ = mem.UpsertRoute(scheduler.Route{ID: "r-agg", Name: "Agg", ProviderKeyID: "k2", ModelID: "agg-model", UpstreamModel: "agg-model", BaseURL: up.URL + "/v1", ProviderType: "openai-compatible", TaskRole: "auto", RouteState: "healthy", CircuitState: "closed", SupportsTools: true, SupportsJSONMode: true, SupportsStreaming: true, MaxContext: 128000, ReliabilityScore: 100, CostWeight: 1, Enabled: true})

	gw.keyPacer().RecordRateLimit("k1", time.Now())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"race-lowend","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("x-gateway-race") != "fallback-aggregator" {
		t.Fatalf("x-gateway-race = %q, want 'fallback-aggregator'", rec.Header().Get("x-gateway-race"))
	}
	handler.mu.Lock()
	propCalls := handler.calls["prop-a"] + handler.calls["prop-b"]
	handler.mu.Unlock()
	if propCalls != 0 {
		t.Fatalf("paced racers must not be called, got %d calls", propCalls)
	}
}

func TestAdminKeyRPMLimitValidationAndOverview(t *testing.T) {
	gw, _ := swarmTestGateway(t, "http://example.invalid/v1")

	// Invalid negative rpmLimit -> 400.
	req := httptest.NewRequest(http.MethodPatch, "/api/gateway/keys/k1", strings.NewReader(`{"rpmLimit":-5}`))
	rec := httptest.NewRecorder()
	gw.handleKeyByID(rec, req)
	if rec.Code != 400 {
		t.Fatalf("negative rpmLimit status %d, want 400", rec.Code)
	}

	// Valid rpmLimit -> 200.
	req2 := httptest.NewRequest(http.MethodPatch, "/api/gateway/keys/k1", strings.NewReader(`{"rpmLimit":12}`))
	rec2 := httptest.NewRecorder()
	gw.handleKeyByID(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("valid rpmLimit status %d, want 200, body: %s", rec2.Code, rec2.Body.String())
	}
	var updated map[string]interface{}
	_ = json.Unmarshal(rec2.Body.Bytes(), &updated)
	if int(updated["rpmLimit"].(float64)) != 12 {
		t.Fatalf("rpmLimit = %v, want 12", updated["rpmLimit"])
	}

	// Overview exposes pacing snapshot for keys.
	ovReq := httptest.NewRequest(http.MethodGet, "/api/gateway/overview", nil)
	ovRec := httptest.NewRecorder()
	gw.handleOverview(ovRec, ovReq)
	if ovRec.Code != 200 || !strings.Contains(ovRec.Body.String(), `"pacing"`) {
		t.Fatalf("overview must include key pacing snapshot, status=%d", ovRec.Code)
	}
}
