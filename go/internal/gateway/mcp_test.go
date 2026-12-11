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

	"github.com/wxm0394/Switchyard/internal/crypto"
	"github.com/wxm0394/Switchyard/internal/store"
)

func TestMCPGateway_EndToEndAggregationAndRouting(t *testing.T) {
	masterKey := bytes.Repeat([]byte{0x42}, 32)
	dbPath := filepath.Join(t.TempDir(), "mcp_test.db")
	st, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}

	_ = st.UpsertToken(store.ClientToken{
		ID: "tok-mcp", Name: "mcp-client", Token: "sk-portal-mcp-1", Active: true,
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

	// Mock Upstream MCP Server A: JSON responses + Mcp-Session-Id + custom auth header
	var srvASecretSeen atomic.Value
	var srvASessionSeen atomic.Value
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req mcpRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if sec := r.Header.Get("X-Upstream-Secret"); sec != "" {
			srvASecretSeen.Store(sec)
		}
		if sid := r.Header.Get("Mcp-Session-Id"); sid != "" {
			srvASessionSeen.Store(sid)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "upstream-session-A")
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
						{"name": "search_issues", "description": "Search GitHub issues"},
					},
				},
			})
		case "tools/call":
			var p struct {
				Name      string                 `json:"name"`
				Arguments map[string]interface{} `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]interface{}{
					"content": []map[string]interface{}{
						{"type": "text", "text": "called:" + p.Name + ":" + stringVal(p.Arguments["q"])},
					},
				},
			})
		}
	}))
	defer srvA.Close()

	// Mock Upstream MCP Server B: SSE (text/event-stream) JSON-RPC responses
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req mcpRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch req.Method {
		case "initialize":
			_, _ = w.Write([]byte(`event: message` + "\n" + `data: {"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26"}}` + "\n\n"))
		case "tools/list":
			_, _ = w.Write([]byte(`event: message` + "\n" + `data: {"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"query","description":"Run SQL query"}]}}` + "\n\n"))
		case "tools/call":
			var p struct {
				Name      string                 `json:"name"`
				Arguments map[string]interface{} `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			resBytes, _ := json.Marshal(map[string]interface{}{
				"jsonrpc": "2.0", "id": 3,
				"result": map[string]interface{}{
					"content": []map[string]interface{}{
						{"type": "text", "text": "sse-sql:" + p.Name + ":" + stringVal(p.Arguments["sql"])},
					},
				},
			})
			_, _ = w.Write([]byte("event: message\ndata: " + string(resBytes) + "\n\n"))
		}
	}))
	defer srvB.Close()

	// Mock Upstream MCP Server C: broken 500 server to verify graceful resilience
	srvC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream down", http.StatusInternalServerError)
	}))
	defer srvC.Close()

	// Register all three via Admin API (with encrypted headers on Server A)
	postAdmin := func(path string, payload map[string]interface{}) *httptest.ResponseRecorder {
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	rA := postAdmin("/api/gateway/mcp/servers", map[string]interface{}{
		"name": "GitHub", "url": srvA.URL, "toolPrefix": "gh",
		"headers": map[string]string{"X-Upstream-Secret": "super-secret-token"},
	})
	if rA.Code != http.StatusCreated {
		t.Fatalf("create server A failed: %d %s", rA.Code, rA.Body.String())
	}
	if strings.Contains(rA.Body.String(), "super-secret-token") {
		t.Fatalf("admin response must never leak raw upstream header secret")
	}
	var createdA map[string]interface{}
	_ = json.Unmarshal(rA.Body.Bytes(), &createdA)
	if createdA["hasHeaders"] != true {
		t.Fatalf("expected hasHeaders=true")
	}

	rB := postAdmin("/api/gateway/mcp/servers", map[string]interface{}{
		"name": "Analytics DB", "url": srvB.URL, "toolPrefix": "db",
	})
	if rB.Code != http.StatusCreated {
		t.Fatalf("create server B failed: %d %s", rB.Code, rB.Body.String())
	}
	rC := postAdmin("/api/gateway/mcp/servers", map[string]interface{}{
		"name": "Broken", "url": srvC.URL, "toolPrefix": "broken",
	})
	if rC.Code != http.StatusCreated {
		t.Fatalf("create server C failed: %d %s", rC.Code, rC.Body.String())
	}

	callMCP := func(tokenHeader, tokenVal string, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if tokenHeader != "" {
			req.Header.Set(tokenHeader, tokenVal)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Auth enforcement
	if rec := callMCP("", "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}

	// 2. initialize + notification
	initRec := callMCP("Authorization", "Bearer sk-portal-mcp-1", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	if initRec.Code != http.StatusOK || initRec.Header().Get("Mcp-Session-Id") == "" {
		t.Fatalf("initialize failed: code=%d sid=%q body=%s", initRec.Code, initRec.Header().Get("Mcp-Session-Id"), initRec.Body.String())
	}
	notifRec := callMCP("X-API-Key", "sk-portal-mcp-1", `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if notifRec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for notification, got %d", notifRec.Code)
	}

	// 3. tools/list aggregates healthy JSON + SSE upstreams and skips broken server
	listRec := callMCP("Authorization", "Bearer sk-portal-mcp-1", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if listRec.Code != http.StatusOK {
		t.Fatalf("tools/list failed: %d %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Result struct {
			Tools []mcpTool `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 2 {
		t.Fatalf("expected 2 aggregated tools, got %d: %+v", len(listResp.Result.Tools), listResp.Result.Tools)
	}
	if listResp.Result.Tools[0].Name != "db__query" || listResp.Result.Tools[1].Name != "gh__search_issues" {
		t.Fatalf("unexpected tool names: %+v", listResp.Result.Tools)
	}

	// 4. tools/call routes to JSON upstream A with decrypted header + cached session
	callA := callMCP("Authorization", "Bearer sk-portal-mcp-1", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"gh__search_issues","arguments":{"q":"streaming"}}}`)
	if callA.Code != http.StatusOK || !strings.Contains(callA.Body.String(), "called:search_issues:streaming") {
		t.Fatalf("tools/call A failed: %d %s", callA.Code, callA.Body.String())
	}
	if srvASecretSeen.Load() != "super-secret-token" {
		t.Fatalf("expected decrypted upstream header secret, got %v", srvASecretSeen.Load())
	}
	if srvASessionSeen.Load() != "upstream-session-A" {
		t.Fatalf("expected upstream Mcp-Session-Id reuse, got %v", srvASessionSeen.Load())
	}

	// 5. tools/call routes to SSE upstream B and parses SSE result
	callB := callMCP("X-API-Key", "sk-portal-mcp-1", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"db__query","arguments":{"sql":"SELECT 1"}}}`)
	if callB.Code != http.StatusOK || !strings.Contains(callB.Body.String(), "sse-sql:query:SELECT 1") {
		t.Fatalf("tools/call B failed: %d %s", callB.Code, callB.Body.String())
	}

	// 6. Unknown tool returns JSON-RPC -32602
	callUnknown := callMCP("Authorization", "Bearer sk-portal-mcp-1", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"nope__tool"}}`)
	if !strings.Contains(callUnknown.Body.String(), "-32602") {
		t.Fatalf("expected -32602 for unknown tool, got %s", callUnknown.Body.String())
	}

	// 7. Admin GET + refresh + DELETE
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/gateway/mcp/servers", nil))
	if getRec.Code != http.StatusOK || !strings.Contains(getRec.Body.String(), "Analytics DB") {
		t.Fatalf("GET /api/gateway/mcp/servers failed: %d %s", getRec.Code, getRec.Body.String())
	}
	idA := stringVal(createdA["id"])
	refreshRec := httptest.NewRecorder()
	mux.ServeHTTP(refreshRec, httptest.NewRequest(http.MethodPost, "/api/gateway/mcp/servers/"+idA+"/refresh", nil))
	if refreshRec.Code != http.StatusOK || !strings.Contains(refreshRec.Body.String(), `"toolCount":1`) {
		t.Fatalf("POST refresh failed: %d %s", refreshRec.Code, refreshRec.Body.String())
	}
	delRec := httptest.NewRecorder()
	mux.ServeHTTP(delRec, httptest.NewRequest(http.MethodDelete, "/api/gateway/mcp/servers/"+idA, nil))
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE failed: %d %s", delRec.Code, delRec.Body.String())
	}
}
