package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

func newOffersPlanTestGateway(t *testing.T) *Gateway {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "offers_plan_test.db")
	st, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	return New(st, Config{})
}

func TestPlanOfferImport_DiffMatrixAndDryRunSafety(t *testing.T) {
	gw := newOffersPlanTestGateway(t)

	// Seed local provider keys (never exposed in plan output)
	groqKey := scheduler.ProviderKey{
		ID:           "pkey-groq",
		Name:         "Groq Cloud",
		ProviderType: "openai",
		EncryptedKey: "enc:super-secret-groq-key-value",
		KeyMask:      "gsk_...1234",
		KeyState:     "healthy",
		BaseURL:      "https://api.groq.com/openai/v1",
	}
	modelscopeKey := scheduler.ProviderKey{
		ID:           "pkey-ms",
		Name:         "ModelScope 魔搭",
		ProviderType: "openai",
		EncryptedKey: "enc:super-secret-ms-key-value",
		KeyMask:      "ms-...9999",
		KeyState:     "healthy",
		BaseURL:      "https://api-inference.modelscope.cn/v1",
	}
	zhipuKey := scheduler.ProviderKey{
		ID:           "pkey-zhipu",
		Name:         "智谱 GLM",
		ProviderType: "openai",
		EncryptedKey: "enc:super-secret-zhipu-key",
		KeyMask:      "zp-...5678",
		KeyState:     "healthy",
		BaseURL:      "https://open.bigmodel.cn/api/paas/v4",
	}
	for _, k := range []scheduler.ProviderKey{groqKey, modelscopeKey, zhipuKey} {
		if err := gw.Store.UpsertKey(k); err != nil {
			t.Fatalf("upsert key %s: %v", k.ID, err)
		}
	}

	// Seed existing routes:
	// 1) groq/llama-3.3-70b-versatile -> matches cleanly (noop)
	// 2) zhipu_glm/glm-4.7-flash -> drifted base_url & disabled (update)
	// 3) modelscope/GLM-5.2 -> currently enabled, but offer is provider_withdrawn (retire)
	existingRoutes := []scheduler.Route{
		{
			ID:            "rt-groq-llama",
			Name:          "groq/llama-3.3-70b-versatile",
			ProviderKeyID: "pkey-groq",
			ModelID:       "groq/llama-3.3-70b-versatile",
			BaseURL:       "https://api.groq.com/openai/v1",
			ProviderType:  "openai",
			UpstreamModel: "llama-3.3-70b-versatile",
			Enabled:       true,
		},
		{
			ID:            "rt-zhipu-flash",
			Name:          "zhipu_glm/glm-4.7-flash",
			ProviderKeyID: "pkey-zhipu",
			ModelID:       "zhipu_glm/glm-4.7-flash",
			BaseURL:       "https://open.bigmodel.cn/api/paas/v3",
			ProviderType:  "openai",
			UpstreamModel: "glm-4.7-flash",
			Enabled:       false,
		},
		{
			ID:            "rt-ms-glm52",
			Name:          "modelscope/GLM-5.2",
			ProviderKeyID: "pkey-ms",
			ModelID:       "modelscope/GLM-5.2",
			BaseURL:       "https://api-inference.modelscope.cn/v1",
			ProviderType:  "openai",
			UpstreamModel: "GLM-5.2",
			Enabled:       true,
		},
	}
	for _, rt := range existingRoutes {
		if err := gw.Store.UpsertRoute(rt); err != nil {
			t.Fatalf("upsert route %s: %v", rt.ID, err)
		}
	}

	doc := OfferRegistryDocument{
		SchemaVersion:  "0.1",
		GeneratedAt:    "2026-12-19T07:30:00Z",
		Source:         "WoolRadar test snapshot",
		Count:          5,
		ProvidersCount: 4,
		Offers: []OfferRecord{
			{
				OfferID:        "groq:llama-3.3-70b-versatile",
				ProviderID:     "groq",
				ProviderName:   "Groq Cloud",
				ModelID:        "llama-3.3-70b-versatile",
				BaseURL:        "https://api.groq.com/openai/v1",
				APIFormat:      "openai_chat",
				Quota:          OfferQuota{Unit: "tokens", ResetCycle: "daily", Summary: "100k TPD"},
				TermsRisk:      "low",
				LifecycleState: "active",
				ClaimURL:       "https://console.groq.com/keys",
				Switchyard:     &OfferSwitchyardHint{ProviderType: "openai", RoutePrefix: "groq", SuggestedAliases: []string{"fast"}},
			},
			{
				OfferID:        "groq:qwen/qwen3-32b",
				ProviderID:     "groq",
				ProviderName:   "Groq Cloud",
				ModelID:        "qwen/qwen3-32b",
				BaseURL:        "https://api.groq.com/openai/v1",
				APIFormat:      "openai_chat",
				Quota:          OfferQuota{Unit: "tokens", ResetCycle: "daily", Summary: "500k TPD"},
				TermsRisk:      "low",
				LifecycleState: "active",
				ClaimURL:       "https://console.groq.com/keys",
				Switchyard:     &OfferSwitchyardHint{ProviderType: "openai", RoutePrefix: "groq", SuggestedAliases: []string{"coding"}},
			},
			{
				OfferID:        "zhipu_glm:glm-4.7-flash",
				ProviderID:     "zhipu_glm",
				ProviderName:   "智谱 GLM",
				ModelID:        "glm-4.7-flash",
				BaseURL:        "https://open.bigmodel.cn/api/paas/v4",
				APIFormat:      "openai_chat",
				Quota:          OfferQuota{Unit: "unlimited_rate_limited", ResetCycle: "none", Summary: "0-cost Flash"},
				TermsRisk:      "low",
				LifecycleState: "active",
				ClaimURL:       "https://bigmodel.cn/",
				Switchyard:     &OfferSwitchyardHint{ProviderType: "openai", RoutePrefix: "zhipu_glm"},
			},
			{
				OfferID:         "modelscope:GLM-5.2",
				ProviderID:      "modelscope",
				ProviderName:    "ModelScope",
				ModelID:         "GLM-5.2",
				BaseURL:         "https://api-inference.modelscope.cn/v1",
				APIFormat:       "openai_chat",
				Quota:           OfferQuota{Unit: "requests", ResetCycle: "daily", Summary: "2000 RPD"},
				TermsRisk:       "medium",
				LifecycleState:  "provider_withdrawn",
				LifecycleReason: "Upstream removed GLM-5.2 from free inference",
				ClaimURL:        "https://modelscope.cn/my/myaccesstoken",
				Switchyard:      &OfferSwitchyardHint{ProviderType: "openai", RoutePrefix: "modelscope"},
			},
			{
				OfferID:        "cerebras:qwen-3-32b",
				ProviderID:     "cerebras",
				ProviderName:   "Cerebras",
				ModelID:        "qwen-3-32b",
				BaseURL:        "https://api.cerebras.ai/v1",
				APIFormat:      "openai_chat",
				Quota:          OfferQuota{Unit: "tokens", ResetCycle: "daily", Summary: "1M TPD"},
				TermsRisk:      "low",
				LifecycleState: "active",
				ClaimURL:       "https://cloud.cerebras.ai/",
				Switchyard:     &OfferSwitchyardHint{ProviderType: "openai", RoutePrefix: "cerebras", KeyEnvHint: "CEREBRAS_API_KEY"},
			},
		},
	}

	payload, _ := json.Marshal(OfferPlanRequest{
		Document:    &doc,
		IncludeNoop: true,
	})
	rec := httptest.NewRecorder()
	httpReq := httptest.NewRequest(http.MethodPost, "/api/gateway/offers/plan", bytes.NewReader(payload))
	gw.handleOffersPlan(rec, httpReq)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Ensure no encrypted key or secret material leaked
	if strings.Contains(rec.Body.String(), "super-secret") {
		t.Fatalf("secret leaked in offers plan response: %s", rec.Body.String())
	}

	var plan OfferImportPlan
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil {
		t.Fatalf("unmarshal plan: %v", err)
	}
	if !plan.DryRun {
		t.Fatalf("expected dry_run=true")
	}
	if plan.Summary.Add != 1 || plan.Summary.Update != 1 || plan.Summary.Retire != 1 || plan.Summary.SkipNoKey != 1 || plan.Summary.Noop != 1 {
		t.Fatalf("unexpected summary: %+v", plan.Summary)
	}

	byOffer := map[string]OfferPlanAction{}
	for _, a := range plan.Actions {
		byOffer[a.OfferID] = a
	}

	if got := byOffer["modelscope:GLM-5.2"]; got.Action != "retire" || !strings.Contains(got.Reason, "provider_withdrawn") {
		t.Fatalf("expected retire for GLM-5.2, got %+v", got)
	}
	if got := byOffer["groq:qwen/qwen3-32b"]; got.Action != "add" || got.ProposedRoute == nil || got.ProposedRoute.ModelID != "groq/qwen/qwen3-32b" {
		t.Fatalf("expected add draft for groq qwen3-32b, got %+v", got)
	}
	if got := byOffer["zhipu_glm:glm-4.7-flash"]; got.Action != "update" || len(got.Changes) != 2 {
		t.Fatalf("expected update with 2 changes for zhipu_glm, got %+v", got)
	}
	if got := byOffer["cerebras:qwen-3-32b"]; got.Action != "skip_no_key" || got.KeyEnvHint != "CEREBRAS_API_KEY" {
		t.Fatalf("expected skip_no_key for cerebras, got %+v", got)
	}
	if got := byOffer["groq:llama-3.3-70b-versatile"]; got.Action != "noop" {
		t.Fatalf("expected noop for existing groq llama, got %+v", got)
	}

	// Verify dry-run performed ZERO mutations in SQLite
	afterRoutes, err := gw.Store.ListRoutes()
	if err != nil {
		t.Fatalf("list routes after plan: %v", err)
	}
	if len(afterRoutes) != len(existingRoutes) {
		t.Fatalf("dry-run mutated routes: before=%d after=%d", len(existingRoutes), len(afterRoutes))
	}
}

func TestHandleOffersPlan_SourcePathAndProviderFilter(t *testing.T) {
	gw := newOffersPlanTestGateway(t)
	_ = gw.Store.UpsertKey(scheduler.ProviderKey{
		ID: "pkey-or", Name: "OpenRouter", ProviderType: "openai",
		EncryptedKey: "enc:or-key", KeyMask: "sk-or-...abcd", KeyState: "healthy",
		BaseURL: "https://openrouter.ai/api/v1",
	})

	offersFile := filepath.Join(t.TempDir(), "offers.json")
	doc := OfferRegistryDocument{
		SchemaVersion:  "0.1",
		GeneratedAt:    "2026-12-19T07:30:00Z",
		Source:         "local offers.json",
		Count:          2,
		ProvidersCount: 2,
		Offers: []OfferRecord{
			{
				OfferID: "openrouter:deepseek/deepseek-r1:free", ProviderID: "openrouter", ProviderName: "OpenRouter",
				ModelID: "deepseek/deepseek-r1:free", BaseURL: "https://openrouter.ai/api/v1", APIFormat: "openai_chat",
				Quota: OfferQuota{Unit: "requests", ResetCycle: "daily", Summary: "50 RPD"}, TermsRisk: "medium",
				LifecycleState: "active", ClaimURL: "https://openrouter.ai/keys",
			},
			{
				OfferID: "groq:llama-3.3-70b-versatile", ProviderID: "groq", ProviderName: "Groq",
				ModelID: "llama-3.3-70b-versatile", BaseURL: "https://api.groq.com/openai/v1", APIFormat: "openai_chat",
				Quota: OfferQuota{Unit: "tokens", ResetCycle: "daily", Summary: "100k TPD"}, TermsRisk: "low",
				LifecycleState: "active", ClaimURL: "https://console.groq.com/keys",
			},
		},
	}
	raw, _ := json.Marshal(doc)
	if err := os.WriteFile(offersFile, raw, 0600); err != nil {
		t.Fatalf("write temp offers file: %v", err)
	}

	mux := http.NewServeMux()
	gw.RegisterAdmin(mux, AdminGuardConfig{AllowNoAuth: true})

	body, _ := json.Marshal(OfferPlanRequest{
		SourcePath: offersFile,
		Providers:  []string{"openrouter"},
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/gateway/offers/plan", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var plan OfferImportPlan
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if plan.Summary.Evaluated != 1 || plan.Summary.Add != 1 {
		t.Fatalf("expected 1 evaluated & 1 add, got %+v", plan.Summary)
	}
	if plan.Actions[0].ProposedRoute.PrivacyTier != "public" {
		t.Fatalf("expected medium terms_risk to map to privacy_tier=public, got %q", plan.Actions[0].ProposedRoute.PrivacyTier)
	}
}

func TestHandleOffersPlan_OversizedBodyReturns413(t *testing.T) {
	gw := newOffersPlanTestGateway(t)
	oversized := bytes.Repeat([]byte("a"), int(offersPlanMaxBodyBytes)+64)
	rec := httptest.NewRecorder()
	httpReq := httptest.NewRequest(http.MethodPost, "/api/gateway/offers/plan", bytes.NewReader(oversized))
	gw.handleOffersPlan(rec, httpReq)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMatchLocalProviderKeyExactOnly(t *testing.T) {
	keys := []scheduler.ProviderKey{
		{ID: "k1", Name: "Kaggle GPU (30h/week - Qwen3.6-35B-A3B)", BaseURL: "https://kaggle.example/v1"},
		{ID: "k2", Name: "openference Key (DeepSeek-V4.1-Flash-Free)", BaseURL: "https://openference.example/v1"},
		{ID: "k3", Name: "Mistral Key", BaseURL: "https://api.mistral.ai/v1"},
		{ID: "k4", Name: "openrouter-a", BaseURL: "https://openrouter.ai/api/v1"},
		{ID: "k5", Name: "openrouter-b", BaseURL: "https://openrouter.ai/api/v1/"},
	}

	// Name substring must not bind.
	if got := matchLocalProviderKey(OfferRecord{ProviderID: "aliyun_qwen", BaseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1"}, keys, nil); got != nil {
		t.Fatalf("aliyun_qwen bound by name to %q", got.Name)
	}
	if got := matchLocalProviderKey(OfferRecord{ProviderID: "deepseek", BaseURL: "https://api.deepseek.com/v1"}, keys, nil); got != nil {
		t.Fatalf("deepseek bound by name to %q", got.Name)
	}
	// Unique exact base_url binds.
	if got := matchLocalProviderKey(OfferRecord{ProviderID: "mistral", BaseURL: "https://api.mistral.ai/v1/"}, keys, nil); got == nil || got.ID != "k3" {
		t.Fatalf("mistral exact base_url not bound: %+v", got)
	}
	// Ambiguous base_url does not bind without explicit binding.
	if got := matchLocalProviderKey(OfferRecord{ProviderID: "openrouter", BaseURL: "https://openrouter.ai/api/v1"}, keys, nil); got != nil {
		t.Fatalf("ambiguous base_url bound to %q", got.Name)
	}
	if got := matchLocalProviderKey(OfferRecord{ProviderID: "openrouter", BaseURL: "https://openrouter.ai/api/v1"}, keys, map[string]string{"openrouter": "k5"}); got == nil || got.ID != "k5" {
		t.Fatalf("explicit binding not honored: %+v", got)
	}
}

func TestOfferPoolSuggestions(t *testing.T) {
	gw := newOffersPlanTestGateway(t)
	if err := gw.Store.UpsertAlias(store.Alias{ID: "pool-fast", Alias: "fast", TargetModels: []string{"mistral/old"}}); err != nil {
		t.Fatal(err)
	}
	offer := OfferRecord{
		ProviderID: "mistral", ModelID: "codestral-latest", LifecycleState: "active",
		Verification: OfferVerification{Status: "verified"},
		Switchyard:   &OfferSwitchyardHint{RoutePrefix: "mistral", SuggestedAliases: []string{"fast", "new-pool", "pi"}},
	}
	aliases, err := gw.Store.ListAliases()
	if err != nil {
		t.Fatal(err)
	}
	got, skipped := offerPoolSuggestions(offer, aliases)
	if len(got) != 2 || got[0].Alias != "fast" || !got[0].Exists || got[0].AlreadyMember {
		t.Fatalf("unexpected suggestions: %+v", got)
	}
	if got[1].Exists || got[1].Position != "tail" || got[1].AlreadyMember {
		t.Fatalf("unexpected missing-pool suggestion: %+v", got[1])
	}
	if !strings.Contains(got[0].Reason, "verification.status=verified") || !strings.Contains(got[0].Reason, "lifecycle_state=active") {
		t.Fatalf("reason missing verification/lifecycle: %q", got[0].Reason)
	}
	if !strings.Contains(skipped, "pi") {
		t.Fatalf("dedicated alias was not explained: %q", skipped)
	}
	empty, skipped := offerPoolSuggestions(OfferRecord{LifecycleState: "active"}, aliases)
	if len(empty) != 0 || skipped != "" {
		t.Fatalf("empty suggestions must remain empty: %+v %q", empty, skipped)
	}
}

func TestParseOfferRegistryDocument_RejectsUnsupportedSchemaVersions(t *testing.T) {
	valid := []byte(`{"schema_version":"0.1","generated_at":"2026-12-27T00:00:00Z","source":"test","count":0,"providers_count":0,"offers":[]}`)
	if _, err := parseOfferRegistryDocument(valid, "test"); err != nil {
		t.Fatalf("valid schema version rejected: %v", err)
	}

	for _, version := range []string{"1.0", "2.0", "0.2", ""} {
		raw := []byte(`{"schema_version":"` + version + `","generated_at":"2026-12-27T00:00:00Z","source":"test","count":0,"providers_count":0,"offers":[]}`)
		if _, err := parseOfferRegistryDocument(raw, "test"); err == nil {
			t.Fatalf("schema version %q was accepted", version)
		}
	}
	missing := []byte(`{"generated_at":"2026-12-27T00:00:00Z","source":"test","count":0,"providers_count":0,"offers":[]}`)
	if _, err := parseOfferRegistryDocument(missing, "test"); err == nil {
		t.Fatal("missing schema version was accepted")
	}
}
