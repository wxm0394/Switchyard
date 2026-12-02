package gateway

import (
	"net/http"
	"strings"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

// modelMetaPreset holds curated capability & context-window defaults inspired
// by Agent2API's sync-modelsdev.mjs normalized key lookup.
type modelMetaPreset struct {
	MaxContext        int
	SupportsVision    bool
	SupportsTools     bool
	SupportsJSONMode  bool
	SupportsStreaming bool
	TaskRole          string
}

// normalizeModelKey mirrors Agent2API's keyOf(id): take the last path segment
// (stripping vendor/lab prefix), lowercase, and retain only alphanumeric chars.
func normalizeModelKey(id string) string {
	s := strings.TrimSpace(id)
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
	if idx := strings.Index(s, ":"); idx >= 0 {
		s = s[:idx]
	}
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func inferModelMeta(modelID string) modelMetaPreset {
	k := normalizeModelKey(modelID)
	meta := modelMetaPreset{
		MaxContext:        32768,
		SupportsVision:    false,
		SupportsTools:     true,
		SupportsJSONMode:  true,
		SupportsStreaming: true,
		TaskRole:          "auto",
	}
	switch {
	case strings.Contains(k, "gemini25") || strings.Contains(k, "gemini3") || strings.Contains(k, "gemini15"):
		meta.MaxContext = 1000000
		meta.SupportsVision = true
		if strings.Contains(k, "flash") {
			meta.TaskRole = "fast"
		}
	case strings.Contains(k, "qwen3") || strings.Contains(k, "qwen25coder") || strings.Contains(k, "deepseekv4") || strings.Contains(k, "deepseekv3"):
		meta.MaxContext = 131072
		if strings.Contains(k, "coder") {
			meta.TaskRole = "coder"
		} else if strings.Contains(k, "flash") {
			meta.TaskRole = "fast"
		}
	case strings.Contains(k, "deepseekr1") || strings.Contains(k, "qwq"):
		meta.MaxContext = 131072
		meta.TaskRole = "reasoning"
	case strings.Contains(k, "glm4") || strings.Contains(k, "glm5") || strings.Contains(k, "kimi") || strings.Contains(k, "claude"):
		meta.MaxContext = 128000
		if strings.Contains(k, "v") || strings.Contains(k, "vision") || strings.Contains(k, "claude3") || strings.Contains(k, "claude4") {
			meta.SupportsVision = true
		}
	case strings.Contains(k, "llama3") || strings.Contains(k, "codestral") || strings.Contains(k, "mistral"):
		meta.MaxContext = 128000
	}
	if strings.Contains(k, "vl") || strings.Contains(k, "vision") || strings.Contains(k, "pixtral") {
		meta.SupportsVision = true
	}
	return meta
}

func normalizePrivacyTier(tier string) string {
	switch tier {
	case "local_private", "cloud_zero_retention", "cloud_free_training":
		return tier
	default:
		return "cloud_free_training"
	}
}

// handleOnboard implements POST /api/gateway/onboard and POST /api/gateway/import-probed
// per GO_API_CONTRACT.md §3.7 (including hotSwapRouteId fast-path, in-place route
// updates preserving reliability/metrics, and optional alias attachment).
func (g *Gateway) handleOnboard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]interface{}{"error": "method not allowed"})
		return
	}
	body := readBody(r)
	baseURL := strings.TrimSpace(stringVal(body["baseUrl"]))
	if baseURL == "" {
		writeJSON(w, 400, map[string]interface{}{"error": "baseUrl is required"})
		return
	}
	if _, err := validateExternalProbeURL(baseURL); err != nil {
		writeJSON(w, 400, map[string]interface{}{"error": err.Error()})
		return
	}

	providerKeyID := strings.TrimSpace(stringVal(body["providerKeyId"]))
	providerName := strings.TrimSpace(stringVal(body["providerName"]))
	if providerName == "" {
		providerName = "Onboarded Provider"
	}
	providerType := strings.TrimSpace(stringVal(body["providerType"]))
	if providerType == "" {
		providerType = "openai-compatible"
	}
	rawAPIKey := strings.TrimSpace(stringVal(body["apiKey"]))
	if rawAPIKey == "" {
		rawAPIKey = strings.TrimSpace(stringVal(body["rawApiKey"]))
	}

	// Fast path: hotSwapRouteId
	hotSwapID := strings.TrimSpace(stringVal(body["hotSwapRouteId"]))
	if hotSwapID != "" {
		routes, _ := g.Store.ListRoutes()
		var target *scheduler.Route
		for i := range routes {
			if routes[i].ID == hotSwapID {
				target = &routes[i]
				break
			}
		}
		if target != nil {
			keyID := target.ProviderKeyID
			if providerKeyID != "" {
				keyID = providerKeyID
			}
			keys, _ := g.Store.ListKeys()
			var existingKey *scheduler.ProviderKey
			for i := range keys {
				if keys[i].ID == keyID {
					existingKey = &keys[i]
					break
				}
			}
			if rawAPIKey != "" {
				if g.Cfg.MasterKey == nil {
					writeJSON(w, 503, map[string]interface{}{"error": "master key is not configured"})
					return
				}
				enc, err := encryptWithMaster(g.Cfg.MasterKey, rawAPIKey)
				if err != nil {
					writeJSON(w, 500, map[string]interface{}{"error": err.Error()})
					return
				}
				if existingKey != nil {
					existingKey.EncryptedKey = enc
					existingKey.KeyMask = cryptoMask(rawAPIKey)
					existingKey.KeyState = "healthy"
					existingKey.BaseURL = baseURL
					_ = g.Store.UpsertKey(*existingKey)
				} else {
					if keyID == "" {
						keyID = "pkey-" + newRequestID()
					}
					nk := scheduler.ProviderKey{
						ID: keyID, Name: providerName, ProviderType: providerType,
						EncryptedKey: enc, KeyMask: cryptoMask(rawAPIKey), KeyState: "healthy",
						BaseURL: baseURL, CreatedAt: time.Now().UTC().Format(time.RFC3339),
					}
					_ = g.Store.UpsertKey(nk)
				}
			} else if existingKey != nil {
				existingKey.BaseURL = baseURL
				_ = g.Store.UpsertKey(*existingKey)
			}
			target.ProviderKeyID = keyID
			target.BaseURL = baseURL
			target.Enabled = true
			target.RouteState = "healthy"
			target.CircuitState = "closed"
			_ = g.Store.UpsertRoute(*target)
			writeJSON(w, 200, map[string]interface{}{
				"success":       true,
				"hotSwapped":    true,
				"providerKeyId": keyID,
				"importedCount": 1,
				"routes":        []scheduler.Route{*target},
			})
			return
		}
	}

	modelsRaw, ok := body["models"].([]interface{})
	if !ok || len(modelsRaw) == 0 {
		writeJSON(w, 400, map[string]interface{}{"error": "models array is required"})
		return
	}

	// Resolve or create provider key
	if providerKeyID != "" {
		keys, _ := g.Store.ListKeys()
		var found *scheduler.ProviderKey
		for i := range keys {
			if keys[i].ID == providerKeyID {
				found = &keys[i]
				break
			}
		}
		if found != nil {
			if rawAPIKey != "" && g.Cfg.MasterKey != nil {
				if enc, err := encryptWithMaster(g.Cfg.MasterKey, rawAPIKey); err == nil {
					found.EncryptedKey = enc
					found.KeyMask = cryptoMask(rawAPIKey)
					found.KeyState = "healthy"
				}
			}
			found.BaseURL = baseURL
			_ = g.Store.UpsertKey(*found)
		}
	} else {
		enc := ""
		mask := "unconfigured"
		state := "unconfigured"
		if rawAPIKey != "" {
			if g.Cfg.MasterKey == nil {
				writeJSON(w, 503, map[string]interface{}{"error": "master key is not configured"})
				return
			}
			var err error
			enc, err = encryptWithMaster(g.Cfg.MasterKey, rawAPIKey)
			if err != nil {
				writeJSON(w, 500, map[string]interface{}{"error": err.Error()})
				return
			}
			mask = cryptoMask(rawAPIKey)
			state = "healthy"
		}
		nk := scheduler.ProviderKey{
			ID:           "pkey-" + newRequestID(),
			Name:         providerName,
			ProviderType: providerType,
			EncryptedKey: enc,
			KeyMask:      mask,
			KeyState:     state,
			BaseURL:      baseURL,
			CreatedAt:    time.Now().UTC().Format(time.RFC3339),
		}
		_ = g.Store.UpsertKey(nk)
		providerKeyID = nk.ID
	}

	reqPrivacyTier := normalizePrivacyTier(stringVal(body["privacyTier"]))
	existingRoutes, _ := g.Store.ListRoutes()
	routeByModelID := map[string]scheduler.Route{}
	for _, rt := range existingRoutes {
		routeByModelID[rt.ModelID] = rt
	}

	importedRoutes := []scheduler.Route{}
	importedModelIDs := []string{}

	for _, item := range modelsRaw {
		var mMap map[string]interface{}
		switch v := item.(type) {
		case string:
			mMap = map[string]interface{}{"id": v}
		case map[string]interface{}:
			mMap = v
		default:
			continue
		}
		modelID := strings.TrimSpace(stringVal(mMap["id"]))
		if modelID == "" {
			modelID = strings.TrimSpace(stringVal(mMap["modelId"]))
		}
		if modelID == "" {
			modelID = strings.TrimSpace(stringVal(mMap["upstreamModel"]))
		}
		if modelID == "" {
			continue
		}
		upstreamModel := strings.TrimSpace(stringVal(mMap["upstreamModel"]))
		if upstreamModel == "" {
			upstreamModel = modelID
		}
		displayName := strings.TrimSpace(stringVal(mMap["displayName"]))
		if displayName == "" {
			displayName = modelID
		}

		inferred := inferModelMeta(upstreamModel)
		taskRole := strings.TrimSpace(stringVal(mMap["taskRole"]))
		if taskRole == "" {
			taskRole = inferred.TaskRole
		}
		supportsVision := inferred.SupportsVision
		if b, ok := mMap["supportsVision"].(bool); ok {
			supportsVision = b
		}
		supportsTools := true
		if b, ok := mMap["supportsTools"].(bool); ok {
			supportsTools = b
		}
		supportsJSON := true
		if b, ok := mMap["supportsJsonMode"].(bool); ok {
			supportsJSON = b
		}
		supportsStream := true
		if b, ok := mMap["supportsStreaming"].(bool); ok {
			supportsStream = b
		}
		maxCtx := inferred.MaxContext
		if f, ok := mMap["maxContext"].(float64); ok && f > 0 {
			maxCtx = int(f)
		}
		pTier := reqPrivacyTier
		if s := strings.TrimSpace(stringVal(mMap["privacyTier"])); s != "" {
			pTier = normalizePrivacyTier(s)
		}
		allowSens := pTier == "local_private"
		if b, ok := mMap["allowSensitive"].(bool); ok {
			allowSens = b
		}
		costWeight := 1.0
		if f, ok := mMap["costWeight"].(float64); ok && f > 0 {
			costWeight = f
		}

		updateExisting := true
		if b, ok := mMap["updateExistingByModelId"].(bool); ok {
			updateExisting = b
		}

		var rt scheduler.Route
		if prev, exists := routeByModelID[modelID]; exists && updateExisting {
			// Update in place, preserving reliabilityScore and existing ID
			rt = prev
			rt.ProviderKeyID = providerKeyID
			rt.DisplayName = displayName
			rt.BaseURL = baseURL
			rt.ProviderType = providerType
			rt.UpstreamModel = upstreamModel
			rt.TaskRole = taskRole
			rt.SupportsVision = supportsVision
			rt.SupportsTools = supportsTools
			rt.SupportsJSONMode = supportsJSON
			rt.SupportsStreaming = supportsStream
			rt.MaxContext = maxCtx
			rt.AllowSensitive = allowSens
			rt.PrivacyTier = pTier
			rt.CostWeight = costWeight
			rt.Enabled = true
		} else {
			rt = scheduler.Route{
				ID:                "route-" + newRequestID(),
				Name:              displayName,
				ProviderKeyID:     providerKeyID,
				ModelID:           modelID,
				DisplayName:       displayName,
				BaseURL:           baseURL,
				ProviderType:      providerType,
				UpstreamModel:     upstreamModel,
				TaskRole:          taskRole,
				RouteState:        "healthy",
				CircuitState:      "closed",
				SupportsVision:    supportsVision,
				SupportsTools:     supportsTools,
				SupportsJSONMode:  supportsJSON,
				SupportsStreaming: supportsStream,
				MaxContext:        maxCtx,
				AllowSensitive:    allowSens,
				PrivateOnly:       pTier == "local_private",
				PrivacyTier:       pTier,
				CostWeight:        costWeight,
				ReliabilityScore:  100,
				Enabled:           true,
				CreatedAt:         time.Now().UTC().Format(time.RFC3339),
			}
		}
		_ = g.Store.UpsertRoute(rt)
		importedRoutes = append(importedRoutes, rt)
		importedModelIDs = append(importedModelIDs, modelID)
	}

	var attachedAlias interface{} = nil
	attachName := strings.TrimSpace(stringVal(body["attachAlias"]))
	if attachName != "" && len(importedModelIDs) > 0 {
		prepend, _ := body["prependToAlias"].(bool)
		existingAlias, _ := g.Store.GetAlias(attachName)
		var al store.Alias
		if existingAlias != nil {
			al = *existingAlias
		} else {
			al = store.Alias{
				ID:          "alias-" + newRequestID(),
				Alias:       attachName,
				Description: "Auto-attached by onboard",
				CreatedAt:   time.Now().UTC().Format(time.RFC3339),
			}
		}
		seen := map[string]bool{}
		merged := []string{}
		if prepend {
			for _, m := range importedModelIDs {
				if !seen[m] {
					seen[m] = true
					merged = append(merged, m)
				}
			}
			for _, m := range al.TargetModels {
				if !seen[m] {
					seen[m] = true
					merged = append(merged, m)
				}
			}
		} else {
			for _, m := range al.TargetModels {
				if !seen[m] {
					seen[m] = true
					merged = append(merged, m)
				}
			}
			for _, m := range importedModelIDs {
				if !seen[m] {
					seen[m] = true
					merged = append(merged, m)
				}
			}
		}
		al.TargetModels = merged
		_ = g.Store.UpsertAlias(al)
		attachedAlias = map[string]interface{}{
			"id":           al.ID,
			"alias":        al.Alias,
			"targetModels": al.TargetModels,
			"description":  al.Description,
		}
	}

	writeJSON(w, 201, map[string]interface{}{
		"success":       true,
		"providerKeyId": providerKeyID,
		"importedCount": len(importedRoutes),
		"routes":        importedRoutes,
		"attachedAlias": attachedAlias,
	})
}

// computeDiagnostics implements GET /api/gateway/diagnostics per GO_API_CONTRACT.md §3.9.
func (g *Gateway) computeDiagnostics() map[string]interface{} {
	routes, _ := g.Store.ListRoutes()
	keys, _ := g.Store.ListKeys()
	aliases, _ := g.Store.ListAliases()

	keyMap := map[string]scheduler.ProviderKey{}
	for _, k := range keys {
		keyMap[k.ID] = k
	}
	usedKeys := map[string]bool{}
	modelCount := map[string]int{}
	modelExists := map[string]bool{}

	orphanedRoutes := []map[string]interface{}{}
	for _, rt := range routes {
		modelExists[rt.ModelID] = true
		modelCount[rt.ModelID]++
		if rt.ProviderKeyID == "" {
			orphanedRoutes = append(orphanedRoutes, map[string]interface{}{
				"id": rt.ID, "modelId": rt.ModelID, "reason": "missing providerKeyId",
			})
			continue
		}
		if _, ok := keyMap[rt.ProviderKeyID]; !ok {
			orphanedRoutes = append(orphanedRoutes, map[string]interface{}{
				"id": rt.ID, "modelId": rt.ModelID, "providerKeyId": rt.ProviderKeyID, "reason": "provider key does not exist",
			})
		} else {
			usedKeys[rt.ProviderKeyID] = true
		}
	}

	orphanedKeys := []map[string]interface{}{}
	for _, k := range keys {
		if !usedKeys[k.ID] {
			orphanedKeys = append(orphanedKeys, map[string]interface{}{
				"id": k.ID, "name": k.Name, "keyMask": k.KeyMask, "reason": "not referenced by any route",
			})
		}
	}

	staleAliases := []map[string]interface{}{}
	for _, al := range aliases {
		missing := []string{}
		for _, tm := range al.TargetModels {
			if !modelExists[tm] {
				missing = append(missing, tm)
			}
		}
		if len(missing) > 0 {
			staleAliases = append(staleAliases, map[string]interface{}{
				"id": al.ID, "alias": al.Alias, "missingTargets": missing,
			})
		}
	}

	duplicateModelIDs := []string{}
	for m, c := range modelCount {
		if c > 1 {
			duplicateModelIDs = append(duplicateModelIDs, m)
		}
	}

	checklist := []map[string]interface{}{}
	for _, or := range orphanedRoutes {
		checklist = append(checklist, map[string]interface{}{
			"kind": "orphaned_route", "targetId": or["id"],
			"label": "Delete orphaned route " + stringVal(or["modelId"]) + " (" + stringVal(or["reason"]) + ")",
		})
	}
	for _, ok := range orphanedKeys {
		checklist = append(checklist, map[string]interface{}{
			"kind": "orphaned_key", "targetId": ok["id"],
			"label": "Delete unused provider key " + stringVal(ok["name"]),
		})
	}
	for _, sa := range staleAliases {
		checklist = append(checklist, map[string]interface{}{
			"kind": "stale_alias", "targetId": sa["id"],
			"label": "Prune missing target models from alias " + stringVal(sa["alias"]),
		})
	}

	return map[string]interface{}{
		"routeCount":        len(routes),
		"keyCount":          len(keys),
		"aliasCount":        len(aliases),
		"orphanedRoutes":    orphanedRoutes,
		"orphanedKeys":      orphanedKeys,
		"staleAliases":      staleAliases,
		"duplicateModelIds": duplicateModelIDs,
		"cleanupChecklist":  checklist,
	}
}
