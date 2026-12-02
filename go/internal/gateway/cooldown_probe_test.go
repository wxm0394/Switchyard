package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

func allowProbeLoopback(t *testing.T) {
	t.Helper()
	prev := allowLoopbackProbeForTest
	allowLoopbackProbeForTest = true
	t.Cleanup(func() { allowLoopbackProbeForTest = prev })
}

func addCooldownProbeKey(t *testing.T, mem *store.MemStore, id, baseURL string, until time.Time) {
	t.Helper()
	if err := mem.UpsertKey(scheduler.ProviderKey{
		ID: id, Name: id, ProviderType: "openai-compatible",
		KeyState: "cooldown", CooldownUntil: until.Format(time.RFC3339), BaseURL: baseURL,
	}); err != nil {
		t.Fatalf("UpsertKey %s: %v", id, err)
	}
}

func addCooldownProbeRoute(t *testing.T, mem *store.MemStore, id, keyID, modelID, upstream string, enabled bool) {
	t.Helper()
	if err := mem.UpsertRoute(scheduler.Route{
		ID: id, ProviderKeyID: keyID, ModelID: modelID, UpstreamModel: upstream,
		Enabled: enabled, RouteState: "healthy",
	}); err != nil {
		t.Fatalf("UpsertRoute %s: %v", id, err)
	}
}

func keyState(t *testing.T, mem *store.MemStore, id string) string {
	t.Helper()
	keys, _ := mem.ListKeys()
	for _, k := range keys {
		if k.ID == id {
			return k.KeyState
		}
	}
	t.Fatalf("key %s not found", id)
	return ""
}

// TestCooldownProbeChatFailureKeepsCooldown: a 429 from the chat probe must
// NOT heal the key (the old /models probe could not even see a 429 like
// this), and the failure backoff must suppress an immediate re-probe.
func TestCooldownProbeChatFailureKeepsCooldown(t *testing.T) {
	allowProbeLoopback(t)

	var chatHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			chatHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	mem := store.NewMemStore()
	now := time.Now().UTC()
	addCooldownProbeKey(t, mem, "k-429", srv.URL+"/v1", now.Add(3*time.Minute))
	addCooldownProbeRoute(t, mem, "r-429", "k-429", "m-429", "m-429", true)

	gw := New(mem, Config{})
	ctx := httptest.NewRequest(http.MethodPost, "/", nil).Context()
	results := gw.ProbeBenchedCooldowns(ctx, now, false)
	if len(results) != 1 || results[0].Recovered {
		t.Fatalf("expected one failed probe for k-429, got %+v", results)
	}
	if !strings.Contains(results[0].Reason, "429") {
		t.Fatalf("expected 429 in failure reason, got %q", results[0].Reason)
	}
	if got := keyState(t, mem, "k-429"); got != "cooldown" {
		t.Fatalf("expected k-429 to stay in cooldown, got %s", got)
	}
	if chatHits.Load() != 1 {
		t.Fatalf("expected exactly 1 chat probe, got %d", chatHits.Load())
	}

	// Immediate re-probe must be suppressed by the failure backoff.
	if again := gw.ProbeBenchedCooldowns(ctx, now, false); len(again) != 0 {
		t.Fatalf("expected backoff to suppress re-probe, got %+v", again)
	}
	if chatHits.Load() != 1 {
		t.Fatalf("expected no second chat probe, got %d", chatHits.Load())
	}
}

// TestCooldownProbeEmptyCompletionKeepsCooldown: an HTTP 200 that carries no
// completion (empty choices, or an empty message) proves nothing about chat
// quota, so the key must stay in cooldown.
func TestCooldownProbeEmptyCompletionKeepsCooldown(t *testing.T) {
	allowProbeLoopback(t)

	for _, body := range []string{
		`{"choices":[]}`,
		`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":""}}]}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		mem := store.NewMemStore()
		now := time.Now().UTC()
		addCooldownProbeKey(t, mem, "k-empty", srv.URL+"/v1", now.Add(3*time.Minute))
		addCooldownProbeRoute(t, mem, "r-empty", "k-empty", "m-empty", "m-empty", true)

		gw := New(mem, Config{})
		results := gw.ProbeBenchedCooldowns(httptest.NewRequest(http.MethodPost, "/", nil).Context(), now, false)
		if len(results) != 1 || results[0].Recovered {
			t.Fatalf("body %s: expected one failed probe, got %+v", body, results)
		}
		if got := keyState(t, mem, "k-empty"); got != "cooldown" {
			t.Fatalf("body %s: expected k-empty to stay in cooldown, got %s", body, got)
		}
		srv.Close()
	}
}

// TestCooldownProbeMerkiumExcluded: the merkium key must be skipped without
// consuming one of the 3 probe slots, so three other keys still recover in
// the same pass; the merkium key stays in cooldown until it expires.
func TestCooldownProbeMerkiumExcluded(t *testing.T) {
	allowProbeLoopback(t)

	var chatHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			chatHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	mem := store.NewMemStore()
	now := time.Now().UTC()
	until := now.Add(3 * time.Minute)
	addCooldownProbeKey(t, mem, "pkey-req_5854ae57cff3cf09", srv.URL+"/v1", until)
	for _, id := range []string{"k-a", "k-b", "k-c"} {
		addCooldownProbeKey(t, mem, id, srv.URL+"/v1", until)
		addCooldownProbeRoute(t, mem, "r-"+id, id, "m-"+id, "m-"+id, true)
	}

	gw := New(mem, Config{})
	results := gw.ProbeBenchedCooldowns(httptest.NewRequest(http.MethodPost, "/", nil).Context(), now, false)
	byKey := map[string]CooldownProbeResult{}
	for _, r := range results {
		byKey[r.KeyID] = r
	}
	mk, ok := byKey["pkey-req_5854ae57cff3cf09"]
	if !ok {
		t.Fatalf("expected a result entry for the merkium key, got %+v", results)
	}
	if mk.Recovered || !strings.Contains(mk.Reason, "excluded") {
		t.Fatalf("expected merkium skipped as excluded, got %+v", mk)
	}
	for _, id := range []string{"k-a", "k-b", "k-c"} {
		r, ok := byKey[id]
		if !ok || !r.Recovered {
			t.Fatalf("expected %s recovered (slot not consumed by merkium), got %+v", id, results)
		}
		if got := keyState(t, mem, id); got != "healthy" {
			t.Fatalf("expected %s healed, got %s", id, got)
		}
	}
	if got := keyState(t, mem, "pkey-req_5854ae57cff3cf09"); got != "cooldown" {
		t.Fatalf("expected merkium key to stay in cooldown, got %s", got)
	}
	if chatHits.Load() != 3 {
		t.Fatalf("expected exactly 3 chat probes (merkium never probed), got %d", chatHits.Load())
	}
}

// TestResolveCooldownProbeModel: the dispatcher map picks the route, and the
// route row supplies the upstream model string (which can differ from the
// model_id — the Zai case). Keys not in the map fall back to the first
// enabled route on the key.
func TestResolveCooldownProbeModel(t *testing.T) {
	routes := []scheduler.Route{
		{ID: "r-zai", ProviderKeyID: "pkey-1793270067738-qvem", ModelID: "zai-glm-4.7-flash", UpstreamModel: "glm-4.7-flash", Enabled: true},
		{ID: "r-zai-other", ProviderKeyID: "pkey-1793270067738-qvem", ModelID: "other-model", UpstreamModel: "other-model", Enabled: true},
		{ID: "r-unmapped-disabled", ProviderKeyID: "k-unmapped", ModelID: "off-model", UpstreamModel: "off-model", Enabled: false},
		{ID: "r-unmapped", ProviderKeyID: "k-unmapped", ModelID: "first-model", UpstreamModel: "first-model", Enabled: true},
		{ID: "r-unmapped-2", ProviderKeyID: "k-unmapped", ModelID: "second-model", UpstreamModel: "second-model", Enabled: true},
	}

	if got := resolveCooldownProbeModel("pkey-1793270067738-qvem", routes); got != "glm-4.7-flash" {
		t.Fatalf("Zai dispatcher must send the upstream model glm-4.7-flash, got %q", got)
	}
	if got := resolveCooldownProbeModel("k-unmapped", routes); got != "first-model" {
		t.Fatalf("unmapped key must fall back to first enabled route, got %q", got)
	}
	if got := resolveCooldownProbeModel("k-noroutes", routes); got != "" {
		t.Fatalf("key with no routes must resolve to empty, got %q", got)
	}
}

// TestCooldownProbeUsesDispatcherModel: end to end, the probe for a mapped
// key sends the mapped route's upstream model — not the model_id, and not
// some other route on the key.
func TestCooldownProbeUsesDispatcherModel(t *testing.T) {
	allowProbeLoopback(t)

	var probedModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			body, _ := io.ReadAll(r.Body)
			var req struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(body, &req)
			probedModel = req.Model
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	mem := store.NewMemStore()
	now := time.Now().UTC()
	addCooldownProbeKey(t, mem, "pkey-1793270067738-qvem", srv.URL+"/v1", now.Add(3*time.Minute))
	addCooldownProbeRoute(t, mem, "r-zai", "pkey-1793270067738-qvem", "zai-glm-4.7-flash", "glm-4.7-flash", true)
	addCooldownProbeRoute(t, mem, "r-zai-other", "pkey-1793270067738-qvem", "other-model", "other-model", true)

	gw := New(mem, Config{})
	results := gw.ProbeBenchedCooldowns(httptest.NewRequest(http.MethodPost, "/", nil).Context(), now, false)
	if len(results) != 1 || !results[0].Recovered {
		t.Fatalf("expected recovery for the Zai key, got %+v", results)
	}
	if probedModel != "glm-4.7-flash" {
		t.Fatalf("expected probe model glm-4.7-flash (upstream model), got %q", probedModel)
	}
}
