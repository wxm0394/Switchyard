package gateway

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

// Configurable constants for Pool Observation promotion and eviction thresholds.
// Annotations:
// - ObservationMinSamples: Minimum total invocation sample count (N >= 20) required to evaluate route promotion.
// - ObservationMinSuccessRate: Minimum historical success rate threshold (>= 90%) required for route promotion.
// - ObservationMinInterval: Minimum time interval (10 minutes) between background observation evaluation runs.
// - ObservationEvictCircuitDuration: Duration (24 hours) an open/unavailable circuit must persist before triggering eviction.
const (
	ObservationMinSamples           = 20
	ObservationMinSuccessRate       = 0.90
	ObservationMinInterval          = 10 * time.Minute
	ObservationEvictCircuitDuration  = 24 * time.Hour
)

type ObservationMode string

const (
	ObservationModeOff    ObservationMode = "off"
	ObservationModeShadow ObservationMode = "shadow"
	ObservationModeOn     ObservationMode = "on"
)

// GetObservationMode parses SWITCHYARD_POOL_OBSERVATION env var.
// Default mode is "shadow" if unset, empty, or unrecognised.
func GetObservationMode() ObservationMode {
	val := strings.ToLower(strings.TrimSpace(os.Getenv("SWITCHYARD_POOL_OBSERVATION")))
	switch val {
	case "off":
		return ObservationModeOff
	case "on":
		return ObservationModeOn
	default:
		return ObservationModeShadow
	}
}

// EvaluatePoolObservation evaluates promotion and eviction across candidate pool aliases.
func (g *Gateway) EvaluatePoolObservation(ctx context.Context, now time.Time, force bool) {
	mode := GetObservationMode()
	if mode == ObservationModeOff {
		return
	}

	g.obsMu.Lock()
	if !force && !g.lastObsRun.IsZero() && now.Sub(g.lastObsRun) < ObservationMinInterval {
		g.obsMu.Unlock()
		return
	}
	g.lastObsRun = now
	g.obsMu.Unlock()

	routes, err := g.Store.ListRoutes()
	if err != nil {
		log.Printf("[pool-observation] failed to list routes: %v", err)
		return
	}
	aliases, err := g.Store.ListAliases()
	if err != nil {
		log.Printf("[pool-observation] failed to list aliases: %v", err)
		return
	}
	keys, err := g.Store.ListKeys()
	if err != nil {
		log.Printf("[pool-observation] failed to list keys: %v", err)
		return
	}

	keyByID := make(map[string]scheduler.ProviderKey, len(keys))
	for _, k := range keys {
		keyByID[k.ID] = k
	}

	routeByID := make(map[string]scheduler.Route, len(routes))
	routesByModelID := make(map[string][]scheduler.Route)
	for _, r := range routes {
		routeByID[r.ID] = r
		routesByModelID[r.ModelID] = append(routesByModelID[r.ModelID], r)
	}

	// 1. Eviction Pass (死亡摘除)
	g.evaluateEvictions(ctx, now, mode, aliases, routes, keyByID)

	// Re-fetch aliases after potential evictions if in "on" mode
	if mode == ObservationModeOn {
		if updatedAliases, err := g.Store.ListAliases(); err == nil {
			aliases = updatedAliases
		}
	}

	// 2. Promotion Pass (升权)
	g.evaluatePromotions(ctx, mode, aliases, routeByID, routesByModelID, keyByID)
}

func (g *Gateway) evaluateEvictions(
	ctx context.Context,
	now time.Time,
	mode ObservationMode,
	aliases []store.Alias,
	routes []scheduler.Route,
	keyByID map[string]scheduler.ProviderKey,
) {
	for _, r := range routes {
		key, hasKey := keyByID[r.ProviderKeyID]
		shouldEvict := false
		evictReason := ""

		// Condition A: provider_withdrawn or exhausted status verified via pin probe re-check
		keyExhaustedOrWithdrawn := hasKey && (key.KeyState == "exhausted" || key.KeyState == "withdrawn")
		routeExhaustedOrWithdrawn := r.RouteState == "withdrawn" || r.RouteState == "exhausted"

		if keyExhaustedOrWithdrawn || routeExhaustedOrWithdrawn {
			if apiKey, keyErr := g.resolveOfferKeySecret(r.ProviderKeyID); keyErr == nil {
				probeRes := defaultOfferPreflightProbe(ctx, r, apiKey, 5*time.Second)
				if !probeRes.OK {
					// Single 429 or 5xx does NOT confirm eviction
					if probeRes.HTTPStatus != 429 && probeRes.HTTPStatus < 500 {
						_, isClassified := ClassifyProbeFailure(probeRes.HTTPStatus, probeRes.ErrMsg, false)
						if isClassified || probeRes.HTTPStatus == 404 || probeRes.HTTPStatus == 410 || probeRes.HTTPStatus == 402 {
							shouldEvict = true
							evictReason = fmt.Sprintf("pin probe re-check confirmed status HTTP %d: %s", probeRes.HTTPStatus, probeRes.ErrMsg)
						}
					}
				}
			}
		}

		// Condition B: Consecutive failures reach circuit threshold and state stays open/unavailable > 24 hours
		if !shouldEvict && (r.CircuitState == "open" || r.ConsecutiveFailures >= 3) {
			if r.CircuitOpensUntil != "" {
				if opensUntil, err := time.Parse(time.RFC3339, r.CircuitOpensUntil); err == nil {
					// Check if circuit has been open for more than 24h (or created > 24h ago while remaining open)
					if now.Sub(opensUntil) >= 0 || now.Sub(opensUntil.Add(-3*time.Minute)) >= ObservationEvictCircuitDuration {
						if createdTime, err := time.Parse(time.RFC3339, r.CreatedAt); err == nil && now.Sub(createdTime) >= ObservationEvictCircuitDuration {
							shouldEvict = true
							evictReason = "circuit open and consecutive failures persisted > 24 hours"
						}
					}
				}
			} else if r.CreatedAt != "" {
				if createdTime, err := time.Parse(time.RFC3339, r.CreatedAt); err == nil && now.Sub(createdTime) >= ObservationEvictCircuitDuration {
					shouldEvict = true
					evictReason = "consecutive failures persisted > 24 hours"
				}
			}
		}

		if !shouldEvict {
			continue
		}

		// Apply eviction to non-dedicated pool aliases containing this modelID
		for i := range aliases {
			alias := &aliases[i]
			if isDedicatedOfferAlias(alias.Alias) {
				// Exclusive / dedicated lines are NEVER automatically evicted
				continue
			}

			if !containsModel(alias.TargetModels, r.ModelID) {
				// Idempotent: already not in pool
				continue
			}

			if mode == ObservationModeShadow {
				log.Printf("[pool-observation] shadow: would evict model %s (route %s) from pool %s (reason: %s)", r.ModelID, r.ID, alias.Alias, evictReason)
			} else if mode == ObservationModeOn {
				newModels := make([]string, 0, len(alias.TargetModels)-1)
				for _, m := range alias.TargetModels {
					if m != r.ModelID {
						newModels = append(newModels, m)
					}
				}
				alias.TargetModels = newModels
				if err := g.Store.UpsertAlias(*alias); err == nil {
					log.Printf("[pool-observation] evicted model %s (route %s) from pool %s (reason: %s)", r.ModelID, r.ID, alias.Alias, evictReason)
					evType := "provider_withdrawn"
					if strings.Contains(evictReason, "exhausted") {
						evType = "exhausted"
					}
					_, _ = g.EmitLifecycleEvent(ctx, OfferLifecycleEvent{
						ProviderID: InferProviderSlug(r),
						ModelID:    r.ModelID,
						Event:      evType,
						ObservedAt: now.UTC().Format(time.RFC3339),
						Reason:     fmt.Sprintf("pool observation evicted from pool %s: %s", alias.Alias, evictReason),
					})
				}
			}
		}
	}
}

func (g *Gateway) evaluatePromotions(
	ctx context.Context,
	mode ObservationMode,
	aliases []store.Alias,
	routeByID map[string]scheduler.Route,
	routesByModelID map[string][]scheduler.Route,
	keyByID map[string]scheduler.ProviderKey,
) {
	for i := range aliases {
		alias := &aliases[i]
		if isDedicatedOfferAlias(alias.Alias) {
			// Dedicated lines: manual ordering only
			continue
		}

		// Evaluate target models in pool from front to back
		for idx := 0; idx < len(alias.TargetModels); idx++ {
			mID := alias.TargetModels[idx]
			routes := routesByModelID[mID]
			if len(routes) == 0 {
				continue
			}

			// Find candidate offer route with route-offer- prefix
			var candidateRoute *scheduler.Route
			for rIdx := range routes {
				if strings.HasPrefix(routes[rIdx].ID, "route-offer-") {
					candidateRoute = &routes[rIdx]
					break
				}
			}

			if candidateRoute == nil {
				// Manual route: positions are never automatically adjusted
				continue
			}

			// Check metrics
			metrics, err := g.Store.GetMetrics(candidateRoute.ID)
			if err != nil {
				continue
			}

			totalSamples := metrics.SuccessCount + metrics.FailureCount
			if totalSamples < ObservationMinSamples {
				// Insufficient sample count (N < 20)
				continue
			}

			successRate := float64(metrics.SuccessCount) / float64(totalSamples)
			if successRate < ObservationMinSuccessRate {
				// Insufficient success rate (< 90%)
				continue
			}

			// Check key and route state
			key, hasKey := keyByID[candidateRoute.ProviderKeyID]
			if hasKey && (key.KeyState == "exhausted" || key.KeyState == "withdrawn") {
				continue
			}
			if candidateRoute.RouteState == "withdrawn" || candidateRoute.CircuitState == "open" {
				continue
			}

			if idx == 0 {
				// Already at head of pool
				continue
			}

			// Inspect immediate predecessor
			prevMID := alias.TargetModels[idx-1]
			prevRoutes := routesByModelID[prevMID]
			isPrevOffer := false
			if len(prevRoutes) > 0 {
				for rIdx := range prevRoutes {
					if strings.HasPrefix(prevRoutes[rIdx].ID, "route-offer-") {
						isPrevOffer = true
						break
					}
				}
			}

			if !isPrevOffer {
				// Predecessor is a manual route: stop and do NOT swap!
				log.Printf("[pool-observation] promote blocked: route %s in pool %s reached manual route predecessor %s at index %d; stopping at current position", candidateRoute.ID, alias.Alias, prevMID, idx)
				continue
			}

			// Promote: swap index idx with idx-1 (move 1 position forward)
			fromPos := idx
			toPos := idx - 1

			if mode == ObservationModeShadow {
				log.Printf("[pool-observation] shadow: would promote route %s (model %s) in pool %s from index %d to %d (success_rate=%.2f, samples=%d)", candidateRoute.ID, mID, alias.Alias, fromPos, toPos, successRate, totalSamples)
			} else if mode == ObservationModeOn {
				alias.TargetModels[idx-1], alias.TargetModels[idx] = alias.TargetModels[idx], alias.TargetModels[idx-1]
				if err := g.Store.UpsertAlias(*alias); err == nil {
					log.Printf("[pool-observation] promoted route %s (model %s) in pool %s from index %d to %d (success_rate=%.2f, samples=%d)", candidateRoute.ID, mID, alias.Alias, fromPos, toPos, successRate, totalSamples)
				}
			}
		}
	}
}
