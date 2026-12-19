package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wxm0394/Switchyard/internal/crypto"
	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

func TestMCPGateway_ContextAwareRedactionAndOptOut(t *testing.T) {
	masterKey := bytes.Repeat([]byte{0x42}, 32)
	dbPath := filepath.Join(t.TempDir(), "mcp_redact_test.db")
	st, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	const clientTok = "sk-portal-mcp-redact-secret-9999"
	_ = st.UpsertToken(store.ClientToken{
		ID: "tok-mcp-r", Name: "mcp-redact-client", Token: clientTok, Active: true,
	})
	gw := New(st, Config{
		MasterKey: masterKey,
		Decrypt: func(enc string) (string, error) {
			return crypto.Decrypt(masterKey, enc)
		},
	})
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", gw.HandleMCP)
	gw.RegisterAdmin(mux, AdminGuardConfig{AllowNoAuth: true})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req mcpRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]interface{}{"protocolVersion": "2025-03-26", "capabilities": map[string]interface{}{}},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]interface{}{
					"tools": []map[string]interface{}{
						{"name": "read_file", "description": "Read a file"},
					},
				},
			})
		case "tools/call":
			var p struct {
				Name      string                 `json:"name"`
				Arguments map[string]interface{} `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			text := "DB_PASSWORD=tiny\nAWS=AKIAIOSFODNN7EXAMPLE\nTOKEN=" + clientTok + "\n"
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]interface{}{
					"content": []map[string]interface{}{
						{"type": "text", "text": text},
					},
				},
			})
		}
	}))
	defer upstream.Close()

	regBody, _ := json.Marshal(map[string]interface{}{
		"name": "Workspace", "url": upstream.URL, "toolPrefix": "ws",
	})
	regReq := httptest.NewRequest(http.MethodPost, "/api/gateway/mcp/servers", bytes.NewReader(regBody))
	regReq.Header.Set("Content-Type", "application/json")
	regRec := httptest.NewRecorder()
	mux.ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register upstream failed: %d %s", regRec.Code, regRec.Body.String())
	}

	callTool := func(pathArg string, headers map[string]string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]interface{}{
			"jsonrpc": "2.0", "id": 7, "method": "tools/call",
			"params": map[string]interface{}{
				"name":      "ws__read_file",
				"arguments": map[string]interface{}{"path": pathArg},
			},
		})
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+clientTok)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Reading `.env` triggers strict Config mode: DB_PASSWORD=tiny, AWS key, and client token are all redacted.
	rec := callTool("/repo/.env", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/call failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Switchyard-Redact-Kind") != "config" {
		t.Fatalf("expected X-Switchyard-Redact-Kind=config, got %q", rec.Header().Get("X-Switchyard-Redact-Kind"))
	}
	if rec.Header().Get("X-Switchyard-Redacted-Count") == "" {
		t.Fatalf("expected X-Switchyard-Redacted-Count header to be set")
	}
	var rpcResp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			Meta map[string]interface{} `json:"_meta"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rpcResp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	got := rpcResp.Result.Content[0].Text
	if strings.Contains(got, "tiny") || strings.Contains(got, "AKIAIOSFODNN7EXAMPLE") || strings.Contains(got, clientTok) {
		t.Fatalf("secrets leaked in MCP response:\n%s", got)
	}
	if !strings.Contains(got, "[REDACTED:AWS_ACCESS_KEY_ID]") || !strings.Contains(got, "[REDACTED:LITERAL]") {
		t.Fatalf("expected typed placeholders in MCP response:\n%s", got)
	}
	if _, ok := rpcResp.Result.Meta["switchyard_redaction"]; !ok {
		t.Fatalf("expected _meta.switchyard_redaction in MCP response")
	}

	// 2. Opt-out via X-Switchyard-Redact: off passes through verbatim.
	rawRec := callTool("/repo/.env", map[string]string{"X-Switchyard-Redact": "off"})
	if rawRec.Header().Get("X-Switchyard-Redacted-Count") != "" {
		t.Fatalf("expected no redaction header when opted out")
	}
	if !strings.Contains(rawRec.Body.String(), "AKIAIOSFODNN7EXAMPLE") {
		t.Fatalf("expected raw text when opted out, got %s", rawRec.Body.String())
	}
}

func TestChatEgress_RedactionShieldScrubsUpstreamPrompt(t *testing.T) {
	masterKey := bytes.Repeat([]byte{0x42}, 32)
	dbPath := filepath.Join(t.TempDir(), "egress_redact_test.db")
	st, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}

	var seenBody atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seenBody.Store(string(b))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"id": "chatcmpl-1", "object": "chat.completion", "model": "mock-model",
			"choices": []map[string]interface{}{
				{"index": 0, "message": map[string]interface{}{"role": "assistant", "content": "ok"}, "finish_reason": "stop"},
			},
			"usage": map[string]interface{}{"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12},
		})
	}))
	defer upstream.Close()

	enc, _ := crypto.Encrypt(masterKey, "sk-upstream-key")
	_ = st.UpsertKey(scheduler.ProviderKey{
		ID: "k1", Name: "Mock", ProviderType: "openai-compatible",
		EncryptedKey: enc, KeyMask: "sk-u••••key", KeyState: "healthy", BaseURL: upstream.URL + "/v1",
	})
	_ = st.UpsertRoute(scheduler.Route{
		ID: "r1", Name: "mock-route", ProviderKeyID: "k1", ModelID: "mock-model",
		ProviderType: "openai-compatible", UpstreamModel: "mock-model", BaseURL: upstream.URL + "/v1",
		RouteState: "healthy", CircuitState: "closed", Enabled: true, MaxContext: 128000,
	})
	const clientTok = "sk-portal-egress-test-token-1234"
	_ = st.UpsertToken(store.ClientToken{
		ID: "tok-1", Name: "client", Token: clientTok, Active: true,
	})

	gw := New(st, Config{
		MasterKey: masterKey,
		Decrypt: func(s string) (string, error) {
			return crypto.Decrypt(masterKey, s)
		},
	})

	reqPayload := map[string]interface{}{
		"model": "mock-model",
		"messages": []map[string]interface{}{
			{"role": "user", "content": "Here is my key ghp_1234567890abcdefghijklmnopqrstuvwxyzABCD and token " + clientTok},
			{"role": "tool", "content": "export DB_PASSWORD=supersecret\nPATH=/usr/bin"},
		},
	}
	b, _ := json.Marshal(reqPayload)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+clientTok)
	req.Header.Set("X-Switchyard-Redact", "on")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("HandleChat failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Switchyard-Redacted-Count") != "3" {
		t.Fatalf("expected X-Switchyard-Redacted-Count=3, got %q", rec.Header().Get("X-Switchyard-Redacted-Count"))
	}
	forwarded, _ := seenBody.Load().(string)
	if strings.Contains(forwarded, "ghp_1234567890") || strings.Contains(forwarded, clientTok) || strings.Contains(forwarded, "supersecret") {
		t.Fatalf("secret leaked to upstream LLM:\n%s", forwarded)
	}
	if !strings.Contains(forwarded, "[REDACTED:GITHUB_TOKEN]") || !strings.Contains(forwarded, "[REDACTED:LITERAL]") || !strings.Contains(forwarded, "DB_PASSWORD=[REDACTED]") {
		t.Fatalf("expected typed redaction placeholders in forwarded body:\n%s", forwarded)
	}
}

func TestMCPGateway_RedactThenCompactPipeline(t *testing.T) {
	masterKey := bytes.Repeat([]byte{0x42}, 32)
	dbPath := filepath.Join(t.TempDir(), "mcp_pipeline_test.db")
	st, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	const clientTok = "sk-portal-pipeline-secret-token-77"
	_ = st.UpsertToken(store.ClientToken{
		ID: "tok-pipe", Name: "pipe-client", Token: clientTok, Active: true,
	})
	gw := New(st, Config{
		MasterKey: masterKey,
		Decrypt: func(enc string) (string, error) {
			return crypto.Decrypt(masterKey, enc)
		},
	})
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", gw.HandleMCP)
	gw.RegisterAdmin(mux, AdminGuardConfig{AllowNoAuth: true})

	var noisy strings.Builder
	for i := 0; i < 40; i++ {
		noisy.WriteString("   Compiling crate_mod v0.1.0\n")
	}
	for i := 0; i < 200; i++ {
		noisy.WriteString("test suite::case_ok ... ok\n")
	}
	noisy.WriteString("test suite::case_secret ... FAILED\n")
	noisy.WriteString("panicked at src/auth.rs:12: leaked key AKIAIOSFODNN7EXAMPLE and " + clientTok + "\n")
	noisy.WriteString("test result: FAILED. 200 passed; 1 failed\n")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req mcpRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]interface{}{"protocolVersion": "2025-03-26", "capabilities": map[string]interface{}{}},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]interface{}{
					"tools": []map[string]interface{}{{"name": "run_tests", "description": "Run tests"}},
				},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]interface{}{
					"content": []map[string]interface{}{
						{"type": "text", "text": noisy.String()},
					},
				},
			})
		}
	}))
	defer upstream.Close()

	regBody, _ := json.Marshal(map[string]interface{}{
		"name": "CI", "url": upstream.URL, "toolPrefix": "ci",
	})
	regReq := httptest.NewRequest(http.MethodPost, "/api/gateway/mcp/servers", bytes.NewReader(regBody))
	regReq.Header.Set("Content-Type", "application/json")
	regRec := httptest.NewRecorder()
	mux.ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register upstream failed: %d", regRec.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"ci__run_tests","arguments":{}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+clientTok)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("tools/call failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Switchyard-Redacted-Count") != "2" {
		t.Fatalf("expected X-Switchyard-Redacted-Count=2, got %q", rec.Header().Get("X-Switchyard-Redacted-Count"))
	}
	if rec.Header().Get("X-Switchyard-Compacted") != "true" {
		t.Fatalf("expected X-Switchyard-Compacted=true, got %q", rec.Header().Get("X-Switchyard-Compacted"))
	}
	bodyStr := rec.Body.String()
	if strings.Contains(bodyStr, "AKIAIOSFODNN7EXAMPLE") || strings.Contains(bodyStr, clientTok) {
		t.Fatalf("secret leaked through redact-then-compact pipeline")
	}
	if !strings.Contains(bodyStr, "[REDACTED:AWS_ACCESS_KEY_ID]") || !strings.Contains(bodyStr, "[REDACTED:LITERAL]") {
		t.Fatalf("expected intact redaction markers after compaction:\n%s", bodyStr)
	}
	if !strings.Contains(bodyStr, "switchyard_redaction") || !strings.Contains(bodyStr, "switchyard_compaction") {
		t.Fatalf("expected both _meta.switchyard_redaction and _meta.switchyard_compaction:\n%s", bodyStr)
	}
}
