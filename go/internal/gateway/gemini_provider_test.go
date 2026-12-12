package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

func setupNativeGeminiTestGateway(t *testing.T, baseURL string) (*Gateway, string) {
	t.Helper()
	st := store.NewMemStore()
	_ = st.UpsertToken(store.ClientToken{
		ID: "tok-gem", Name: "gemini-client", Token: "sk-portal-gem-test", Active: true,
	})
	_ = st.UpsertKey(scheduler.ProviderKey{
		ID: "key-gem", Name: "google-ai-studio", ProviderType: "gemini",
		EncryptedKey: "enc:AIza-secret-key", KeyMask: "AIza...key", KeyState: "healthy",
	})
	_ = st.UpsertRoute(scheduler.Route{
		ID: "route-gem", Name: "Gemini 2.5 Pro", ProviderKeyID: "key-gem",
		ModelID: "gemini-2.5-pro", DisplayName: "Gemini 2.5 Pro",
		BaseURL: baseURL, ProviderType: "gemini", UpstreamModel: "gemini-2.5-pro",
		TaskRole: "reasoning", RouteState: "healthy", CircuitState: "closed",
		SupportsTools: true, SupportsStreaming: true, Enabled: true, MaxContext: 1048576,
	})
	gw := New(st, Config{
		Decrypt: func(enc string) (string, error) {
			return strings.TrimPrefix(enc, "enc:"), nil
		},
	})
	return gw, "sk-portal-gem-test"
}

func TestNativeGemini_NonStream_ToolsThinkingAndCachedTokens(t *testing.T) {
	var gotPath, gotAPIKey, gotAuth, gotQuery string
	var gotBody map[string]interface{}

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAPIKey = r.Header.Get("x-goog-api-key")
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates": [{
				"content": {
					"role": "model",
					"parts": [
						{"text": "Let me check the weather.", "thought": true},
						{"text": "Checking now."},
						{"functionCall": {"name": "get_weather", "args": {"city": "Shanghai"}}}
					]
				},
				"finishReason": "STOP"
			}],
			"usageMetadata": {
				"promptTokenCount": 120,
				"candidatesTokenCount": 35,
				"totalTokenCount": 155,
				"cachedContentTokenCount": 80
			}
		}`))
	}))
	defer upstreamSrv.Close()

	gw, tok := setupNativeGeminiTestGateway(t, upstreamSrv.URL+"/v1beta")

	reqPayload := map[string]interface{}{
		"model": "gemini-2.5-pro",
		"messages": []map[string]interface{}{
			{"role": "system", "content": "You are a helpful assistant."},
			{"role": "user", "content": "Weather in Shanghai?"},
		},
		"temperature": 0.2,
		"max_tokens":  512,
		"tools": []map[string]interface{}{
			{
				"type": "function",
				"function": map[string]interface{}{
					"name":        "get_weather",
					"description": "Get city weather",
					"parameters": map[string]interface{}{
						"$schema":              "http://json-schema.org/draft-07/schema#",
						"type":                 "object",
						"additionalProperties": false,
						"properties": map[string]interface{}{
							"city": map[string]interface{}{"type": "string"},
						},
						"required": []string{"city"},
					},
				},
			},
		},
	}
	rb, _ := json.Marshal(reqPayload)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(rb))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/v1beta/models/gemini-2.5-pro:generateContent" {
		t.Fatalf("unexpected Gemini path: %s", gotPath)
	}
	if gotQuery != "" {
		t.Fatalf("API key must not leak in query string, got query=%q", gotQuery)
	}
	if gotAPIKey != "AIza-secret-key" || gotAuth != "" {
		t.Fatalf("expected x-goog-api-key header and empty Authorization, got key=%q auth=%q", gotAPIKey, gotAuth)
	}
	if gotBody["systemInstruction"] == nil {
		t.Fatalf("expected systemInstruction in Gemini request body")
	}
	// Verify unsupported schema keys ($schema, additionalProperties) were stripped.
	bodyBytes, _ := json.Marshal(gotBody)
	if strings.Contains(string(bodyBytes), "$schema") || strings.Contains(string(bodyBytes), "additionalProperties") {
		t.Fatalf("expected unsupported JSON schema keywords stripped, got: %s", string(bodyBytes))
	}

	var out map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("invalid OpenAI JSON response: %v", err)
	}
	choices := out["choices"].([]interface{})
	c0 := choices[0].(map[string]interface{})
	if c0["finish_reason"] != "tool_calls" {
		t.Fatalf("expected finish_reason=tool_calls, got %v", c0["finish_reason"])
	}
	msg := c0["message"].(map[string]interface{})
	if msg["reasoning_content"] != "Let me check the weather." {
		t.Fatalf("unexpected reasoning_content: %v", msg["reasoning_content"])
	}
	if msg["content"] != "Checking now." {
		t.Fatalf("unexpected content: %v", msg["content"])
	}
	tcs := msg["tool_calls"].([]interface{})
	if len(tcs) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(tcs))
	}
	usage := out["usage"].(map[string]interface{})
	if int(usage["total_tokens"].(float64)) != 155 {
		t.Fatalf("expected total_tokens=155, got %v", usage["total_tokens"])
	}
	ptd := usage["prompt_tokens_details"].(map[string]interface{})
	if int(ptd["cached_tokens"].(float64)) != 80 {
		t.Fatalf("expected cached_tokens=80, got %v", ptd["cached_tokens"])
	}
}

func TestNativeGemini_Stream_OpenAIAndAnthropicEndToEnd(t *testing.T) {
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, ":streamGenerateContent") || r.URL.Query().Get("alt") != "sse" {
			http.Error(w, "bad stream endpoint", 400)
			return
		}
		if r.Header.Get("x-goog-api-key") != "AIza-secret-key" {
			http.Error(w, "missing api key", 401)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Thinking step 1.","thought":true}]}}]}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Hello "}]}}]}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"world!"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":12,"totalTokenCount":62,"cachedContentTokenCount":30}}`,
		}
		for _, c := range chunks {
			_, _ = w.Write([]byte(c + "\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer upstreamSrv.Close()

	gw, tok := setupNativeGeminiTestGateway(t, upstreamSrv.URL+"/v1beta")

	// 1) OpenAI streaming
	oaiReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(`{
		"model": "gemini-2.5-pro",
		"stream": true,
		"messages": [{"role": "user", "content": "Hi"}]
	}`)))
	oaiReq.Header.Set("Authorization", "Bearer "+tok)
	oaiReq.Header.Set("Content-Type", "application/json")
	oaiRec := httptest.NewRecorder()
	gw.HandleChat(oaiRec, oaiReq)

	if oaiRec.Code != 200 {
		t.Fatalf("OpenAI stream expected 200, got %d: %s", oaiRec.Code, oaiRec.Body.String())
	}
	if oaiRec.Header().Get("X-Gateway-TTFT-Ms") == "" {
		t.Fatalf("expected X-Gateway-TTFT-Ms header on native Gemini stream")
	}
	oaiBody := oaiRec.Body.String()
	if !strings.Contains(oaiBody, `"reasoning_content":"Thinking step 1."`) {
		t.Fatalf("expected reasoning_content delta in OpenAI SSE, got: %s", oaiBody)
	}
	if !strings.Contains(oaiBody, `"content":"Hello "`) || !strings.Contains(oaiBody, `"content":"world!"`) {
		t.Fatalf("expected content deltas in OpenAI SSE, got: %s", oaiBody)
	}
	if !strings.Contains(oaiBody, "data: [DONE]") {
		t.Fatalf("expected synthetic data: [DONE] terminator on native Gemini stream")
	}

	// 2) Anthropic /v1/messages streaming against the same native Gemini upstream
	antReq := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(`{
		"model": "gemini-2.5-pro",
		"max_tokens": 256,
		"stream": true,
		"messages": [{"role": "user", "content": "Hi"}]
	}`)))
	antReq.Header.Set("x-api-key", tok)
	antReq.Header.Set("Content-Type", "application/json")
	antRec := httptest.NewRecorder()
	gw.HandleAnthropicMessages(antRec, antReq)

	if antRec.Code != 200 {
		t.Fatalf("Anthropic stream expected 200, got %d: %s", antRec.Code, antRec.Body.String())
	}
	antBody := antRec.Body.String()
	if !strings.Contains(antBody, `"type":"thinking_delta"`) || !strings.Contains(antBody, "Thinking step 1.") {
		t.Fatalf("expected Anthropic thinking_delta translated from Gemini thought part, got: %s", antBody)
	}
	if !strings.Contains(antBody, `"type":"text_delta"`) || !strings.Contains(antBody, "world!") {
		t.Fatalf("expected Anthropic text_delta translated from Gemini text part, got: %s", antBody)
	}
	if !strings.Contains(antBody, `"cache_read_input_tokens":30`) {
		t.Fatalf("expected cache_read_input_tokens=30 from Gemini cachedContentTokenCount, got: %s", antBody)
	}
}
