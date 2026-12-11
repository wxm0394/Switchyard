package gateway

import (
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
)

const (
	pacerInitialAdaptiveGap = 4 * time.Second
	pacerMaxAdaptiveGap     = 30 * time.Second
	pacerDefaultHeaderHold  = 15 * time.Second
	pacerMinHeaderHold      = 2 * time.Second
	pacerMaxHeaderHold      = 60 * time.Second
)

// pacerMaxSingleWait is the maximum time the single-route path will wait
// for a paced key when no unpaced candidate is available. Exposed as a var
// so unit tests can keep runs fast.
var pacerMaxSingleWait = 3 * time.Second

// KeyPaceSnapshot describes the live pacing state of one provider key for
// admin observability (/api/gateway/overview).
type KeyPaceSnapshot struct {
	RPMLimit      int    `json:"rpmLimit"`
	AdaptiveGapMs int    `json:"adaptiveGapMs"`
	Paced         bool   `json:"paced"`
	WaitMs        int    `json:"waitMs"`
	Reason        string `json:"reason,omitempty"`
}

type keyPaceState struct {
	tat             time.Time     // GCRA theoretical arrival time for static RPMLimit
	lastDispatch    time.Time     // last upstream request sent with this key
	adaptiveGap     time.Duration // AIMD post-429 minimum spacing
	cleanStreak     int           // consecutive clean successes while adaptiveGap > 0
	headerHoldUntil time.Time     // live hold when upstream reports remaining=0
}

// KeyPacer enforces per-ProviderKeyID active rate-limit pacing using three
// complementary signals:
//  1. Static GCRA token-bucket pacing when ProviderKey.RPMLimit > 0.
//  2. Automatic AIMD adaptive spacing after any HTTP 429 (starts at 4s,
//     doubles up to 30s on consecutive 429s, relaxes smoothly on clean 200s).
//  3. Live upstream header hold when x-ratelimit-remaining-requests == 0.
type KeyPacer struct {
	mu     sync.Mutex
	states map[string]*keyPaceState
}

func NewKeyPacer() *KeyPacer {
	return &KeyPacer{states: map[string]*keyPaceState{}}
}

func (p *KeyPacer) stateLocked(keyID string) *keyPaceState {
	if p.states == nil {
		p.states = map[string]*keyPaceState{}
	}
	st, ok := p.states[keyID]
	if !ok {
		st = &keyPaceState{}
		p.states[keyID] = st
	}
	return st
}

// gcraParams returns the per-request emission interval and burst allowance
// for a given RPM limit. Burst is capped at min(max(1, rpm/4), 3) so a key
// with e.g. 10 RPM allows a short burst of 2 and then spaces requests smoothly
// every 6s rather than firing 10 in 1s and triggering upstream burst 429s.
func gcraParams(rpmLimit int) (interval time.Duration, burstWindow time.Duration) {
	if rpmLimit <= 0 {
		return 0, 0
	}
	interval = time.Minute / time.Duration(rpmLimit)
	if interval <= 0 {
		interval = time.Millisecond
	}
	burst := rpmLimit / 4
	if burst < 1 {
		burst = 1
	}
	if burst > 3 {
		burst = 3
	}
	return interval, time.Duration(burst) * interval
}

// Check reports how long callers must wait before dispatching another request
// on keyID (0 means ready immediately) and the active pacing reason.
func (p *KeyPacer) Check(keyID string, rpmLimit int, now time.Time) (time.Duration, string) {
	if p == nil || keyID == "" {
		return 0, ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	st, ok := p.states[keyID]
	if !ok {
		return 0, ""
	}

	var maxWait time.Duration
	var reason string

	// 1. Static GCRA pacing for configured RPMLimit.
	if rpmLimit > 0 && !st.tat.IsZero() {
		_, burstWin := gcraParams(rpmLimit)
		allowAt := st.tat.Add(-burstWin)
		if w := allowAt.Sub(now); w > maxWait {
			maxWait = w
			reason = "rpm_limit"
		}
	}

	// 2. AIMD post-429 adaptive spacing.
	if st.adaptiveGap > 0 && !st.lastDispatch.IsZero() {
		allowAt := st.lastDispatch.Add(st.adaptiveGap)
		if w := allowAt.Sub(now); w > maxWait {
			maxWait = w
			reason = "adaptive_429"
		}
	}

	// 3. Upstream header remaining=0 hold.
	if !st.headerHoldUntil.IsZero() && st.headerHoldUntil.After(now) {
		if w := st.headerHoldUntil.Sub(now); w > maxWait {
			maxWait = w
			reason = "header_remaining_zero"
		}
	}

	return maxWait, reason
}

// RecordDispatch consumes one GCRA slot (when rpmLimit > 0) and records the
// dispatch timestamp for adaptive spacing.
func (p *KeyPacer) RecordDispatch(keyID string, rpmLimit int, now time.Time) {
	if p == nil || keyID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	st := p.stateLocked(keyID)
	st.lastDispatch = now
	if rpmLimit > 0 {
		interval, _ := gcraParams(rpmLimit)
		if st.tat.Before(now) {
			st.tat = now.Add(interval)
		} else {
			st.tat = st.tat.Add(interval)
		}
	}
}

// RecordRateLimit engages or tightens AIMD adaptive pacing after a 429.
func (p *KeyPacer) RecordRateLimit(keyID string, now time.Time) {
	if p == nil || keyID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	st := p.stateLocked(keyID)
	st.lastDispatch = now
	st.cleanStreak = 0
	if st.adaptiveGap <= 0 {
		st.adaptiveGap = pacerInitialAdaptiveGap
	} else {
		st.adaptiveGap *= 2
		if st.adaptiveGap > pacerMaxAdaptiveGap {
			st.adaptiveGap = pacerMaxAdaptiveGap
		}
	}
}

// RecordSuccess gradually relaxes AIMD adaptive pacing after clean 200s.
func (p *KeyPacer) RecordSuccess(keyID string) {
	if p == nil || keyID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	st, ok := p.states[keyID]
	if !ok || st.adaptiveGap <= 0 {
		return
	}
	st.cleanStreak++
	if st.cleanStreak >= 2 {
		st.cleanStreak = 0
		dec := st.adaptiveGap / 4
		if dec < time.Second {
			dec = time.Second
		}
		st.adaptiveGap -= dec
		if st.adaptiveGap < time.Second {
			st.adaptiveGap = 0
		}
	}
}

// ObserveHeaderRemaining updates the live header hold when an upstream
// explicitly reports x-ratelimit-remaining-requests == 0 (or clears it
// when remaining > 0).
func (p *KeyPacer) ObserveHeaderRemaining(keyID string, remaining *int, resetRaw string, now time.Time) {
	if p == nil || keyID == "" || remaining == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	st := p.stateLocked(keyID)
	if *remaining > 0 {
		st.headerHoldUntil = time.Time{}
		return
	}
	hold := parseHeaderResetDuration(resetRaw, now)
	st.headerHoldUntil = now.Add(hold)
}

// parseHeaderResetDuration parses common upstream reset header formats:
// Go duration ("12s", "1m30s"), numeric seconds ("15"), Unix epoch seconds,
// or RFC3339 timestamp, clamped to [pacerMinHeaderHold, pacerMaxHeaderHold].
func parseHeaderResetDuration(raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return pacerDefaultHeaderHold
	}
	var d time.Duration
	if dur, err := time.ParseDuration(raw); err == nil && dur > 0 {
		d = dur
	} else if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		d = ts.Sub(now)
	} else if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
		if n > 1_000_000_000 {
			// Unix epoch seconds.
			d = time.Unix(n, 0).Sub(now)
		} else {
			// Relative seconds.
			d = time.Duration(n) * time.Second
		}
	} else {
		return pacerDefaultHeaderHold
	}
	if d < pacerMinHeaderHold {
		return pacerMinHeaderHold
	}
	if d > pacerMaxHeaderHold {
		return pacerMaxHeaderHold
	}
	return d
}

// Reset clears all pacing state for keyID (e.g. manual admin key reset).
func (p *KeyPacer) Reset(keyID string) {
	if p == nil || keyID == "" {
		return
	}
	p.mu.Lock()
	delete(p.states, keyID)
	p.mu.Unlock()
}

// Snapshot returns the current pacing status for admin observability.
func (p *KeyPacer) Snapshot(keyID string, rpmLimit int, now time.Time) KeyPaceSnapshot {
	snap := KeyPaceSnapshot{RPMLimit: rpmLimit}
	if p == nil || keyID == "" {
		return snap
	}
	wait, reason := p.Check(keyID, rpmLimit, now)
	p.mu.Lock()
	if st, ok := p.states[keyID]; ok {
		snap.AdaptiveGapMs = int(st.adaptiveGap.Milliseconds())
	}
	p.mu.Unlock()
	if wait > 0 {
		snap.Paced = true
		snap.WaitMs = int(wait.Milliseconds())
		snap.Reason = reason
	}
	return snap
}

// keyPacer returns the Gateway's pacer, lazily initializing it if nil so
// tests constructing &Gateway{} directly stay safe.
func (g *Gateway) keyPacer() *KeyPacer {
	g.mu.Lock()
	if g.pacer == nil {
		g.pacer = NewKeyPacer()
	}
	p := g.pacer
	g.mu.Unlock()
	return p
}

// filterUnpacedCandidates drops candidates whose provider key is currently
// paced. Used by swarm and race fan-out so parallel/speculative traffic never
// piles onto a key that is already at its RPM limit or in post-429 pacing.
func (g *Gateway) filterUnpacedCandidates(cands []scheduler.Candidate, now time.Time) []scheduler.Candidate {
	if len(cands) == 0 {
		return nil
	}
	pacer := g.keyPacer()
	out := make([]scheduler.Candidate, 0, len(cands))
	for _, c := range cands {
		if wait, _ := pacer.Check(c.Key.ID, c.Key.RPMLimit, now); wait == 0 {
			out = append(out, c)
		}
	}
	return out
}
