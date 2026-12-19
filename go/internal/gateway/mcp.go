package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wxm0394/Switchyard/internal/store"
)

const (
	mcpProtocolVersionDefault = "2025-03-26"
	mcpToolCacheTTL           = 60 * time.Second
	mcpDefaultTimeoutMs       = 15000
	mcpMaxBodyBytes           = 4 * 1024 * 1024
)

type mcpRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpRPCError struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

type mcpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  interface{}     `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpTool struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description,omitempty"`
	InputSchema map[string]interface{} `json:"inputSchema,omitempty"`
	Annotations map[string]interface{} `json:"annotations,omitempty"`
}

type mcpToolRoute struct {
	ServerID     string
	OriginalName string
	ExposedName  string
}

type mcpServerCache struct {
	tools      []mcpTool
	fetchedAt  time.Time
	lastErr    string
	sessionID  string
	toolPrefix string
}

type mcpRuntime struct {
	mu      sync.RWMutex
	servers map[string]*mcpServerCache
	routes  map[string]mcpToolRoute // exposed tool name -> route
}

func (g *Gateway) mcpRT() *mcpRuntime {
	g.mcpMu.Lock()
	defer g.mcpMu.Unlock()
	if g.mcpState == nil {
		g.mcpState = &mcpRuntime{
			servers: map[string]*mcpServerCache{},
			routes:  map[string]mcpToolRoute{},
		}
	}
	return g.mcpState
}

func (rt *mcpRuntime) invalidate(serverID string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	delete(rt.servers, serverID)
	for k, r := range rt.routes {
		if r.ServerID == serverID {
			delete(rt.routes, k)
		}
	}
}

func sanitizeMCPPrefix(prefix, name string) string {
	raw := strings.TrimSpace(prefix)
	if raw == "" {
		raw = strings.TrimSpace(name)
	}
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range strings.ToLower(raw) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-':
			b.WriteRune(r)
		case r == ' ' || r == '.' || r == '/':
			b.WriteRune('_')
		}
	}
	return strings.Trim(b.String(), "_-")
}

func exposeMCPToolName(prefix, orig string) string {
	if prefix == "" {
		return orig
	}
	return prefix + "__" + orig
}

func (g *Gateway) decryptMCPHeaders(srv store.MCPServer) (map[string]string, error) {
	if strings.TrimSpace(srv.HeadersEncrypted) == "" {
		return nil, nil
	}
	plain, err := g.decrypt(srv.HeadersEncrypted)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	if err := json.Unmarshal([]byte(plain), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func writeMCPRPC(w http.ResponseWriter, status int, resp mcpRPCResponse) {
	if resp.JSONRPC == "" {
		resp.JSONRPC = "2.0"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

func setMCPCORSHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-API-Key, Mcp-Session-Id, X-Switchyard-Redact, X-Switchyard-Compact, X-Switchyard-Compact-Max-Bytes, X-Switchyard-Cache, X-Switchyard-Cache-TTL")
	w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id, X-Switchyard-Redacted-Count, X-Switchyard-Redact-Kind, X-Switchyard-Compacted, X-Switchyard-Compact-Saved-Bytes, X-Switchyard-Compact-Framework, X-Switchyard-Cache, X-Switchyard-Cache-Key, X-Switchyard-Cache-Age")
}

// authenticateMCPClient validates a Switchyard client token from either
// Authorization: Bearer <tok> or x-api-key: <tok>.
func (g *Gateway) authenticateMCPClient(r *http.Request) (*store.ClientToken, int, string) {
	tok := ""
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
			tok = strings.TrimSpace(auth[7:])
		}
	}
	if tok == "" {
		tok = strings.TrimSpace(r.Header.Get("X-API-Key"))
	}
	if tok == "" {
		return nil, http.StatusUnauthorized, "Missing client token (Authorization: Bearer or X-API-Key)"
	}
	ct, err := g.Store.GetTokenByValue(tok)
	if err != nil || ct == nil || !ct.Active {
		return nil, http.StatusUnauthorized, "Invalid or inactive client token"
	}
	cfg, _ := g.Store.GetConfig()
	if !g.checkRateLimit(ct.ID, cfg.RateLimitRPM) {
		return nil, http.StatusTooManyRequests, "Client token rate limit exceeded"
	}
	return ct, http.StatusOK, ""
}

// HandleMCP serves the unified Streamable HTTP MCP endpoint (/mcp and /api/mcp).
func (g *Gateway) HandleMCP(w http.ResponseWriter, r *http.Request) {
	setMCPCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "MCP endpoint requires POST"})
		return
	}

	mcpClientToken, status, msg := g.authenticateMCPClient(r)
	if status != http.StatusOK {
		writeJSON(w, status, map[string]interface{}{"error": msg})
		return
	}

	body, err := readBounded(r.Body, maxMCPBodyBytes(), "mcp request body")
	if err != nil {
		status := http.StatusBadRequest
		if isByteBudgetError(err) {
			status = http.StatusRequestEntityTooLarge
		}
		writeMCPRPC(w, status, mcpRPCResponse{
			Error: &mcpRPCError{Code: -32700, Message: err.Error()},
		})
		return
	}

	var req mcpRPCRequest
	if err := json.Unmarshal(body, &req); err != nil || strings.TrimSpace(req.Method) == "" {
		writeMCPRPC(w, http.StatusBadRequest, mcpRPCResponse{
			Error: &mcpRPCError{Code: -32600, Message: "Invalid JSON-RPC 2.0 request"},
		})
		return
	}

	// JSON-RPC notification (no id): accept with 202 and empty body.
	isNotification := len(bytes.TrimSpace(req.ID)) == 0 || string(bytes.TrimSpace(req.ID)) == "null"
	if isNotification || strings.HasPrefix(req.Method, "notifications/") {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		proto := mcpProtocolVersionDefault
		var initParams struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 && json.Unmarshal(req.Params, &initParams) == nil && strings.TrimSpace(initParams.ProtocolVersion) != "" {
			proto = strings.TrimSpace(initParams.ProtocolVersion)
		}
		sid := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))
		if sid == "" {
			sid = "sw-mcp-" + newRequestID()
		}
		w.Header().Set("Mcp-Session-Id", sid)
		writeMCPRPC(w, http.StatusOK, mcpRPCResponse{
			ID: req.ID,
			Result: map[string]interface{}{
				"protocolVersion": proto,
				"capabilities": map[string]interface{}{
					"tools": map[string]interface{}{"listChanged": true},
				},
				"serverInfo": map[string]interface{}{
					"name":    "Switchyard MCP Gateway",
					"version": "1.0.0",
				},
			},
		})
	case "ping":
		writeMCPRPC(w, http.StatusOK, mcpRPCResponse{ID: req.ID, Result: map[string]interface{}{}})
	case "tools/list":
		tools := g.listAggregatedMCPTools(r.Context(), false)
		writeMCPRPC(w, http.StatusOK, mcpRPCResponse{
			ID:     req.ID,
			Result: map[string]interface{}{"tools": tools},
		})
	case "tools/call":
		var params struct {
			Name      string                 `json:"name"`
			Arguments map[string]interface{} `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
			writeMCPRPC(w, http.StatusOK, mcpRPCResponse{
				ID:    req.ID,
				Error: &mcpRPCError{Code: -32602, Message: "tools/call requires params.name"},
			})
			return
		}
		toolName := strings.TrimSpace(params.Name)
		mcpCachePol := resolveMCPCachePolicy(r)
		mcpCacheKey := ""
		if mcpCachePol.Enabled {
			mcpCacheKey = computeMCPCacheKey(toolName, params.Arguments)
			if mcpCacheKey != "" {
				if ent, hit := g.respCache().Get(mcpCacheKey); hit {
					var cachedRes interface{}
					if json.Unmarshal(ent.body, &cachedRes) == nil {
						w.Header().Set("X-Switchyard-Cache", "HIT")
						w.Header().Set("X-Switchyard-Cache-Key", mcpCacheKey[:12])
						w.Header().Set("X-Switchyard-Cache-Age", strconv.Itoa(int(time.Since(ent.createdAt).Seconds())))
						writeMCPRPC(w, http.StatusOK, mcpRPCResponse{ID: req.ID, Result: cachedRes})
						return
					}
				}
				w.Header().Set("X-Switchyard-Cache", "MISS")
				w.Header().Set("X-Switchyard-Cache-Key", mcpCacheKey[:12])
			}
		}
		res, rpcErr := g.callUpstreamMCPTool(r.Context(), toolName, params.Arguments)
		if rpcErr != nil {
			writeMCPRPC(w, http.StatusOK, mcpRPCResponse{ID: req.ID, Error: rpcErr})
			return
		}
		// Pipeline order: redact FIRST (before any line folding or head/tail
		// truncation can split a PEM block or secret), then compact.
		clientSecret := ""
		if mcpClientToken != nil {
			clientSecret = mcpClientToken.Token
		}
		if rsum := redactMCPToolResult(res, toolName, params.Arguments, mcpRedactPolicyFromRequest(r), clientSecret); rsum.Hits > 0 {
			setRedactionHeaders(w, rsum.Hits, rsum.Kind)
		}
		compactOpts := mcpCompactOptionsFromRequest(r)
		if compactOpts.Enabled {
			if stats := compactMCPToolResult(res, compactOpts.MaxBytes); stats.Compacted {
				w.Header().Set("X-Switchyard-Compacted", "true")
				w.Header().Set("X-Switchyard-Compact-Saved-Bytes", strconv.Itoa(stats.SavedBytes()))
				if stats.Framework != "" {
					w.Header().Set("X-Switchyard-Compact-Framework", stats.Framework)
				}
			}
		}
		if mcpCachePol.Enabled && mcpCacheKey != "" {
			if encoded, encErr := encodeJSONBounded(res, defaultMaxCacheEntryBytes, "mcp cache entry"); encErr == nil {
				g.respCache().Set(mcpCacheKey, http.StatusOK, toolName, encoded, mcpCachePol.TTL)
			}
		}
		writeMCPRPC(w, http.StatusOK, mcpRPCResponse{ID: req.ID, Result: res})
	case "resources/list":
		writeMCPRPC(w, http.StatusOK, mcpRPCResponse{
			ID:     req.ID,
			Result: map[string]interface{}{"resources": []interface{}{}},
		})
	case "prompts/list":
		writeMCPRPC(w, http.StatusOK, mcpRPCResponse{
			ID:     req.ID,
			Result: map[string]interface{}{"prompts": []interface{}{}},
		})
	default:
		writeMCPRPC(w, http.StatusOK, mcpRPCResponse{
			ID:    req.ID,
			Error: &mcpRPCError{Code: -32601, Message: fmt.Sprintf("Method not found: %s", req.Method)},
		})
	}
}

func (g *Gateway) listAggregatedMCPTools(ctx context.Context, forceRefresh bool) []mcpTool {
	servers, err := g.Store.ListMCPServers()
	if err != nil {
		return []mcpTool{}
	}
	rt := g.mcpRT()
	enabled := make([]store.MCPServer, 0, len(servers))
	for _, s := range servers {
		if s.Enabled && strings.TrimSpace(s.URL) != "" {
			enabled = append(enabled, s)
		}
	}

	var wg sync.WaitGroup
	for _, srv := range enabled {
		srv := srv
		if !forceRefresh {
			rt.mu.RLock()
			cached, ok := rt.servers[srv.ID]
			fresh := ok && time.Since(cached.fetchedAt) < mcpToolCacheTTL && cached.lastErr == ""
			rt.mu.RUnlock()
			if fresh {
				continue
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = g.syncMCPServerTools(ctx, srv)
		}()
	}
	wg.Wait()

	rt.mu.Lock()
	defer rt.mu.Unlock()
	newRoutes := map[string]mcpToolRoute{}
	all := make([]mcpTool, 0)
	for _, srv := range enabled {
		entry, ok := rt.servers[srv.ID]
		if !ok {
			continue
		}
		prefix := sanitizeMCPPrefix(srv.ToolPrefix, srv.Name)
		for _, t := range entry.tools {
			exposed := exposeMCPToolName(prefix, t.Name)
			// Disambiguate rare collision across servers with identical prefixes.
			if _, exists := newRoutes[exposed]; exists {
				exposed = exposeMCPToolName(sanitizeMCPPrefix(srv.ID, srv.ID), t.Name)
			}
			tCopy := t
			tCopy.Name = exposed
			all = append(all, tCopy)
			newRoutes[exposed] = mcpToolRoute{
				ServerID:     srv.ID,
				OriginalName: t.Name,
				ExposedName:  exposed,
			}
		}
	}
	rt.routes = newRoutes
	sort.Slice(all, func(i, j int) bool { return all[i].Name < all[j].Name })
	return all
}

func (g *Gateway) syncMCPServerTools(ctx context.Context, srv store.MCPServer) ([]mcpTool, error) {
	rt := g.mcpRT()
	sessionID, err := g.ensureUpstreamMCPSession(ctx, srv, false)
	if err != nil {
		rt.mu.Lock()
		prev := rt.servers[srv.ID]
		if prev == nil {
			prev = &mcpServerCache{}
			rt.servers[srv.ID] = prev
		}
		prev.lastErr = err.Error()
		prev.fetchedAt = time.Now()
		rt.mu.Unlock()
		return nil, err
	}

	rawRes, newSID, rpcErr, httpStatus, callErr := g.doUpstreamMCPRPC(ctx, srv, sessionID, "tools/list", map[string]interface{}{})
	if (callErr != nil || httpStatus == http.StatusNotFound) && sessionID != "" {
		// Retry once with a fresh session in case the upstream expired the old session.
		if freshSID, initErr := g.ensureUpstreamMCPSession(ctx, srv, true); initErr == nil {
			sessionID = freshSID
			rawRes, newSID, rpcErr, _, callErr = g.doUpstreamMCPRPC(ctx, srv, sessionID, "tools/list", map[string]interface{}{})
		}
	}
	if newSID != "" {
		sessionID = newSID
	}
	if callErr != nil || rpcErr != nil {
		msg := ""
		if callErr != nil {
			msg = callErr.Error()
		} else {
			msg = rpcErr.Message
		}
		rt.mu.Lock()
		prev := rt.servers[srv.ID]
		if prev == nil {
			prev = &mcpServerCache{}
			rt.servers[srv.ID] = prev
		}
		prev.lastErr = msg
		prev.fetchedAt = time.Now()
		rt.mu.Unlock()
		return nil, fmt.Errorf("%s", msg)
	}

	var parsed struct {
		Tools []mcpTool `json:"tools"`
	}
	if err := json.Unmarshal(rawRes, &parsed); err != nil {
		rt.mu.Lock()
		rt.servers[srv.ID] = &mcpServerCache{fetchedAt: time.Now(), lastErr: "invalid tools/list payload: " + err.Error(), sessionID: sessionID}
		rt.mu.Unlock()
		return nil, err
	}

	rt.mu.Lock()
	rt.servers[srv.ID] = &mcpServerCache{
		tools:      parsed.Tools,
		fetchedAt:  time.Now(),
		lastErr:    "",
		sessionID:  sessionID,
		toolPrefix: sanitizeMCPPrefix(srv.ToolPrefix, srv.Name),
	}
	rt.mu.Unlock()
	return parsed.Tools, nil
}

func (g *Gateway) ensureUpstreamMCPSession(ctx context.Context, srv store.MCPServer, forceNew bool) (string, error) {
	rt := g.mcpRT()
	if !forceNew {
		rt.mu.RLock()
		if entry, ok := rt.servers[srv.ID]; ok && entry.sessionID != "" {
			sid := entry.sessionID
			rt.mu.RUnlock()
			return sid, nil
		}
		rt.mu.RUnlock()
	}
	params := map[string]interface{}{
		"protocolVersion": mcpProtocolVersionDefault,
		"capabilities":    map[string]interface{}{},
		"clientInfo": map[string]interface{}{
			"name":    "Switchyard",
			"version": "1.0.0",
		},
	}
	_, sid, rpcErr, _, err := g.doUpstreamMCPRPC(ctx, srv, "", "initialize", params)
	if err != nil {
		return "", err
	}
	if rpcErr != nil {
		return "", fmt.Errorf("upstream initialize failed: %s", rpcErr.Message)
	}
	// Best-effort notifications/initialized per MCP lifecycle.
	_ = g.sendUpstreamMCPNotification(ctx, srv, sid, "notifications/initialized")
	return sid, nil
}

func (g *Gateway) callUpstreamMCPTool(ctx context.Context, exposedName string, arguments map[string]interface{}) (interface{}, *mcpRPCError) {
	rt := g.mcpRT()
	rt.mu.RLock()
	route, ok := rt.routes[exposedName]
	rt.mu.RUnlock()
	if !ok {
		// Cache miss: refresh tool list once and retry lookup.
		g.listAggregatedMCPTools(ctx, true)
		rt.mu.RLock()
		route, ok = rt.routes[exposedName]
		rt.mu.RUnlock()
		if !ok {
			return nil, &mcpRPCError{Code: -32602, Message: fmt.Sprintf("Unknown MCP tool: %s", exposedName)}
		}
	}

	srv, err := g.Store.GetMCPServer(route.ServerID)
	if err != nil || srv == nil || !srv.Enabled {
		return nil, &mcpRPCError{Code: -32001, Message: fmt.Sprintf("Upstream MCP server for tool %q is unavailable", exposedName)}
	}

	sessionID, err := g.ensureUpstreamMCPSession(ctx, *srv, false)
	if err != nil {
		return nil, &mcpRPCError{Code: -32002, Message: fmt.Sprintf("Upstream MCP handshake failed: %v", err)}
	}

	if arguments == nil {
		arguments = map[string]interface{}{}
	}
	callParams := map[string]interface{}{
		"name":      route.OriginalName,
		"arguments": arguments,
	}
	rawRes, newSID, rpcErr, httpStatus, callErr := g.doUpstreamMCPRPC(ctx, *srv, sessionID, "tools/call", callParams)
	if (callErr != nil || httpStatus == http.StatusNotFound) && sessionID != "" {
		if freshSID, initErr := g.ensureUpstreamMCPSession(ctx, *srv, true); initErr == nil {
			sessionID = freshSID
			rawRes, newSID, rpcErr, _, callErr = g.doUpstreamMCPRPC(ctx, *srv, sessionID, "tools/call", callParams)
		}
	}
	if newSID != "" {
		rt.mu.Lock()
		if entry, exists := rt.servers[srv.ID]; exists {
			entry.sessionID = newSID
		}
		rt.mu.Unlock()
	}
	if callErr != nil {
		return nil, &mcpRPCError{Code: -32003, Message: fmt.Sprintf("Upstream MCP call failed: %v", callErr)}
	}
	if rpcErr != nil {
		return nil, rpcErr
	}
	var out interface{}
	if err := json.Unmarshal(rawRes, &out); err != nil {
		return nil, &mcpRPCError{Code: -32004, Message: "Invalid JSON result from upstream MCP server"}
	}
	return out, nil
}

func (g *Gateway) sendUpstreamMCPNotification(ctx context.Context, srv store.MCPServer, sessionID, method string) error {
	timeoutMs := srv.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = mcpDefaultTimeoutMs
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()

	payload, _ := json.Marshal(map[string]interface{}{
		"jsonrpc": "2.0",
		"method":  method,
	})
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, srv.URL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	if hdrs, err := g.decryptMCPHeaders(srv); err == nil {
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
	}
	client := &http.Client{Transport: sharedUpstreamTransport}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return nil
}

// doUpstreamMCPRPC sends one JSON-RPC 2.0 request to an upstream Streamable HTTP
// MCP server and parses either an application/json or text/event-stream reply.
func (g *Gateway) doUpstreamMCPRPC(
	ctx context.Context,
	srv store.MCPServer,
	sessionID string,
	method string,
	params interface{},
) (json.RawMessage, string, *mcpRPCError, int, error) {
	timeoutMs := srv.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = mcpDefaultTimeoutMs
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()

	rpcID := "sw-" + newRequestID()
	payload, _ := json.Marshal(map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      rpcID,
		"method":  method,
		"params":  params,
	})
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, srv.URL, bytes.NewReader(payload))
	if err != nil {
		return nil, "", nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	if hdrs, err := g.decryptMCPHeaders(srv); err == nil {
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
	}

	client := &http.Client{Transport: sharedUpstreamTransport}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", nil, 0, err
	}
	defer resp.Body.Close()

	newSID := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id"))
	body, err := readBounded(resp.Body, maxMCPBodyBytes(), "upstream mcp response")
	if err != nil {
		return nil, newSID, nil, resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, newSID, nil, resp.StatusCode, fmt.Errorf("upstream HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		rpcRes, rpcErr, parseErr := parseMCPSSEBody(body)
		return rpcRes, newSID, rpcErr, resp.StatusCode, parseErr
	}
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *mcpRPCError    `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, newSID, nil, resp.StatusCode, fmt.Errorf("invalid upstream JSON-RPC body: %w", err)
	}
	return env.Result, newSID, env.Error, resp.StatusCode, nil
}

func parseMCPSSEBody(body []byte) (json.RawMessage, *mcpRPCError, error) {
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), mcpMaxBodyBytes)
	var lastResult json.RawMessage
	var lastErr *mcpRPCError
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var env struct {
			Result json.RawMessage `json:"result"`
			Error  *mcpRPCError    `json:"error"`
		}
		if err := json.Unmarshal([]byte(payload), &env); err == nil {
			if env.Error != nil {
				lastErr = env.Error
			} else if len(env.Result) > 0 && string(env.Result) != "null" {
				lastResult = env.Result
			}
		}
	}
	if lastErr != nil {
		return nil, lastErr, nil
	}
	if len(lastResult) > 0 {
		return lastResult, nil, nil
	}
	return nil, nil, fmt.Errorf("no JSON-RPC result found in upstream SSE stream")
}

// ---- Admin API for MCP Servers (/api/gateway/mcp/servers) ----

func (g *Gateway) mcpServerJSON(srv store.MCPServer) map[string]interface{} {
	rt := g.mcpRT()
	rt.mu.RLock()
	entry := rt.servers[srv.ID]
	toolCount := 0
	lastErr := ""
	lastSyncedAt := ""
	if entry != nil {
		toolCount = len(entry.tools)
		lastErr = entry.lastErr
		if !entry.fetchedAt.IsZero() {
			lastSyncedAt = entry.fetchedAt.UTC().Format(time.RFC3339)
		}
	}
	rt.mu.RUnlock()
	return map[string]interface{}{
		"id":              srv.ID,
		"name":            srv.Name,
		"url":             srv.URL,
		"toolPrefix":      srv.ToolPrefix,
		"effectivePrefix": sanitizeMCPPrefix(srv.ToolPrefix, srv.Name),
		"enabled":         srv.Enabled,
		"timeoutMs":       srv.TimeoutMs,
		"hasHeaders":      strings.TrimSpace(srv.HeadersEncrypted) != "",
		"cachedToolCount": toolCount,
		"lastSyncedAt":    nullOr(lastSyncedAt),
		"lastError":       nullOr(lastErr),
		"createdAt":       srv.CreatedAt,
		"updatedAt":       srv.UpdatedAt,
	}
}

func (g *Gateway) handleMCPServers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		servers, err := g.Store.ListMCPServers()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
			return
		}
		out := make([]map[string]interface{}, 0, len(servers))
		for _, srv := range servers {
			out = append(out, g.mcpServerJSON(srv))
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"servers": out})
	case http.MethodPost:
		body := readBody(r)
		name := strings.TrimSpace(stringVal(body["name"]))
		urlStr := strings.TrimSpace(stringVal(body["url"]))
		if name == "" || urlStr == "" {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "name and url are required"})
			return
		}
		if !strings.HasPrefix(urlStr, "http://") && !strings.HasPrefix(urlStr, "https://") {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "url must start with http:// or https://"})
			return
		}
		encHeaders := ""
		if rawHdrs, ok := body["headers"].(map[string]interface{}); ok && len(rawHdrs) > 0 {
			if g.Cfg.MasterKey == nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{"error": "master key is not configured; cannot encrypt MCP headers"})
				return
			}
			clean := map[string]string{}
			for k, v := range rawHdrs {
				if sv := strings.TrimSpace(stringVal(v)); strings.TrimSpace(k) != "" && sv != "" {
					clean[strings.TrimSpace(k)] = sv
				}
			}
			if len(clean) > 0 {
				jb, _ := json.Marshal(clean)
				enc, err := encryptWithMaster(g.Cfg.MasterKey, string(jb))
				if err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
					return
				}
				encHeaders = enc
			}
		}
		id := strings.TrimSpace(stringVal(body["id"]))
		if id == "" {
			id = "mcp-" + newRequestID()
		}
		enabled := true
		if v, ok := body["enabled"].(bool); ok {
			enabled = v
		}
		timeoutMs := mcpDefaultTimeoutMs
		if v, ok := body["timeoutMs"].(float64); ok && int(v) >= 1000 && int(v) <= 120000 {
			timeoutMs = int(v)
		}
		now := time.Now().UTC().Format(time.RFC3339)
		srv := store.MCPServer{
			ID:               id,
			Name:             name,
			URL:              urlStr,
			HeadersEncrypted: encHeaders,
			ToolPrefix:       strings.TrimSpace(stringVal(body["toolPrefix"])),
			Enabled:          enabled,
			TimeoutMs:        timeoutMs,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		if err := g.Store.UpsertMCPServer(srv); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
			return
		}
		g.mcpRT().invalidate(srv.ID)
		writeJSON(w, http.StatusCreated, g.mcpServerJSON(srv))
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method not allowed"})
	}
}

func (g *Gateway) handleMCPServerByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/gateway/mcp/servers/")
	if strings.HasSuffix(id, "/refresh") && r.Method == http.MethodPost {
		realID := strings.TrimSuffix(id, "/refresh")
		srv, err := g.Store.GetMCPServer(realID)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
			return
		}
		if srv == nil {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "MCP server not found"})
			return
		}
		tools, syncErr := g.syncMCPServerTools(r.Context(), *srv)
		if syncErr != nil {
			writeJSON(w, http.StatusBadGateway, map[string]interface{}{
				"ok":     false,
				"error":  syncErr.Error(),
				"server": g.mcpServerJSON(*srv),
			})
			return
		}
		// Refresh aggregated route map so newly discovered tools are immediately callable.
		_ = g.listAggregatedMCPTools(r.Context(), false)
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":        true,
			"server":    g.mcpServerJSON(*srv),
			"toolCount": len(tools),
			"tools":     tools,
		})
		return
	}

	switch r.Method {
	case http.MethodPatch:
		srv, err := g.Store.GetMCPServer(id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
			return
		}
		if srv == nil {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "MCP server not found"})
			return
		}
		body := readBody(r)
		if v, ok := body["name"].(string); ok && strings.TrimSpace(v) != "" {
			srv.Name = strings.TrimSpace(v)
		}
		if v, ok := body["url"].(string); ok && strings.TrimSpace(v) != "" {
			u := strings.TrimSpace(v)
			if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "url must start with http:// or https://"})
				return
			}
			srv.URL = u
		}
		if v, ok := body["toolPrefix"].(string); ok {
			srv.ToolPrefix = strings.TrimSpace(v)
		}
		if v, ok := body["enabled"].(bool); ok {
			srv.Enabled = v
		}
		if v, ok := body["timeoutMs"].(float64); ok && int(v) >= 1000 && int(v) <= 120000 {
			srv.TimeoutMs = int(v)
		}
		if rawHdrs, exists := body["headers"]; exists {
			if rawHdrs == nil {
				srv.HeadersEncrypted = ""
			} else if hdrMap, ok := rawHdrs.(map[string]interface{}); ok {
				if len(hdrMap) == 0 {
					srv.HeadersEncrypted = ""
				} else {
					if g.Cfg.MasterKey == nil {
						writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{"error": "master key is not configured; cannot encrypt MCP headers"})
						return
					}
					clean := map[string]string{}
					for k, v := range hdrMap {
						if sv := strings.TrimSpace(stringVal(v)); strings.TrimSpace(k) != "" && sv != "" {
							clean[strings.TrimSpace(k)] = sv
						}
					}
					jb, _ := json.Marshal(clean)
					enc, err := encryptWithMaster(g.Cfg.MasterKey, string(jb))
					if err != nil {
						writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
						return
					}
					srv.HeadersEncrypted = enc
				}
			}
		}
		srv.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		if err := g.Store.UpsertMCPServer(*srv); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
			return
		}
		g.mcpRT().invalidate(srv.ID)
		writeJSON(w, http.StatusOK, g.mcpServerJSON(*srv))
	case http.MethodDelete:
		if err := g.Store.DeleteMCPServer(id); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
			return
		}
		g.mcpRT().invalidate(id)
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method not allowed"})
	}
}
