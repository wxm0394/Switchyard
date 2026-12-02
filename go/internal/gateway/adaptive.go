package gateway

import (
	"math"
	"time"

	bandit "github.com/wxm0394/Multi-Armed-Bandit"
	"github.com/wxm0394/Multi-Armed-Bandit/bridge"
	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

// SetAdaptive enables adaptive rotation with c, or disables it with nil.
// Call it once at startup, before serving requests: the field and the
// rotator hook are read without locking afterwards.
func (g *Gateway) SetAdaptive(c *bridge.Controller) {
	g.Adaptive = c
	if c == nil {
		g.Rotator.WeightFn = nil
		return
	}
	g.Rotator.WeightFn = g.adaptiveWeights
}

// adaptiveWeights is the Rotator.WeightFn hook. It returns nil (use the
// static weights) when the controller is off or in shadow mode.
func (g *Gateway) adaptiveWeights(poolKey string, size scheduler.SizeClass, pool []scheduler.Candidate, static []float64) []float64 {
	if g.Adaptive == nil {
		return nil
	}
	routes := make([]bridge.Route, len(pool))
	for i, c := range pool {
		routes[i] = bridge.Route{ID: c.Route.ID, Private: c.Route.PrivateOnly}
	}
	return g.Adaptive.Weights(poolKey, string(size), routes, static)
}

// observe reports the outcome of one upstream attempt. attempt must be the
// duration of that single attempt, not of the whole request.
func (g *Gateway) observe(cand scheduler.Candidate, size scheduler.SizeClass, category string, attempt time.Duration, stream bool) {
	if g.Adaptive == nil {
		return
	}
	g.Adaptive.Observe(cand.Route.ID, string(size), cand.Route.PrivateOnly, category, attempt, stream)
}

func positionWeightForIndex(pos int) float64 {
	switch pos {
	case 0:
		return 4
	case 1:
		return 3
	case 2:
		return 2
	default:
		return 1
	}
}

func roundFloat(v float64, decimals int) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	p := math.Pow10(decimals)
	return math.Round(v*p) / p
}

// adaptiveOverview builds the "adaptive" payload for GET /api/gateway/overview.
// It reports the current Multi-Armed-Bandit mode ("off" | "shadow" | "on"),
// the persisted arm snapshots, and per-alias dynamic weight breakdowns across
// each alias's enabled candidate routes.
func (g *Gateway) adaptiveOverview(aliases []store.Alias, enabledRoutes []scheduler.Route) map[string]interface{} {
	mode := "off"
	if g.Adaptive != nil {
		mode = g.Adaptive.Mode().String()
	}
	armsOut := []map[string]interface{}{}
	if g.Adaptive != nil && g.Adaptive.Bandit() != nil {
		snap := g.Adaptive.Bandit().Snapshot()
		for _, a := range snap.Arms {
			var latencyMs interface{}
			if a.LatN > 0 {
				latencyMs = int(math.Round(math.Exp(a.LatMean) * 1000))
			}
			armsOut = append(armsOut, map[string]interface{}{
				"routeId":   a.Arm.Route,
				"bucket":    a.Arm.Bucket,
				"s":         roundFloat(a.S, 3),
				"f":         roundFloat(a.F, 3),
				"latMean":   roundFloat(a.LatMean, 4),
				"latN":      roundFloat(a.LatN, 3),
				"latencyMs": latencyMs,
				"updatedAt": a.Updated.UTC().Format(time.RFC3339),
			})
		}
	}

	routeByModel := map[string]scheduler.Route{}
	for _, rt := range enabledRoutes {
		if _, exists := routeByModel[rt.ModelID]; !exists {
			routeByModel[rt.ModelID] = rt
		}
	}

	poolsOut := map[string]interface{}{}
	now := time.Now()
	for _, al := range aliases {
		type poolEntry struct {
			modelID string
			route   scheduler.Route
			cand    bandit.Candidate
		}
		entries := []poolEntry{}
		var staticSum float64
		for _, tm := range al.TargetModels {
			rt, ok := routeByModel[tm]
			if !ok {
				continue
			}
			posW := positionWeightForIndex(len(entries))
			staticSum += posW
			entries = append(entries, poolEntry{
				modelID: tm,
				route:   rt,
				cand: bandit.Candidate{
					Arm:            bandit.ArmKey{Route: rt.ID},
					PositionWeight: posW,
					Frozen:         rt.PrivateOnly,
				},
			})
		}
		if len(entries) == 0 {
			poolsOut[al.Alias] = []interface{}{}
			continue
		}

		cands := make([]bandit.Candidate, len(entries))
		for i, e := range entries {
			cands[i] = e.cand
		}

		var details []bandit.Detail
		if g.Adaptive != nil && g.Adaptive.Bandit() != nil {
			details = g.Adaptive.Bandit().Explain(now, cands)
		}

		var adaptiveSum float64
		if len(details) == len(entries) {
			for _, d := range details {
				adaptiveSum += d.Weight
			}
		} else {
			adaptiveSum = staticSum
		}

		items := make([]map[string]interface{}, len(entries))
		for i, e := range entries {
			posW := e.cand.PositionWeight
			staticShare := 0.0
			if staticSum > 0 {
				staticShare = posW / staticSum
			}
			mult := 1.0
			qMult := 1.0
			lMult := 1.0
			quality := 0.8
			optimistic := 0.8
			dynW := posW
			if len(details) == len(entries) {
				d := details[i]
				mult = d.Multiplier
				qMult = d.QualityMult
				lMult = d.LatencyMult
				quality = d.Quality
				optimistic = d.Optimistic
				dynW = d.Weight
			}
			adaptiveShare := staticShare
			if adaptiveSum > 0 {
				adaptiveShare = dynW / adaptiveSum
			}
			effectiveW := posW
			effectiveShare := staticShare
			if mode == "on" {
				effectiveW = dynW
				effectiveShare = adaptiveShare
			}
			items[i] = map[string]interface{}{
				"routeId":        e.route.ID,
				"modelId":        e.modelID,
				"displayName":    e.route.DisplayName,
				"privateOnly":    e.route.PrivateOnly,
				"positionWeight": posW,
				"quality":        roundFloat(quality, 4),
				"optimistic":     roundFloat(optimistic, 4),
				"qualityMult":    roundFloat(qMult, 4),
				"latencyMult":    roundFloat(lMult, 4),
				"multiplier":     roundFloat(mult, 4),
				"dynamicWeight":  roundFloat(dynW, 4),
				"effectiveWeight": roundFloat(effectiveW, 4),
				"staticShare":    roundFloat(staticShare, 4),
				"adaptiveShare":  roundFloat(adaptiveShare, 4),
				"effectiveShare": roundFloat(effectiveShare, 4),
			}
		}
		poolsOut[al.Alias] = items
	}

	return map[string]interface{}{
		"mode":   mode,
		"active": mode == "on",
		"arms":   armsOut,
		"pools":  poolsOut,
	}
}
