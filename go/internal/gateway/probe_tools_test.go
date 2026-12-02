package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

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
