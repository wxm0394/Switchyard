package gateway

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

// TestSwarmAggregatorTrueLiveStream proves the swarm aggregator stage flushes
// chunk 1 to the HTTP client BEFORE the aggregator finishes (gate-channel
// test), sets X-Gateway-TTFT-Ms, and records real TTFTMs on the aggregator
// audit row.
func TestSwarmAggregatorTrueLiveStream(t *testing.T) {
	gate := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		model, _ := req["model"].(string)
		if model == "prop-a" || model == "prop-b" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(swarmChatResponse("Proposal from "+model, 50)))
			return
		}
		// Aggregator: stream chunk 1 and block on gate until client receives it.
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"agg1\",\"choices\":[{\"delta\":{\"content\":\"live-agg-1\"}}]}\n\n"))
		flusher.Flush()
		select {
		case <-gate:
		case <-time.After(3 * time.Second):
			return
		}
		_, _ = w.Write([]byte("data: {\"id\":\"agg1\",\"choices\":[{\"delta\":{\"content\":\" live-agg-2\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"agg1\",\"choices\":[],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":20,\"total_tokens\":50}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
	}))
	defer up.Close()

	gw, mem := swarmTestGateway(t, up.URL+"/v1")
	srv := httptest.NewServer(http.HandlerFunc(gw.HandleChat))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"swarm","stream":true,"messages":[{"role":"user","content":"synthesize"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("client do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if resp.Header.Get("X-Gateway-TTFT-Ms") == "" {
		t.Fatalf("expected X-Gateway-TTFT-Ms header to be set")
	}

	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if strings.Contains(line, "live-agg-1") {
			close(gate)
			break
		}
		if err != nil {
			t.Fatalf("stream ended before receiving first live aggregator chunk: %v", err)
		}
	}
	rest, _ := io.ReadAll(reader)
	if !strings.Contains(string(rest), "live-agg-2") {
		t.Fatalf("expected second live chunk after gate release, got: %s", string(rest))
	}

	time.Sleep(30 * time.Millisecond)
	logs, _ := mem.ListAudit(10, 0)
	sawAggTTFT := false
	for _, l := range logs {
		if l.SelectedModelID == "agg-model" && l.TTFTMs != nil {
			sawAggTTFT = true
		}
	}
	if !sawAggTTFT {
		t.Fatalf("expected aggregator audit row to record non-nil TTFTMs, got %+v", logs)
	}
}

// TestSwarmFallbackAggregatorTrueLiveStream verifies that when 0 proposers
// succeed on a stream=true request, the fallback-aggregator streams live.
func TestSwarmFallbackAggregatorTrueLiveStream(t *testing.T) {
	gate := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		model, _ := req["model"].(string)
		if model != "agg-model" {
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"error":{"message":"proposer down"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"fb1\",\"choices\":[{\"delta\":{\"content\":\"fallback-live\"}}]}\n\n"))
		flusher.Flush()
		select {
		case <-gate:
		case <-time.After(3 * time.Second):
			return
		}
		_, _ = w.Write([]byte("data: {\"id\":\"fb1\",\"choices\":[{\"delta\":{\"content\":\"-done\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
	}))
	defer up.Close()

	gw, _ := swarmTestGateway(t, up.URL+"/v1")
	srv := httptest.NewServer(http.HandlerFunc(gw.HandleChat))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"swarm","stream":true,"messages":[{"role":"user","content":"help"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("client do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("x-gateway-swarm"); got != "fallback-aggregator" {
		t.Fatalf("x-gateway-swarm = %q, want fallback-aggregator", got)
	}
	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if strings.Contains(line, "fallback-live") {
			close(gate)
			break
		}
		if err != nil {
			t.Fatalf("fallback stream did not flush live: %v", err)
		}
	}
	rest, _ := io.ReadAll(reader)
	if !strings.Contains(string(rest), "-done") {
		t.Fatalf("expected second fallback chunk, got: %s", string(rest))
	}
}

// TestSwarmStreamAggregatorFailover verifies that when aggregator 1 fails
// before commit on a stream=true request, swarm cleanly fails over to
// aggregator 2 and streams its response live.
func TestSwarmStreamAggregatorFailover(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		model, _ := req["model"].(string)
		switch model {
		case "prop-a", "prop-b":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(swarmChatResponse("Proposal "+model, 40)))
		case "agg-bad":
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"error":{"message":"agg-bad failed"}}`))
		case "agg-good":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"ag2\",\"choices\":[{\"delta\":{\"content\":\"agg-good-streamed\"},\"finish_reason\":\"stop\"}]}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		}
	}))
	defer up.Close()

	gw, mem := swarmTestGateway(t, up.URL+"/v1")
	for _, m := range []string{"agg-bad", "agg-good"} {
		_ = mem.UpsertRoute(scheduler.Route{
			ID: "r-" + m, Name: m, ProviderKeyID: "k1",
			ModelID: m, DisplayName: m, BaseURL: up.URL + "/v1", ProviderType: "openai-compatible",
			UpstreamModel: m, TaskRole: "auto", RouteState: "healthy", CircuitState: "closed",
			SupportsTools: true, SupportsJSONMode: true, SupportsStreaming: true,
			MaxContext: 128000, ReliabilityScore: 100, CostWeight: 1, Enabled: true,
		})
	}
	_ = mem.UpsertAlias(store.Alias{
		ID: "a-swarm", Alias: "swarm",
		TargetModels:      []string{"prop-a", "prop-b"},
		Mode:              "swarm",
		AggregatorModels:  []string{"agg-bad", "agg-good"},
		SwarmMaxProposers: 5,
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swarm","stream":true,"messages":[{"role":"user","content":"go"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "agg-good-streamed") {
		t.Fatalf("expected failover to agg-good, got: %s", rec.Body.String())
	}
}

// TestSessionStickinessHeaderAndPacedDemotion verifies single-route session
// stickiness observability: turn 1 -> miss, turn 2 -> hit, and when the
// sticky key becomes paced, turn 3 -> demoted and routes to the unpaced route.
func TestSessionStickinessHeaderAndPacedDemotion(t *testing.T) {
	up1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(swarmChatResponse("from-route-1", 20)))
	}))
	defer up1.Close()
	up2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(swarmChatResponse("from-route-2", 20)))
	}))
	defer up2.Close()

	gw, mem := testGatewayTwoRoutes(t, up1.URL+"/v1", up2.URL+"/v1")
	// Give route 2 its own distinct key k2 so pacing k1 demotes only route 1.
	keys, _ := mem.ListKeys()
	k1 := keys[0]
	k2 := k1
	k2.ID = "k2"
	k2.Name = "Key 2"
	k2.BaseURL = up2.URL + "/v1"
	_ = mem.UpsertKey(k2)
	routes, _ := mem.ListRoutes()
	for _, rt := range routes {
		if rt.BaseURL == up2.URL+"/v1" {
			rt.ProviderKeyID = "k2"
			_ = mem.UpsertRoute(rt)
		}
	}

	makeReq := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"coder","stream":false,"messages":[{"role":"user","content":"hello"}]}`))
		req.Header.Set("Authorization", "Bearer sk-portal-test")
		req.Header.Set("X-Session-Id", "sticky-sess-1")
		rec := httptest.NewRecorder()
		gw.HandleChat(rec, req)
		return rec
	}

	// Turn 1: no prior affinity -> miss.
	r1 := makeReq()
	if r1.Code != 200 || r1.Header().Get("x-gateway-session-sticky") != "miss" {
		t.Fatalf("turn 1: code=%d sticky=%q", r1.Code, r1.Header().Get("x-gateway-session-sticky"))
	}
	// Turn 2: sticks to turn 1's route -> hit.
	r2 := makeReq()
	if r2.Code != 200 || r2.Header().Get("x-gateway-session-sticky") != "hit" {
		t.Fatalf("turn 2: code=%d sticky=%q", r2.Code, r2.Header().Get("x-gateway-session-sticky"))
	}

	// Pace whichever key was pinned by turn 1/2.
	_, pinnedKeyID, ok, _ := mem.GetAffinity("sticky-sess-1")
	if !ok {
		t.Fatalf("expected affinity to be stored for sticky-sess-1")
	}
	gw.keyPacer().RecordRateLimit(pinnedKeyID, time.Now())

	// Turn 3: sticky key is paced -> demoted to unpaced healthy route.
	r3 := makeReq()
	if r3.Code != 200 || r3.Header().Get("x-gateway-session-sticky") != "demoted" {
		t.Fatalf("turn 3: code=%d sticky=%q", r3.Code, r3.Header().Get("x-gateway-session-sticky"))
	}
}

// TestRaceSessionStickiness verifies staggered-hedge race mode persists
// affinity for the winning route on turn 1 and hits it first on turn 2.
func TestRaceSessionStickiness(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		model, _ := req["model"].(string)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(swarmChatResponse("winner "+model, 30)))
	}))
	defer up.Close()

	gw, mem := swarmTestGateway(t, up.URL+"/v1")
	_ = mem.UpsertAlias(store.Alias{
		ID: "a-race", Alias: "race-sticky",
		TargetModels:      []string{"prop-a", "prop-b"},
		Mode:              "race",
		SwarmMaxProposers: 2,
		RaceHedgeDelayMs:  500,
	})

	send := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"race-sticky","stream":false,"messages":[{"role":"user","content":"fast"}]}`))
		req.Header.Set("Authorization", "Bearer sk-portal-test")
		req.Header.Set("X-Session-Id", "race-sess-42")
		rec := httptest.NewRecorder()
		gw.HandleChat(rec, req)
		return rec
	}

	r1 := send()
	if r1.Code != 200 || r1.Header().Get("x-gateway-session-sticky") != "miss" {
		t.Fatalf("race turn 1: code=%d sticky=%q", r1.Code, r1.Header().Get("x-gateway-session-sticky"))
	}
	w1 := r1.Header().Get("x-gateway-race-winner")

	r2 := send()
	if r2.Code != 200 || r2.Header().Get("x-gateway-session-sticky") != "hit" {
		t.Fatalf("race turn 2: code=%d sticky=%q", r2.Code, r2.Header().Get("x-gateway-session-sticky"))
	}
	if w2 := r2.Header().Get("x-gateway-race-winner"); w2 != w1 {
		t.Fatalf("race turn 2 winner = %q, want sticky %q", w2, w1)
	}
}

// TestSwarmAggregatorSessionStickiness verifies swarm mode remembers the
// winning aggregator for a session and reuses it on turn 2.
func TestSwarmAggregatorSessionStickiness(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		model, _ := req["model"].(string)
		if model == "prop-a" || model == "prop-b" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(swarmChatResponse("Proposal "+model, 30)))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"a\",\"choices\":[{\"delta\":{\"content\":\"agg-from-" + model + "\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer up.Close()

	gw, mem := swarmTestGateway(t, up.URL+"/v1")
	_ = mem.UpsertRoute(scheduler.Route{
		ID: "r-agg-2", Name: "Aggregator 2", ProviderKeyID: "k1",
		ModelID: "agg-2", DisplayName: "agg-2", BaseURL: up.URL + "/v1", ProviderType: "openai-compatible",
		UpstreamModel: "agg-2", TaskRole: "auto", RouteState: "healthy", CircuitState: "closed",
		SupportsTools: true, SupportsJSONMode: true, SupportsStreaming: true,
		MaxContext: 128000, ReliabilityScore: 100, CostWeight: 1, Enabled: true,
	})
	_ = mem.UpsertAlias(store.Alias{
		ID: "a-swarm", Alias: "swarm",
		TargetModels:      []string{"prop-a", "prop-b"},
		Mode:              "swarm",
		AggregatorModels:  []string{"agg-model", "agg-2"},
		SwarmMaxProposers: 5,
	})
	// Pre-seed aggregator affinity to agg-2 (second in config order).
	_ = mem.SetAffinity("swarm-sess-9:agg", "r-agg-2", "k1", 1800)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swarm","stream":true,"messages":[{"role":"user","content":"continue"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	req.Header.Set("X-Session-Id", "swarm-sess-9")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("x-gateway-session-sticky"); got != "hit" {
		t.Fatalf("x-gateway-session-sticky = %q, want hit", got)
	}
	if !strings.Contains(rec.Body.String(), "agg-from-agg-2") {
		t.Fatalf("expected sticky aggregator agg-2 to be selected first, got: %s", rec.Body.String())
	}
}
