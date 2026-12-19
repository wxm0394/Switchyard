package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/wxm0394/Switchyard/internal/crypto"
	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

func TestByteBudgets_ReadEncodeAndTruncateUTF8(t *testing.T) {
	// 1. readBounded exact boundary vs +1 overflow
	data, err := readBounded(strings.NewReader("123456789"), 9, "test-record")
	if err != nil || len(data) != 9 {
		t.Fatalf("expected 9 bytes ok, got len=%d err=%v", len(data), err)
	}
	_, err = readBounded(strings.NewReader("1234567890"), 9, "test-record")
	if !isByteBudgetError(err) {
		t.Fatalf("expected byteBudgetError on 10>9 bytes, got %v", err)
	}

	// 2. encodeJSONBounded enforces cap while encoding
	small, err := encodeJSONBounded(map[string]string{"a": "ok"}, 64, "json")
	if err != nil || string(small) != `{"a":"ok"}` {
		t.Fatalf("encodeJSONBounded small failed: %q err=%v", string(small), err)
	}
	_, err = encodeJSONBounded(map[string]string{"big": strings.Repeat("x", 100)}, 32, "json")
	if !isByteBudgetError(err) {
		t.Fatalf("expected byteBudgetError on oversized JSON encode, got %v", err)
	}

	// 3. truncateUTF8WithHint preserves UTF-8 boundaries with Chinese text
	zh := strings.Repeat("很长的中文字符串。", 20)
	out := truncateUTF8WithHint(zh, 32, "…[truncated]")
	if len(out) > 32 || !utf8.ValidString(out) || !strings.HasSuffix(out, "…[truncated]") {
		t.Fatalf("invalid UTF-8 truncation: len=%d valid=%v out=%q", len(out), utf8.ValidString(out), out)
	}
}

func TestHandleChat_RejectsOversizedBodyWith413(t *testing.T) {
	t.Setenv("SWITCHYARD_MAX_CHAT_BODY_BYTES", "128")
	gw, _ := testGateway(t, "http://127.0.0.1:1/v1")

	oversized := `{"model":"coder","messages":[{"role":"user","content":"` + strings.Repeat("a", 200) + `"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(oversized))
	req.Header.Set("Authorization", "Bearer sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 Payload Too Large, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "payload_too_large") {
		t.Fatalf("expected payload_too_large error code, got %s", rec.Body.String())
	}
}

func TestDeterministicCache_ChatHitMissBypassAndAdminStats(t *testing.T) {
	masterKey := bytes.Repeat([]byte{0x42}, 32)
	dbPath := filepath.Join(t.TempDir(), "cache_test.db")
	st, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}

	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"id": "chatcmpl-cache", "object": "chat.completion", "model": "mock-model",
			"choices": []map[string]interface{}{
				{"index": 0, "message": map[string]interface{}{"role": "assistant", "content": "answer"}, "finish_reason": "stop"},
			},
			"usage": map[string]interface{}{"prompt_tokens": 10, "completion_tokens": int(n), "total_tokens": 10 + int(n)},
		})
	}))
	defer upstream.Close()

	enc, _ := crypto.Encrypt(masterKey, "sk-cache-upstream")
	_ = st.UpsertKey(scheduler.ProviderKey{
		ID: "k1", Name: "Mock", ProviderType: "openai-compatible",
		EncryptedKey: enc, KeyMask: "sk-c••••am", KeyState: "healthy", BaseURL: upstream.URL + "/v1",
	})
	_ = st.UpsertRoute(scheduler.Route{
		ID: "r1", Name: "mock-route", ProviderKeyID: "k1", ModelID: "mock-model",
		ProviderType: "openai-compatible", UpstreamModel: "mock-model", BaseURL: upstream.URL + "/v1",
		RouteState: "healthy", CircuitState: "closed", Enabled: true, MaxContext: 128000,
	})
	_ = st.UpsertToken(store.ClientToken{
		ID: "tok-1", Name: "client", Token: "sk-portal-cache-test-1234", Active: true,
	})

	gw := New(st, Config{
		MasterKey: masterKey,
		Decrypt:   func(s string) (string, error) { return crypto.Decrypt(masterKey, s) },
	})
	gw.respCache().Clear()

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", gw.HandleChat)
	gw.RegisterAdmin(mux, AdminGuardConfig{AllowNoAuth: true})

	callChat := func(headers map[string]string) *httptest.ResponseRecorder {
		body := `{"model":"mock-model","temperature":0,"messages":[{"role":"user","content":"2+2=?"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-portal-cache-test-1234")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. First call with X-Switchyard-Cache-TTL: 60 -> MISS, hits upstream once.
	r1 := callChat(map[string]string{"X-Switchyard-Cache-TTL": "60"})
	if r1.Code != http.StatusOK || r1.Header().Get("X-Switchyard-Cache") != "MISS" {
		t.Fatalf("expected 200 MISS, got code=%d hdr=%q body=%s", r1.Code, r1.Header().Get("X-Switchyard-Cache"), r1.Body.String())
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("expected 1 upstream call, got %d", upstreamCalls.Load())
	}

	// 2. Identical second call -> HIT, 0 additional upstream calls!
	r2 := callChat(map[string]string{"X-Switchyard-Cache-TTL": "60"})
	if r2.Code != http.StatusOK || r2.Header().Get("X-Switchyard-Cache") != "HIT" {
		t.Fatalf("expected 200 HIT, got code=%d hdr=%q", r2.Code, r2.Header().Get("X-Switchyard-Cache"))
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("expected upstreamCalls to stay 1 on cache HIT, got %d", upstreamCalls.Load())
	}

	// 3. Bypass via X-Switchyard-Cache: off -> calls upstream again.
	r3 := callChat(map[string]string{"X-Switchyard-Cache": "off"})
	if r3.Code != http.StatusOK || upstreamCalls.Load() != 2 {
		t.Fatalf("expected bypass to call upstream (calls=%d)", upstreamCalls.Load())
	}

	// 4. Admin GET /api/gateway/cache & DELETE /api/gateway/cache
	statRec := httptest.NewRecorder()
	mux.ServeHTTP(statRec, httptest.NewRequest(http.MethodGet, "/api/gateway/cache", nil))
	if statRec.Code != http.StatusOK || !strings.Contains(statRec.Body.String(), `"entries":1`) {
		t.Fatalf("GET /api/gateway/cache unexpected: %d %s", statRec.Code, statRec.Body.String())
	}
	delRec := httptest.NewRecorder()
	mux.ServeHTTP(delRec, httptest.NewRequest(http.MethodDelete, "/api/gateway/cache", nil))
	if delRec.Code != http.StatusOK || !strings.Contains(delRec.Body.String(), `"cleared":1`) {
		t.Fatalf("DELETE /api/gateway/cache unexpected: %d %s", delRec.Code, delRec.Body.String())
	}

	// 5. LRU eviction & TTL expiration on standalone responseCache
	rc := newResponseCache(2, 1024)
	rc.Set("k1", 200, "m", []byte("aaaa"), time.Minute)
	rc.Set("k2", 200, "m", []byte("bbbb"), time.Minute)
	rc.Set("k3", 200, "m", []byte("cccc"), time.Minute)
	if _, ok := rc.Get("k1"); ok {
		t.Fatalf("expected k1 to be evicted by LRU")
	}
	rc.Set("short", 200, "m", []byte("x"), 20*time.Millisecond)
	time.Sleep(40 * time.Millisecond)
	if _, ok := rc.Get("short"); ok {
		t.Fatalf("expected short TTL entry to expire")
	}
}
