package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxm0394/Switchyard/internal/crypto"
	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

func TestVerifyModelToolsValidationAndSSRF(t *testing.T) {
	gw := New(store.NewMemStore(), Config{})

	// Missing baseUrl/modelId -> 400
	req := httptest.NewRequest(http.MethodPost, "/api/gateway/verify-model-tools", strings.NewReader(`{"modelId":"x"}`))
	rec := httptest.NewRecorder()
	gw.handleVerifyModelTools(rec, req)
	if rec.Code != 400 {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}

	// SSRF guard blocks loopback by default
	req2 := httptest.NewRequest(http.MethodPost, "/api/gateway/verify-model-tools", strings.NewReader(`{"baseUrl":"http://127.0.0.1:9999/v1","modelId":"gpt-4o"}`))
	rec2 := httptest.NewRecorder()
	gw.handleVerifyModelTools(rec2, req2)
	if rec2.Code != 400 {
		t.Fatalf("expected 400 SSRF block, got %d: %s", rec2.Code, rec2.Body.String())
	}
}

func TestVerifyModelToolsRetryAndRoundtrip(t *testing.T) {
	prev := allowLoopbackProbeForTest
	allowLoopbackProbeForTest = true
	defer func() { allowLoopbackProbeForTest = prev }()

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			// First prompt: model replies with plain text instead of tool_calls -> triggers retry
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Beijing is sunny"}}]}`))
		case 2:
			// Second prompt (stricter): model calls get_weather
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"北京\"}"}}]}}]}`))
		default:
			// Roundtrip: model consumes tool message and returns final answer
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"北京今天晴，26度。"}}]}`))
		}
	}))
	defer srv.Close()

	gw := New(store.NewMemStore(), Config{})
	body := `{"baseUrl":"` + srv.URL + `/v1","apiKey":"sk-test","modelId":"test-model"}`
	req := httptest.NewRequest(http.MethodPost, "/api/gateway/verify-model-tools", strings.NewReader(body))
	rec := httptest.NewRecorder()
	gw.handleVerifyModelTools(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var res map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res["supported"] != true || res["roundtripVerified"] != true {
		t.Fatalf("expected supported & roundtripVerified true, got %v", res)
	}
	if atomic.LoadInt32(&calls) != 3 {
		t.Fatalf("expected 3 upstream calls (1st fail + retry + roundtrip), got %d", calls)
	}
}

func TestCatalogWatchRunDiffsModels(t *testing.T) {
	prev := allowLoopbackProbeForTest
	allowLoopbackProbeForTest = true
	defer func() { allowLoopbackProbeForTest = prev }()

	var runNum int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if atomic.LoadInt32(&runNum) == 1 {
			_, _ = w.Write([]byte(`{"data":[{"id":"model-a"},{"id":"model-b:free"}]}`))
		} else {
			_, _ = w.Write([]byte(`{"data":[{"id":"model-b:free"},{"id":"model-c:free"}]}`))
		}
	}))
	defer srv.Close()

	mem := store.NewMemStore()
	keyBytes := make([]byte, 32)
	enc, _ := crypto.Encrypt(keyBytes, "sk-upstream")
	_ = mem.UpsertKey(scheduler.ProviderKey{
		ID:           "k1",
		Name:         "TestProvider",
		ProviderType: "openai-compatible",
		EncryptedKey: enc,
		KeyMask:      "sk-u...eam",
		KeyState:     "healthy",
		BaseURL:      srv.URL + "/v1",
	})
	_ = mem.UpsertRoute(scheduler.Route{
		ID:            "r1",
		Name:          "r1",
		ProviderKeyID: "k1",
		ModelID:       "model-a",
		UpstreamModel: "model-a",
		BaseURL:       srv.URL + "/v1",
		Enabled:       true,
	})

	gw := New(mem, Config{
		MasterKey: keyBytes,
		Decrypt:   func(e string) (string, error) { return crypto.Decrypt(keyBytes, e) },
	})

	// Run 1
	atomic.StoreInt32(&runNum, 1)
	rec1 := httptest.NewRecorder()
	gw.handleCatalogWatchRun(rec1, httptest.NewRequest(http.MethodPost, "/api/gateway/catalog-watch/run", nil))
	if rec1.Code != 200 {
		t.Fatalf("run 1 status %d: %s", rec1.Code, rec1.Body.String())
	}
	var st1 CatalogWatchState
	if err := json.Unmarshal(rec1.Body.Bytes(), &st1); err != nil {
		t.Fatal(err)
	}
	if st1.TotalModelsDiscovered != 2 || len(st1.Changes) != 0 {
		t.Fatalf("unexpected run 1 state: %+v", st1)
	}

	// Run 2: model-a removed, model-c:free added
	atomic.StoreInt32(&runNum, 2)
	rec2 := httptest.NewRecorder()
	gw.handleCatalogWatchRun(rec2, httptest.NewRequest(http.MethodPost, "/api/gateway/catalog-watch/run", nil))
	if rec2.Code != 200 {
		t.Fatalf("run 2 status %d: %s", rec2.Code, rec2.Body.String())
	}
	var st2 CatalogWatchState
	if err := json.Unmarshal(rec2.Body.Bytes(), &st2); err != nil {
		t.Fatal(err)
	}
	if len(st2.Changes) != 1 || len(st2.Changes[0].AddedModels) != 1 || st2.Changes[0].AddedModels[0] != "model-c:free" {
		t.Fatalf("expected added model-c:free in changes, got %+v", st2.Changes)
	}
	if len(st2.Changes[0].RemovedModels) != 1 || st2.Changes[0].RemovedModels[0] != "model-a" {
		t.Fatalf("expected removed model-a in changes, got %+v", st2.Changes)
	}
	// Verify routes were NOT mutated
	routes, _ := mem.ListRoutes()
	if len(routes) != 1 || routes[0].ModelID != "model-a" {
		t.Fatalf("catalog watch must never mutate routes: %+v", routes)
	}
}

func TestOnboardBatchImportAndHotSwap(t *testing.T) {
	prev := allowLoopbackProbeForTest
	allowLoopbackProbeForTest = true
	defer func() { allowLoopbackProbeForTest = prev }()

	mem := store.NewMemStore()
	keyBytes := make([]byte, 32)
	for i := range keyBytes {
		keyBytes[i] = byte(i + 1)
	}
	gw := New(mem, Config{
		MasterKey: keyBytes,
		Decrypt:   func(e string) (string, error) { return crypto.Decrypt(keyBytes, e) },
	})

	// 1. Batch onboard with model metadata inference + alias attach
	body := `{"providerName":"GroqTest","baseUrl":"http://127.0.0.1:8888/v1","apiKey":"gsk_1234567890","models":[{"id":"qwen/qwen2.5-coder-32b"},{"id":"gemini-2.5-flash"}],"attachAlias":"coder","prependToAlias":true}`
	req := httptest.NewRequest(http.MethodPost, "/api/gateway/onboard", strings.NewReader(body))
	rec := httptest.NewRecorder()
	gw.handleOnboard(rec, req)
	if rec.Code != 201 {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	routes, _ := mem.ListRoutes()
	if len(routes) != 2 {
		t.Fatalf("expected 2 imported routes, got %d", len(routes))
	}
	al, _ := mem.GetAlias("coder")
	if al == nil || len(al.TargetModels) != 2 {
		t.Fatalf("expected coder alias with 2 models, got %+v", al)
	}

	// 2. Hot-swap route
	hsBody := `{"hotSwapRouteId":"` + routes[0].ID + `","baseUrl":"http://127.0.0.1:9999/v1","apiKey":"gsk_newkey9999"}`
	req2 := httptest.NewRequest(http.MethodPost, "/api/gateway/onboard", strings.NewReader(hsBody))
	rec2 := httptest.NewRecorder()
	gw.handleOnboard(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("expected 200 hot-swap, got %d: %s", rec2.Code, rec2.Body.String())
	}
}

func TestRouteVerifyToolsAndClearLogsAndDiagnostics(t *testing.T) {
	prev := allowLoopbackProbeForTest
	allowLoopbackProbeForTest = true
	defer func() { allowLoopbackProbeForTest = prev }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"北京\"}"}}]}}]}`))
	}))
	defer srv.Close()

	mem := store.NewMemStore()
	keyBytes := make([]byte, 32)
	for i := range keyBytes {
		keyBytes[i] = byte(i + 3)
	}
	enc, _ := crypto.Encrypt(keyBytes, "sk-test")
	_ = mem.UpsertKey(scheduler.ProviderKey{ID: "k1", Name: "K1", EncryptedKey: enc, KeyState: "healthy", BaseURL: srv.URL + "/v1"})
	_ = mem.UpsertKey(scheduler.ProviderKey{ID: "k-orphan", Name: "OrphanKey", KeyState: "healthy"})
	_ = mem.UpsertRoute(scheduler.Route{ID: "r1", ProviderKeyID: "k1", ModelID: "m1", UpstreamModel: "m1", BaseURL: srv.URL + "/v1", SupportsTools: false, Enabled: true})
	_ = mem.UpsertRoute(scheduler.Route{ID: "r-orphan", ProviderKeyID: "missing-key", ModelID: "m2", Enabled: true})
	_ = mem.AddAudit(store.AuditRow{RequestID: "req1", Timestamp: time.Now().UTC().Format(time.RFC3339)})

	gw := New(mem, Config{
		MasterKey: keyBytes,
		Decrypt:   func(e string) (string, error) { return crypto.Decrypt(keyBytes, e) },
	})

	// 1. POST /api/gateway/routes/r1/verify-tools sets SupportsTools = true
	reqVT := httptest.NewRequest(http.MethodPost, "/api/gateway/routes/r1/verify-tools", nil)
	recVT := httptest.NewRecorder()
	gw.handleRouteByID(recVT, reqVT)
	if recVT.Code != 200 {
		t.Fatalf("route verify-tools status %d: %s", recVT.Code, recVT.Body.String())
	}
	routes, _ := mem.ListRoutes()
	for _, rt := range routes {
		if rt.ID == "r1" && !rt.SupportsTools {
			t.Fatal("expected r1 SupportsTools to be updated to true")
		}
	}

	// 2. GET /api/gateway/diagnostics finds orphaned route & orphaned key
	diag := gw.computeDiagnostics()
	if len(diag["orphanedRoutes"].([]map[string]interface{})) != 1 || len(diag["orphanedKeys"].([]map[string]interface{})) != 1 {
		t.Fatalf("unexpected diagnostics: %+v", diag)
	}

	// 3. DELETE /api/gateway/logs clears audit logs
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/gateway/logs", nil)
	recDel := httptest.NewRecorder()
	gw.handleLogs(recDel, reqDel)
	if recDel.Code != 200 {
		t.Fatalf("delete logs status %d: %s", recDel.Code, recDel.Body.String())
	}
	logs, _ := mem.ListAudit(10, 0)
	if len(logs) != 0 {
		t.Fatalf("expected 0 logs after clear, got %d", len(logs))
	}
}

func TestCooldownEarlyRecoveryAndHeaderQuotaForecast(t *testing.T) {
	prev := allowLoopbackProbeForTest
	allowLoopbackProbeForTest = true
	defer func() { allowLoopbackProbeForTest = prev }()

	// The probe must be a minimal chat completion, not GET /models.
	var probeReq struct {
		Model     string `json:"model"`
		Stream    bool   `json:"stream"`
		MaxTokens int    `json:"max_tokens"`
		Messages  []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Ratelimit-Limit-Requests", "1000")
		w.Header().Set("X-Ratelimit-Remaining-Requests", "50")
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/chat/completions" && r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &probeReq)
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
	}))
	defer srv.Close()

	mem := store.NewMemStore()
	now := time.Now().UTC()
	// Cooldown with 3 minutes remaining (< 50% of 15m default bench, > 60s min remaining)
	until := now.Add(3 * time.Minute).Format(time.RFC3339)
	_ = mem.UpsertKey(scheduler.ProviderKey{
		ID: "k-cool", Name: "CooledProvider", ProviderType: "openai-compatible",
		KeyState: "cooldown", CooldownUntil: until, BaseURL: srv.URL + "/v1",
	})
	_ = mem.UpsertRoute(scheduler.Route{
		ID: "r-cool", ProviderKeyID: "k-cool", ModelID: "test-model", UpstreamModel: "test-model",
		BaseURL: srv.URL + "/v1", Enabled: true, RouteState: "cooldown", CircuitState: "open",
	})
	for i := 0; i < 5; i++ {
		_ = mem.AddAudit(store.AuditRow{
			RequestID:             "r" + string(rune('a'+i)),
			Timestamp:             now.Add(-1 * time.Minute).Format(time.RFC3339),
			SelectedProviderKeyID: "k-cool",
			BilledTokens:          200,
		})
	}

	gw := New(mem, Config{})
	results := gw.ProbeBenchedCooldowns(httptest.NewRequest(http.MethodPost, "/", nil).Context(), now, false)
	if len(results) != 1 || !results[0].Recovered {
		t.Fatalf("expected early recovery for k-cool, got %+v", results)
	}
	if probeReq.Model != "test-model" || probeReq.Stream || probeReq.MaxTokens != 20 ||
		len(probeReq.Messages) != 1 || probeReq.Messages[0].Role != "user" ||
		probeReq.Messages[0].Content != "Reply with exactly: ok" {
		t.Fatalf("unexpected probe request: %+v", probeReq)
	}
	keys, _ := mem.ListKeys()
	if keys[0].KeyState != "healthy" {
		t.Fatalf("expected key state healed to healthy, got %s", keys[0].KeyState)
	}
	routes, _ := mem.ListRoutes()
	if routes[0].RouteState != "healthy" || routes[0].CircuitState != "closed" {
		t.Fatalf("expected route healed (healthy/closed), got %s/%s", routes[0].RouteState, routes[0].CircuitState)
	}

	forecasts := gw.ComputeQuotaForecasts(now)
	if len(forecasts) != 1 || forecasts[0].Source != "header" || !forecasts[0].LowBalance || forecasts[0].EstimatedExhaustionAt == "" {
		t.Fatalf("unexpected quota forecast: %+v", forecasts)
	}
}
