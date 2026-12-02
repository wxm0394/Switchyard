package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
)

// FreeVendorIntel mirrors curated entries from free-llm-intel (llm-intel.yaml &
// provider_profiles.py) for OpenAI-compatible free-tier discovery.
type FreeVendorIntel struct {
	ID       string   `json:"id"`
	Brand    string   `json:"brand"`
	Homepage string   `json:"homepage"`
	BaseURL  string   `json:"baseUrl"`
	FreeNote string   `json:"freeNote"`
	Products []string `json:"products"`
}

var curatedFreeVendors = []FreeVendorIntel{
	{ID: "groq", Brand: "Groq Cloud", Homepage: "https://groq.com/", BaseURL: "https://api.groq.com/openai/v1", FreeNote: "Free developer tier with RPM/TPD caps (gsk_ keys)", Products: []string{"llama-3.3-70b-versatile", "qwen/qwen3-32b"}},
	{ID: "cerebras", Brand: "Cerebras", Homepage: "https://cerebras.ai/", BaseURL: "https://api.cerebras.ai/v1", FreeNote: "Free inference tier (1M tokens/day)", Products: []string{"qwen-3-32b", "gpt-oss-120b"}},
	{ID: "google_gemini", Brand: "Google Gemini", Homepage: "https://ai.google.dev/", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", FreeNote: "Free tier on AI Studio OpenAI-compatible endpoint", Products: []string{"gemini-2.5-flash", "gemma-3-27b-it"}},
	{ID: "openrouter", Brand: "OpenRouter", Homepage: "https://openrouter.ai/", BaseURL: "https://openrouter.ai/api/v1", FreeNote: "Daily free quota on :free model endpoints (sk-or- keys)", Products: []string{"deepseek/deepseek-r1:free", "qwen/qwen3-coder:free"}},
	{ID: "zhipu_glm", Brand: "智谱 AI GLM", Homepage: "https://bigmodel.cn/", BaseURL: "https://open.bigmodel.cn/api/paas/v4", FreeNote: "Long-term free Flash models (glm-4.7-flash / glm-4.6v-flash)", Products: []string{"glm-4.7-flash", "glm-4.6v-flash"}},
	{ID: "siliconflow", Brand: "SiliconFlow 硅基流动", Homepage: "https://siliconflow.cn/", BaseURL: "https://api.siliconflow.cn/v1", FreeNote: "Permanent free 7B-9B models + signup credits", Products: []string{"Qwen/Qwen2.5-7B-Instruct", "THUDM/glm-4-9b-chat"}},
	{ID: "nvidia_nim", Brand: "NVIDIA NIM", Homepage: "https://build.nvidia.com/", BaseURL: "https://integrate.api.nvidia.com/v1", FreeNote: "Free developer API credits across hosted open models", Products: []string{"deepseek-ai/deepseek-r1", "qwen/qwen2.5-coder-32b-instruct"}},
	{ID: "mistral", Brand: "Mistral AI", Homepage: "https://mistral.ai/", BaseURL: "https://api.mistral.ai/v1", FreeNote: "Free Experiment plan tier (rate-limited)", Products: []string{"codestral-latest", "mistral-small-latest"}},
	{ID: "deepseek", Brand: "DeepSeek", Homepage: "https://www.deepseek.com/", BaseURL: "https://api.deepseek.com/v1", FreeNote: "Low-cost frontier coding & reasoning API", Products: []string{"deepseek-chat", "deepseek-reasoner"}},
}

type CatalogProviderSnapshot struct {
	ProviderKeyID string   `json:"providerKeyId"`
	ProviderName  string   `json:"providerName"`
	BaseURL       string   `json:"baseUrl"`
	Status        string   `json:"status"` // ok | error | skipped
	ModelCount    int      `json:"modelCount"`
	AddedModels   []string `json:"addedModels,omitempty"`
	RemovedModels []string `json:"removedModels,omitempty"`
	Error         string   `json:"error,omitempty"`
}

type CatalogChange struct {
	ProviderKeyID string   `json:"providerKeyId"`
	ProviderName  string   `json:"providerName"`
	BaseURL       string   `json:"baseUrl"`
	AddedModels   []string `json:"addedModels,omitempty"`
	RemovedModels []string `json:"removedModels,omitempty"`
}

type CatalogSuggestion struct {
	Kind    string `json:"kind"` // unconfigured_route | removed_upstream | vendor_available
	Title   string `json:"title"`
	Detail  string `json:"detail"`
	BaseURL string `json:"baseUrl,omitempty"`
	ModelID string `json:"modelId,omitempty"`
}

type CatalogWatchState struct {
	Status                string                    `json:"status"`
	LastCheckAt           string                    `json:"lastCheckAt,omitempty"`
	TotalProvidersChecked int                       `json:"totalProvidersChecked"`
	TotalModelsDiscovered int                       `json:"totalModelsDiscovered"`
	Providers             []CatalogProviderSnapshot `json:"providers"`
	Changes               []CatalogChange           `json:"changes"`
	Suggestions           []CatalogSuggestion       `json:"suggestions"`
	FreeVendors           []FreeVendorIntel         `json:"freeVendors"`
	LastModelsByKey       map[string][]string       `json:"-"`
}

func (g *Gateway) getCatalogWatchState() CatalogWatchState {
	g.catalogMu.RLock()
	defer g.catalogMu.RUnlock()
	if g.catalogState == nil {
		return CatalogWatchState{
			Status:      "idle",
			Providers:   []CatalogProviderSnapshot{},
			Changes:     []CatalogChange{},
			Suggestions: []CatalogSuggestion{},
			FreeVendors: curatedFreeVendors,
		}
	}
	cp := *g.catalogState
	cp.FreeVendors = curatedFreeVendors
	return cp
}

// runCatalogWatch inspects all configured upstream provider endpoints (/models),
// diffs discovered models against the previous snapshot, and cross-references
// curatedFreeVendors (from free-llm-intel). Strictly read-only & suggestion-only:
// never mutates or deletes routes.
func (g *Gateway) runCatalogWatch(ctx context.Context) CatalogWatchState {
	keys, _ := g.Store.ListKeys()
	routes, _ := g.Store.ListRoutes()

	configuredModels := map[string]bool{}
	configuredBases := map[string]bool{}
	for _, rt := range routes {
		configuredModels[rt.ModelID] = true
		configuredModels[rt.UpstreamModel] = true
		configuredBases[strings.TrimRight(strings.ToLower(rt.BaseURL), "/")] = true
	}
	for _, k := range keys {
		if k.BaseURL != "" {
			configuredBases[strings.TrimRight(strings.ToLower(k.BaseURL), "/")] = true
		}
	}

	g.catalogMu.RLock()
	prevModels := map[string][]string{}
	if g.catalogState != nil && g.catalogState.LastModelsByKey != nil {
		for k, v := range g.catalogState.LastModelsByKey {
			prevModels[k] = v
		}
	}
	g.catalogMu.RUnlock()

	type target struct {
		key     scheduler.ProviderKey
		baseURL string
	}
	seenTargets := map[string]bool{}
	targets := []target{}
	for _, k := range keys {
		base := strings.TrimSpace(k.BaseURL)
		if base == "" {
			for _, rt := range routes {
				if rt.ProviderKeyID == k.ID && strings.TrimSpace(rt.BaseURL) != "" {
					base = strings.TrimSpace(rt.BaseURL)
					break
				}
			}
		}
		if base == "" {
			continue
		}
		dedup := k.ID + "|" + strings.TrimRight(base, "/")
		if seenTargets[dedup] {
			continue
		}
		seenTargets[dedup] = true
		targets = append(targets, target{key: k, baseURL: base})
	}

	client := &http.Client{Timeout: 15 * time.Second}
	snapshots := []CatalogProviderSnapshot{}
	changes := []CatalogChange{}
	suggestions := []CatalogSuggestion{}
	nextModelsByKey := map[string][]string{}
	totalDiscovered := 0

	for _, t := range targets {
		snap := CatalogProviderSnapshot{
			ProviderKeyID: t.key.ID,
			ProviderName:  t.key.Name,
			BaseURL:       t.baseURL,
		}
		if _, err := validateExternalProbeURL(t.baseURL); err != nil {
			snap.Status = "skipped"
			snap.Error = err.Error()
			snapshots = append(snapshots, snap)
			continue
		}
		var apiKey string
		if t.key.EncryptedKey != "" {
			if dec, err := g.decrypt(t.key.EncryptedKey); err == nil {
				apiKey = dec
			}
		}
		modelsURL := strings.TrimRight(t.baseURL, "/") + "/models"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
		if err != nil {
			snap.Status = "error"
			snap.Error = err.Error()
			snapshots = append(snapshots, snap)
			continue
		}
		if strings.TrimSpace(apiKey) != "" {
			req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
		}
		resp, err := client.Do(req)
		if err != nil {
			snap.Status = "error"
			snap.Error = err.Error()
			snapshots = append(snapshots, snap)
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			snap.Status = "error"
			snap.Error = "HTTP " + http.StatusText(resp.StatusCode)
			snapshots = append(snapshots, snap)
			continue
		}
		var parsed struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			snap.Status = "error"
			snap.Error = "invalid /models JSON"
			snapshots = append(snapshots, snap)
			continue
		}
		models := make([]string, 0, len(parsed.Data))
		currSet := map[string]bool{}
		for _, m := range parsed.Data {
			if m.ID != "" && !currSet[m.ID] {
				currSet[m.ID] = true
				models = append(models, m.ID)
			}
		}
		sort.Strings(models)
		nextModelsByKey[t.key.ID] = models
		totalDiscovered += len(models)
		snap.Status = "ok"
		snap.ModelCount = len(models)

		if prev, hadPrev := prevModels[t.key.ID]; hadPrev {
			prevSet := map[string]bool{}
			for _, m := range prev {
				prevSet[m] = true
			}
			for _, m := range models {
				if !prevSet[m] {
					snap.AddedModels = append(snap.AddedModels, m)
				}
			}
			for _, m := range prev {
				if !currSet[m] {
					snap.RemovedModels = append(snap.RemovedModels, m)
				}
			}
			if len(snap.AddedModels) > 0 || len(snap.RemovedModels) > 0 {
				changes = append(changes, CatalogChange{
					ProviderKeyID: t.key.ID,
					ProviderName:  t.key.Name,
					BaseURL:       t.baseURL,
					AddedModels:   snap.AddedModels,
					RemovedModels: snap.RemovedModels,
				})
			}
		}

		// Suggest unconfigured free models (detection + suggestion only).
		for _, m := range models {
			if !configuredModels[m] && (strings.Contains(m, ":free") || strings.Contains(strings.ToLower(m), "flash")) {
				suggestions = append(suggestions, CatalogSuggestion{
					Kind:    "unconfigured_route",
					Title:   t.key.Name + " discovered unconfigured free/flash model",
					Detail:  "Model " + m + " is available on " + t.baseURL + " but not yet added to Routes.",
					BaseURL: t.baseURL,
					ModelID: m,
				})
				if len(suggestions) >= 12 {
					break
				}
			}
		}
		snapshots = append(snapshots, snap)
	}

	// Cross-reference free-llm-intel curated vendors not yet configured.
	for _, v := range curatedFreeVendors {
		norm := strings.TrimRight(strings.ToLower(v.BaseURL), "/")
		if !configuredBases[norm] {
			suggestions = append(suggestions, CatalogSuggestion{
				Kind:    "vendor_available",
				Title:   "Free-tier vendor available: " + v.Brand,
				Detail:  v.FreeNote + " (" + v.Homepage + ")",
				BaseURL: v.BaseURL,
			})
		}
	}

	state := CatalogWatchState{
		Status:                "ok",
		LastCheckAt:           time.Now().UTC().Format(time.RFC3339),
		TotalProvidersChecked: len(targets),
		TotalModelsDiscovered: totalDiscovered,
		Providers:             snapshots,
		Changes:               changes,
		Suggestions:           suggestions,
		FreeVendors:           curatedFreeVendors,
		LastModelsByKey:       nextModelsByKey,
	}

	g.catalogMu.Lock()
	g.catalogState = &state
	g.catalogMu.Unlock()
	return state
}
