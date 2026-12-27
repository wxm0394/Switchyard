package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

func TestApplyOfferAddsCreatesOnlyAddsIdempotent(t *testing.T) {
	gw := newOffersPlanTestGateway(t)
	key := scheduler.ProviderKey{
		ID: "pkey-mistral", Name: "Mistral Key", ProviderType: "openai",
		EncryptedKey: "enc:x", KeyMask: "m-...1", KeyState: "healthy",
		BaseURL: "https://api.mistral.ai/v1",
	}
	if err := gw.Store.UpsertKey(key); err != nil {
		t.Fatal(err)
	}
	doc := OfferRegistryDocument{
		SchemaVersion: "0.1",
		Offers: []OfferRecord{
			{OfferID: "o1", ProviderID: "mistral", ModelID: "codestral-latest", BaseURL: "https://api.mistral.ai/v1", APIFormat: "openai_compatible", LifecycleState: "active"},
			{OfferID: "o2", ProviderID: "cerebras", ModelID: "gpt-oss-120b", BaseURL: "https://api.cerebras.ai/v1", APIFormat: "openai_compatible", LifecycleState: "active"},
		},
	}
	rep, err := gw.ApplyOfferAdds(doc, OfferApplyRequest{SkipPreflight: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Created != 1 || len(rep.Results) != 1 || rep.Results[0].ModelID != "mistral/codestral-latest" {
		t.Fatalf("unexpected report %+v", rep)
	}
	routes, _ := gw.Store.ListRoutes()
	if len(routes) != 1 || !routes[0].Enabled || routes[0].ProviderKeyID != "pkey-mistral" {
		t.Fatalf("route not created as expected %+v", routes)
	}
	// Idempotent: second apply creates nothing.
	rep2, err := gw.ApplyOfferAdds(doc, OfferApplyRequest{SkipPreflight: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Created != 0 {
		t.Fatalf("second apply created %d", rep2.Created)
	}
}

func TestApplyOfferAddsMountsPoolsOverridesAndIsIdempotent(t *testing.T) {
	gw := newOffersPlanTestGateway(t)
	if err := gw.Store.UpsertKey(scheduler.ProviderKey{
		ID: "pkey-mistral", Name: "Mistral Key", ProviderType: "openai", EncryptedKey: "enc:x", KeyState: "healthy", BaseURL: "https://api.mistral.ai/v1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := gw.Store.UpsertAlias(store.Alias{ID: "fast-id", Alias: "fast", TargetModels: []string{"mistral/existing"}}); err != nil {
		t.Fatal(err)
	}
	doc := OfferRegistryDocument{SchemaVersion: "0.1", Offers: []OfferRecord{{
		OfferID: "o-pool", ProviderID: "mistral", ModelID: "codestral-latest", BaseURL: "https://api.mistral.ai/v1", APIFormat: "openai_compatible", LifecycleState: "active",
		Verification: OfferVerification{Status: "verified"}, Switchyard: &OfferSwitchyardHint{RoutePrefix: "mistral", SuggestedAliases: []string{"fast", "created-pool", "pi"}},
	}}}
	rep, err := gw.ApplyOfferAdds(doc, OfferApplyRequest{SkipPreflight: true, MountPools: true})
	if err != nil {
		t.Fatal(err)
	}
	// "pi" is a dedicated line and is filtered at plan time (explained in the
	// plan reason), so it never reaches apply: 2 mounted, 0 skipped.
	if len(rep.Results) != 1 || len(rep.Results[0].MountedPools) != 2 || len(rep.Results[0].SkippedPools) != 0 {
		t.Fatalf("unexpected pool mount report: %+v", rep.Results)
	}
	fast, _ := gw.Store.GetAlias("fast")
	created, _ := gw.Store.GetAlias("created-pool")
	if fast == nil || created == nil || fast.TargetModels[len(fast.TargetModels)-1] != "mistral/codestral-latest" || created.TargetModels[0] != "mistral/codestral-latest" {
		t.Fatalf("pools not mounted at tail: fast=%+v created=%+v", fast, created)
	}
	rep2, err := gw.ApplyOfferAdds(doc, OfferApplyRequest{SkipPreflight: true, MountPools: true, PoolOverrides: map[string][]string{"o-pool": {"fast"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep2.Results) != 1 || len(rep2.Results[0].MountedPools) != 0 || len(rep2.Results[0].SkippedPools) != 1 {
		t.Fatalf("idempotent mount did not skip existing member: %+v", rep2.Results)
	}
	rep3, err := gw.ApplyOfferAdds(doc, OfferApplyRequest{SkipPreflight: true, MountPools: true, PoolOverrides: map[string][]string{"o-pool": {}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep3.Results) != 1 || len(rep3.Results[0].MountedPools) != 0 || len(rep3.Results[0].SkippedPools) != 1 {
		t.Fatalf("empty override not reported: %+v", rep3.Results)
	}
	// An override that names a dedicated line must be refused at apply time.
	rep4, err := gw.ApplyOfferAdds(doc, OfferApplyRequest{SkipPreflight: true, MountPools: true, PoolOverrides: map[string][]string{"o-pool": {"pi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep4.Results) != 1 || len(rep4.Results[0].MountedPools) != 0 || len(rep4.Results[0].SkippedPools) != 1 {
		t.Fatalf("dedicated override not refused: %+v", rep4.Results)
	}
}

func TestApplyOfferAdds_PreflightBlocksDeadRoutesAndEmitsLifecycle(t *testing.T) {
	// Mock OpenAI-compatible upstream returning 200 / 410 Gone / 402 / 404 by model
	openaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer live-secret-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		buf := make([]byte, 2048)
		n, _ := r.Body.Read(buf)
		body := string(buf[:n])
		switch {
		case strings.Contains(body, "live-model"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"ok","choices":[{"message":{"content":"pong"}}]}`))
		case strings.Contains(body, "retired-410-model"):
			w.WriteHeader(http.StatusGone)
			_, _ = w.Write([]byte(`{"error":"model retired"}`))
		case strings.Contains(body, "exhausted-402-model"):
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte(`{"error":"insufficient_quota"}`))
		case strings.Contains(body, "missing-404-model"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"model_not_found"}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer openaiSrv.Close()

	// Mock native Gemini upstream verifying x-goog-api-key and :generateContent path
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1beta/models/gemini-2.5-flash:generateContent" && r.Header.Get("x-goog-api-key") == "gemini-secret" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"pong"}]}}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer geminiSrv.Close()

	gw := newOffersPlanTestGateway(t)
	_ = gw.Store.UpsertKey(scheduler.ProviderKey{
		ID: "pkey-openai", Name: "NVIDIA NIM", ProviderType: "openai",
		EncryptedKey: "live-secret-key", KeyMask: "nv-...1", KeyState: "healthy",
		BaseURL: openaiSrv.URL + "/v1",
	})
	_ = gw.Store.UpsertKey(scheduler.ProviderKey{
		ID: "pkey-gemini", Name: "Google Gemini", ProviderType: "gemini",
		EncryptedKey: "gemini-secret", KeyMask: "AIza...1", KeyState: "healthy",
		BaseURL: geminiSrv.URL + "/v1beta",
	})

	doc := OfferRegistryDocument{
		SchemaVersion: "0.1",
		Offers: []OfferRecord{
			{
				OfferID: "nvidia_nim:live-model", ProviderID: "nvidia_nim", ModelID: "live-model",
				BaseURL: openaiSrv.URL + "/v1", APIFormat: "openai_chat", LifecycleState: "active",
				Switchyard: &OfferSwitchyardHint{ProviderType: "openai", RoutePrefix: "nvidia_nim"},
			},
			{
				OfferID: "nvidia_nim:retired-410-model", ProviderID: "nvidia_nim", ModelID: "retired-410-model",
				BaseURL: openaiSrv.URL + "/v1", APIFormat: "openai_chat", LifecycleState: "active",
				Switchyard: &OfferSwitchyardHint{ProviderType: "openai", RoutePrefix: "nvidia_nim"},
			},
			{
				OfferID: "nvidia_nim:exhausted-402-model", ProviderID: "nvidia_nim", ModelID: "exhausted-402-model",
				BaseURL: openaiSrv.URL + "/v1", APIFormat: "openai_chat", LifecycleState: "active",
				Switchyard: &OfferSwitchyardHint{ProviderType: "openai", RoutePrefix: "nvidia_nim"},
			},
			{
				OfferID: "nvidia_nim:missing-404-model", ProviderID: "nvidia_nim", ModelID: "missing-404-model",
				BaseURL: openaiSrv.URL + "/v1", APIFormat: "openai_chat", LifecycleState: "active",
				Switchyard: &OfferSwitchyardHint{ProviderType: "openai", RoutePrefix: "nvidia_nim"},
			},
			{
				OfferID: "google_gemini:gemini-2.5-flash", ProviderID: "google_gemini", ModelID: "gemini-2.5-flash",
				BaseURL: geminiSrv.URL + "/v1beta", APIFormat: "gemini_native", LifecycleState: "active",
				Switchyard: &OfferSwitchyardHint{ProviderType: "gemini", RoutePrefix: "gemini"},
			},
		},
	}

	rep, err := gw.ApplyOfferAdds(doc, OfferApplyRequest{
		OfferPlanRequest: OfferPlanRequest{
			ProviderKeyBindings: map[string]string{
				"nvidia_nim":    "pkey-openai",
				"google_gemini": "pkey-gemini",
			},
		},
		PreflightTimeoutMs: 5000,
	})
	if err != nil {
		t.Fatalf("ApplyOfferAdds failed: %v", err)
	}
	if !rep.Preflight {
		t.Fatalf("expected preflight=true by default")
	}
	if rep.Created != 2 || rep.Blocked != 3 || rep.Skipped != 0 {
		t.Fatalf("expected created=2 blocked=3 skipped=0, got %+v", rep)
	}

	// Only the 2 live routes should exist in SQLite; 0 dead routes created!
	routes, err := gw.Store.ListRoutes()
	if err != nil {
		t.Fatalf("ListRoutes: %v", err)
	}
	if len(routes) != 2 {
		t.Fatalf("expected exactly 2 live routes in SQLite, got %d: %+v", len(routes), routes)
	}

	// Verify 3 lifecycle events were emitted (410->provider_withdrawn, 402->exhausted, 404->provider_withdrawn)
	sink := gw.getLifecycleSink()
	sink.mu.Lock()
	events := append([]OfferLifecycleEvent(nil), sink.events...)
	sink.mu.Unlock()
	if len(events) != 3 {
		t.Fatalf("expected 3 lifecycle events emitted, got %d: %+v", len(events), events)
	}
	eventByModel := map[string]OfferLifecycleEvent{}
	for _, ev := range events {
		eventByModel[ev.ModelID] = ev
	}
	if eventByModel["retired-410-model"].Event != "provider_withdrawn" || eventByModel["retired-410-model"].HTTPStatus != 410 {
		t.Fatalf("expected 410->provider_withdrawn, got %+v", eventByModel["retired-410-model"])
	}
	if eventByModel["exhausted-402-model"].Event != "exhausted" || eventByModel["exhausted-402-model"].HTTPStatus != 402 {
		t.Fatalf("expected 402->exhausted, got %+v", eventByModel["exhausted-402-model"])
	}
	if eventByModel["missing-404-model"].Event != "provider_withdrawn" || eventByModel["missing-404-model"].HTTPStatus != 404 {
		t.Fatalf("expected 404->provider_withdrawn, got %+v", eventByModel["missing-404-model"])
	}
}
