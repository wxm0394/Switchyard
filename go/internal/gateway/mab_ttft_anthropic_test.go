package gateway

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wxm0394/Multi-Armed-Bandit/bridge"
)

// TestMABObservesStreamingTTFTNotTotalDuration verifies that for streaming
// completions, MAB records real TTFT rather than total generation duration so
// fast-starting long outputs are not misclassified as slow routes.
func TestMABObservesStreamingTTFTNotTotalDuration(t *testing.T) {
	ctl := bridge.New(bridge.Options{Mode: bridge.Shadow, Logf: func(string, ...any) {}})
	streamHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		// Emit first content chunk quickly (~5ms TTFT), then pause 260ms before finishing.
		time.Sleep(5 * time.Millisecond)
		_, _ = w.Write([]byte("data: {\"id\":\"s1\",\"choices\":[{\"delta\":{\"content\":\"fast-start\"}}]}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		time.Sleep(260 * time.Millisecond)
		_, _ = w.Write([]byte("data: {\"id\":\"s1\",\"choices\":[{\"delta\":{\"content\":\" long-body\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}

	gw, _ := adaptiveGateway(t, ctl, fakeRoute{id: "r-fast-ttft", handler: streamHandler})
	rec := chat(gw, `{"model":"coder","stream":true,"messages":[{"role":"user","content":"write code"}]}`, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200, body: %s", rec.Code, rec.Body.String())
	}

	arm, ok := routeArm(ctl, "r-fast-ttft")
	if !ok || arm.LatN == 0 {
		t.Fatalf("expected latency observation on r-fast-ttft, got ok=%v arm=%+v", ok, arm)
	}
	observedMs := math.Exp(arm.LatMean) * 1000
	if observedMs >= 150 {
		t.Fatalf("MAB observed latency = %.1fms, expected TTFT (<150ms) rather than total stream duration (~265ms)", observedMs)
	}
}

// TestAnthropicStreamingThinkingAndCachedTokens verifies that OpenAI
// reasoning_content / reasoning deltas translate incrementally into Anthropic
// thinking + thinking_delta blocks before text_delta, and that
// prompt_tokens_details.cached_tokens maps to cache_read_input_tokens.
func TestAnthropicStreamingThinkingAndCachedTokens(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"reasoning_content\":\"let me think\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"reasoning\":\" step 2\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"42\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[],\"usage\":{\"prompt_tokens\":2000,\"completion_tokens\":50,\"total_tokens\":2050,\"prompt_tokens_details\":{\"cached_tokens\":1500}}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer up.Close()

	gw, _ := testGateway(t, up.URL+"/v1")
	req := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-sonnet-4-5","max_tokens":1024,"stream":true,"messages":[{"role":"user","content":"answer?"}]}`))
	req.Header.Set("x-api-key", "sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleAnthropicMessages(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`"type":"thinking"`,
		`"type":"thinking_delta"`,
		`"thinking":"let me think"`,
		`"thinking":" step 2"`,
		`"type":"text_delta"`,
		`"text":"42"`,
		`"cache_read_input_tokens":1500`,
		"event: message_stop",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("Anthropic SSE missing %q; full body:\n%s", want, body)
		}
	}
	// Thinking block must open before text block.
	if strings.Index(body, `"type":"thinking"`) > strings.Index(body, `"type":"text"`) {
		t.Fatalf("expected thinking block to precede text block:\n%s", body)
	}
}

// TestAnthropicNonStreamingThinkingAndCachedTokens verifies non-streaming
// OpenAI reasoning_content and cached_tokens translation into Anthropic JSON.
func TestAnthropicNonStreamingThinkingAndCachedTokens(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl-1",
			"choices":[{"message":{"content":"final answer","reasoning_content":"deep chain of thought"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1200,"completion_tokens":40,"total_tokens":1240,"prompt_tokens_details":{"cached_tokens":800}}
		}`))
	}))
	defer up.Close()

	gw, _ := testGateway(t, up.URL+"/v1")
	req := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"messages":[{"role":"user","content":"solve"}]}`))
	req.Header.Set("x-api-key", "sk-portal-test")
	rec := httptest.NewRecorder()
	gw.HandleAnthropicMessages(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200, body: %s", rec.Code, rec.Body.String())
	}
	var parsed struct {
		Content []struct {
			Type     string `json:"type"`
			Thinking string `json:"thinking"`
			Text     string `json:"text"`
		} `json:"content"`
		Usage struct {
			InputTokens          int `json:"input_tokens"`
			OutputTokens         int `json:"output_tokens"`
			CacheReadInputTokens int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal anthropic response: %v", err)
	}
	if len(parsed.Content) != 2 || parsed.Content[0].Type != "thinking" || parsed.Content[0].Thinking != "deep chain of thought" {
		t.Fatalf("unexpected content[0]: %+v", parsed.Content)
	}
	if parsed.Content[1].Type != "text" || parsed.Content[1].Text != "final answer" {
		t.Fatalf("unexpected content[1]: %+v", parsed.Content)
	}
	if parsed.Usage.CacheReadInputTokens != 800 {
		t.Fatalf("cache_read_input_tokens = %d, want 800", parsed.Usage.CacheReadInputTokens)
	}
}

// TestAnthropicCacheControlPassthrough verifies cache_control markers on
// system blocks, user text blocks, and tools pass through to OpenAI-compatible
// upstreams while plain system prompts without cache_control stay flat strings.
func TestAnthropicCacheControlPassthrough(t *testing.T) {
	reqWithCache := anthropicRequest{
		Model:     "claude-sonnet-4-5",
		MaxTokens: 1024,
		System: json.RawMessage(`[
			{"type":"text","text":"Large static system prompt","cache_control":{"type":"ephemeral"}}
		]`),
		Messages: []anthropicMessage{
			{
				Role: "user",
				Content: json.RawMessage(`[
					{"type":"text","text":"Repo context","cache_control":{"type":"ephemeral"}},
					{"type":"text","text":"Fix the bug"}
				]`),
			},
		},
		Tools: []anthropicTool{
			{
				Name:         "read_file",
				Description:  "Read a file",
				InputSchema:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
				CacheControl: map[string]interface{}{"type": "ephemeral"},
			},
		},
	}

	raw, _, _, err := translateAnthropicRequest(&reqWithCache)
	if err != nil {
		t.Fatalf("translateAnthropicRequest: %v", err)
	}
	msgs, _ := raw["messages"].([]interface{})
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages (system+user), got %d", len(msgs))
	}
	sysMsg := msgs[0].(map[string]interface{})
	sysParts, ok := sysMsg["content"].([]interface{})
	if !ok || len(sysParts) != 1 {
		t.Fatalf("expected structured system parts when cache_control is present, got %T %+v", sysMsg["content"], sysMsg["content"])
	}
	sysCC, _ := sysParts[0].(map[string]interface{})["cache_control"].(map[string]interface{})
	if sysCC["type"] != "ephemeral" {
		t.Fatalf("expected system cache_control.type=ephemeral, got %+v", sysCC)
	}

	userMsg := msgs[1].(map[string]interface{})
	userParts := userMsg["content"].([]interface{})
	u0CC, _ := userParts[0].(map[string]interface{})["cache_control"].(map[string]interface{})
	if u0CC["type"] != "ephemeral" {
		t.Fatalf("expected user part 0 cache_control.type=ephemeral, got %+v", u0CC)
	}
	if _, hasCC := userParts[1].(map[string]interface{})["cache_control"]; hasCC {
		t.Fatalf("expected user part 1 without cache_control")
	}

	tools := raw["tools"].([]interface{})
	toolCC, _ := tools[0].(map[string]interface{})["cache_control"].(map[string]interface{})
	if toolCC["type"] != "ephemeral" {
		t.Fatalf("expected tool cache_control.type=ephemeral, got %+v", toolCC)
	}

	// Plain system blocks without cache_control must remain a flat string.
	reqNoCache := anthropicRequest{
		Model:     "claude-sonnet-4-5",
		MaxTokens: 1024,
		System:    json.RawMessage(`[{"type":"text","text":"Plain system"}]`),
		Messages:  []anthropicMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	}
	rawPlain, _, _, err := translateAnthropicRequest(&reqNoCache)
	if err != nil {
		t.Fatalf("translateAnthropicRequest plain: %v", err)
	}
	plainSys := rawPlain["messages"].([]interface{})[0].(map[string]interface{})
	if s, ok := plainSys["content"].(string); !ok || s != "Plain system" {
		t.Fatalf("expected flat string system prompt without cache_control, got %T %+v", plainSys["content"], plainSys["content"])
	}
}
