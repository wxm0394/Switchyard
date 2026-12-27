package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wxm0394/Switchyard/internal/redact"
	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/bridge-contracts"
)

const (
	lifecycleMaxRingSize         = 200
	lifecycleMaxWebhookQueueSize = 250
	lifecycleMaxBodyBytes        = 64 * 1024 // 64 KiB cap for single lifecycle event POST
)

// OfferLifecycleEvent is the generated anonymous, secret-free bridge contract.
type OfferLifecycleEvent = contracts.LifecycleEvent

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
	mu             sync.Mutex
	events         []OfferLifecycleEvent
	lastEmitted    map[string]time.Time
	jsonlPath      string
	webhookURL     string
	webhookToken   string
	httpClient     *http.Client
	webhookQueue   chan OfferLifecycleEvent
	backoffDelays  []time.Duration
	webhookSuccess uint64
	webhookFailure uint64
	webhookDropped uint64
	workerOnce     sync.Once
	workerCancel   context.CancelFunc
}

func newLifecycleEventSink() *LifecycleEventSink {
	sink := &LifecycleEventSink{
		events:        make([]OfferLifecycleEvent, 0, 32),
		jsonlPath:     strings.TrimSpace(os.Getenv("SWITCHYARD_LIFECYCLE_EVENTS_PATH")),
		webhookURL:    strings.TrimSpace(os.Getenv("SWITCHYARD_WOOLRADAR_WEBHOOK_URL")),
		webhookToken:  strings.TrimSpace(os.Getenv("SWITCHYARD_WOOLRADAR_WEBHOOK_TOKEN")),
		httpClient:    &http.Client{Timeout: 8 * time.Second},
		webhookQueue:  make(chan OfferLifecycleEvent, lifecycleMaxWebhookQueueSize),
		backoffDelays: []time.Duration{1 * time.Second, 4 * time.Second, 16 * time.Second},
	}
	if sink.webhookURL != "" {
		sink.ensureWebhookWorker()
	}
	return sink
}

func (sink *LifecycleEventSink) ensureWebhookWorker() {
	sink.workerOnce.Do(func() {
		if sink.webhookQueue == nil {
			sink.webhookQueue = make(chan OfferLifecycleEvent, lifecycleMaxWebhookQueueSize)
		}
		if sink.httpClient == nil {
			sink.httpClient = &http.Client{Timeout: 8 * time.Second}
		}
		if len(sink.backoffDelays) == 0 {
			sink.backoffDelays = []time.Duration{1 * time.Second, 4 * time.Second, 16 * time.Second}
		}
		ctx, cancel := context.WithCancel(context.Background())
		sink.workerCancel = cancel
		go sink.runWebhookWorker(ctx)
	})
}

func (sink *LifecycleEventSink) runWebhookWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-sink.webhookQueue:
			if !ok {
				return
			}
			sink.deliverWebhookEventWithRetry(ctx, ev)
		}
	}
}

func (sink *LifecycleEventSink) deliverWebhookEventWithRetry(ctx context.Context, ev OfferLifecycleEvent) {
	sink.mu.Lock()
	targetURL := sink.webhookURL
	token := sink.webhookToken
	client := sink.httpClient
	delays := make([]time.Duration, len(sink.backoffDelays))
	copy(delays, sink.backoffDelays)
	sink.mu.Unlock()

	if targetURL == "" {
		return
	}

	maxAttempts := len(delays) + 1
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			backoff := delays[attempt-1]
			select {
			case <-ctx.Done():
				atomic.AddUint64(&sink.webhookFailure, 1)
				return
			case <-time.After(backoff):
			}
		}

		reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		status, err := postLifecycleWebhook(reqCtx, client, targetURL, token, ev)
		cancel()

		if err == nil && status >= 200 && status < 300 {
			atomic.AddUint64(&sink.webhookSuccess, 1)
			return
		}

		// 4xx status (client error): DO NOT RETRY!
		if status >= 400 && status < 500 {
			atomic.AddUint64(&sink.webhookFailure, 1)
			log.Printf("[lifecycle-webhook] non-retryable HTTP %d for %s/%s: %v", status, ev.ProviderID, ev.ModelID, err)
			return
		}

		// 5xx status or network error (status == 0 or status >= 500):
		if attempt == maxAttempts-1 {
			atomic.AddUint64(&sink.webhookFailure, 1)
			log.Printf("[lifecycle-webhook] exhausted retries for %s/%s (last status %d): %v", ev.ProviderID, ev.ModelID, status, err)
			return
		}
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
		sink.ensureWebhookWorker()
		res.WebhookAttempted = true
		sink.mu.Lock()
		q := sink.webhookQueue
		sink.mu.Unlock()
		if q != nil {
			select {
			case q <- ev:
				res.WebhookDelivered = true
			default:
				atomic.AddUint64(&sink.webhookDropped, 1)
				log.Printf("[lifecycle-webhook] queue full (capacity %d), dropped event for %s/%s", lifecycleMaxWebhookQueueSize, ev.ProviderID, ev.ModelID)
				res.WebhookError = "queue full, event dropped"
			}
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
		successCount := atomic.LoadUint64(&sink.webhookSuccess)
		failureCount := atomic.LoadUint64(&sink.webhookFailure)
		droppedCount := atomic.LoadUint64(&sink.webhookDropped)
		sink.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"count":                 len(copied),
			"webhook_configured":    webhookConfigured,
			"jsonl_path_configured": jsonlConfigured,
			"webhook_success_count": successCount,
			"webhook_failure_count": failureCount,
			"webhook_dropped_count": droppedCount,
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
