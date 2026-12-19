package gateway

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/wxm0394/Switchyard/internal/redact"
)

type redactMode int

const (
	redactModeOff redactMode = iota
	redactModeAuto
	redactModeStrict
)

type redactPolicy struct {
	Mode redactMode
}

func (p redactPolicy) Enabled() bool {
	return p.Mode != redactModeOff
}

func parseRedactMode(raw string) (redactMode, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "no", "off", "disabled":
		return redactModeOff, true
	case "1", "true", "yes", "on", "auto", "enabled":
		return redactModeAuto, true
	case "strict", "config":
		return redactModeStrict, true
	default:
		return redactModeOff, false
	}
}

func mcpRedactPolicyFromRequest(r *http.Request) redactPolicy {
	p := redactPolicy{Mode: redactModeAuto}
	if m, ok := parseRedactMode(os.Getenv("SWITCHYARD_MCP_REDACT")); ok {
		p.Mode = m
	}
	if r != nil {
		if m, ok := parseRedactMode(r.Header.Get("X-Switchyard-Redact")); ok {
			p.Mode = m
		}
	}
	return p
}

func egressRedactPolicyFromRequest(r *http.Request) redactPolicy {
	p := redactPolicy{Mode: redactModeOff}
	if m, ok := parseRedactMode(os.Getenv("SWITCHYARD_EGRESS_REDACT")); ok {
		p.Mode = m
	}
	if r != nil {
		if m, ok := parseRedactMode(r.Header.Get("X-Switchyard-Redact")); ok {
			p.Mode = m
		}
	}
	return p
}

var (
	baseRedactorMu      sync.RWMutex
	baseRedactorEnv     string
	baseRedactorCached  *redact.Redactor
)

// baseRedactor returns a shared Redactor configured from
// SWITCHYARD_REDACT_EXTRA_PATTERNS (separated by `;;` or newlines), caching
// the compiled regex set across requests.
func baseRedactor() *redact.Redactor {
	raw := os.Getenv("SWITCHYARD_REDACT_EXTRA_PATTERNS")
	baseRedactorMu.RLock()
	if baseRedactorCached != nil && baseRedactorEnv == raw {
		r := baseRedactorCached
		baseRedactorMu.RUnlock()
		return r
	}
	baseRedactorMu.RUnlock()

	var patterns []string
	if strings.TrimSpace(raw) != "" {
		for _, chunk := range strings.Split(raw, "\n") {
			for _, part := range strings.Split(chunk, ";;") {
				if p := strings.TrimSpace(part); p != "" {
					patterns = append(patterns, p)
				}
			}
		}
	}

	r, err := redact.New(redact.Config{
		Enabled:       true,
		ExtraPatterns: patterns,
	})
	if err != nil {
		r = redact.Default()
	}

	baseRedactorMu.Lock()
	baseRedactorEnv = raw
	baseRedactorCached = r
	baseRedactorMu.Unlock()
	return r
}

func newRequestRedactor(exactSecrets ...string) *redact.Redactor {
	r := baseRedactor()
	for _, s := range exactSecrets {
		if strings.TrimSpace(s) != "" {
			r = r.WithExactSecret(s)
		}
	}
	return r
}

func inferMCPTextKind(toolName string, args map[string]interface{}, mode redactMode) (redact.TextKind, bool) {
	if mode == redactModeStrict {
		return redact.TextKindConfig, false
	}
	lowerTool := strings.ToLower(toolName)
	isDiffTool := strings.Contains(lowerTool, "diff")

	for _, key := range []string{"path", "file", "file_path", "filepath", "filename", "target"} {
		if v, ok := args[key].(string); ok && strings.TrimSpace(v) != "" {
			if redact.TextKindForPath(v) == redact.TextKindConfig {
				return redact.TextKindConfig, isDiffTool
			}
		}
	}
	for _, key := range []string{"command", "cmd", "script"} {
		if v, ok := args[key].(string); ok && strings.TrimSpace(v) != "" {
			if redact.TextKindForCommand(v) == redact.TextKindConfig {
				return redact.TextKindConfig, isDiffTool
			}
		}
	}
	return redact.TextKindOutput, isDiffTool
}

func looksLikeUnifiedDiff(text string) bool {
	return strings.Contains(text, "--- a/") && strings.Contains(text, "+++ b/")
}

type mcpRedactSummary struct {
	Hits int
	Kind string
}

// redactMCPToolResult scrubs secrets from MCP `tools/call` `content[].text`
// blocks in place, inferring TextKind from tool name/arguments and attaching
// `_meta.switchyard_redaction` when secrets are removed.
func redactMCPToolResult(
	res interface{},
	toolName string,
	args map[string]interface{},
	policy redactPolicy,
	exactSecrets ...string,
) mcpRedactSummary {
	var summary mcpRedactSummary
	if !policy.Enabled() {
		return summary
	}
	obj, ok := res.(map[string]interface{})
	if !ok || obj == nil {
		return summary
	}
	contentRaw, ok := obj["content"].([]interface{})
	if !ok || len(contentRaw) == 0 {
		return summary
	}

	r := newRequestRedactor(exactSecrets...)
	kind, isDiffTool := inferMCPTextKind(toolName, args, policy.Mode)
	summary.Kind = kind.String()

	for _, itemRaw := range contentRaw {
		item, ok := itemRaw.(map[string]interface{})
		if !ok || item == nil {
			continue
		}
		if typ, _ := item["type"].(string); typ != "text" {
			continue
		}
		text, ok := item["text"].(string)
		if !ok || text == "" {
			continue
		}

		var scrubbed string
		var hits int
		if policy.Mode != redactModeStrict && (isDiffTool || looksLikeUnifiedDiff(text)) {
			scrubbed, hits = r.RedactDiff(text)
			if hits > 0 {
				summary.Kind = "diff"
			}
		} else {
			scrubbed, hits = r.RedactCounted(kind, text)
		}

		if hits > 0 {
			item["text"] = scrubbed
			summary.Hits += hits
		}
	}

	if summary.Hits == 0 {
		return summary
	}

	meta, ok := obj["_meta"].(map[string]interface{})
	if !ok || meta == nil {
		meta = map[string]interface{}{}
		obj["_meta"] = meta
	}
	meta["switchyard_redaction"] = map[string]interface{}{
		"redacted": true,
		"hits":     summary.Hits,
		"kind":     summary.Kind,
	}
	return summary
}

// redactOutboundChatPayload scrubs secrets from `raw["messages"]` (and
// Anthropic `raw["system"]` if present) before forwarding to an upstream LLM,
// returning updated bodyBytes and total secret hits removed.
func redactOutboundChatPayload(
	raw map[string]interface{},
	bodyBytes []byte,
	policy redactPolicy,
	exactSecrets ...string,
) ([]byte, int) {
	if !policy.Enabled() || raw == nil {
		return bodyBytes, 0
	}

	r := newRequestRedactor(exactSecrets...)
	totalHits := 0

	redactText := func(role, text string) (string, int) {
		if text == "" {
			return text, 0
		}
		if policy.Mode == redactModeStrict {
			return r.RedactCounted(redact.TextKindConfig, text)
		}
		if looksLikeUnifiedDiff(text) {
			return r.RedactDiff(text)
		}
		if strings.EqualFold(role, "tool") {
			return r.RedactCounted(redact.TextKindOutput, text)
		}
		return r.RedactCounted(redact.TextKindSource, text)
	}

	redactContent := func(role string, content interface{}) (interface{}, int) {
		switch c := content.(type) {
		case string:
			return redactText(role, c)
		case []interface{}:
			hits := 0
			for _, partRaw := range c {
				part, ok := partRaw.(map[string]interface{})
				if !ok || part == nil {
					continue
				}
				if txt, ok := part["text"].(string); ok && txt != "" {
					ns, n := redactText(role, txt)
					if n > 0 {
						part["text"] = ns
						hits += n
					}
				}
				// Anthropic tool_result blocks may carry string or nested content.
				if typ, _ := part["type"].(string); typ == "tool_result" {
					if nested, ok := part["content"].(string); ok && nested != "" {
						ns, n := redactText("tool", nested)
						if n > 0 {
							part["content"] = ns
							hits += n
						}
					}
				}
			}
			return c, hits
		default:
			return content, 0
		}
	}

	if sys, exists := raw["system"]; exists {
		ns, n := redactContent("system", sys)
		if n > 0 {
			raw["system"] = ns
			totalHits += n
		}
	}

	if msgs, ok := raw["messages"].([]interface{}); ok {
		for _, mRaw := range msgs {
			m, ok := mRaw.(map[string]interface{})
			if !ok || m == nil {
				continue
			}
			role, _ := m["role"].(string)
			if content, exists := m["content"]; exists {
				nc, n := redactContent(role, content)
				if n > 0 {
					m["content"] = nc
					totalHits += n
				}
			}
		}
	}

	if totalHits == 0 {
		return bodyBytes, 0
	}
	nb, err := json.Marshal(raw)
	if err != nil {
		return bodyBytes, totalHits
	}
	return nb, totalHits
}

func setRedactionHeaders(w http.ResponseWriter, hits int, kind string) {
	if hits <= 0 || w == nil {
		return
	}
	w.Header().Set("X-Switchyard-Redacted-Count", strconv.Itoa(hits))
	if kind != "" {
		w.Header().Set("X-Switchyard-Redact-Kind", kind)
	}
}
