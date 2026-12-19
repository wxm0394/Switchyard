package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wxm0394/Switchyard/internal/redact"
	"github.com/wxm0394/Switchyard/internal/scheduler"
)

const (
	lifecycleMaxRingSize  = 200
	lifecycleMaxBodyBytes = 64 * 1024 // 64 KiB cap for single lifecycle event POST
)

// OfferLifecycleEvent is the anonymous, secret-free feedback contract emitted by
// Switchyard probes/failover and consumed by WoolRadar's Offer Registry
// (`POST /api/lifecycle-events` / `applyLifecycleEvent`).
type OfferLifecycleEvent struct {
	ProviderID string `json:"provider_id"`
	ModelID    string `json:"model_id"`
	Event      string `json:"event"` // exhausted | provider_withdrawn | identity_mismatch | rate_limited | expired | recovered
	ObservedAt string `json:"observed_at"`
	HTTPStatus int    `json:"http_status,omitempty"`
	Reason     string `json:"reason"`
}

type LifecycleDeliveryResult struct {
	Recorded         bool                `json:"recorded"`
	JSONLWritten     bool                `json:"jsonl_written"`
	WebhookAttempted bool                `json:"webhook_attempted"`
	WebhookDelivered bool                `json:"webhook_delivered"`
	WebhookStatus    int                 `json:"webhook_status,omitempty"`
	WebhookError     string              `json:"webhook_error,omitempty"`
	Event            OfferLifecycleEvent `json:"event"`
}

type LifecycleEventSink struct {
	mu           sync.Mutex
	events       []OfferLifecycleEvent
	lastEmitted  map[string]time.Time
	jsonlPath    string
	webhookURL   string
	webhookToken string
	httpClient   *http.Client
}

func newLifecycleEventSink() *LifecycleEventSink {
	return &LifecycleEventSink{
		events:       make([]OfferLifecycleEvent, 0, 32),
		jsonlPath:    strings.TrimSpace(os.Getenv("SWITCHYARD_LIFECYCLE_EVENTS_PATH")),
		webhookURL:   strings.TrimSpace(os.Getenv("SWITCHYARD_WOOLRADAR_WEBHOOK_URL")),
		webhookToken: strings.TrimSpace(os.Getenv("SWITCHYARD_WOOLRADAR_WEBHOOK_TOKEN")),
		httpClient:   &http.Client{Timeout: 8 * time.Second},
	}
}

func (g *Gateway) getLifecycleSink() *LifecycleEventSink {
	g.lifecycleMu.Lock()
	defer g.lifecycleMu.Unlock()
	if g.lifecycleSink == nil {
		g.lifecycleSink = newLifecycleEventSink()
	}
	return g.lifecycleSink
}

var validLifecycleEvents = map[string]bool{
	"exhausted":          true,
	"provider_withdrawn": true,
	"identity_mismatch":  true,
	"rate_limited":       true,
	"expired":            true,
	"recovered":          true,
}

// ValidateLifecycleEvent checks required fields and enum constraints.
func ValidateLifecycleEvent(ev OfferLifecycleEvent) error {
	if strings.TrimSpace(ev.ProviderID) == "" {
		return errors.New("provider_id is required")
	}
	if strings.TrimSpace(ev.ModelID) == "" {
		return errors.New("model_id is required")
	}
	if !validLifecycleEvents[strings.TrimSpace(ev.Event)] {
		return fmt.Errorf("invalid lifecycle event %q", ev.Event)
	}
	if strings.TrimSpace(ev.Reason) == "" {
		return errors.New("reason is required")
	}
	return nil
}

// ClassifyProbeFailure maps an upstream probe HTTP status / error message /
// identity check result to a WoolRadar OfferLifecycleEvent type.
func ClassifyProbeFailure(statusCode int, errMsg string, identityMismatch bool) (string, bool) {
	if identityMismatch {
		return "identity_mismatch", true
	}
	lower := strings.ToLower(errMsg)
	if statusCode == http.StatusPaymentRequired ||
		strings.Contains(lower, "insufficient_quota") ||
		strings.Contains(lower, "quota exhausted") ||
		strings.Contains(lower, "insufficient balance") ||
		strings.Contains(lower, "credit balance is too low") {
		return "exhausted", true
	}
	if statusCode == http.StatusNotFound ||
		statusCode == http.StatusGone ||
		strings.Contains(lower, "model_not_found") ||
		strings.Contains(lower, "model not found") ||
		strings.Contains(lower, "does not exist") ||
		strings.Contains(lower, "deprecated") ||
		strings.Contains(lower, "withdrawn") {
		return "provider_withdrawn", true
	}
	if statusCode == http.StatusTooManyRequests {
		return "rate_limited", true
	}
	return "", false
}

// InferProviderSlug maps a Switchyard Route to WoolRadar's canonical snake_case
// `provider_id` slug so lifecycle events match `offers.json` 1-to-1.
func InferProviderSlug(rt scheduler.Route) string {
	base := strings.ToLower(strings.TrimSpace(rt.BaseURL))
	switch {
	case strings.Contains(base, "openrouter.ai"):
		return "openrouter"
	case strings.Contains(base, "api.groq.com"):
		return "groq"
	case strings.Contains(base, "cerebras.ai"):
		return "cerebras"
	case strings.Contains(base, "generativelanguage.googleapis.com"):
		return "google_gemini"
	case strings.Contains(base, "api.mistral.ai"):
		return "mistral"
	case strings.Contains(base, "integrate.api.nvidia.com"):
		return "nvidia_nim"
	case strings.Contains(base, "bigmodel.cn"):
		return "zhipu_glm"
	case strings.Contains(base, "siliconflow.cn"):
		return "siliconflow"
	case strings.Contains(base, "modelscope.cn"):
		return "modelscope"
	case strings.Contains(base, "dashscope.aliyuncs.com"):
		return "aliyun_qwen"
	case strings.Contains(base, "api.deepseek.com"):
		return "deepseek"
	case strings.Contains(base, "api.cloudflare.com"):
		return "cloudflare_workers_ai"
	case strings.Contains(base, "router.huggingface.co"), strings.Contains(base, "huggingface.co"):
		return "huggingface"
	}

	// Fallback: inspect route ModelID prefix ("<prefix>/<model>")
	if idx := strings.Index(rt.ModelID, "/"); idx > 0 {
		prefix := strings.ToLower(strings.TrimSpace(rt.ModelID[:idx]))
		switch prefix {
		case "gemini":
			return "google_gemini"
		case "cloudflare":
			return "cloudflare_workers_ai"
		default:
			if prefix != "" {
				return strings.ReplaceAll(prefix, "-", "_")
			}
		}
	}
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(rt.ProviderType), "-", "_"))
}

// EmitLifecycleEvent sanitizes, records, optionally persists to JSONL, and
// optionally pushes an anonymous OfferLifecycleEvent to WoolRadar.
func (g *Gateway) EmitLifecycleEvent(ctx context.Context, ev OfferLifecycleEvent) (LifecycleDeliveryResult, error) {
	ev.ProviderID = strings.ToLower(strings.TrimSpace(ev.ProviderID))
	ev.ModelID = strings.TrimSpace(ev.ModelID)
	ev.Event = strings.TrimSpace(ev.Event)
	if strings.TrimSpace(ev.ObservedAt) == "" {
		ev.ObservedAt = time.Now().UTC().Format(time.RFC3339)
	}
	// Scrub any accidental secret or key material from reason before recording or sending.
	ev.Reason = redact.Default().Redact(redact.TextKindOutput, strings.TrimSpace(ev.Reason))

	if err := ValidateLifecycleEvent(ev); err != nil {
		return LifecycleDeliveryResult{}, err
	}

	sink := g.getLifecycleSink()
	sink.mu.Lock()
	if len(sink.events) >= lifecycleMaxRingSize {
		copy(sink.events, sink.events[1:])
		sink.events[len(sink.events)-1] = ev
	} else {
		sink.events = append(sink.events, ev)
	}
	jsonlPath := sink.jsonlPath
	webhookURL := sink.webhookURL
	webhookToken := sink.webhookToken
	httpClient := sink.httpClient
	sink.mu.Unlock()

	res := LifecycleDeliveryResult{
		Recorded: true,
		Event:    ev,
	}

	if jsonlPath != "" {
		if err := appendLifecycleJSONL(jsonlPath, ev); err == nil {
			res.JSONLWritten = true
		}
	}

	if webhookURL != "" {
		res.WebhookAttempted = true
		status, err := postLifecycleWebhook(ctx, httpClient, webhookURL, webhookToken, ev)
		res.WebhookStatus = status
		if err != nil {
			res.WebhookError = err.Error()
		} else {
			res.WebhookDelivered = true
		}
	}

	return res, nil
}

// EmitRouteProbeFailure classifies a route probe failure and emits a lifecycle
// event if it represents a terminal or rate-limit condition.
func (g *Gateway) EmitRouteProbeFailure(
	ctx context.Context,
	rt scheduler.Route,
	statusCode int,
	errMsg string,
	identityMismatch bool,
) (LifecycleDeliveryResult, bool) {
	evType, ok := ClassifyProbeFailure(statusCode, errMsg, identityMismatch)
	if !ok {
		return LifecycleDeliveryResult{}, false
	}
	providerID := InferProviderSlug(rt)
	modelID := strings.TrimSpace(rt.UpstreamModel)
	if modelID == "" {
		modelID = strings.TrimSpace(rt.ModelID)
	}
	if providerID == "" || modelID == "" {
		return LifecycleDeliveryResult{}, false
	}
	reason := strings.TrimSpace(errMsg)
	if reason == "" {
		reason = fmt.Sprintf("probe detected %s (HTTP %d)", evType, statusCode)
	}
	res, err := g.EmitLifecycleEvent(ctx, OfferLifecycleEvent{
		ProviderID: providerID,
		ModelID:    modelID,
		Event:      evType,
		ObservedAt: time.Now().UTC().Format(time.RFC3339),
		HTTPStatus: statusCode,
		Reason:     reason,
	})
	if err != nil {
		return LifecycleDeliveryResult{}, false
	}
	return res, true
}

func appendLifecycleJSONL(path string, ev OfferLifecycleEvent) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(line)
	return err
}

func postLifecycleWebhook(
	ctx context.Context,
	client *http.Client,
	targetURL string,
	bearerToken string,
	ev OfferLifecycleEvent,
) (int, error) {
	parsed, err := url.Parse(targetURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return 0, fmt.Errorf("invalid webhook url %q", targetURL)
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = readBounded(resp.Body, 16*1024, "lifecycle_webhook_resp")
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}

// handleLifecycleEvents serves GET/POST /api/gateway/offers/lifecycle-events.
func (g *Gateway) handleLifecycleEvents(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		sink := g.getLifecycleSink()
		sink.mu.Lock()
		copied := make([]OfferLifecycleEvent, len(sink.events))
		copy(copied, sink.events)
		webhookConfigured := sink.webhookURL != ""
		jsonlConfigured := sink.jsonlPath != ""
		sink.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"count":                 len(copied),
			"webhook_configured":    webhookConfigured,
			"jsonl_path_configured": jsonlConfigured,
			"events":                copied,
		})
	case http.MethodPost:
		raw, err := readBounded(r.Body, lifecycleMaxBodyBytes, "lifecycle_event_body")
		if err != nil {
			var bErr *byteBudgetError
			if errors.As(err, &bErr) {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]interface{}{"error": bErr.Error()})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
			return
		}
		var ev OfferLifecycleEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid JSON: " + err.Error()})
			return
		}
		res, err := g.EmitLifecycleEvent(r.Context(), ev)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method not allowed"})
	}
}

// emitLifecycleForFailure is the automatic trigger: called from applyFailure
// for every upstream candidate failure. Classifies the failure, throttles
// repeats per provider/model/event to one per hour, and emits async so the
// request path never blocks on JSONL/webhook delivery.
func (g *Gateway) emitLifecycleForFailure(cand scheduler.Candidate, status int, errMsg string) {
	event, ok := ClassifyProbeFailure(status, errMsg, false)
	if !ok {
		return
	}
	ev := OfferLifecycleEvent{
		ProviderID: InferProviderSlug(cand.Route),
		ModelID:    cand.Route.UpstreamModel,
		Event:      event,
		HTTPStatus: status,
		Reason:     errMsg,
	}
	if ev.ModelID == "" {
		ev.ModelID = cand.Route.ModelID
	}
	sink := g.getLifecycleSink()
	key := ev.ProviderID + "|" + ev.ModelID + "|" + ev.Event
	sink.mu.Lock()
	if sink.lastEmitted == nil {
		sink.lastEmitted = map[string]time.Time{}
	}
	if last, seen := sink.lastEmitted[key]; seen && time.Since(last) < time.Hour {
		sink.mu.Unlock()
		return
	}
	sink.lastEmitted[key] = time.Now()
	sink.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = g.EmitLifecycleEvent(ctx, ev)
	}()
}
