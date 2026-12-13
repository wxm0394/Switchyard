package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
	"github.com/wxm0394/Switchyard/internal/upstream"
)

func TestAnthropicThinkingBudgetMappingAndGeminiTranslation(t *testing.T) {
	cases := []struct {
		name           string
		thinking       *anthropicThinkingConfig
		wantEffort     string
		wantGemBudget  int
		expectGemField bool
	}{
		{
			name:           "disabled",
			thinking:       &anthropicThinkingConfig{Type: "disabled"},
			wantEffort:     "none",
			wantGemBudget:  0,
			expectGemField: true,
		},
		{
			name:           "low_budget",
			thinking:       &anthropicThinkingConfig{Type: "enabled", BudgetTokens: 1500},
			wantEffort:     "low",
			wantGemBudget:  1500,
			expectGemField: true,
		},
		{
			name:           "medium_budget",
			thinking:       &anthropicThinkingConfig{Type: "enabled", BudgetTokens: 4096},
			wantEffort:     "medium",
			wantGemBudget:  4096,
			expectGemField: true,
		},
		{
			name:           "high_budget",
			thinking:       &anthropicThinkingConfig{Type: "enabled", BudgetTokens: 16000},
			wantEffort:     "high",
			wantGemBudget:  16000,
			expectGemField: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &anthropicRequest{
				Model:     "claude-sonnet-4",
				MaxTokens: 2048,
				Thinking:  tc.thinking,
				Messages:  []anthropicMessage{{Role: "user", Content: json.RawMessage(`"hello"`)}},
			}
			raw, body, _, err := translateAnthropicRequest(req)
			if err != nil {
				t.Fatalf("translateAnthropicRequest: %v", err)
			}
			if got := stringVal(raw["reasoning_effort"]); got != tc.wantEffort {
				t.Fatalf("reasoning_effort = %q, want %q", got, tc.wantEffort)
			}
			gemBytes, err := openAIToGeminiRequest(body)
			if err != nil {
				t.Fatalf("openAIToGeminiRequest: %v", err)
			}
			var gem map[string]interface{}
			_ = json.Unmarshal(gemBytes, &gem)
			genCfg, _ := gem["generationConfig"].(map[string]interface{})
			tcMap, _ := genCfg["thinkingConfig"].(map[string]interface{})
			if tc.expectGemField {
				if tcMap == nil {
					t.Fatalf("expected thinkingConfig in Gemini generationConfig, got %v", gem)
				}
				if gotBudget := int(tcMap["thinkingBudget"].(float64)); gotBudget != tc.wantGemBudget {
					t.Fatalf("Gemini thinkingBudget = %d, want %d", gotBudget, tc.wantGemBudget)
				}
			}
		})
	}
}

func TestAliasDefaultReasoningEffortAndClientOverride(t *testing.T) {
	var seenBodies []map[string]interface{}
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]interface{}
		_ = json.Unmarshal(b, &m)
		seenBodies = append(seenBodies, m)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`))
	}))
	defer upstreamSrv.Close()

	dbPath := filepath.Join(t.TempDir(), "effort.db")
	st, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	_ = st.UpsertToken(store.ClientToken{ID: "tok-1", Name: "dev", Token: "sk-portal-effort", Active: true})
	_ = st.UpsertKey(scheduler.ProviderKey{
		ID: "k1", Name: "up", ProviderType: "openai-compatible",
		EncryptedKey: "enc:k1", KeyMask: "k1", KeyState: "healthy",
	})
	_ = st.UpsertRoute(scheduler.Route{
		ID: "r1", Name: "coder-model", ProviderKeyID: "k1", ModelID: "coder-model",
		DisplayName: "Coder Model", BaseURL: upstreamSrv.URL, ProviderType: "openai-compatible",
		UpstreamModel: "coder-model", TaskRole: "reasoning", RouteState: "healthy",
		CircuitState: "closed", SupportsTools: true, SupportsStreaming: true, Enabled: true, MaxContext: 128000,
	})
	if err := st.UpsertAlias(store.Alias{
		ID: "alias-coder", Alias: "coder", TargetModels: []string{"coder-model"},
		Mode: "single", ReasoningEffort: "low",
	}); err != nil {
		t.Fatalf("UpsertAlias: %v", err)
	}

	// Verify SQLite round-trip
	gotAlias, err := st.GetAlias("coder")
	if err != nil || gotAlias == nil || gotAlias.ReasoningEffort != "low" {
		t.Fatalf("expected persisted ReasoningEffort=low, got %+v err=%v", gotAlias, err)
	}

	gw := New(st, Config{
		Decrypt: func(enc string) (string, error) { return strings.TrimPrefix(enc, "enc:"), nil },
	})

	// 1) Client omits reasoning_effort -> alias default "low" injected
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(`{
		"model": "coder",
		"messages": [{"role": "user", "content": "check port 8080"}]
	}`)))
	req1.Header.Set("Authorization", "Bearer sk-portal-effort")
	req1.Header.Set("Content-Type", "application/json")
	rec1 := httptest.NewRecorder()
	gw.HandleChat(rec1, req1)
	if rec1.Code != 200 {
		t.Fatalf("req1 expected 200, got %d: %s", rec1.Code, rec1.Body.String())
	}
	if rec1.Header().Get("X-Gateway-Reasoning-Effort") != "low" {
		t.Fatalf("expected X-Gateway-Reasoning-Effort=low, got %q", rec1.Header().Get("X-Gateway-Reasoning-Effort"))
	}
	if len(seenBodies) != 1 || stringVal(seenBodies[0]["reasoning_effort"]) != "low" {
		t.Fatalf("expected upstream reasoning_effort=low, got %+v", seenBodies)
	}

	// 2) Client explicitly sends reasoning_effort="high" -> client override wins
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(`{
		"model": "coder",
		"reasoning_effort": "high",
		"messages": [{"role": "user", "content": "hard architecture problem"}]
	}`)))
	req2.Header.Set("Authorization", "Bearer sk-portal-effort")
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	gw.HandleChat(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("req2 expected 200, got %d: %s", rec2.Code, rec2.Body.String())
	}
	if rec2.Header().Get("X-Gateway-Reasoning-Effort") != "high" {
		t.Fatalf("expected X-Gateway-Reasoning-Effort=high, got %q", rec2.Header().Get("X-Gateway-Reasoning-Effort"))
	}
	if len(seenBodies) != 2 || stringVal(seenBodies[1]["reasoning_effort"]) != "high" {
		t.Fatalf("expected upstream reasoning_effort=high, got %+v", seenBodies[1])
	}
}

func TestStreamPreCommitThinkingHardCapAbortsRunawayReasoning(t *testing.T) {
	oldCap := streamMaxPreCommitThinking
	streamMaxPreCommitThinking = 120 * time.Millisecond
	defer func() { streamMaxPreCommitThinking = oldCap }()

	runawaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				_, _ = w.Write([]byte("data: {\"id\":\"runaway\",\"choices\":[{\"delta\":{\"reasoning_content\":\"still overthinking...\"}}]}\n\n"))
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	}))
	defer runawaySrv.Close()

	st := store.NewMemStore()
	gw := New(st, Config{
		Decrypt: func(enc string) (string, error) { return "test-key", nil },
	})
	cand := scheduler.Candidate{
		Route: scheduler.Route{
			ID: "r-runaway", BaseURL: runawaySrv.URL, UpstreamModel: "thinking-model",
			ProviderType: "openai-compatible",
		},
		Key: scheduler.ProviderKey{ID: "k-runaway", EncryptedKey: "enc"},
	}

	start := time.Now()
	rec := httptest.NewRecorder()
	res := gw.callUpstreamStream(
		context.Background(),
		rec,
		cand,
		[]byte(`{"model":"thinking-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
		"openai",
		"thinking-model",
		10,
		1000,                  // firstTokenTimeoutMs = 1s
		500*time.Millisecond,  // idleChunkTimeout = 500ms (would otherwise reset forever)
	)
	elapsed := time.Since(start)

	if res.committed {
		t.Fatalf("runaway reasoning-only stream must not commit")
	}
	if res.upstreamErr == nil || res.upstreamErr.Category != upstream.CategoryTimeout {
		t.Fatalf("expected timeout upstreamErr, got %+v", res.upstreamErr)
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("expected pre-commit thinking cap (~120ms) to abort promptly, took %v", elapsed)
	}
}
