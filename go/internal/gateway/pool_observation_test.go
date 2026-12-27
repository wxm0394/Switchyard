package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

func TestPoolObservation_PromoteAndEvict(t *testing.T) {
	gw := newOffersPlanTestGateway(t)
	ctx := context.Background()

	// Setup initial routes & alias
	// manual-1: manual route
	// route-offer-1: candidate offer route
	_ = gw.Store.UpsertRoute(scheduler.Route{
		ID:            "manual-1",
		ModelID:       "manual-route",
		UpstreamModel: "m1",
		Enabled:       true,
	})
	_ = gw.Store.UpsertRoute(scheduler.Route{
		ID:            "route-offer-1",
		ModelID:       "route-offer-1",
		UpstreamModel: "o1",
		Enabled:       true,
	})

	_ = gw.Store.UpsertAlias(store.Alias{
		Alias:        "test-pool",
		TargetModels: []string{"manual-1", "route-offer-1"},
	})

	// Test 1: Promotion in Shadow Mode (SWITCHYARD_POOL_OBSERVATION=shadow)
	t.Setenv("SWITCHYARD_POOL_OBSERVATION", "shadow")
	now := time.Now()

	// Record 20 calls with success count in Store
	for i := 0; i < 20; i++ {
		_ = gw.Store.RecordSuccess("route-offer-1", "key-1", 100, 0, 100)
	}

	gw.EvaluatePoolObservation(ctx, now, true)

	// In shadow mode, DB targets should remain unchanged
	alias, err := gw.Store.GetAlias("test-pool")
	if err != nil {
		t.Fatalf("get alias: %v", err)
	}
	if len(alias.TargetModels) != 2 || alias.TargetModels[0] != "manual-1" || alias.TargetModels[1] != "route-offer-1" {
		t.Fatalf("shadow mode mutated alias: %+v", alias.TargetModels)
	}

	// Test 2: Promotion in ON Mode (SWITCHYARD_POOL_OBSERVATION=on)
	// But immediate predecessor is manual-1, so promotion must NOT swap with manual route
	t.Setenv("SWITCHYARD_POOL_OBSERVATION", "on")
	gw.EvaluatePoolObservation(ctx, now.Add(11*time.Minute), true)

	alias, _ = gw.Store.GetAlias("test-pool")
	if alias.TargetModels[0] != "manual-1" || alias.TargetModels[1] != "route-offer-1" {
		t.Fatalf("unexpected promotion past manual route: %+v", alias.TargetModels)
	}

	// Now add another offer route at index 1: ["manual-1", "route-offer-2", "route-offer-1"]
	_ = gw.Store.UpsertRoute(scheduler.Route{
		ID:            "route-offer-2",
		ModelID:       "route-offer-2",
		UpstreamModel: "o2",
		Enabled:       true,
	})
	_ = gw.Store.UpsertAlias(store.Alias{
		Alias:        "test-pool",
		TargetModels: []string{"manual-1", "route-offer-2", "route-offer-1"},
	})

	// Evaluate again - route-offer-1 should move max 1 position ahead, swapping with route-offer-2
	gw.EvaluatePoolObservation(ctx, now.Add(22*time.Minute), true)
	alias, _ = gw.Store.GetAlias("test-pool")
	if len(alias.TargetModels) != 3 || alias.TargetModels[1] != "route-offer-1" || alias.TargetModels[2] != "route-offer-2" {
		t.Fatalf("expected route-offer-1 to promote to index 1, got %+v", alias.TargetModels)
	}

	// Test 3: Eviction of withdrawn route via pin probe
	// Mock an upstream server returning 404 for route-offer-2
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"model_not_found"}}`))
	}))
	defer upstreamServer.Close()

	_ = gw.Store.UpsertKey(scheduler.ProviderKey{
		ID:           "key-offer-2",
		KeyState:     "withdrawn",
		EncryptedKey: "sk-test",
	})
	_ = gw.Store.UpsertRoute(scheduler.Route{
		ID:            "route-offer-2",
		ModelID:       "route-offer-2",
		UpstreamModel: "o2",
		ProviderKeyID: "key-offer-2",
		BaseURL:       upstreamServer.URL,
		RouteState:    "withdrawn",
		Enabled:       true,
	})

	// Trigger eviction pass
	gw.EvaluatePoolObservation(ctx, now.Add(33*time.Minute), true)

	// route-offer-2 should be evicted from test-pool alias
	alias, _ = gw.Store.GetAlias("test-pool")
	for _, m := range alias.TargetModels {
		if m == "route-offer-2" {
			t.Fatalf("expected route-offer-2 to be evicted from alias targets, got %+v", alias.TargetModels)
		}
	}

	// route-offer-2 route itself must remain enabled in store
	routes, _ := gw.Store.ListRoutes()
	var r2 *scheduler.Route
	for _, r := range routes {
		if r.ID == "route-offer-2" {
			r2 = &r
			break
		}
	}
	if r2 == nil || !r2.Enabled {
		t.Fatalf("expected route-offer-2 route to remain enabled in store, got r2=%+v", r2)
	}
}

func TestLifecycleWebhook_RetryAndMetrics(t *testing.T) {
	var attempts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if attempts.Load() <= 2 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	sink := &LifecycleEventSink{
		events:        make([]OfferLifecycleEvent, 0, 8),
		webhookURL:    srv.URL,
		webhookToken:  "test-token",
		httpClient:    srv.Client(),
		webhookQueue:  make(chan OfferLifecycleEvent, 10),
		backoffDelays: []time.Duration{10 * time.Millisecond, 20 * time.Millisecond},
	}
	sink.ensureWebhookWorker()

	ev := OfferLifecycleEvent{
		ProviderID: "test-prov",
		ModelID:    "test-model",
		Event:      "exhausted",
		Reason:     "out of credit",
		ObservedAt: time.Now().UTC().Format(time.RFC3339),
	}

	sink.webhookQueue <- ev

	// Wait for retries to complete and succeed on 3rd attempt
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if atomic.LoadUint64(&sink.webhookSuccess) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if atomic.LoadUint64(&sink.webhookSuccess) != 1 {
		t.Fatalf("expected 1 webhook success, got %d (attempts=%d)", atomic.LoadUint64(&sink.webhookSuccess), attempts.Load())
	}
}
