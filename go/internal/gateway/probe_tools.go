package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
)

// allowLoopbackProbeForTest is overridden only in unit tests so httptest
// servers on 127.0.0.1 can be probed while production keeps full SSRF blocking.
var allowLoopbackProbeForTest = false

func validateExternalProbeURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("invalid baseUrl")
	}
	host := u.Hostname()
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		return nil, fmt.Errorf("could not resolve upstream host")
	}
	if !allowLoopbackProbeForTest {
		for _, ip := range ips {
			if isSSRFBlockedIP(ip) {
				return nil, fmt.Errorf("upstream host resolves to a private or reserved address; probe refused (SSRF guard)")
			}
		}
	}
	return u, nil
}

// weatherProbeTool mirrors Agent2API's minimal get_weather tool schema
// (scripts/probe-cases.mjs) so models do not skip tool calls due to schema complexity.
var weatherProbeTool = map[string]interface{}{
	"type": "function",
	"function": map[string]interface{}{
		"name":        "get_weather",
		"description": "查询指定城市的当前天气",
		"parameters": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"city": map[string]interface{}{
					"type":        "string",
					"description": "城市名，例如 北京",
				},
			},
			"required": []string{"city"},
		},
	},
}

type probeToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type probeChatResponse struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Role      string          `json:"role"`
			Content   interface{}     `json:"content"`
			ToolCalls []probeToolCall `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func probeContentText(v interface{}) string {
	switch c := v.(type) {
	case string:
		return c
	case []interface{}:
		var b strings.Builder
		for _, part := range c {
			switch p := part.(type) {
			case string:
				b.WriteString(p)
			case map[string]interface{}:
				if t, ok := p["text"].(string); ok {
					b.WriteString(t)
				}
			}
		}
		return b.String()
	}
	return ""
}

func doProbeChat(ctx context.Context, client *http.Client, endpoint, apiKey string, payload map[string]interface{}) (*probeChatResponse, int, string, http.Header, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, "", nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, 0, "", nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, "", nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	// Headers are returned even on error: 429s carry the rate-limit
	// observations the quota forecast needs.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.StatusCode, string(body), resp.Header, fmt.Errorf("upstream HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed probeChatResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, resp.StatusCode, string(body), resp.Header, fmt.Errorf("invalid JSON response from upstream: %w", err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return &parsed, resp.StatusCode, string(body), resp.Header, fmt.Errorf("upstream error: %s", parsed.Error.Message)
	}
	return &parsed, resp.StatusCode, string(body), resp.Header, nil
}

// verifyModelTools runs Agent2API's tool_call (with strict-prompt retry) and
// tool_roundtrip verification against an OpenAI-compatible /chat/completions endpoint.
func (g *Gateway) verifyModelTools(ctx context.Context, baseURL, apiKey, modelID string, checkRoundtrip bool) (int, map[string]interface{}) {
	if _, err := validateExternalProbeURL(baseURL); err != nil {
		return 400, map[string]interface{}{"supported": false, "latencyMs": 0, "error": err.Error()}
	}
	chatURL := strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/chat/completions"
	client := &http.Client{Timeout: 30 * time.Second}
	start := time.Now()

	// Step 1: tool_call probe (Agent2API probe-cases.mjs: normal prompt then stricter prompt retry).
	prompts := []string{
		"请调用 get_weather 工具查询北京的天气，不要用文字回答。",
		"必须调用 get_weather 工具，参数 city 填「北京」。禁止直接回答，只允许发起工具调用。",
	}
	var matchedCall *probeToolCall
	var lastFinish, lastReply string
	var lastCount int

	for _, prompt := range prompts {
		payload := map[string]interface{}{
			"model":       modelID,
			"stream":      false,
			"messages":    []map[string]interface{}{{"role": "user", "content": prompt}},
			"tools":       []interface{}{weatherProbeTool},
			"tool_choice": "auto",
		}
		resp, _, _, _, err := doProbeChat(ctx, client, chatURL, apiKey, payload)
		if err != nil {
			return 200, map[string]interface{}{
				"supported": false,
				"latencyMs": int(time.Since(start).Milliseconds()),
				"error":     err.Error(),
			}
		}
		if len(resp.Choices) > 0 {
			ch := resp.Choices[0]
			lastFinish = ch.FinishReason
			lastCount = len(ch.Message.ToolCalls)
			lastReply = probeContentText(ch.Message.Content)
			for i := range ch.Message.ToolCalls {
				if ch.Message.ToolCalls[i].Function.Name == "get_weather" {
					tc := ch.Message.ToolCalls[i]
					matchedCall = &tc
					break
				}
			}
		}
		if matchedCall != nil {
			break
		}
	}

	if matchedCall == nil {
		if len(lastReply) > 160 {
			lastReply = lastReply[:160]
		}
		return 200, map[string]interface{}{
			"supported":    false,
			"latencyMs":    int(time.Since(start).Milliseconds()),
			"finishReason": lastFinish,
			"toolCalls":    lastCount,
			"reply":        lastReply,
			"error":        "上游没有返回 get_weather tool_calls（已重试一次）",
		}
	}

	callID := strings.TrimSpace(matchedCall.ID)
	if callID == "" {
		callID = "call_probe_0"
	}
	argsPreview := matchedCall.Function.Arguments
	if len(argsPreview) > 200 {
		argsPreview = argsPreview[:200]
	}

	out := map[string]interface{}{
		"supported":    true,
		"latencyMs":    int(time.Since(start).Milliseconds()),
		"toolName":     matchedCall.Function.Name,
		"callId":       callID,
		"arguments":    argsPreview,
		"finishReason": lastFinish,
	}

	if !checkRoundtrip {
		return 200, out
	}

	// Step 2: tool_roundtrip probe (feed tool result back and expect a text answer).
	roundtripPayload := map[string]interface{}{
		"model":  modelID,
		"stream": false,
		"tools":  []interface{}{weatherProbeTool},
		"messages": []map[string]interface{}{
			{"role": "user", "content": "请调用 get_weather 工具查询北京的天气。"},
			{
				"role":    "assistant",
				"content": "",
				"tool_calls": []map[string]interface{}{
					{
						"id":   callID,
						"type": "function",
						"function": map[string]interface{}{
							"name":      matchedCall.Function.Name,
							"arguments": matchedCall.Function.Arguments,
						},
					},
				},
			},
			{
				"role":         "tool",
				"tool_call_id": callID,
				"content":      `{"city":"北京","weather":"晴","temperature":26}`,
			},
			{"role": "user", "content": "根据上面的工具结果，用一句话告诉我北京天气。"},
		},
	}
	rtResp, _, _, _, rtErr := doProbeChat(ctx, client, chatURL, apiKey, roundtripPayload)
	out["latencyMs"] = int(time.Since(start).Milliseconds())
	if rtErr != nil {
		out["roundtripVerified"] = false
		out["roundtripError"] = "回灌后请求失败：" + rtErr.Error()
		return 200, out
	}
	rtReply := ""
	if len(rtResp.Choices) > 0 {
		rtReply = strings.TrimSpace(probeContentText(rtResp.Choices[0].Message.Content))
	}
	if rtReply == "" {
		out["roundtripVerified"] = false
		out["roundtripError"] = "回灌后没有正文（可能又发起了一次工具调用，或上游丢弃了 tool 消息）"
		return 200, out
	}
	if len(rtReply) > 160 {
		rtReply = rtReply[:160]
	}
	out["roundtripVerified"] = true
	out["roundtripReply"] = rtReply
	return 200, out
}

func (g *Gateway) resolveKeyCredentials(providerKeyID, routeID string) (baseURL, apiKey string, err error) {
	keys, _ := g.Store.ListKeys()
	keyMap := map[string]scheduler.ProviderKey{}
	for _, k := range keys {
		keyMap[k.ID] = k
	}
	if routeID != "" {
		routes, _ := g.Store.ListRoutes()
		for _, rt := range routes {
			if rt.ID == routeID {
				baseURL = rt.BaseURL
				if providerKeyID == "" {
					providerKeyID = rt.ProviderKeyID
				}
				break
			}
		}
	}
	if providerKeyID != "" {
		k, ok := keyMap[providerKeyID]
		if !ok {
			return "", "", fmt.Errorf("providerKeyId not found")
		}
		if baseURL == "" {
			baseURL = k.BaseURL
		}
		if k.EncryptedKey != "" {
			dec, derr := g.decrypt(k.EncryptedKey)
			if derr == nil {
				apiKey = dec
			}
		}
	}
	return baseURL, apiKey, nil
}
