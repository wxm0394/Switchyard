package gateway

import (
	"log"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

// Auto-enroll, ported from Node scheduler.ts.
//
// Node has TWO triggers, not one; both are ported here, because
// porting only one would silently change behaviour:
//
//  1. On success (handleRouteSuccess step 6): a route that just
//     succeeded is proven working, so it enters Layer 1 aliases
//     (last position) without manual editing. This path does NOT
//     re-check verification status: success itself is the proof.
//  2. At startup (server.ts listen callback): autoEnrollVerifiedRoutes
//     scans all enabled routes and enrols those whose verification
//     status is "verified" (successCount > 0, no failure flags, no
//     disabled/exhausted/unavailable_for_key/cooldown state).
//
// Shared rules, identical in both triggers:
//  - Only Layer 1 aliases are candidates: coder, fast, reasoning, and
//    vision (the latter only when the route supports vision,
//    capability-filtered). Dedicated single-model aliases (pi, lnr,
//    kaggle-gpu, ceo, ...) are pinned lines: a client that asks for
//    one must get exactly that model, never a pool fallback. Before
//    this rule, auto-enroll appended every verified route to every
//    alias, so a restart (or any success) silently turned the pinned
//    lines into pools — pi traffic leaked onto the LNR GLM route and
//    LNR traffic onto deepseek (2026-11-22). A new Layer 1 pool is a
//    deliberate addition to layer1Aliases below; a new dedicated alias
//    needs no code change, it is excluded by not being listed.
//  - An alias that already contains the route's modelId is SKIPPED.
//    This is why reordering an in-pool route sticks, but a removed
//    route re-enrols on its next success.
//  - EXCEPT: a model that is a member of an excluded branch (lowend,
//    midend, cloud-compute) is NEVER enrolled, on success or at startup.
//    Those branches were deliberately removed from the main pools, and a
//    successful pin served from one used to re-add its model to
//    coder/fast/reasoning (command-a-03-2025, 2026-12-10;
//    Xing4.1-Preview, 2026-12-10). The exclusion is by alias ID (stable
//    across renames), with the branch name as a fallback if an alias is
//    recreated. See autoEnrollExcludedAliasIDs.
//  - The modelId is appended at the LAST position, never inserted
//    in front.
//  - Any error is logged and swallowed (fail-open, as in Node); a
//    failed enrolment must never break a chat response.
//
// In Go this lives in the gateway package, not scheduler: scheduler
// cannot import store (store already imports scheduler), and
// enrolment needs alias persistence.

// layer1Aliases is the set of pool aliases auto-enroll may append to.
// Everything else is a pinned/dedicated line and is left alone.
var layer1Aliases = map[string]bool{
	"coder":     true,
	"fast":      true,
	"reasoning": true,
	"vision":    true,
}

// autoEnrollExcludedAliasIDs is the set of dedicated-branch aliases whose
// member models must NEVER be auto-enrolled into Layer 1 pools.
// Keyed by alias ID, not name: a rename changes the name, never the ID,
// so the exclusion survives the kaggle-gpu -> 云算力 rename (2026-12-10).
// lowend is the small-task branch (short context / small / single-modality
// models, pi-assigned); midend is the mid-tier branch (capability ranks
// 11-21 of the former 21-model main pool); the cloud-compute branch is
// the hourly-billed compute line (Kaggle GPU today, more to come). All
// three were deliberately removed from the main pools, and a successful
// pin on any of them used to re-add its model to coder/fast/reasoning
// (command-a-03-2025, 2026-12-10; Xing4.1-Preview, 2026-12-10) — that
// is the bug this exclusion closes.
// If any alias is ever deleted and recreated, it mints a new ID:
// update the constant below, or add the new name to
// autoEnrollExcludedAliasNames.
var autoEnrollExcludedAliasIDs = map[string]bool{
	"alias-req_0b143f854b1dc097": true, // lowend
	"alias-req_9a6930a774f1ca47": true, // midend
	"alias-req_5c62e6eac378889d": true, // cloud-compute branch (kaggle-gpu, renamed 云算力)
}

// autoEnrollExcludedAliasNames is the fallback name match for the same
// exclusion: if an excluded branch is deleted and recreated under the
// same name (new ID), its members are still kept out of the pools.
var autoEnrollExcludedAliasNames = map[string]bool{
	"lowend": true,
	"midend": true,
	"云算力":    true,
}

// excludedBranchModels returns the set of model IDs that belong to an
// excluded branch (lowend / midend / cloud-compute), from a ListAliases snapshot.
func excludedBranchModels(aliases []store.Alias) map[string]bool {
	excluded := map[string]bool{}
	for _, alias := range aliases {
		if !autoEnrollExcludedAliasIDs[alias.ID] && !autoEnrollExcludedAliasNames[alias.Alias] {
			continue
		}
		for _, m := range alias.TargetModels {
			excluded[m] = true
		}
	}
	return excluded
}

func containsModel(targets []string, modelID string) bool {
	for _, t := range targets {
		if t == modelID {
			return true
		}
	}
	return false
}

// isOfferManagedRoute identifies deterministic route IDs created by offers apply.
// Keeping the marker in the route ID preserves the existing SQLite schema and
// also survives restarts and migrations: manual routes retain their prior
// auto-enroll behavior, while offer routes always yield to explicit decisions.
func isOfferManagedRoute(route scheduler.Route) bool {
	return len(route.ID) > len("route-offer-") && route.ID[:len("route-offer-")] == "route-offer-"
}

func (g *Gateway) enrollRouteIntoAliases(route scheduler.Route, logSuffix string) []string {
	if isOfferManagedRoute(route) {
		log.Printf("[AUTO-ENROLL] skipped %s: offer-created route requires explicit pool decision", route.ModelID)
		return nil
	}
	aliases, err := g.Store.ListAliases()
	if err != nil {
		log.Printf("[AUTO-ENROLL] failed: %v", err)
		return nil
	}
	// A model that belongs to an excluded branch (lowend / midend /
	// cloud-compute) is out of the main pools by design and must never
	// come back, even on a successful pin served from that branch.
	if excludedBranchModels(aliases)[route.ModelID] {
		log.Printf("[AUTO-ENROLL] skipped %s: member of an excluded branch (lowend/midend/cloud-compute)", route.ModelID)
		return nil
	}
	enrolled := []string{}
	for _, alias := range aliases {
		if !layer1Aliases[alias.Alias] {
			continue
		}
		if alias.Alias == "vision" && !route.SupportsVision {
			continue
		}
		if containsModel(alias.TargetModels, route.ModelID) {
			continue
		}
		next := append(append([]string{}, alias.TargetModels...), route.ModelID)
		alias.TargetModels = next
		if err := g.Store.UpsertAlias(alias); err != nil {
			log.Printf("[AUTO-ENROLL] failed: %v", err)
			continue
		}
		log.Printf("[AUTO-ENROLL] route %s -> alias %s (%s)", route.ModelID, alias.Alias, logSuffix)
		enrolled = append(enrolled, alias.Alias)
	}
	return enrolled
}

// AutoEnrollRoute is the on-success trigger: call it after a confirmed
// HTTP 200 success (validator-passed in the non-streaming path, or a
// completed stream), never on validator failure, upstream failure, or
// an unconfirmed pass-through. It returns the alias names the route
// was appended to.
func (g *Gateway) AutoEnrollRoute(route scheduler.Route) []string {
	return g.enrollRouteIntoAliases(route, "last position, on success")
}

// EnrolledPair is one route/alias pair from the startup scan.
type EnrolledPair struct {
	RouteID string
	ModelID string
	Alias   string
}

// AutoEnrollVerifiedRoutes is the startup trigger: it enrols every
// enabled, verification-"verified" route into every eligible alias.
// Call it once at server startup, as Node does in its listen callback.
// It returns the pairs it enrolled.
func (g *Gateway) AutoEnrollVerifiedRoutes() []EnrolledPair {
	routes, keys, _, _, err := g.loadFleet()
	if err != nil {
		log.Printf("[AUTO-ENROLL] failed: %v", err)
		return nil
	}
	enrolled := []EnrolledPair{}
	for _, route := range routes {
		if !route.Enabled {
			continue
		}
		k, ok := keys[route.ProviderKeyID]
		var kp *scheduler.ProviderKey
		if ok {
			kp = &k
		}
		metrics, _ := g.Store.GetMetrics(route.ID)
		eff := g.effectiveStateWithHeal(route, kp)
		if verificationStatus(route, kp, metrics, eff) != "verified" {
			continue
		}
		// Re-read aliases per route, because an earlier route in this
		// scan may have appended to them.
		for _, aliasName := range g.enrollRouteIntoAliases(route, "last position") {
			enrolled = append(enrolled, EnrolledPair{RouteID: route.ID, ModelID: route.ModelID, Alias: aliasName})
		}
	}
	return enrolled
}
