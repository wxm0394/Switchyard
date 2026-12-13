package gateway

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const defaultGeminiBaseURL = "https://generativelanguage.googleapis.com/v1beta"

// isNativeGeminiProvider reports whether a route/key should use the native
// Google Gemini REST API (:generateContent / :streamGenerateContent) rather
// than the OpenAI-compatible /chat/completions endpoint.
func isNativeGeminiProvider(providerType string) bool {
	switch strings.ToLower(strings.TrimSpace(providerType)) {
	case "gemini", "google-gemini", "gemini-native":
		return true
	default:
		return false
	}
}

// geminiEndpointURL builds the native Gemini generateContent or
// streamGenerateContent?alt=sse URL.
func geminiEndpointURL(baseURL, upstreamModel string, stream bool) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = defaultGeminiBaseURL
	}
	model := strings.TrimPrefix(strings.TrimSpace(upstreamModel), "models/")
	if stream {
		return fmt.Sprintf("%s/models/%s:streamGenerateContent?alt=sse", base, model)
	}
	return fmt.Sprintf("%s/models/%s:generateContent", base, model)
}

func newGeminiChatID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return fmt.Sprintf("chatcmpl-gem-%x", b)
}

// stripGeminiUnsupportedSchema removes JSON Schema keywords that Gemini's
// functionDeclarations validator rejects (e.g. $schema, additionalProperties).
func stripGeminiUnsupportedSchema(v interface{}) interface{} {
	switch x := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(x))
		for k, val := range x {
			switch k {
			case "$schema", "$id", "additionalProperties", "examples", "default", "const":
				continue
			}
			out[k] = stripGeminiUnsupportedSchema(val)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(x))
		for i, item := range x {
			out[i] = stripGeminiUnsupportedSchema(item)
		}
		return out
	default:
		return v
	}
}

// openAIToGeminiRequest translates an OpenAI /v1/chat/completions JSON body
// into a native Gemini v1beta generateContent request body.
func openAIToGeminiRequest(origBody []byte) ([]byte, error) {
	var raw map[string]interface{}
	if err := json.Unmarshal(origBody, &raw); err != nil {
		return nil, fmt.Errorf("invalid OpenAI request JSON: %w", err)
	}

	out := map[string]interface{}{}
	var systemParts []map[string]interface{}
	var contents []map[string]interface{}
	toolNameByCallID := map[string]string{}

	if msgs, ok := raw["messages"].([]interface{}); ok {
		for _, item := range msgs {
			m, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			role := strings.ToLower(strings.TrimSpace(stringVal(m["role"])))
			switch role {
			case "system", "developer":
				for _, txt := range extractOpenAITextParts(m["content"]) {
					if txt != "" {
						systemParts = append(systemParts, map[string]interface{}{"text": txt})
					}
				}
			case "assistant":
				var parts []map[string]interface{}
				for _, txt := range extractOpenAITextParts(m["content"]) {
					if txt != "" {
						parts = append(parts, map[string]interface{}{"text": txt})
					}
				}
				if tcs, ok := m["tool_calls"].([]interface{}); ok {
					for _, tcItem := range tcs {
						tc, ok := tcItem.(map[string]interface{})
						if !ok {
							continue
						}
						fn, _ := tc["function"].(map[string]interface{})
						name := stringVal(fn["name"])
						if id := stringVal(tc["id"]); id != "" && name != "" {
							toolNameByCallID[id] = name
						}
						args := map[string]interface{}{}
						if argStr := stringVal(fn["arguments"]); strings.TrimSpace(argStr) != "" {
							_ = json.Unmarshal([]byte(argStr), &args)
						}
						if name != "" {
							parts = append(parts, map[string]interface{}{
								"functionCall": map[string]interface{}{
									"name": name,
									"args": args,
								},
							})
						}
					}
				}
				if len(parts) > 0 {
					contents = append(contents, map[string]interface{}{"role": "model", "parts": parts})
				}
			case "tool":
				callID := stringVal(m["tool_call_id"])
				name := stringVal(m["name"])
				if name == "" {
					name = toolNameByCallID[callID]
				}
				if name == "" {
					name = "tool"
				}
				respText := strings.Join(extractOpenAITextParts(m["content"]), "\n")
				respObj := map[string]interface{}{"result": respText}
				var parsed map[string]interface{}
				if json.Unmarshal([]byte(respText), &parsed) == nil && parsed != nil {
					respObj = parsed
				}
				part := map[string]interface{}{
					"functionResponse": map[string]interface{}{
						"name":     name,
						"response": respObj,
					},
				}
				contents = append(contents, map[string]interface{}{
					"role":  "user",
					"parts": []map[string]interface{}{part},
				})
			default: // user
				parts := openAIContentToGeminiParts(m["content"])
				if len(parts) > 0 {
					contents = append(contents, map[string]interface{}{"role": "user", "parts": parts})
				}
			}
		}
	}

	if len(systemParts) > 0 {
		out["systemInstruction"] = map[string]interface{}{"parts": systemParts}
	}
	out["contents"] = contents

	// Generation config
	genCfg := map[string]interface{}{}
	if mt, ok := raw["max_tokens"].(float64); ok && mt > 0 {
		genCfg["maxOutputTokens"] = int(mt)
	} else if mt, ok := raw["max_completion_tokens"].(float64); ok && mt > 0 {
		genCfg["maxOutputTokens"] = int(mt)
	}
	if temp, ok := raw["temperature"].(float64); ok {
		genCfg["temperature"] = temp
	}
	if topP, ok := raw["top_p"].(float64); ok {
		genCfg["topP"] = topP
	}
	if stop := raw["stop"]; stop != nil {
		switch s := stop.(type) {
		case string:
			if s != "" {
				genCfg["stopSequences"] = []string{s}
			}
		case []interface{}:
			var seqs []string
			for _, v := range s {
				if str := stringVal(v); str != "" {
					seqs = append(seqs, str)
				}
			}
			if len(seqs) > 0 {
				genCfg["stopSequences"] = seqs
			}
		}
	}
	if rf, ok := raw["response_format"].(map[string]interface{}); ok {
		if strings.ToLower(stringVal(rf["type"])) == "json_object" {
			genCfg["responseMimeType"] = "application/json"
		}
	}
	// Map explicit thinking_budget_tokens or OpenAI reasoning_effort into
	// native Gemini thinkingConfig.thinkingBudget.
	if bt, ok := raw["thinking_budget_tokens"].(float64); ok && bt >= 0 {
		genCfg["thinkingConfig"] = map[string]interface{}{"thinkingBudget": int(bt)}
	} else if eff := strings.ToLower(strings.TrimSpace(stringVal(raw["reasoning_effort"]))); eff != "" {
		switch eff {
		case "none":
			genCfg["thinkingConfig"] = map[string]interface{}{"thinkingBudget": 0}
		case "minimal":
			genCfg["thinkingConfig"] = map[string]interface{}{"thinkingBudget": 512}
		case "low":
			genCfg["thinkingConfig"] = map[string]interface{}{"thinkingBudget": 1024}
		case "medium":
			genCfg["thinkingConfig"] = map[string]interface{}{"thinkingBudget": 4096}
		case "high":
			genCfg["thinkingConfig"] = map[string]interface{}{"thinkingBudget": 16384}
		}
	}
	if len(genCfg) > 0 {
		out["generationConfig"] = genCfg
	}

	// Tools
	if tools, ok := raw["tools"].([]interface{}); ok && len(tools) > 0 {
		var decls []map[string]interface{}
		for _, tItem := range tools {
			tm, ok := tItem.(map[string]interface{})
			if !ok {
				continue
			}
			fn, ok := tm["function"].(map[string]interface{})
			if !ok {
				continue
			}
			name := stringVal(fn["name"])
			if name == "" {
				continue
			}
			decl := map[string]interface{}{
				"name":        name,
				"description": stringVal(fn["description"]),
			}
			if params := fn["parameters"]; params != nil {
				decl["parameters"] = stripGeminiUnsupportedSchema(params)
			}
			decls = append(decls, decl)
		}
		if len(decls) > 0 {
			out["tools"] = []map[string]interface{}{{"functionDeclarations": decls}}
		}
	}

	return json.Marshal(out)
}

func extractOpenAITextParts(content interface{}) []string {
	switch c := content.(type) {
	case string:
		return []string{c}
	case []interface{}:
		var parts []string
		for _, item := range c {
			pm, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			if stringVal(pm["type"]) == "text" {
				if txt := stringVal(pm["text"]); txt != "" {
					parts = append(parts, txt)
				}
			}
		}
		return parts
	default:
		return nil
	}
}

func openAIContentToGeminiParts(content interface{}) []map[string]interface{} {
	switch c := content.(type) {
	case string:
		if c == "" {
			return nil
		}
		return []map[string]interface{}{{"text": c}}
	case []interface{}:
		var parts []map[string]interface{}
		for _, item := range c {
			pm, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			switch stringVal(pm["type"]) {
			case "text":
				if txt := stringVal(pm["text"]); txt != "" {
					parts = append(parts, map[string]interface{}{"text": txt})
				}
			case "image_url":
				iu, _ := pm["image_url"].(map[string]interface{})
				url := stringVal(iu["url"])
				if strings.HasPrefix(url, "data:") {
					// data:<mime>;base64,<payload>
					rest := strings.TrimPrefix(url, "data:")
					if semi := strings.Index(rest, ";base64,"); semi > 0 {
						mime := rest[:semi]
						data := rest[semi+len(";base64,"):]
						parts = append(parts, map[string]interface{}{
							"inlineData": map[string]interface{}{
								"mimeType": mime,
								"data":     data,
							},
						})
					}
				} else if url != "" {
					parts = append(parts, map[string]interface{}{
						"fileData": map[string]interface{}{
							"fileUri": url,
						},
					})
				}
			}
		}
		return parts
	default:
		return nil
	}
}

type geminiPart struct {
	Text         string `json:"text"`
	Thought      bool   `json:"thought"`
	FunctionCall *struct {
		Name string                 `json:"name"`
		Args map[string]interface{} `json:"args"`
	} `json:"functionCall"`
}

type geminiGenerateResponse struct {
	Candidates []struct {
		Content struct {
			Parts []geminiPart `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	UsageMetadata *struct {
		PromptTokenCount        int `json:"promptTokenCount"`
		CandidatesTokenCount    int `json:"candidatesTokenCount"`
		TotalTokenCount         int `json:"totalTokenCount"`
		CachedContentTokenCount int `json:"cachedContentTokenCount"`
	} `json:"usageMetadata"`
}

func mapGeminiFinishReason(fr string, hasTools bool) string {
	if hasTools {
		return "tool_calls"
	}
	switch strings.ToUpper(strings.TrimSpace(fr)) {
	case "MAX_TOKENS":
		return "length"
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII":
		return "content_filter"
	case "STOP":
		return "stop"
	default:
		if fr == "" {
			return ""
		}
		return "stop"
	}
}

func buildGeminiUsageObj(um *struct {
	PromptTokenCount        int `json:"promptTokenCount"`
	CandidatesTokenCount    int `json:"candidatesTokenCount"`
	TotalTokenCount         int `json:"totalTokenCount"`
	CachedContentTokenCount int `json:"cachedContentTokenCount"`
}) (map[string]interface{}, int) {
	if um == nil {
		return nil, 0
	}
	tot := um.TotalTokenCount
	if tot <= 0 && (um.PromptTokenCount > 0 || um.CandidatesTokenCount > 0) {
		tot = um.PromptTokenCount + um.CandidatesTokenCount
	}
	u := map[string]interface{}{
		"prompt_tokens":     um.PromptTokenCount,
		"completion_tokens": um.CandidatesTokenCount,
		"total_tokens":      tot,
	}
	if um.CachedContentTokenCount > 0 {
		u["prompt_tokens_details"] = map[string]interface{}{
			"cached_tokens": um.CachedContentTokenCount,
		}
	}
	return u, tot
}

// geminiToOpenAIResponse translates a non-streaming native Gemini JSON
// response into a standard OpenAI chat.completion JSON body.
func geminiToOpenAIResponse(body []byte, model string) ([]byte, int, error) {
	var gr geminiGenerateResponse
	if err := json.Unmarshal(body, &gr); err != nil {
		return nil, 0, fmt.Errorf("invalid Gemini response JSON: %w", err)
	}
	var textParts, thoughtParts []string
	var toolCalls []map[string]interface{}
	finishReason := "stop"

	if len(gr.Candidates) > 0 {
		cand := gr.Candidates[0]
		for i, p := range cand.Content.Parts {
			if p.FunctionCall != nil {
				argsBytes, _ := json.Marshal(p.FunctionCall.Args)
				if len(argsBytes) == 0 || string(argsBytes) == "null" {
					argsBytes = []byte("{}")
				}
				toolCalls = append(toolCalls, map[string]interface{}{
					"id":   fmt.Sprintf("call_gem_%d", i+1),
					"type": "function",
					"function": map[string]interface{}{
						"name":      p.FunctionCall.Name,
						"arguments": string(argsBytes),
					},
				})
				continue
			}
			if p.Thought && p.Text != "" {
				thoughtParts = append(thoughtParts, p.Text)
			} else if p.Text != "" {
				textParts = append(textParts, p.Text)
			}
		}
		if fr := mapGeminiFinishReason(cand.FinishReason, len(toolCalls) > 0); fr != "" {
			finishReason = fr
		}
	}

	msg := map[string]interface{}{
		"role":    "assistant",
		"content": strings.Join(textParts, ""),
	}
	if len(thoughtParts) > 0 {
		msg["reasoning_content"] = strings.Join(thoughtParts, "")
	}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}

	out := map[string]interface{}{
		"id":      newGeminiChatID(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]interface{}{
			{
				"index":         0,
				"message":       msg,
				"finish_reason": finishReason,
			},
		},
	}
	usageObj, totalTokens := buildGeminiUsageObj(gr.UsageMetadata)
	if usageObj != nil {
		out["usage"] = usageObj
	}
	b, err := json.Marshal(out)
	return b, totalTokens, err
}

// geminiSSELineToOpenAI converts one native Gemini SSE "data: {...}" line
// into an OpenAI-compatible SSE "data: {...}\n\n" line. Non-data lines return
// ("", false) so callers can skip blank/comment lines cleanly.
func geminiSSELineToOpenAI(line, model, streamID string, toolCallSeq *int) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "data:") {
		return "", false
	}
	payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
	if payload == "" || payload == "[DONE]" {
		return "", false
	}
	var gr geminiGenerateResponse
	if err := json.Unmarshal([]byte(payload), &gr); err != nil {
		return "", false
	}

	delta := map[string]interface{}{}
	var textParts, thoughtParts []string
	var toolCalls []map[string]interface{}
	var finishReason interface{}

	if len(gr.Candidates) > 0 {
		cand := gr.Candidates[0]
		for _, p := range cand.Content.Parts {
			if p.FunctionCall != nil {
				idx := 0
				if toolCallSeq != nil {
					idx = *toolCallSeq
					*toolCallSeq++
				}
				argsBytes, _ := json.Marshal(p.FunctionCall.Args)
				if len(argsBytes) == 0 || string(argsBytes) == "null" {
					argsBytes = []byte("{}")
				}
				toolCalls = append(toolCalls, map[string]interface{}{
					"index": idx,
					"id":    fmt.Sprintf("call_gem_%d", idx+1),
					"type":  "function",
					"function": map[string]interface{}{
						"name":      p.FunctionCall.Name,
						"arguments": string(argsBytes),
					},
				})
				continue
			}
			if p.Thought && p.Text != "" {
				thoughtParts = append(thoughtParts, p.Text)
			} else if p.Text != "" {
				textParts = append(textParts, p.Text)
			}
		}
		if fr := mapGeminiFinishReason(cand.FinishReason, len(toolCalls) > 0); fr != "" {
			finishReason = fr
		}
	}
	if len(textParts) > 0 {
		delta["content"] = strings.Join(textParts, "")
	}
	if len(thoughtParts) > 0 {
		delta["reasoning_content"] = strings.Join(thoughtParts, "")
	}
	if len(toolCalls) > 0 {
		delta["tool_calls"] = toolCalls
	}

	chunk := map[string]interface{}{
		"id":      streamID,
		"object":  "chat.completion.chunk",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]interface{}{
			{
				"index":         0,
				"delta":         delta,
				"finish_reason": finishReason,
			},
		},
	}
	if usageObj, _ := buildGeminiUsageObj(gr.UsageMetadata); usageObj != nil {
		chunk["usage"] = usageObj
	}
	b, err := json.Marshal(chunk)
	if err != nil {
		return "", false
	}
	return "data: " + string(b) + "\n\n", true
}
