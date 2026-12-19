package gateway

import (
	"testing"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/upstream"
)

func TestEmitLifecycleForFailureWiringAndThrottle(t *testing.T) {
	gw := newOffersPlanTestGateway(t)
	cand := scheduler.Candidate{Route: scheduler.Route{
		ID: "rt1", ModelID: "openrouter/z-ai/glm-5.3-flash",
		UpstreamModel: "z-ai/glm-5.3-flash", BaseURL: "https://openrouter.ai/api/v1",
	}}
	gw.applyFailure(cand, &upstream.Error{Category: upstream.CategoryQuotaExhausted, Message: "402 quota_exhausted"}, 402, 10)
	gw.applyFailure(cand, &upstream.Error{Category: upstream.CategoryQuotaExhausted, Message: "402 quota_exhausted"}, 402, 10)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sink := gw.getLifecycleSink()
		sink.mu.Lock()
		n := len(sink.events)
		sink.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	sink := gw.getLifecycleSink()
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.events) != 1 {
		t.Fatalf("expected 1 throttled event, got %d", len(sink.events))
	}
	ev := sink.events[0]
	if ev.ProviderID != "openrouter" || ev.Event != "exhausted" || ev.ModelID != "z-ai/glm-5.3-flash" {
		t.Fatalf("unexpected event %+v", ev)
	}
}
