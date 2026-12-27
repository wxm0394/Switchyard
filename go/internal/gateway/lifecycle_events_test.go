package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
)

func TestClassifyProbeFailureAndInferProviderSlug(t *testing.T) {
	if ev, ok := ClassifyProbeFailure(402, "insufficient_quota", false); !ok || ev != "exhausted" {
		t.Fatalf("expected exhausted for 402, got %q %v", ev, ok)
	}
	if ev, ok := ClassifyProbeFailure(404, "model_not_found", false); !ok || ev != "provider_withdrawn" {
		t.Fatalf("expected provider_withdrawn for 404, got %q %v", ev, ok)
	}
	if ev, ok := ClassifyProbeFailure(200, "wrong model identity", true); !ok || ev != "identity_mismatch" {
		t.Fatalf("expected identity_mismatch, got %q %v", ev, ok)
	}
	if ev, ok := ClassifyProbeFailure(429, "rate limit", false); !ok || ev != "rate_limited" {
		t.Fatalf("expected rate_limited for 429, got %q %v", ev, ok)
	}

	if slug := InferProviderSlug(scheduler.Route{BaseURL: "https://api-inference.modelscope.cn/v1"}); slug != "modelscope" {
		t.Fatalf("expected modelscope, got %q", slug)
	}
	if slug := InferProviderSlug(scheduler.Route{BaseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1"}); slug != "aliyun_qwen" {
		t.Fatalf("expected aliyun_qwen, got %q", slug)
	}
	if slug := InferProviderSlug(scheduler.Route{BaseURL: "https://openrouter.ai/api/v1"}); slug != "openrouter" {
		t.Fatalf("expected openrouter, got %q", slug)
	}
}

func TestLifecycleEvents_WebhookJSONLSecretScrubbingAndReplay(t *testing.T) {
	var mu sync.Mutex
	var received []OfferLifecycleEvent
	var authHeader string

	woolWebhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authHeader = r.Header.Get("Authorization")
		var ev OfferLifecycleEvent
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		received = append(received, ev)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer woolWebhook.Close()

	jsonlPath := filepath.Join(t.TempDir(), "lifecycle.jsonl")
	gw := newOffersPlanTestGateway(t)
	gw.lifecycleSink = &LifecycleEventSink{
		events:       make([]OfferLifecycleEvent, 0, 8),
		jsonlPath:    jsonlPath,
		webhookURL:   woolWebhook.URL,
		webhookToken: "test-webhook-secret",
		httpClient:   woolWebhook.Client(),
	}

	// 1. Replay historical GLM-5.2@ModelScope withdrawal via EmitRouteProbeFailure
	// Include a fake API key in error message to verify redaction before emit
	res1, emitted := gw.EmitRouteProbeFailure(
		context.Background(),
		scheduler.Route{
			ModelID:       "modelscope/GLM-5.2",
			UpstreamModel: "GLM-5.2",
			BaseURL:       "https://api-inference.modelscope.cn/v1",
		},
		http.StatusNotFound,
		"model GLM-5.2 withdrawn (key sk-proj-1234567890abcdefghijklmnop)",
		false,
	)
	if !emitted || !res1.Recorded || !res1.WebhookDelivered || !res1.JSONLWritten {
		t.Fatalf("unexpected delivery result: %+v emitted=%v", res1, emitted)
	}
	if strings.Contains(res1.Event.Reason, "sk-proj-1234567890") {
		t.Fatalf("expected API key in reason to be redacted, got %q", res1.Event.Reason)
	}

	// 2. Replay historical qwen4-max identity_mismatch via POST /api/gateway/offers/lifecycle-events
	mux := http.NewServeMux()
	gw.RegisterAdmin(mux, AdminGuardConfig{AllowNoAuth: true})

	body, _ := json.Marshal(OfferLifecycleEvent{
		ProviderID: "aliyun_qwen",
		ModelID:    "qwen4-max",
		Event:      "identity_mismatch",
		HTTPStatus: 200,
		Reason:     "Model identity probe mismatch / discontinued free tier",
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/gateway/offers/lifecycle-events", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Verify GET /api/gateway/offers/lifecycle-events returns both events
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/gateway/offers/lifecycle-events", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET expected 200, got %d", getRec.Code)
	}
	var listResp struct {
		Count  int                   `json:"count"`
		Events []OfferLifecycleEvent `json:"events"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if listResp.Count != 2 {
		t.Fatalf("expected 2 recorded events, got %d", listResp.Count)
	}

	// 4. Verify webhook received both events with Bearer auth (wait for async delivery)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		count := len(received)
		mu.Unlock()
		if count >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	mu.Lock()
	if len(received) != 2 || authHeader != "Bearer test-webhook-secret" {
		t.Fatalf("webhook mismatch: count=%d auth=%q", len(received), authHeader)
	}
	mu.Unlock()

	// 5. Verify JSONL file has 2 lines and no leaked key
	rawJSONL, err := os.ReadFile(jsonlPath)
	if err != nil {
		t.Fatalf("read jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawJSONL)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 JSONL lines, got %d", len(lines))
	}
	if strings.Contains(string(rawJSONL), "sk-proj-1234567890") {
		t.Fatalf("secret leaked into JSONL")
	}
}
