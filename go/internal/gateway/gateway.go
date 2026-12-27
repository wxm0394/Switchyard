// Package gateway implements the core gateway: POST
// /v1/chat/completions, GET /v1/models, and the admin API surface
// documented in GO_API_CONTRACT.md. Phase 5 adds tool-rescue,
// tool-args, the Kaggle timer, privacy routing, and auto-enroll.
// Gemini conversion is NOT in this pass (see GO_API_CONTRACT.md §7).
package gateway

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wxm0394/Multi-Armed-Bandit/bridge"
	"github.com/wxm0394/Switchyard/internal/kaggle"
	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
	"github.com/wxm0394/Switchyard/internal/toolargs"
	"github.com/wxm0394/Switchyard/internal/toolrescue"
	"github.com/wxm0394/Switchyard/internal/upstream"
	"github.com/wxm0394/Switchyard/internal/validator"
)

type Config struct {
	MasterKey []byte
	// Decrypt is injected so tests can use a test key without env.
	Decrypt func(encrypted string) (string, error)
}

type Gateway struct {
	Store    store.Store
	Cfg      Config
	Rotator  *scheduler.Rotator
	// Kaggle is the Phase 5 Kaggle timer refresher. Nil means the
	// timer is not configured for this instance; the admin Kaggle
	// endpoints then report honestly instead of faking a result.
	Kaggle   *kaggle.Refresher
	// Adaptive is the adaptive rotation controller. Nil means adaptive
	// rotation is off. Set once at startup through SetAdaptive.
	Adaptive *bridge.Controller
	mu           sync.Mutex
	rateWin      map[string]*rateWindow
	halfOpen     map[string]time.Time
	pacer        *KeyPacer
	catalogMu          sync.RWMutex
	catalogState       *CatalogWatchState
	forecastMu         sync.RWMutex
	headerQuotas       map[string]HeaderRateLimitObservation
	probeBackoffs      map[string]cooldownProbeBackoff
	lastCooldownProbes []CooldownProbeResult
	batchReportsMu sync.RWMutex
	batchReports   map[string]ingestedBatchReport

	mcpMu              sync.Mutex
	mcpState           *mcpRuntime

	lifecycleMu        sync.Mutex
	lifecycleSink      *LifecycleEventSink

	obsMu      sync.Mutex
	lastObsRun time.Time
}

type rateWindow struct {
	minute int64
	count  int
}

func New(s store.Store, cfg Config) *Gateway {
	return &Gateway{Store: s, Cfg: cfg, Rotator: scheduler.NewRotator(), rateWin: map[string]*rateWindow{}, halfOpen: map[string]time.Time{}, pacer: NewKeyPacer()}
}

func (g *Gateway) decrypt(enc string) (string, error) {
	if g.Cfg.Decrypt != nil {
		return g.Cfg.Decrypt(enc)
	}
	return "", fmt.Errorf("no decryptor configured")
}

// ---- admin guard (GO_API_CONTRACT.md §1) ----

type AdminGuardConfig struct {
	Password     string
	Production   bool
	AllowNoAuth  bool
	AllowedHosts []string
	AllowedOrigins []string
}

func isHostAllowed(r *http.Request, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	host := strings.TrimSpace(strings.ToLower(r.Host))
	if host == "" {
		return false
	}
	name := host
	if strings.HasPrefix(host, "[") {
		if idx := strings.Index(host, "]"); idx >= 0 {
			name = host[:idx+1]
		}
	} else if idx := strings.Index(host, ":"); idx >= 0 {
		name = host[:idx]
	}
	for _, a := range allowed {
		if a == host || a == name {
			return true
		}
	}
	return false
}

func isOriginAllowed(r *http.Request, allowed []string) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	if origin == "null" {
		return false
	}
	for _, a := range allowed {
		if a == origin {
			return true
		}
	}
	// Same-origin: origin host == request host.
	if u, err := parseOriginHost(origin); err == nil && u == r.Host {
		return true
	}
	// Origin host without port vs Host with port: compare bare names.
	return false
}

func parseOriginHost(origin string) (string, error) {
	// origin is scheme://host[:port]
	rest := origin
	if idx := strings.Index(rest, "://"); idx >= 0 {
		rest = rest[idx+3:]
	}
	if idx := strings.Index(rest, "/"); idx >= 0 {
		rest = rest[:idx]
	}
	if rest == "" {
		return "", fmt.Errorf("empty origin host")
	}
	return rest, nil
}

// DecideAdminAccess returns (ok, status, body).
func DecideAdminAccess(r *http.Request, cfg AdminGuardConfig) (bool, int, map[string]interface{}) {
	if !isHostAllowed(r, cfg.AllowedHosts) {
		return false, 403, map[string]interface{}{"error": "Host not allowed for the admin API", "code": "admin_host_forbidden"}
	}
	if !isOriginAllowed(r, cfg.AllowedOrigins) {
		return false, 403, map[string]interface{}{"error": "Cross-origin admin requests are not allowed", "code": "admin_origin_forbidden"}
	}
	if cfg.Password == "" {
		if cfg.Production && !cfg.AllowNoAuth {
			return false, 503, map[string]interface{}{"error": "Admin API is disabled: set GATEWAY_ADMIN_PASSWORD (or GATEWAY_ALLOW_NO_ADMIN_AUTH=true to run without one)", "code": "admin_password_not_configured"}
		}
		return true, 0, nil
	}
	provided := strings.TrimSpace(r.Header.Get("X-Admin-Password"))
	if provided == "" || !constantTimeEqual(provided, cfg.Password) {
		return false, 401, map[string]interface{}{"error": "Admin password required", "requiresAdminPassword": true}
	}
	return true, 0, nil
}

func constantTimeEqual(a, b string) bool {
	// Hash first so lengths never leak (Node safeEqual).
	ha := sha256Sum(a)
	hb := sha256Sum(b)
	if len(ha) != len(hb) {
		return false
	}
	diff := 0
	for i := range ha {
		diff |= int(ha[i] ^ hb[i])
	}
	return diff == 0
}

func sha256Sum(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func openAIError(w http.ResponseWriter, status int, message, typ, code string) {
	writeJSON(w, status, map[string]interface{}{"error": map[string]interface{}{"message": message, "type": typ, "code": code}})
}

// chatError writes a chat-pipeline error in the caller's format: the
// OpenAI shape for /v1/chat/completions, the Anthropic shape for
// /v1/messages. The OpenAI branch is byte-identical to openAIError;
// the Anthropic branch maps the HTTP status to an Anthropic error
// type (the OpenAI typ/code are ignored there).
func (g *Gateway) chatError(w http.ResponseWriter, format string, status int, message, typ, code string) {
	if format == "anthropic" {
		anthropicError(w, status, message, anthropicErrorType(status))
		return
	}
	openAIError(w, status, message, typ, code)
}

// chatSuccess writes a successful chat response in the caller's
// format. The OpenAI branch is byte-identical to the old HandleChat
// tail; the Anthropic branch translates the buffered OpenAI body
// (JSON or SSE) into Anthropic Messages format first. A translation
// failure is reported as a 502 api_error, never as a half-written
// 200, because nothing has been written yet at this point.
func (g *Gateway) chatSuccess(w http.ResponseWriter, format string, respBody []byte, stream bool, displayModel string, estPromptTokens int) {
	if format == "anthropic" {
		out, err := translateChatResponse(respBody, stream, displayModel, estPromptTokens)
		if err != nil {
			anthropicError(w, 502, "failed to translate upstream response: "+err.Error(), "api_error")
			return
		}
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(200)
		_, _ = w.Write(out)
		return
	}
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(200)
	_, _ = w.Write(respBody)
}

func (g *Gateway) checkRateLimit(tokenID string, rpm int) bool {
	if rpm <= 0 {
		rpm = 120
	}
	nowMin := time.Now().Unix() / 60
	g.mu.Lock()
	defer g.mu.Unlock()
	win, ok := g.rateWin[tokenID]
	if !ok || win.minute != nowMin {
		g.rateWin[tokenID] = &rateWindow{minute: nowMin, count: 1}
		return true
	}
	if win.count >= rpm {
		return false
	}
	win.count++
	return true
}

func (g *Gateway) halfOpenLocked(routeID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	until, ok := g.halfOpen[routeID]
	return ok && time.Now().Before(until)
}
func (g *Gateway) acquireHalfOpen(routeID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if until, ok := g.halfOpen[routeID]; ok && time.Now().Before(until) {
		return false
	}
	g.halfOpen[routeID] = time.Now().Add(30 * time.Second)
	return true
}
func (g *Gateway) releaseHalfOpen(routeID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.halfOpen, routeID)
}

// loadFleet loads routes/keys/aliases/config and applies circuit
// auto-heal transitions that Node performs inside getEffectiveState
// (open -> half_open after opens_until; the store is updated so a
// later request sees half_open, not a stale open).
func (g *Gateway) loadFleet() (routes []scheduler.Route, keys map[string]scheduler.ProviderKey, aliases []store.Alias, cfg scheduler.SchedulerConfig, err error) {
	routes, err = g.Store.ListRoutes()
	if err != nil {
		return
	}
	kl, err := g.Store.ListKeys()
	if err != nil {
		return
	}
	keys = map[string]scheduler.ProviderKey{}
	for _, k := range kl {
		keys[k.ID] = k
	}
	aliases, err = g.Store.ListAliases()
	if err != nil {
		return
	}
	cfg, err = g.Store.GetConfig()
	return
}

// effectiveStateWithHeal mirrors Node getEffectiveState, including
// key cooldown auto-heal (cooldownUntil passed -> healthy), exhausted
// key auto-heal when its cooldown date has passed, and circuit open ->
// half_open transition. It updates the store for transitions it performs.
func (g *Gateway) effectiveStateWithHeal(route scheduler.Route, key *scheduler.ProviderKey) string {
	if !route.Enabled || route.RouteState == "disabled" {
		return "disabled"
	}
	if key == nil {
		return "unconfigured"
	}
	if key.KeyState == "disabled" {
		return "disabled"
	}
	if key.KeyState == "unconfigured" || strings.TrimSpace(key.EncryptedKey) == "" {
		return "unconfigured"
	}
	if key.KeyState == "cooldown" {
		// A cooldown with no date recorded (pre-PR#13 rows left the
		// date NULL) has nothing to wait for: treat the missing date
		// as already expired and heal on next request. If the
		// upstream is truly still limiting, the next 429 re-cools it
		// with a dated backoff (PR #13), so a dead key cannot spin
		// in a tight retry loop.
		if key.CooldownUntil == "" {
			_ = g.Store.UpdateKeyState(key.ID, "healthy", "", false)
			key.KeyState = "healthy"
		} else if t, err := time.Parse(time.RFC3339, key.CooldownUntil); err == nil && !time.Now().Before(t) {
			_ = g.Store.UpdateKeyState(key.ID, "healthy", "", false)
			key.KeyState = "healthy"
		} else {
			return "cooldown"
		}
	}
	if key.KeyState == "exhausted" {
		// Daily-limit exhaustion heals once its cooldown date passes,
		// using the same store call the admin key-reset endpoint uses
		// (healthy + clear cooldown, consecutive_429 untouched). This
		// is persisted, not memory-only, so the next request and the
		// admin panel see the healed state — same as the cooldown and
		// route-block heals above.
		// A key exhausted without a cooldown date (pre-PR#13 rows left
		// the date NULL) previously stayed exhausted forever, because
		// there was nothing to heal from. Treat the missing date as
		// already expired and heal it on next request instead: if the
		// upstream is truly out of quota, the next 429 re-cools it with
		// a dated backoff (PR #13), so a dead key cannot spin in a
		// tight retry loop.
		if key.CooldownUntil == "" {
			_ = g.Store.UpdateKeyState(key.ID, "healthy", "", false)
			key.KeyState = "healthy"
		} else if t, err := time.Parse(time.RFC3339, key.CooldownUntil); err == nil && !time.Now().Before(t) {
			_ = g.Store.UpdateKeyState(key.ID, "healthy", "", false)
			key.KeyState = "healthy"
		} else {
			return "exhausted"
		}
	}
	if route.RouteState == "unavailable_for_key" {
		if route.UnavailableUntil != "" {
			if t, err := time.Parse(time.RFC3339, route.UnavailableUntil); err == nil && !time.Now().Before(t) {
				_ = g.Store.UpdateRouteState(route.ID, "healthy", "")
				route.RouteState = "healthy"
			} else {
				return "unavailable_for_key"
			}
		} else {
			return "unavailable_for_key"
		}
	}
	if route.CircuitState == "open" {
		if route.CircuitOpensUntil != "" {
			if t, err := time.Parse(time.RFC3339, route.CircuitOpensUntil); err == nil && !time.Now().Before(t) {
				_ = g.Store.UpdateCircuit(route.ID, "half_open", "", route.ConsecutiveTimeouts, route.Consecutive5xx)
				route.CircuitState = "half_open"
			} else {
				return "cooldown"
			}
		} else {
			return "cooldown"
		}
	}
	if route.CircuitState == "half_open" {
		if g.halfOpenLocked(route.ID) {
			return "cooldown"
		}
		return "degraded"
	}
	if route.RouteState == "degraded" {
		return "degraded"
	}
	return "healthy"
}

func verificationStatus(route scheduler.Route, key *scheduler.ProviderKey, metrics scheduler.Metrics, eff string) string {
	return scheduler.VerificationStatus(route, key, metrics, eff)
}

type poolEval struct {
	PoolStatus      string
	Missing         []string
	Failed          []string
	Verified        []string
	Untested        []string
}

func (g *Gateway) evaluatePool(targets []string, routes []scheduler.Route, keys map[string]scheduler.ProviderKey) poolEval {
	ev := poolEval{Missing: []string{}, Failed: []string{}, Verified: []string{}, Untested: []string{}}
	for _, target := range targets {
		var matching []scheduler.Route
		for _, r := range routes {
			if r.Enabled && r.ModelID == target {
				matching = append(matching, r)
			}
		}
		if len(matching) == 0 {
			ev.Missing = append(ev.Missing, target)
			continue
		}
		statuses := []string{}
		for _, r := range matching {
			k, ok := keys[r.ProviderKeyID]
			var kp *scheduler.ProviderKey
			if ok {
				kp = &k
			}
			metrics, _ := g.Store.GetMetrics(r.ID)
			eff := g.effectiveStateWithHeal(r, kp)
			statuses = append(statuses, verificationStatus(r, kp, metrics, eff))
		}
		has := func(s string) bool {
			for _, x := range statuses {
				if x == s {
					return true
				}
			}
			return false
		}
		switch {
		case has("verified"):
			ev.Verified = append(ev.Verified, target)
		case has("untested"):
			ev.Untested = append(ev.Untested, target)
		case has("failed"):
			ev.Failed = append(ev.Failed, target)
		default:
			ev.Missing = append(ev.Missing, target)
		}
	}
	usable := len(ev.Verified) + len(ev.Untested)
	invalid := len(ev.Missing) + len(ev.Failed)
	switch {
	case len(targets) == 0 || usable == 0:
		ev.PoolStatus = "no_routes"
	case invalid > 0:
		ev.PoolStatus = "partial_invalid"
	case len(ev.Verified) > 0:
		ev.PoolStatus = "callable"
	default:
		ev.PoolStatus = "untested"
	}
	return ev
}

// ---- /v1/models ----

// claudeNameForAlias advertises each pool under its Claude model
// name for clients that only discover "recognizably Claude" IDs.
// Claude Desktop's third-party inference auto-discovery drops every
// ID that does not contain "claude" or "anthropic", so the bare
// alias IDs (coder/reasoning/fast) leave its model picker empty and
// the setup reports "required fields are missing or malformed".
// These entries are aliases, not routes: sending one to
// /v1/messages maps it back to its pool (anthropicModelToAlias),
// and /v1/chat/completions resolves it to the same pool.
var claudeNameForAlias = map[string]struct{ id, display string }{
	"coder":     {"claude-sonnet-4-5", "Claude Sonnet 4.5"},
	"reasoning": {"claude-opus-4-5", "Claude Opus 4.5"},
	"fast":      {"claude-haiku-4-5", "Claude Haiku 4.5"},
}

// modelListEntry builds one /v1/models entry. displayName is the
// Anthropic display name, set only for the Claude-named entries
// (bare aliases carry no display_name, as before).
func modelListEntry(id, displayName string, targets []string, description string, ev poolEval) map[string]interface{} {
	e := map[string]interface{}{
		"id": id, "object": "model", "created": 1735689600, "owned_by": "portal-alias",
		"permission": []interface{}{}, "root": id, "parent": nil,
		"portal_type": "task_pool_alias", "upstream_model": strings.Join(targets, " -> "),
		"verified": ev.PoolStatus == "callable",
		"capabilities": map[string]interface{}{"vision": true, "tools": true, "json_mode": true, "streaming": true, "max_context": 128000, "task_role": "auto", "description": description, "target_routes": targets},
		"health_status": ev.PoolStatus,
	}
	if displayName != "" {
		e["type"] = "model"
		e["display_name"] = displayName
	}
	return e
}

func (g *Gateway) HandleModels(w http.ResponseWriter, r *http.Request) {
	routes, keys, aliases, _, err := g.loadFleet()
	if err != nil {
		writeJSON(w, 500, map[string]interface{}{"error": err.Error()})
		return
	}
	enabled := []scheduler.Route{}
	for _, rt := range routes {
		if rt.Enabled {
			enabled = append(enabled, rt)
		}
	}
	data := []interface{}{}
	for _, a := range aliases {
		ev := g.evaluatePool(a.TargetModels, enabled, keys)
		if ev.PoolStatus == "no_routes" {
			continue
		}
		data = append(data, modelListEntry(a.Alias, "", a.TargetModels, a.Description, ev))
		if cn, ok := claudeNameForAlias[a.Alias]; ok {
			data = append(data, modelListEntry(cn.id, cn.display, a.TargetModels, a.Description, ev))
		}
	}
	writeJSON(w, 200, map[string]interface{}{"object": "list", "data": data})
}

// unionActTargets returns the Phase 8 Act pool: coder order first,
// then any fast-only modelIds in fast order, deduplicated by exact
// modelId string. Kaggle is first in both coder and fast in
// production, so Kaggle-first is invariant, not a choice. Coder
// order is primary because Act mode is execution (tools, edits,
// terminal): coder priority (Kaggle, qwen, NVIDIA, Groq, ...) is
// safer than fast priority (Kaggle, qwen, Groq, NVIDIA, ...), which
// would push small Act requests to the Groq free tier before
// NVIDIA. Fast-only items, if any, go at the tail so they never
// displace a coder-order position or its 4/3/2/1 rotation weight.
func unionActTargets(coder, fast []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, m := range coder {
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	for _, m := range fast {
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	return out
}

// ---- /v1/chat/completions ----

type chatRequest struct {
	Model    string                 `json:"model"`
	Messages []json.RawMessage      `json:"messages"`
	Tools    []json.RawMessage      `json:"tools"`
	Stream   bool                   `json:"stream"`
	MaxTokens *int                  `json:"max_tokens"`
	Raw      map[string]interface{} `json:"-"`
}

func (g *Gateway) HandleChat(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := readBounded(r.Body, maxChatBodyBytes(), "chat request body")
	if err != nil {
		if isByteBudgetError(err) {
			openAIError(w, http.StatusRequestEntityTooLarge, err.Error(), "invalid_request_error", "payload_too_large")
			return
		}
		openAIError(w, 400, "failed to read body", "invalid_request_error", "bad_request")
		return
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &raw); err != nil {
		openAIError(w, 400, "invalid JSON body", "invalid_request_error", "bad_request")
		return
	}
	// Auth.
	bearer := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	// TrimPrefix is case-sensitive; handle "bearer" too.
	if bearer == strings.TrimSpace(r.Header.Get("Authorization")) {
		// No Bearer prefix was present; bearer is the whole header, which
		// will not match a token, matching Node's behaviour (token lookup fails).
	}
	token, err := g.Store.GetTokenByValue(bearer)
	if err != nil || token == nil {
		openAIError(w, 401, "Invalid or missing Portal Gateway API token. Use a valid sk-portal-* token from the console.", "invalid_request_error", "invalid_api_key")
		return
	}
	if !token.Active {
		openAIError(w, 403, fmt.Sprintf("Token %q is currently disabled.", token.Name), "permission_error", "token_disabled")
		return
	}
	if token.QuotaLimit != nil && token.UsedTokens >= *token.QuotaLimit {
		openAIError(w, 429, fmt.Sprintf("Token %q has reached its token quota limit (%d / %d).", token.Name, token.UsedTokens, *token.QuotaLimit), "insufficient_quota", "quota_exceeded")
		return
	}
	g.serveChat(w, r, raw, bodyBytes, token, stringVal(raw["model"]), "openai")
}

// serveChat is the shared chat pipeline for /v1/chat/completions
// (format "openai") and /v1/messages (format "anthropic"): fleet
// load, rate limit, classification, alias/pool resolution, rotation,
// the failover loop, audit, cost and auto-enroll are identical. Only
// the error and success wire formats differ, via chatError and
// chatSuccess. displayModel is the model name echoed back to the
// client (the raw model for OpenAI; the original Claude model name
// for Anthropic, where routing already used the mapped alias).
func (g *Gateway) serveChat(w http.ResponseWriter, r *http.Request, raw map[string]interface{}, bodyBytes []byte, token *store.ClientToken, displayModel, format string) {
	start := time.Now()
	routes, keys, aliases, cfg, err := g.loadFleet()
	if err != nil {
		if format == "anthropic" {
			anthropicError(w, 500, "gateway error: "+err.Error(), "api_error")
		} else {
			writeJSON(w, 500, map[string]interface{}{"error": err.Error()})
		}
		return
	}
	if !g.checkRateLimit(token.ID, cfg.RateLimitRPM) {
		rpm := cfg.RateLimitRPM
		if rpm <= 0 {
			rpm = 120
		}
		g.chatError(w, format, 429, fmt.Sprintf("Rate limit exceeded (%d RPM). Gateway circuit breaker paused request to protect upstream quota.", rpm), "rate_limit_error", "client_rate_limited")
		return
	}
	// Optional context-aware egress redaction shield (controlled via
	// SWITCHYARD_EGRESS_REDACT or X-Switchyard-Redact: on|strict|off).
	if rpol := egressRedactPolicyFromRequest(r); rpol.Enabled() {
		clientSecret := ""
		if token != nil {
			clientSecret = token.Token
		}
		var hits int
		bodyBytes, hits = redactOutboundChatPayload(raw, bodyBytes, rpol, clientSecret)
		if hits > 0 {
			kindLabel := "context"
			if rpol.Mode == redactModeStrict {
				kindLabel = "config"
			}
			setRedactionHeaders(w, hits, kindLabel)
		}
	}
	// Parse messages for classification (text parts only, image detection).
	msgs := parseMessages(raw["messages"])
	toolsLen := 0
	if t, ok := raw["tools"]; ok {
		if b, err := json.Marshal(t); err == nil {
			toolsLen = len(b)
		}
	}
	rfType := ""
	if rf, ok := raw["response_format"].(map[string]interface{}); ok {
		if t, ok := rf["type"].(string); ok {
			rfType = t
		}
	}
	cls := scheduler.Classify(scheduler.ClassifyInput{
		TaskHeader: r.Header.Get("X-Router-Task"), PrivateHeader: r.Header.Get("X-Router-Private"),
		Model: stringVal(raw["model"]), Messages: msgs, ToolsJSONLen: toolsLen,
		HasTools: toolsLen > 0, HasJSONMode: rfType == "json_object" || rfType == "json_schema",
		// Privacy mode is normalized to off/low/high here (and
		// defensively inside Classify): an empty or invalid stored
		// mode fails closed to off, per user order, not to high.
		PrivacyMode: scheduler.EffectivePrivacyMode(cfg.PrivacyMode), HeaderSession: r.Header.Get("X-Session-Id"),
		MetaSession: metaSession(raw), RequestID: newRequestID(), ClientTokenID: token.ID,
	})
	// Model resolution.
	rawModel := strings.TrimSpace(stringVal(raw["model"]))
	requestedModel := rawModel
	isImplicit := rawModel == "" || rawModel == "default" || rawModel == "auto"
	if isImplicit {
		requestedModel = "coder"
	}
	// Deterministic request cache (opt-in via X-Switchyard-Cache / X-Switchyard-Cache-TTL,
	// or automatic for temperature=0 non-streaming when SWITCHYARD_CACHE_TTL_SEC > 0).
	isStreamReq, _ := raw["stream"].(bool)
	cachePol := resolveChatCachePolicy(r, raw, isStreamReq)
	chatCacheKey := ""
	if cachePol.Enabled {
		chatCacheKey = computeChatCacheKey(format, requestedModel, raw)
		if chatCacheKey != "" {
			if ent, hit := g.respCache().Get(chatCacheKey); hit {
				ageSec := int(time.Since(ent.createdAt).Seconds())
				w.Header().Set("X-Switchyard-Cache", "HIT")
				w.Header().Set("X-Switchyard-Cache-Key", chatCacheKey[:12])
				w.Header().Set("X-Switchyard-Cache-Age", strconv.Itoa(ageSec))
				g.chatSuccess(w, format, ent.body, false, displayModel, cls.EstimatedTokens)
				return
			}
			w.Header().Set("X-Switchyard-Cache", "MISS")
			w.Header().Set("X-Switchyard-Cache-Key", chatCacheKey[:12])
		}
	}
	explicitPin := strings.TrimSpace(r.Header.Get("X-Portal-Target-Model"))
	if explicitPin == "" && cfg.DispatchMode == "pinned" {
		explicitPin = cfg.PinnedModelID
	}
	var aliasTargets []string
	var resolvedAlias *store.Alias
	aliasByName := map[string]store.Alias{}
	for _, a := range aliases {
		aliasByName[a.Alias] = a
	}
	enabledRoutes := []scheduler.Route{}
	for _, rt := range routes {
		if rt.Enabled && rt.RouteState != "disabled" {
			enabledRoutes = append(enabledRoutes, rt)
		}
	}
	if explicitPin != "" {
		found := false
		for _, rt := range enabledRoutes {
			if rt.ModelID == explicitPin {
				found = true
			}
		}
		if !found {
			if a, ok := aliasByName[explicitPin]; ok && len(a.TargetModels) > 0 {
				aliasTargets = a.TargetModels
				explicitPin = ""
			}
		}
	}
	// Phase 8 Plan/Act (user decision 2026-10-31 17:47, superseding
	// the generic auto classifier): Cline's Plan/Act toggle is the
	// switch, not manual alias switching. The gateway recognises
	// Plan/Act purely by the model ID Cline sends:
	//   Plan mode model = "reasoning" (existing reasoning alias, as-is)
	//   Act mode model  = "act" (new merged entry, see below)
	// No TaskRole re-tagging is used for this mapping, and no
	// content-based coder-vs-reasoning classifier is consulted:
	// Plan/Act is explicit in the client config, not inferred.
	actPool := false
	// len(aliasTargets)==0 guards the header-pin-as-alias case
	// above: a pin that resolved to an alias already filled
	// aliasTargets, and that explicit override must win over act.
	if requestedModel == "act" && explicitPin == "" && len(aliasTargets) == 0 {
		if a, ok := aliasByName["act"]; ok && len(a.TargetModels) > 0 {
			// Operator override: a DB alias named "act" wins over
			// the synthetic union, so an operator can pin Act
			// order via the admin API without a code change.
			aliasTargets = a.TargetModels
			actPool = true
		} else {
			union := unionActTargets(
				aliasByName["coder"].TargetModels,
				aliasByName["fast"].TargetModels,
			)
			if len(union) > 0 {
				aliasTargets = union
				actPool = true
			}
		}
	}
	if explicitPin == "" && len(aliasTargets) == 0 && requestedModel != "" {
		// A Claude model name (as listed by /v1/models for Claude
		// Desktop discovery) resolves to its pool, same as on the
		// Anthropic endpoint; anything else keeps the old behaviour
		// (alias lookup, then exact modelId pin).
		lookupModel := requestedModel
		if mapped := anthropicModelToAlias(requestedModel); mapped != requestedModel {
			lookupModel = mapped
		}
		if a, ok := aliasByName[lookupModel]; ok && len(a.TargetModels) > 0 {
			aliasTargets = a.TargetModels
			resolvedAlias = &a
		} else {
			for _, rt := range enabledRoutes {
				if rt.ModelID == requestedModel {
					aliasTargets = []string{requestedModel}
					break
				}
			}
		}
	}
	// Swarm & Race alias modes: when the resolved alias uses parallel
	// execution (mode=swarm or mode=race) and no capability bypass applies,
	// dispatch to serveSwarm or serveRace. Bypass conditions (fall back to
	// single-route):
	//   - tools present (parallel modes do not run tool-rescue/args)
	//   - vision/images (candidates may not all be vision-capable)
	//   - Anthropic format (parallel modes return OpenAI-format JSON)
	// Note: explicitPin != "" and actPool == true never populate resolvedAlias.
	// Alias-level default reasoning_effort: curb runaway overthinking on
	// pools like coder unless the client explicitly specified an effort.
	defaultEffort := ""
	if resolvedAlias != nil && isValidReasoningEffort(resolvedAlias.ReasoningEffort) {
		defaultEffort = resolvedAlias.ReasoningEffort
	} else if actPool {
		if a, ok := aliasByName["act"]; ok && isValidReasoningEffort(a.ReasoningEffort) {
			defaultEffort = a.ReasoningEffort
		} else if c, ok := aliasByName["coder"]; ok && isValidReasoningEffort(c.ReasoningEffort) {
			defaultEffort = c.ReasoningEffort
		}
	}
	if existing := strings.ToLower(strings.TrimSpace(stringVal(raw["reasoning_effort"]))); existing != "" {
		w.Header().Set("X-Gateway-Reasoning-Effort", existing)
	} else if defaultEffort != "" {
		raw["reasoning_effort"] = defaultEffort
		if nb, err := json.Marshal(raw); err == nil {
			bodyBytes = nb
		}
		w.Header().Set("X-Gateway-Reasoning-Effort", defaultEffort)
	}
	if resolvedAlias != nil && (resolvedAlias.Mode == "swarm" || resolvedAlias.Mode == "race") {
		hdrName := "x-gateway-" + resolvedAlias.Mode
		if toolsLen > 0 {
			w.Header().Set(hdrName, "bypass-tools")
		} else if cls.HasImage {
			w.Header().Set(hdrName, "bypass-vision")
		} else if format == "anthropic" {
			w.Header().Set(hdrName, "bypass-format")
		} else {
			w.Header().Set("x-gateway-pool", requestedModel)
			w.Header().Set("x-gateway-task-type", cls.TaskType)
			if resolvedAlias.Mode == "race" {
				g.serveRace(w, r, raw, bodyBytes, token, displayModel, cls, *resolvedAlias, enabledRoutes, keys, cfg)
			} else {
				g.serveSwarm(w, r, raw, bodyBytes, token, displayModel, cls, *resolvedAlias, enabledRoutes, keys, cfg)
			}
			return
		}
	}
	// Vision universal: when the request contains an image, vision
	// routes must not be excluded by the Plan/Act pool choice.
	// HardFilter already restricts image requests to vision-capable
	// routes, but it can only keep routes that are IN the chosen
	// pool. So expand the pool with vision-alias targets (dedup,
	// chosen pool order first, vision-only additions at the tail)
	// before candidate selection. In production this adds nothing:
	// Kaggle + laguna-xs are already in coder/fast/reasoning, but
	// if an operator ever removes them from a Plan/Act pool, image
	// requests still find a vision route instead of 503-ing or
	// falling back to a text-only route. HardFilter still applies
	// afterwards (vision-capable, tools, JSON, context, private,
	// quota), so expansion never admits a non-vision route.
	if cls.HasImage && explicitPin == "" && len(aliasTargets) > 0 {
		if v, ok := aliasByName["vision"]; ok {
			seen := map[string]bool{}
			for _, m := range aliasTargets {
				seen[m] = true
			}
			for _, m := range v.TargetModels {
				if m != "" && !seen[m] {
					seen[m] = true
					aliasTargets = append(aliasTargets, m)
				}
			}
		}
	}
	// Pool/task audit headers, set before any response write
	// (including the 503 below and the 200/502 later). pool is the
	// pool actually used: "act", an alias name, a direct-pin model,
	// or "auto" for the legacy auto path. task-type is the existing
	// classifier output (vision/reasoning/fast), kept for audit;
	// for Plan/Act it is informational only, pool selection above
	// does not consult it.
	poolName := requestedModel
	if actPool {
		poolName = "act"
	} else if explicitPin != "" {
		poolName = explicitPin
	} else if cls.RoutingMode == "auto" {
		poolName = "auto"
	}
	w.Header().Set("x-gateway-pool", poolName)
	w.Header().Set("x-gateway-task-type", cls.TaskType)
	candidates, affinityPinned := g.selectCandidates(cls, explicitPin, aliasTargets, enabledRoutes, keys, cfg)
	if len(candidates) == 0 && len(aliasTargets) > 0 && explicitPin == "" && isImplicit {
		candidates, affinityPinned = g.selectCandidates(cls, "", nil, enabledRoutes, keys, cfg)
		if len(candidates) > 0 {
			w.Header().Set("x-gateway-alias-fallback", "auto")
		}
	}
	if len(candidates) == 0 {
		img := "否"
		if cls.HasImage {
			img = "是"
		}
		g.chatError(w, format, 503, fmt.Sprintf("没有可用或健康的候选模型。当前任务需求: [%s], 私密需求: [%v], 需要图片支持: [%s]。请在控制台添加对应可用模型或检查 API Key 状态。", cls.TaskType, cls.IsPrivate, img), "no_healthy_route", "no_route_available")
		return
	}
	// Rotation: first pick only, failover keeps scored order.
	// Skipped when alias affinity pinned a route: rotation would
	// otherwise rotate the sticky first pick away on the next round
	// (per-route currents persist across requests), defeating the
	// pin. No-affinity requests rotate exactly as before.
	poolKey := requestedModel
	if explicitPin != "" {
		poolKey = explicitPin
	}
	ordered := candidates
	if explicitPin == "" && len(aliasTargets) > 0 && !affinityPinned {
		billedByKey := map[string]int{}
		for _, c := range candidates {
			q, _ := g.Store.GetQuota(c.Key.ID)
			billedByKey[c.Key.ID] = q.BilledTokensToday
		}
		kaggleID := ""
		for _, c := range candidates {
			if strings.Contains(c.Route.BaseURL, "mp-staging.kaggle.net") || c.Route.ModelID == "google/gemini-3-flash-preview" {
				// Kaggle main route identification: prefer the mp-staging
				// URL; the modelId fallback is documented in the contract
				// as the current production Kaggle alias target.
				kaggleID = c.Route.ModelID
				break
			}
		}
		ordered = g.Rotator.ReorderForRotation(candidates, poolKey, scheduler.SizeClassOf(cls.EstimatedTokens), kaggleID, billedByKey)
	}
	if cls.IsExplicitSession {
		stickyStatus := "miss"
		if affinityPinned && len(ordered) > 0 && ordered[0].IsSticky {
			stickyStatus = "hit"
		} else {
			for _, c := range ordered {
				if c.IsSticky {
					stickyStatus = "demoted"
					break
				}
			}
		}
		w.Header().Set("x-gateway-session-sticky", stickyStatus)
	}
	stream := false
	if v, ok := raw["stream"].(bool); ok {
		stream = v
	}
	sizeClass := scheduler.SizeClassOf(cls.EstimatedTokens)
	// Try candidates in order, failover before first byte only.
	var chain []string
	var lastStatus int
	for _, cand := range ordered {
		// Per-key active pacing: prefer unpaced candidates (already ordered
		// first by selectCandidates). If we reach a paced key, wait briefly
		// when wait <= pacerMaxSingleWait, else skip to avoid blocking.
		if wait, reason := g.keyPacer().Check(cand.Key.ID, cand.Key.RPMLimit, time.Now()); wait > 0 {
			if wait > pacerMaxSingleWait {
				chain = append(chain, fmt.Sprintf("%s (paced:%s)", cand.Route.ModelID, reason))
				continue
			}
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-r.Context().Done():
				timer.Stop()
				return
			}
		}
		// Half-open probe lock: only one trial at a time.
		if cand.Route.CircuitState == "half_open" {
			if !g.acquireHalfOpen(cand.Route.ID) {
				continue
			}
			defer g.releaseHalfOpen(cand.Route.ID)
		}
		g.keyPacer().RecordDispatch(cand.Key.ID, cand.Key.RPMLimit, time.Now())
		tier := upstream.TimeoutTierFor(cand.Route.ID, cand.Route.Name, cand.Route.ModelID, cand.Route.UpstreamModel, cand.Route.BaseURL, cand.Route.TaskRole, stream)
		attemptStart := time.Now()
		if stream {
			sr := g.callUpstreamStream(r.Context(), w, cand, bodyBytes, format, displayModel, cls.EstimatedTokens, tier.TimeoutMs, streamIdleChunkTimeout)
			attemptDur := time.Since(attemptStart)
			latency := int(time.Since(start).Milliseconds())
			if !sr.committed {
				if sr.clientAborted {
					return
				}
				if sr.emptyStream {
					chain = append(chain, fmt.Sprintf("%s (%s)", cand.Route.ModelID, "fail_empty_content"))
					_ = g.Store.RecordFailure(cand.Route.ID, cand.Key.ID, "fail_empty_content", "Streaming response carried no assistant content or tool_calls", latency, false)
					g.observe(cand, sizeClass, bridge.CategoryEmptyStream, attemptDur, true)
					lastStatus = 502
					continue
				}
				if sr.upstreamErr != nil {
					chain = append(chain, fmt.Sprintf("%s (%d %s)", cand.Route.ModelID, sr.statusCode, sr.upstreamErr.Category))
					g.applyFailure(cand, sr.upstreamErr, sr.statusCode, latency)
					g.observe(cand, sizeClass, string(sr.upstreamErr.Category), attemptDur, true)
					lastStatus = sr.statusCode
					continue
				}
				continue
			}
			// Committed stream already flushed live to w. Record metrics & audit.
			billed := sr.totalTokens
			usageSource := "upstream"
			if billed <= 0 {
				billed = cls.EstimatedTokens
				usageSource = "estimate"
			}
			_ = g.Store.RecordSuccess(cand.Route.ID, cand.Key.ID, billed, 0, latency)
			// Feed real TTFT (instead of full-generation wall time) into MAB so
			// fast-starting long outputs are not penalized as slow routes. Pass
			// stream=false when real TTFT was measured because bridge.Observe
			// drops latency when stream=true (legacy buffered-stream behavior).
			if sr.ttft > 0 {
				g.observe(cand, sizeClass, bridge.CategoryOK, sr.ttft, false)
			} else {
				g.observe(cand, sizeClass, bridge.CategoryOK, attemptDur, true)
			}
			_ = g.Store.ResetKey429(cand.Key.ID)
			g.keyPacer().RecordSuccess(cand.Key.ID)
			if cls.IsExplicitSession {
				_ = g.Store.SetAffinity(cls.SessionKey, cand.Route.ID, cand.Key.ID, 1800)
			}
			_ = g.Store.IncrementTokenUsage(token.ID, billed)
			chain = append(chain, fmt.Sprintf("%s (200 校验通过)", cand.Route.ModelID))
			chainJSON, _ := json.Marshal(chain)
			var costUSD *float64
			if sr.hasUsageSplit {
				if v, found := CostFor(cand.Route.ModelID, int64(sr.promptTokens), int64(sr.completionTokens)); found {
					costUSD = &v
				}
			}
			ttftVal := sr.ttftMs
			_ = g.Store.AddAudit(store.AuditRow{
				RequestID: newRequestID(), Timestamp: time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00"),
				SessionKey: cls.SessionKey, ClientTokenID: token.ID, ClientTokenName: token.Name,
				DetectedTaskType: cls.TaskType, IsPrivate: cls.IsPrivate,
				SelectedProviderKeyID: cand.Key.ID, SelectedRouteID: cand.Route.ID, SelectedModelID: cand.Route.ModelID,
				FailoverChainJSON: string(chainJSON), EstimatedTokens: cls.EstimatedTokens, BilledTokens: billed, CostUSD: costUSD,
				UsageSource: usageSource, LatencyMs: latency, TTFTMs: &ttftVal, StatusCode: 200, ValidatorResult: "unverified",
				PreviewPrompt: previewPrompt(msgs), RequestedModel: rawModel,
				BatchID: strings.TrimSpace(r.Header.Get("X-Batch-Id")),
				TaskID:  strings.TrimSpace(r.Header.Get("X-Task-Id")),
			})
			_ = g.AutoEnrollRoute(cand.Route)
			return
		}
		status, respBody, usage, upstreamErr := g.callUpstream(cand, bodyBytes, raw, stream, tier.TimeoutMs)
		attemptDur := time.Since(attemptStart)
		latency := int(time.Since(start).Milliseconds())
		if upstreamErr != nil {
			chain = append(chain, fmt.Sprintf("%s (%d %s)", cand.Route.ModelID, status, upstreamErr.Category))
			g.applyFailure(cand, upstreamErr, status, latency)
			g.observe(cand, sizeClass, string(upstreamErr.Category), attemptDur, stream)
			lastStatus = status
			continue
		}
		// Non-streaming repair, in Node adapters.ts order: tool-rescue
		// first, then tool-args, then the validator runs on the
		// repaired body. Streaming responses skip rescue, args and the
		// full validator, but they do get an SSE content presence
		// check below: an empty stream fails over like a validator
		// failure. Both repairs fail open (original body unchanged on
		// any doubt) and never trigger failover by themselves; a
		// validator failure after repair still fails over, as in Node.
		if !stream {
			declared := []string{}
			toolDefs := []toolargs.ToolDef{}
			if t, ok := raw["tools"].([]interface{}); ok {
				for _, tool := range t {
					if tm, ok := tool.(map[string]interface{}); ok {
						if fn, ok := tm["function"].(map[string]interface{}); ok {
							if name, ok := fn["name"].(string); ok {
								declared = append(declared, name)
								var params map[string]interface{}
								if p, ok := fn["parameters"].(map[string]interface{}); ok {
									params = p
								}
								toolDefs = append(toolDefs, toolargs.ToolDef{Name: name, Parameters: params})
							}
						}
					}
				}
			}
			if repaired, _, _ := toolrescue.RescueResponse(respBody, declared); repaired != nil {
				respBody = repaired
			}
			if repaired, _, _ := toolargs.RepairResponse(respBody, toolDefs); repaired != nil {
				respBody = repaired
			}
			vr := validator.Validate(respBody, declared, rfType)
			if !vr.Valid {
				chain = append(chain, fmt.Sprintf("%s (%s)", cand.Route.ModelID, vr.Code))
				// Validation failure counts as an upstream failure for
				// failover, but does not penalise the route like a 5xx:
				// record the metric only (Node: validator failure -> failover).
				_ = g.Store.RecordFailure(cand.Route.ID, cand.Key.ID, vr.Code, vr.Reason, latency, false)
				g.observe(cand, sizeClass, bridge.CategoryValidatorFail, attemptDur, stream)
				lastStatus = 502
				continue
			}
		}
		// Streaming content check: the buffered SSE body must carry at
		// least one assistant delta with content or a tool_call,
		// otherwise the upstream "succeeded" with an empty stream and
		// the client would see nothing. Empty streams fail over
		// exactly like a validator failure (metric only, no route
		// penalty); tool-rescue and tool-args still never touch a
		// stream, and the full validator never runs on SSE.
		sseUsage := 0
		if stream {
			var hasContent bool
			hasContent, sseUsage = sseStreamContent(respBody)
			if !hasContent {
				chain = append(chain, fmt.Sprintf("%s (%s)", cand.Route.ModelID, "fail_empty_content"))
				_ = g.Store.RecordFailure(cand.Route.ID, cand.Key.ID, "fail_empty_content", "Streaming response carried no assistant content or tool_calls", latency, false)
				g.observe(cand, sizeClass, bridge.CategoryEmptyStream, attemptDur, stream)
				lastStatus = 502
				continue
			}
		}
		// Success.
		billed := usage
		if billed <= 0 {
			billed = cls.EstimatedTokens
		}
		// Audit honesty: only non-streaming responses passed the full
		// validator. Streaming responses only passed the SSE content
		// presence check, so they are "unverified". Billed tokens are
		// upstream usage only when actually parsed (non-streaming
		// usage, or a usage chunk inside the stream); otherwise they
		// are the prompt estimate and must say so.
		validatorResult := "pass"
		usageSource := "upstream"
		if stream {
			validatorResult = "unverified"
			if sseUsage > 0 {
				billed = sseUsage
			} else {
				usageSource = "estimate"
			}
		} else if usage <= 0 {
			usageSource = "estimate"
		}
		_ = g.Store.RecordSuccess(cand.Route.ID, cand.Key.ID, billed, 0, latency)
		g.observe(cand, sizeClass, bridge.CategoryOK, attemptDur, stream)
		_ = g.Store.ResetKey429(cand.Key.ID)
		g.keyPacer().RecordSuccess(cand.Key.ID)
		if cls.IsExplicitSession {
			_ = g.Store.SetAffinity(cls.SessionKey, cand.Route.ID, cand.Key.ID, 1800)
		}
		_ = g.Store.IncrementTokenUsage(token.ID, billed)
		chain = append(chain, fmt.Sprintf("%s (200 校验通过)", cand.Route.ModelID))
		chainJSON, _ := json.Marshal(chain)
		// Cost tracking (market reference, never actual spend): price this
		// request from the upstream usage split. Unknown price or missing
		// usage split => costUSD stays nil (NULL in the audit row), never 0.
		// Pricing must never fail the request.
		var costUSD *float64
		if p, c, ok := parseUsageSplit(respBody, stream); ok {
			if v, found := CostFor(cand.Route.ModelID, int64(p), int64(c)); found {
				costUSD = &v
			}
		}
		_ = g.Store.AddAudit(store.AuditRow{
			// Millisecond precision, matching Node's toISOString shape.
			// Second precision made same-second bursts indistinguishable
			// and broke newest-first audit ordering (Phase 6 battery).
			RequestID: newRequestID(), Timestamp: time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00"),
			SessionKey: cls.SessionKey, ClientTokenID: token.ID, ClientTokenName: token.Name,
			DetectedTaskType: cls.TaskType, IsPrivate: cls.IsPrivate,
			SelectedProviderKeyID: cand.Key.ID, SelectedRouteID: cand.Route.ID, SelectedModelID: cand.Route.ModelID,
			FailoverChainJSON: string(chainJSON), EstimatedTokens: cls.EstimatedTokens, BilledTokens: billed, CostUSD: costUSD,
			UsageSource: usageSource, LatencyMs: latency, StatusCode: 200, ValidatorResult: validatorResult,
			PreviewPrompt: previewPrompt(msgs), RequestedModel: rawModel,
			BatchID: strings.TrimSpace(r.Header.Get("X-Batch-Id")),
			TaskID:  strings.TrimSpace(r.Header.Get("X-Task-Id")),
		})
		// Auto-enroll (Phase 5): a route that just succeeded is proven
		// working, so it appends at the last position of every alias
		// it is not already in (vision capability-filtered). This runs
		// only on confirmed success, never on failure or validator
		// failure, and a failed enrolment never breaks the response.
		_ = g.AutoEnrollRoute(cand.Route)
		if cachePol.Enabled && chatCacheKey != "" && !stream {
			g.respCache().Set(chatCacheKey, 200, cand.Route.ModelID, respBody, cachePol.TTL)
		}
		g.chatSuccess(w, format, respBody, stream, displayModel, cls.EstimatedTokens)
		return
	}
	_ = lastStatus
	g.chatError(w, format, 502, "Upstream failed on all candidates: "+strings.Join(chain, "; "), "upstream_error", "all_candidates_failed")
}

func (g *Gateway) selectCandidates(cls scheduler.Classification, explicitPin string, aliasTargets []string, routes []scheduler.Route, keys map[string]scheduler.ProviderKey, cfg scheduler.SchedulerConfig) ([]scheduler.Candidate, bool) {
	if cls.RoutingMode == "auto" {
		aliasTargets = nil
	}
	wSticky, wRole, wRel, wCost, wLat := cfg.Weights()
	var out []scheduler.Candidate
	// Session affinity (explicit sessions only).
	var affRouteID string
	if cls.IsExplicitSession {
		if rid, _, ok, _ := g.Store.GetAffinity(cls.SessionKey); ok {
			affRouteID = rid
		}
	}
	for _, route := range routes {
		key, ok := keys[route.ProviderKeyID]
		if !ok {
			continue
		}
		eff := g.effectiveStateWithHeal(route, &key)
		switch eff {
		case "unconfigured", "disabled", "exhausted", "unavailable_for_key", "cooldown":
			continue
		}
		quota, _ := g.Store.GetQuota(key.ID)
		if !scheduler.HardFilter(cls, route, &quota) {
			continue
		}
		metrics, _ := g.Store.GetMetrics(route.ID)
		ver := verificationStatus(route, &key, metrics, eff)
		rRel := clamp01(float64(route.ReliabilityScore) / 100)
		lLat := clamp01(float64(metrics.LatencyP50) / 5000)
		cCost := clamp01((route.CostWeight - 1) / 9)
		if explicitPin != "" {
			if route.ModelID == explicitPin {
				score := 1000 + rRel*10 - lLat*5
				out = append(out, scheduler.Candidate{Route: route, Key: key, EffectiveState: eff, Score: score, TargetIdx: -1})
			}
			continue
		}
		if len(aliasTargets) > 0 {
			idx := -1
			for i, t := range aliasTargets {
				if t == route.ModelID {
					idx = i
					break
				}
			}
			if idx >= 0 {
				score, _ := scheduler.ComputeAliasScore(idx, &route.ReliabilityScore, metrics.LatencyP50, &quota, ver, route.MaxContext, route.BaseURL, cls.EstimatedTokens, cls.RequestLanguage, nil, true)
				out = append(out, scheduler.Candidate{Route: route, Key: key, EffectiveState: eff, Score: score, TargetIdx: idx})
			}
			continue
		}
		// Auto: sticky/role/reliability/cost/latency.
		isSticky := affRouteID != "" && affRouteID == route.ID
		sSticky := 0.0
		if isSticky {
			sSticky = 1
			if cls.TaskType == "reasoning" && route.TaskRole == "fast" {
				isSticky, sSticky = false, 0
			}
		}
		mRole := 0.35
		if route.TaskRole == cls.TaskType {
			mRole = 1
		} else if route.TaskRole == "auto" {
			mRole = 0.8
		}
		penalty := 0.0
		if eff == "degraded" {
			penalty = 0.3
		}
		score := wSticky*sSticky + wRole*mRole + wRel*rRel - wCost*cCost - wLat*lLat - penalty
		out = append(out, scheduler.Candidate{Route: route, Key: key, EffectiveState: eff, Score: score, IsSticky: isSticky, TargetIdx: -1})
	}
	// Sort descending by score, stable by original order (alias order
	// is preserved for equal scores because Go sort is stable here
	// only if we use a stable sort; see below).
	sortCandidates(out)
	// Alias affinity: the Auto branch scores stickiness, but alias
	// branches never did, so a conversation could rotate to a
	// different model every round. When a stored affinity points at
	// a route that is in this alias pool and survived HardFilter and
	// the health checks (it is in `out`), pin it first. A route that
	// failed those checks is not in `out` and is never forced.
	// The caller skips rotation when this pins, so the affinity
	// route stays first instead of being rotated away.
	affinityPinned := false
	if len(aliasTargets) > 0 && affRouteID != "" {
		for i := range out {
			if out[i].Route.ID == affRouteID {
				out[i].IsSticky = true
				aff := out[i]
				copy(out[1:i+1], out[0:i])
				out[0] = aff
				affinityPinned = true
				break
			}
		}
	}
	// Deprioritize currently paced keys behind unpaced healthy keys while
	// preserving relative score order inside each group.
	if len(out) > 1 {
		now := time.Now()
		pacer := g.keyPacer()
		unpaced := make([]scheduler.Candidate, 0, len(out))
		paced := make([]scheduler.Candidate, 0)
		for _, c := range out {
			if wait, _ := pacer.Check(c.Key.ID, c.Key.RPMLimit, now); wait > 0 {
				paced = append(paced, c)
			} else {
				unpaced = append(unpaced, c)
			}
		}
		if len(unpaced) > 0 && len(paced) > 0 {
			if affinityPinned {
				// If the sticky route was pushed into paced, allow rotation on unpaced routes.
				if wait, _ := pacer.Check(out[0].Key.ID, out[0].Key.RPMLimit, now); wait > 0 {
					affinityPinned = false
				}
			}
			out = append(unpaced, paced...)
		}
	}
	return out, affinityPinned
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func (g *Gateway) applyFailure(cand scheduler.Candidate, uerr *upstream.Error, status int, latency int) {
	g.releaseHalfOpen(cand.Route.ID)
	g.emitLifecycleForFailure(cand, status, uerr.Message)
	// Metric only for non-penalising categories.
	switch uerr.Category {
	case upstream.CategoryUnsupportedParam, upstream.CategoryBadRequest, upstream.CategoryContextOverflow:
		_ = g.Store.RecordFailure(cand.Route.ID, cand.Key.ID, string(uerr.Category), uerr.Message, latency, false)
		return
	case upstream.CategoryRateLimited:
		g.keyPacer().RecordRateLimit(cand.Key.ID, time.Now())
		if uerr.IsDailyQuota {
			tomorrow := time.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
			_ = g.Store.UpdateKeyState(cand.Key.ID, "exhausted", tomorrow.Format(time.RFC3339), false)
		} else {
			secs := 60
			if uerr.RetryAfter != nil && *uerr.RetryAfter > 0 {
				secs = *uerr.RetryAfter
			} else {
				n := cand.Key.Consecutive429 + 1
				secs = 60
				for i := 1; i < n; i++ {
					secs *= 2
					if secs >= 900 {
						secs = 900
						break
					}
				}
				if secs > 900 {
					secs = 900
				}
			}
			_ = g.Store.UpdateKeyState(cand.Key.ID, "cooldown", time.Now().Add(time.Duration(secs)*time.Second).Format(time.RFC3339), true)
		}
		_ = g.Store.RecordFailure(cand.Route.ID, cand.Key.ID, string(uerr.Category), uerr.Message, latency, false)
	case upstream.CategoryQuotaExhausted:
		// 429-driven quota errors must auto-heal with a dated backoff
		// (60s, doubling per consecutive 429, cap 900s; Retry-After
		// wins), so the key recovers on its own instead of being
		// retried on every request. (A bare "exhausted" with an empty
		// cooldown now also heals on next request — see
		// effectiveStateWithHeal — but the dated backoff is still
		// what keeps a genuinely exhausted key from being hammered.)
		// A genuinely exhausted daily quota simply re-429s after the
		// cooldown and backs off again, recovering automatically when
		// the quota refreshes.
		secs := 60
		if uerr.RetryAfter != nil && *uerr.RetryAfter > 0 {
			secs = *uerr.RetryAfter
		} else {
			n := cand.Key.Consecutive429 + 1
			secs = 60
			for i := 1; i < n; i++ {
				secs *= 2
				if secs >= 900 {
					secs = 900
					break
				}
			}
			if secs > 900 {
				secs = 900
			}
		}
		_ = g.Store.UpdateKeyState(cand.Key.ID, "exhausted", time.Now().Add(time.Duration(secs)*time.Second).Format(time.RFC3339), true)
		_ = g.Store.RecordFailure(cand.Route.ID, cand.Key.ID, string(uerr.Category), uerr.Message, latency, false)
	case upstream.CategoryAuthInvalid:
		_ = g.Store.UpdateKeyState(cand.Key.ID, "disabled", "", false)
		_ = g.Store.RecordFailure(cand.Route.ID, cand.Key.ID, string(uerr.Category), uerr.Message, latency, false)
	case upstream.CategoryModelForbidden:
		// A single upstream 403 is often transient (proxy/quota
		// flicker — e.g. Kaggle Gemini intermittently 403s while
		// quota is alive), so lock briefly and let
		// effectiveStateWithHeal revive the route on its own.
		// A genuinely forbidden model simply re-403s after the
		// lock and backs off again; the cost is one probe request
		// per lock window, versus 12h of a live route being
		// filtered out of every pool it belongs to.
		_ = g.Store.UpdateRouteState(cand.Route.ID, "unavailable_for_key", time.Now().Add(10*time.Minute).Format(time.RFC3339))
		_ = g.Store.RecordFailure(cand.Route.ID, cand.Key.ID, string(uerr.Category), uerr.Message, latency, false)
	case upstream.CategoryModelGone:
		// The model is gone for good (HTTP 410: retired/removed upstream).
		// Disable the route so it is never tried again; an admin can
		// re-enable it from the panel if the model ever comes back.
		// Without this, a dead route burns failover time on every
		// request until someone notices and cleans it up by hand.
		_ = g.Store.DisableRoute(cand.Route.ID)
		_ = g.Store.RecordFailure(cand.Route.ID, cand.Key.ID, string(uerr.Category), uerr.Message, latency, false)
	case upstream.CategoryTimeout, upstream.CategoryServerError:
		_ = g.Store.RecordFailure(cand.Route.ID, cand.Key.ID, string(uerr.Category), uerr.Message, latency, true)
	default:
		_ = g.Store.RecordFailure(cand.Route.ID, cand.Key.ID, string(uerr.Category), uerr.Message, latency, false)
	}
}

// sseStreamContent inspects a buffered SSE response body (already fully
// received from upstream, before the gateway re-streams it). It reports
// whether any data chunk carried assistant content (a non-blank
// choices[].delta.content) or a tool_call, and captures a usage chunk's
// total_tokens when present (OpenAI streams emit usage only when the
// client asked for stream_options.include_usage). Lines that are not
// "data:" payloads, "[DONE]", or malformed JSON are skipped; a body
// with no content-bearing chunk is empty even if it parsed cleanly.
func sseStreamContent(body []byte) (bool, int) {
	hasContent := false
	usageTokens := 0
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						ID string `json:"id"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				TotalTokens      int `json:"total_tokens"`
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		for _, ch := range chunk.Choices {
			if strings.TrimSpace(ch.Delta.Content) != "" || len(ch.Delta.ToolCalls) > 0 {
				hasContent = true
			}
		}
		if chunk.Usage != nil {
			if chunk.Usage.TotalTokens > 0 {
				usageTokens = chunk.Usage.TotalTokens
			} else if p, c := chunk.Usage.PromptTokens, chunk.Usage.CompletionTokens; p > 0 || c > 0 {
				usageTokens = p + c
			}
		}
	}
	return hasContent, usageTokens
}

// ensureStreamUsage asks a streaming upstream to include a usage chunk
// (stream_options.include_usage=true) so the gateway can price the
// request from the real prompt/completion split. Without it most
// upstreams emit no usage in SSE at all, or a total-only chunk, and the
// audit row's cost stays NULL even though the model has a price — that
// is why Roo's streaming coder requests were never priced while
// non-streaming pins and the Anthropic path (which already sets this
// in translateAnthropicRequest) were. Only additive: an explicit
// include_usage=false from the client is respected, and a malformed
// non-object stream_options is left alone.
func ensureStreamUsage(reqBody map[string]interface{}) {
	so, ok := reqBody["stream_options"].(map[string]interface{})
	if !ok {
		if _, present := reqBody["stream_options"]; present {
			return
		}
		reqBody["stream_options"] = map[string]interface{}{"include_usage": true}
		return
	}
	if _, present := so["include_usage"]; !present {
		so["include_usage"] = true
	}
}

// callUpstream forwards to the route's base URL + /chat/completions
// with the route's upstream model substituted. It returns
// (status, body, billedTokens, upstreamError). Streaming bodies are
// returned whole; the caller checks the buffered SSE body for content
// before re-streaming it. Chunk-level watchdog semantics remain a
// documented Phase 3 gap for SSE (see contract).
func (g *Gateway) callUpstream(cand scheduler.Candidate, origBody []byte, raw map[string]interface{}, stream bool, timeoutMs int) (int, []byte, int, *upstream.Error) {
	key, err := g.decrypt(cand.Key.EncryptedKey)
	if err != nil {
		return 0, nil, 0, &upstream.Error{Category: upstream.CategoryAuthInvalid, Message: "stored key could not be decrypted"}
	}
	nativeGemini := isNativeGeminiProvider(cand.Route.ProviderType) || isNativeGeminiProvider(cand.Key.ProviderType)
	var fwd []byte
	var url string
	if nativeGemini {
		var convErr error
		fwd, convErr = openAIToGeminiRequest(origBody)
		if convErr != nil {
			return 400, nil, 0, &upstream.Error{Category: upstream.CategoryBadRequest, Message: convErr.Error()}
		}
		url = geminiEndpointURL(cand.Route.BaseURL, cand.Route.UpstreamModel, false)
	} else {
		reqBody := map[string]interface{}{}
		_ = json.Unmarshal(origBody, &reqBody)
		reqBody["model"] = cand.Route.UpstreamModel
		// Remove gateway-only fields if present.
		delete(reqBody, "metadata")
		delete(reqBody, "thinking_budget_tokens")
		// Streaming: ask the upstream for a usage chunk, so cost tracking
		// (and the billed-token count) use the real split instead of the
		// prompt estimate. The Anthropic path already does this in
		// translateAnthropicRequest; the OpenAI path did not, which is why
		// Roo's streaming coder requests were never priced.
		if stream {
			ensureStreamUsage(reqBody)
		}
		fwd, _ = json.Marshal(reqBody)
		base := strings.TrimRight(cand.Route.BaseURL, "/")
		url = base + "/chat/completions"
		// Base URLs in Node already point at /v1; a base ending in /v1
		// yields /v1/chat/completions, which is correct. A base that
		// already ends in /chat/completions is left alone.
		if strings.HasSuffix(base, "/chat/completions") {
			url = base
		}
	}
	req, err := http.NewRequest("POST", url, bytes.NewReader(fwd))
	if err != nil {
		return 0, nil, 0, &upstream.Error{Category: upstream.CategoryServerError, Message: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	if nativeGemini {
		req.Header.Set("x-goog-api-key", key)
	} else {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := pooledHTTPClient(timeoutMs)
	resp, err := client.Do(req)
	if err == nil && resp != nil {
		g.ObserveUpstreamRateLimitHeaders(cand.Key.ID, resp.Header)
	}
	if err != nil {
		// Timeout detection: net.Error with Timeout() true.
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			return 0, nil, 0, &upstream.Error{Category: upstream.CategoryTimeout, Message: err.Error()}
		}
		return 0, nil, 0, &upstream.Error{Category: upstream.CategoryServerError, Message: err.Error()}
	}
	defer resp.Body.Close()
	body, readErr := readBounded(resp.Body, maxUpstreamBodyBytes(), "upstream response body")
	if readErr != nil {
		return resp.StatusCode, nil, 0, &upstream.Error{Category: upstream.CategoryServerError, Message: readErr.Error()}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Parse error param/code for normalisation.
		var parsed struct {
			Error struct {
				Param string `json:"param"`
				Code  string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &parsed)
		uerr := upstream.Normalize(resp.StatusCode, string(body), resp.Header, strings.ToLower(parsed.Error.Param), strings.ToLower(parsed.Error.Code))
		return resp.StatusCode, nil, 0, uerr
	}
	if nativeGemini {
		oaiBody, tot, convErr := geminiToOpenAIResponse(body, cand.Route.UpstreamModel)
		if convErr != nil {
			return resp.StatusCode, nil, 0, &upstream.Error{Category: upstream.CategoryServerError, Message: convErr.Error()}
		}
		return resp.StatusCode, oaiBody, tot, nil
	}
	billed := 0
	if !stream {
		var parsed struct {
			Usage *struct {
				TotalTokens int `json:"total_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(body, &parsed) == nil && parsed.Usage != nil {
			billed = parsed.Usage.TotalTokens
		}
	}
	return resp.StatusCode, body, billed, nil
}

// ---- parsing helpers ----

func stringVal(v interface{}) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func metaSession(raw map[string]interface{}) string {
	if md, ok := raw["metadata"].(map[string]interface{}); ok {
		for _, k := range []string{"conversation_id", "thread_id", "project_id"} {
			if s := stringVal(md[k]); s != "" {
				return s
			}
		}
	}
	for _, k := range []string{"conversation_id", "thread_id", "user"} {
		if s := stringVal(raw[k]); s != "" {
			return s
		}
	}
	return ""
}

func newRequestID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return fmt.Sprintf("req_%x", b)
}

func parseMessages(v interface{}) []scheduler.Message {
	arr, ok := v.([]interface{})
	if !ok {
		return nil
	}
	out := []scheduler.Message{}
	for _, item := range arr {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		msg := scheduler.Message{Role: stringVal(m["role"])}
		switch c := m["content"].(type) {
		case string:
			msg.Content = c
		case []interface{}:
			parts := []scheduler.ContentPart{}
			for _, p := range c {
				pm, ok := p.(map[string]interface{})
				if !ok {
					continue
				}
				part := scheduler.ContentPart{Type: stringVal(pm["type"]), Text: stringVal(pm["text"])}
				if iu, ok := pm["image_url"].(map[string]interface{}); ok {
					part.ImageURL = &struct {
						URL string `json:"url"`
					}{URL: stringVal(iu["url"])}
				}
				parts = append(parts, part)
			}
			msg.Content = parts
		}
		out = append(out, msg)
	}
	return out
}

func previewPrompt(msgs []scheduler.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			t := msgs[i].Text()
			if len(t) > 100 {
				t = t[:100]
			}
			if msgs[i].HasImage() {
				return "[Image Redacted] " + t
			}
			return t
		}
	}
	if len(msgs) > 0 {
		t := msgs[len(msgs)-1].Text()
		if len(t) > 100 {
			t = t[:100]
		}
		return t
	}
	return ""
}

func sortCandidates(c []scheduler.Candidate) {
	// Stable insertion sort (candidate lists are small).
	for i := 1; i < len(c); i++ {
		for j := i; j > 0 && c[j].Score > c[j-1].Score; j-- {
			c[j], c[j-1] = c[j-1], c[j]
		}
	}
}

func intQuery(r *http.Request, name string, def, min, max int) int {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	if n < min {
		return min
	}
	if n > max {
		return max
	}
	return n
}

func isValidReasoningEffort(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "none", "minimal", "low", "medium", "high":
		return true
	default:
		return false
	}
}
