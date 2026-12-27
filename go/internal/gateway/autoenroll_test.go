package gateway

import (
	"testing"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

func setupAutoEnroll(t *testing.T) *Gateway {
	t.Helper()
	st := store.NewMemStore()
	_ = st.UpsertKey(scheduler.ProviderKey{ID: "k1", Name: "kaggle", KeyState: "healthy", EncryptedKey: "enc:x"})
	_ = st.UpsertAlias(store.Alias{ID: "a1", Alias: "coder", TargetModels: []string{"model-a"}})
	_ = st.UpsertAlias(store.Alias{ID: "a2", Alias: "fast", TargetModels: []string{"model-a"}})
	_ = st.UpsertAlias(store.Alias{ID: "a3", Alias: "vision", TargetModels: []string{"model-a"}})
	// Dedicated single-model lines: auto-enroll must never append to
	// these, on success or at startup (2026-11-22: a restart turned
	// pi/lnr/kaggle-gpu/ceo into pools and cross-routed their traffic).
	_ = st.UpsertAlias(store.Alias{ID: "a4", Alias: "pi", TargetModels: []string{"deepseek-v4.1-flash-free"}})
	_ = st.UpsertAlias(store.Alias{ID: "a5", Alias: "lnr", TargetModels: []string{"openrouter/z-ai/glm-5.3-flash"}})
	_ = st.UpsertRoute(scheduler.Route{ID: "r1", ModelID: "model-new", ProviderKeyID: "k1", Enabled: true, RouteState: "healthy", SupportsVision: false})
	_ = st.UpsertRoute(scheduler.Route{ID: "r2", ModelID: "model-vis", ProviderKeyID: "k1", Enabled: true, RouteState: "healthy", SupportsVision: true})
	return New(st, Config{})
}

func aliasTargets(g *Gateway, name string) []string {
	a, _ := g.Store.GetAlias(name)
	return a.TargetModels
}

func TestAutoEnrollRouteAppendsLastSkipsVision(t *testing.T) {
	g := setupAutoEnroll(t)
	route := scheduler.Route{ID: "r1", ModelID: "model-new", SupportsVision: false}
	enrolled := g.AutoEnrollRoute(route)
	if len(enrolled) != 2 {
		t.Fatalf("expected enrolment into coder+fast only, got %v", enrolled)
	}
	if got := aliasTargets(g, "coder"); len(got) != 2 || got[1] != "model-new" {
		t.Fatalf("coder targets wrong: %v", got)
	}
	if got := aliasTargets(g, "vision"); len(got) != 1 {
		t.Fatalf("vision must be skipped for non-vision route: %v", got)
	}
	// Second call: alias already contains the modelId, so it is skipped.
	if enrolled := g.AutoEnrollRoute(route); len(enrolled) != 0 {
		t.Fatalf("re-enrolment must skip already-containing aliases, got %v", enrolled)
	}
}

func TestOfferCreatedRouteYieldsToExplicitPoolDecision(t *testing.T) {
	g := setupAutoEnroll(t)
	route := scheduler.Route{ID: "route-offer-12345678", ModelID: "offer/model", SupportsVision: true}
	if enrolled := g.AutoEnrollRoute(route); len(enrolled) != 0 {
		t.Fatalf("offer-created route must not auto-enroll, got %v", enrolled)
	}
	if got := aliasTargets(g, "coder"); len(got) != 1 || got[0] != "model-a" {
		t.Fatalf("coder changed for offer-created route: %v", got)
	}
	if got := aliasTargets(g, "fast"); len(got) != 1 || got[0] != "model-a" {
		t.Fatalf("fast changed for offer-created route: %v", got)
	}
}

func TestAutoEnrollRouteVisionRoute(t *testing.T) {
	g := setupAutoEnroll(t)
	route := scheduler.Route{ID: "r2", ModelID: "model-vis", SupportsVision: true}
	if enrolled := g.AutoEnrollRoute(route); len(enrolled) != 3 {
		t.Fatalf("vision-capable route must enrol into all three aliases, got %v", enrolled)
	}
}

func TestAutoEnrollVerifiedRoutesStartup(t *testing.T) {
	g := setupAutoEnroll(t)
	// r1 becomes verified by a recorded success; r2 stays untested
	// (no successes) and must NOT enrol at startup.
	_ = g.Store.RecordSuccess("r1", "k1", 100, 0, 50)
	enrolled := g.AutoEnrollVerifiedRoutes()
	if len(enrolled) != 2 {
		t.Fatalf("startup scan must enrol verified r1 into coder+fast only, got %v", enrolled)
	}
	if got := aliasTargets(g, "coder"); len(got) != 2 || got[1] != "model-new" {
		t.Fatalf("coder targets wrong after startup scan: %v", got)
	}
	if got := aliasTargets(g, "vision"); len(got) != 1 {
		t.Fatalf("untested vision route must not enrol at startup: %v", got)
	}
}

func TestAutoEnrollSkipsDedicatedAliases(t *testing.T) {
	g := setupAutoEnroll(t)
	// A new working route must join the Layer 1 pools but leave the
	// pinned single-model lines untouched, on success and at startup.
	route := scheduler.Route{ID: "r1", ModelID: "model-new", SupportsVision: false}
	if enrolled := g.AutoEnrollRoute(route); len(enrolled) != 2 {
		t.Fatalf("on-success enrolment must hit coder+fast only, got %v", enrolled)
	}
	if got := aliasTargets(g, "pi"); len(got) != 1 || got[0] != "deepseek-v4.1-flash-free" {
		t.Fatalf("pi must stay a single-model line, got %v", got)
	}
	if got := aliasTargets(g, "lnr"); len(got) != 1 || got[0] != "openrouter/z-ai/glm-5.3-flash" {
		t.Fatalf("lnr must stay a single-model line, got %v", got)
	}
	// Startup scan: same rule for the verified-route pass.
	_ = g.Store.RecordSuccess("r1", "k1", 100, 0, 50)
	g.AutoEnrollVerifiedRoutes()
	if got := aliasTargets(g, "pi"); len(got) != 1 {
		t.Fatalf("startup scan must not append to pi, got %v", got)
	}
	if got := aliasTargets(g, "lnr"); len(got) != 1 {
		t.Fatalf("startup scan must not append to lnr, got %v", got)
	}
}

func TestAutoEnrollSkipsLowendMember(t *testing.T) {
	g := setupAutoEnroll(t)
	// The lowend branch (real production ID) holds two of the removed
	// models; a pin served from it must never bring them back to the
	// main pools (2026-12-10: command-a-03-2025 was re-added this way).
	_ = g.Store.UpsertAlias(store.Alias{ID: "alias-req_0b143f854b1dc097", Alias: "lowend", TargetModels: []string{"command-a-03-2025", "gpt-oss:20b"}})
	_ = g.Store.UpsertRoute(scheduler.Route{ID: "r-low", ModelID: "command-a-03-2025", ProviderKeyID: "k1", Enabled: true, RouteState: "healthy"})
	route := scheduler.Route{ID: "r-low", ModelID: "command-a-03-2025", SupportsVision: false}
	if enrolled := g.AutoEnrollRoute(route); len(enrolled) != 0 {
		t.Fatalf("lowend member must not enrol on success, got %v", enrolled)
	}
	if got := aliasTargets(g, "coder"); len(got) != 1 || got[0] != "model-a" {
		t.Fatalf("coder must be unchanged after lowend pin, got %v", got)
	}
	// Startup scan: a verified lowend route must not enrol either.
	_ = g.Store.RecordSuccess("r-low", "k1", 100, 0, 50)
	if enrolled := g.AutoEnrollVerifiedRoutes(); len(enrolled) != 0 {
		t.Fatalf("startup scan must not enrol a lowend member, got %v", enrolled)
	}
	// A normal model still enrols while the lowend branch exists.
	normal := scheduler.Route{ID: "r1", ModelID: "model-new", SupportsVision: false}
	if enrolled := g.AutoEnrollRoute(normal); len(enrolled) != 2 {
		t.Fatalf("normal model must still enrol into coder+fast, got %v", enrolled)
	}
}

func TestAutoEnrollSkipsMidendMember(t *testing.T) {
	g := setupAutoEnroll(t)
	// The midend branch (real production ID) holds the 11 models that
	// were capability ranks 11-21 of the former 21-model main pool; a
	// pin served from it must never bring them back to the main pools
	// (2026-12-10: Xing4.1-Preview was re-added this way, before the
	// midend exclusion existed).
	_ = g.Store.UpsertAlias(store.Alias{ID: "alias-req_9a6930a774f1ca47", Alias: "midend", TargetModels: []string{"Xing4.1-Preview", "gpt-6-luna"}})
	_ = g.Store.UpsertRoute(scheduler.Route{ID: "r-mid", ModelID: "Xing4.1-Preview", ProviderKeyID: "k1", Enabled: true, RouteState: "healthy"})
	route := scheduler.Route{ID: "r-mid", ModelID: "Xing4.1-Preview", SupportsVision: false}
	if enrolled := g.AutoEnrollRoute(route); len(enrolled) != 0 {
		t.Fatalf("midend member must not enrol on success, got %v", enrolled)
	}
	if got := aliasTargets(g, "coder"); len(got) != 1 || got[0] != "model-a" {
		t.Fatalf("coder must be unchanged after midend pin, got %v", got)
	}
	// Startup scan: a verified midend route must not enrol either.
	_ = g.Store.RecordSuccess("r-mid", "k1", 100, 0, 50)
	if enrolled := g.AutoEnrollVerifiedRoutes(); len(enrolled) != 0 {
		t.Fatalf("startup scan must not enrol a midend member, got %v", enrolled)
	}
	// A normal model still enrols while the midend branch exists.
	normal := scheduler.Route{ID: "r1", ModelID: "model-new", SupportsVision: false}
	if enrolled := g.AutoEnrollRoute(normal); len(enrolled) != 2 {
		t.Fatalf("normal model must still enrol into coder+fast, got %v", enrolled)
	}
}

func TestAutoEnrollSkipsCloudComputeMemberByID(t *testing.T) {
	g := setupAutoEnroll(t)
	// The cloud-compute branch is matched by alias ID, not name: this
	// alias still carries the pre-rename name "kaggle-gpu" and must
	// already be excluded, so the kaggle-gpu -> 云算力 rename cannot
	// break the exclusion.
	_ = g.Store.UpsertAlias(store.Alias{ID: "alias-req_5c62e6eac378889d", Alias: "kaggle-gpu", TargetModels: []string{"qwen2.5-coder-14b"}})
	_ = g.Store.UpsertRoute(scheduler.Route{ID: "r-gpu", ModelID: "qwen2.5-coder-14b", ProviderKeyID: "k1", Enabled: true, RouteState: "healthy"})
	route := scheduler.Route{ID: "r-gpu", ModelID: "qwen2.5-coder-14b", SupportsVision: false}
	if enrolled := g.AutoEnrollRoute(route); len(enrolled) != 0 {
		t.Fatalf("cloud-compute member must not enrol on success (matched by ID), got %v", enrolled)
	}
	if got := aliasTargets(g, "coder"); len(got) != 1 {
		t.Fatalf("coder must be unchanged after cloud-compute pin, got %v", got)
	}
}

func TestAutoEnrollSkipsCloudComputeMemberByNameFallback(t *testing.T) {
	g := setupAutoEnroll(t)
	// If the cloud-compute branch is ever deleted and recreated it
	// mints a new ID; the name fallback must still keep its members
	// out of the pools.
	_ = g.Store.UpsertAlias(store.Alias{ID: "alias-recreated", Alias: "云算力", TargetModels: []string{"qwen2.5-coder-14b"}})
	_ = g.Store.UpsertRoute(scheduler.Route{ID: "r-gpu", ModelID: "qwen2.5-coder-14b", ProviderKeyID: "k1", Enabled: true, RouteState: "healthy"})
	route := scheduler.Route{ID: "r-gpu", ModelID: "qwen2.5-coder-14b", SupportsVision: false}
	if enrolled := g.AutoEnrollRoute(route); len(enrolled) != 0 {
		t.Fatalf("renamed cloud-compute member must not enrol on success (name fallback), got %v", enrolled)
	}
}
