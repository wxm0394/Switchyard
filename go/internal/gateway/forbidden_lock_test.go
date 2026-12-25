package gateway

import (
	"testing"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/upstream"
)

// A single upstream 403 must only lock the route briefly: Kaggle
// Gemini intermittently 403s while its quota is alive, and the old
// 12h lock filtered a live 1M-context route out of high for half a
// day (2026-12-24/25, Roo 502s at ~500k context).
func TestModelForbiddenLockIsShort(t *testing.T) {
	gw := newOffersPlanTestGateway(t)
	if err := gw.Store.UpsertKey(scheduler.ProviderKey{
		ID: "pkey-kaggle", Name: "Kaggle", ProviderType: "openai",
		EncryptedKey: "enc:x", KeyMask: "k-...1", KeyState: "healthy",
		BaseURL: "https://example.com/v1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := gw.Store.UpsertRoute(scheduler.Route{
		ID: "rt-gemini", ModelID: "google/gemini-3-flash-preview",
		ProviderKeyID: "pkey-kaggle", BaseURL: "https://example.com/v1",
		Enabled: true, RouteState: "healthy",
	}); err != nil {
		t.Fatal(err)
	}
	cand := scheduler.Candidate{Route: scheduler.Route{
		ID: "rt-gemini", ModelID: "google/gemini-3-flash-preview",
		BaseURL: "https://example.com/v1",
	}}
	before := time.Now()
	gw.applyFailure(cand, &upstream.Error{Category: upstream.CategoryModelForbidden, Message: "403 forbidden"}, 403, 10)
	routes, err := gw.Store.ListRoutes()
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 1 || routes[0].RouteState != "unavailable_for_key" {
		t.Fatalf("unexpected route state %+v", routes)
	}
	until, err := time.Parse(time.RFC3339, routes[0].UnavailableUntil)
	if err != nil {
		t.Fatal(err)
	}
	if until.Before(before.Add(9*time.Minute)) || until.After(before.Add(11*time.Minute)) {
		t.Fatalf("lock until %v, want ~10m after %v", until, before)
	}
}
