package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/wxm0394/Switchyard/internal/crypto"
	"github.com/wxm0394/Switchyard/internal/store"
)

func TestCompactToolOutput_CargoFoldsNoiseKeepsErrors(t *testing.T) {
	var b strings.Builder
	b.WriteString("\x1b[32m   Compiling\x1b[0m serde v1.0.210\n")
	b.WriteString("   Compiling tokio v1.41.0\n")
	b.WriteString("   Compiling reqwest v0.12.9\n")
	b.WriteString("   Compiling switchyard v0.1.0\n")
	b.WriteString("running 5 tests\n")
	b.WriteString("test a::t1 ... ok\n")
	b.WriteString("test a::t2 ... ok\n")
	b.WriteString("test a::t3 ... ok\n")
	b.WriteString("test a::t4 ... FAILED\n")
	b.WriteString("failures:\n")
	b.WriteString("---- a::t4 stdout ----\n")
	b.WriteString("thread 'a::t4' panicked at src/lib.rs:42:5: assertion failed\n")
	b.WriteString("test result: FAILED. 3 passed; 1 failed; 0 ignored\n")

	out := CompactToolOutput(b.String(), defaultMCPCompactMaxBytes)
	if !out.Compacted {
		t.Fatalf("expected cargo output to be compacted")
	}
	if out.Framework != "cargo" {
		t.Fatalf("expected framework=cargo, got %q", out.Framework)
	}
	if out.FoldedLines != 7 {
		t.Fatalf("expected 7 folded lines (4 compiling + 3 ok), got %d", out.FoldedLines)
	}
	if strings.Contains(out.Text, "\x1b[") {
		t.Fatalf("ANSI escape codes should be stripped")
	}
	for _, mustKeep := range []string{"test a::t4 ... FAILED", "panicked at src/lib.rs:42:5", "test result: FAILED"} {
		if !strings.Contains(out.Text, mustKeep) {
			t.Fatalf("missing high-signal line %q in:\n%s", mustKeep, out.Text)
		}
	}
}

func TestCompactToolOutput_PytestAndGoAndJS(t *testing.T) {
	// pytest
	pytestOut := strings.Join([]string{
		"=== test session starts ===",
		"tests/test_a.py::test_1 PASSED [ 25%]",
		"tests/test_a.py::test_2 PASSED [ 50%]",
		"tests/test_a.py::test_3 PASSED [ 75%]",
		"tests/test_a.py::test_4 FAILED [100%]",
		"=== FAILURES ===",
		"AssertionError: expected 200 got 500",
	}, "\n")
	p := CompactToolOutput(pytestOut, defaultMCPCompactMaxBytes)
	if !p.Compacted || p.Framework != "pytest" || p.FoldedLines != 3 {
		t.Fatalf("unexpected pytest compaction: %+v", p)
	}
	if !strings.Contains(p.Text, "AssertionError: expected 200 got 500") {
		t.Fatalf("pytest failure dropped: %s", p.Text)
	}

	// go test
	goOut := strings.Join([]string{
		"=== RUN   TestOne",
		"--- PASS: TestOne (0.00s)",
		"=== RUN   TestTwo",
		"--- PASS: TestTwo (0.00s)",
		"=== RUN   TestThree",
		"--- FAIL: TestThree (0.01s)",
		"    foo_test.go:19: got 1 want 2",
		"FAIL\tgithub.com/wxm0394/Switchyard/internal/gateway\t0.02s",
	}, "\n")
	g := CompactToolOutput(goOut, defaultMCPCompactMaxBytes)
	if !g.Compacted || g.Framework != "go_test" || g.FoldedLines < 5 {
		t.Fatalf("unexpected go_test compaction: %+v", g)
	}
	if !strings.Contains(g.Text, "--- FAIL: TestThree") || !strings.Contains(g.Text, "foo_test.go:19") {
		t.Fatalf("go_test failure dropped: %s", g.Text)
	}

	// js/ts test
	jsOut := strings.Join([]string{
		"PASS src/a.test.ts",
		"PASS src/b.test.ts",
		"PASS src/c.test.ts",
		"FAIL src/d.test.ts",
		"src/d.ts(10,3): error TS2322: Type 'string' is not assignable to type 'number'.",
	}, "\n")
	j := CompactToolOutput(jsOut, defaultMCPCompactMaxBytes)
	if !j.Compacted || j.Framework != "js_test" || j.FoldedLines != 3 {
		t.Fatalf("unexpected js_test compaction: %+v", j)
	}
	if !strings.Contains(j.Text, "error TS2322") {
		t.Fatalf("js_test error dropped: %s", j.Text)
	}
}

func TestCompactToolOutput_ShortVerbatimAndUTF8RedactionSafety(t *testing.T) {
	// Short non-noisy JSON should pass through untouched.
	shortJSON := `{"status":"ok","items":[1,2,3]}`
	res := CompactToolOutput(shortJSON, defaultMCPCompactMaxBytes)
	if res.Compacted || res.Text != shortJSON {
		t.Fatalf("short output should remain untouched, got compacted=%v text=%q", res.Compacted, res.Text)
	}

	// Oversized UTF-8 + [REDACTED_SECRET] payload must never split runes or redaction tokens.
	var big strings.Builder
	for i := 0; i < 120; i++ {
		big.WriteString(fmt.Sprintf("第%03d行日志 token=[REDACTED_API_KEY_%03d] 详情内容填充测试数据\n", i, i))
	}
	bounded := CompactToolOutput(big.String(), 1024)
	if !bounded.Compacted || bounded.TrimmedBytes == 0 {
		t.Fatalf("expected oversized generic output to be trimmed: %+v", bounded)
	}
	if !utf8.ValidString(bounded.Text) {
		t.Fatalf("compacted output contains invalid UTF-8")
	}
	if len(bounded.Text) > 1024 {
		t.Fatalf("expected compacted output <= 1024 bytes, got %d", len(bounded.Text))
	}
	// Ensure no torn [REDACTED marker
	for idx := 0; idx < len(bounded.Text); {
		pos := strings.Index(bounded.Text[idx:], "[REDACTED")
		if pos < 0 {
			break
		}
		abs := idx + pos
		end := strings.IndexByte(bounded.Text[abs:], ']')
		if end < 0 {
			t.Fatalf("torn [REDACTED marker found in output:\n%s", bounded.Text)
		}
		idx = abs + end + 1
	}
}

func TestMCPGateway_EndToEndOutputCompactionAndOptOut(t *testing.T) {
	masterKey := bytes.Repeat([]byte{0x42}, 32)
	dbPath := filepath.Join(t.TempDir(), "mcp_compact_test.db")
	st, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	_ = st.UpsertToken(store.ClientToken{
		ID: "tok-mcp-c", Name: "mcp-compact-client", Token: "sk-portal-mcp-compact", Active: true,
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

	// Build a noisy cargo output payload > 12 KiB
	var noisy strings.Builder
	for i := 0; i < 40; i++ {
		noisy.WriteString(fmt.Sprintf("   Compiling crate_%02d v0.1.0\n", i))
	}
	for i := 0; i < 300; i++ {
		noisy.WriteString(fmt.Sprintf("test suite::case_%03d ... ok\n", i))
	}
	noisy.WriteString("test suite::case_fail ... FAILED\n")
	noisy.WriteString("test result: FAILED. 300 passed; 1 failed; 0 ignored\n")
	rawNoisy := noisy.String()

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
						{"type": "text", "text": rawNoisy},
					},
				},
			})
		}
	}))
	defer upstream.Close()

	// Register upstream server
	regBody, _ := json.Marshal(map[string]interface{}{
		"name": "Runner", "url": upstream.URL, "toolPrefix": "ci",
	})
	regReq := httptest.NewRequest(http.MethodPost, "/api/gateway/mcp/servers", bytes.NewReader(regBody))
	regReq.Header.Set("Content-Type", "application/json")
	regRec := httptest.NewRecorder()
	mux.ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register upstream failed: %d %s", regRec.Code, regRec.Body.String())
	}

	callTool := func(headers map[string]string) *httptest.ResponseRecorder {
		body := `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"ci__run_tests","arguments":{}}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-portal-mcp-compact")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Default enabled: compacts noisy cargo output and sets headers + _meta.switchyard_compaction
	rec := callTool(nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/call failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Switchyard-Compacted") != "true" {
		t.Fatalf("expected X-Switchyard-Compacted=true, got %q", rec.Header().Get("X-Switchyard-Compacted"))
	}
	if rec.Header().Get("X-Switchyard-Compact-Framework") != "cargo" {
		t.Fatalf("expected X-Switchyard-Compact-Framework=cargo, got %q", rec.Header().Get("X-Switchyard-Compact-Framework"))
	}
	var rpcResp struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Meta map[string]interface{} `json:"_meta"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rpcResp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(rpcResp.Result.Content) != 1 {
		t.Fatalf("expected 1 content block, got %d", len(rpcResp.Result.Content))
	}
	gotText := rpcResp.Result.Content[0].Text
	if len(gotText) >= len(rawNoisy)/2 {
		t.Fatalf("expected significant compaction: raw=%d got=%d", len(rawNoisy), len(gotText))
	}
	if !strings.Contains(gotText, "test suite::case_fail ... FAILED") {
		t.Fatalf("expected failure line preserved in compacted output:\n%s", gotText)
	}
	if _, ok := rpcResp.Result.Meta["switchyard_compaction"]; !ok {
		t.Fatalf("expected _meta.switchyard_compaction to be populated")
	}

	// 2. Opt-out via X-Switchyard-Compact: off returns full raw text with no compaction header
	rawRec := callTool(map[string]string{"X-Switchyard-Compact": "off"})
	if rawRec.Header().Get("X-Switchyard-Compacted") != "" {
		t.Fatalf("expected no compaction header when opted out, got %q", rawRec.Header().Get("X-Switchyard-Compacted"))
	}
	var rawResp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	_ = json.Unmarshal(rawRec.Body.Bytes(), &rawResp)
	if len(rawResp.Result.Content) != 1 || rawResp.Result.Content[0].Text != rawNoisy {
		t.Fatalf("expected exact raw output when opted out")
	}
}
