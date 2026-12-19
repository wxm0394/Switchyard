package gateway

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Four-phase sliding stream watchdog defaults (overridable via env vars or in tests).
var (
	// streamConnectTimeout caps Phase 1 (TCP/TLS handshake + HTTP response headers).
	streamConnectTimeout = 15 * time.Second

	// streamIdleChunkTimeout caps per-chunk idle gaps in Phase 3 (thinking) and
	// Phase 4 (post-commit streaming).
	streamIdleChunkTimeout = 20 * time.Second

	// streamMaxPreCommitThinking caps total wall-clock time spent in Phase 3
	// (emitting reasoning deltas before producing real content or tool_calls).
	streamMaxPreCommitThinking = 90 * time.Second

	// streamMaxTotalDuration caps absolute wall-clock duration of Phase 4
	// (post-commit streaming) so a slow-drip zombie upstream cannot pin a
	// goroutine indefinitely.
	streamMaxTotalDuration = 10 * time.Minute
)

type streamWatchdogPhase string

const (
	watchdogPhaseConnect    streamWatchdogPhase = "connect"
	watchdogPhaseFirstToken streamWatchdogPhase = "first_token"
	watchdogPhaseThinking   streamWatchdogPhase = "thinking"
	watchdogPhaseStreaming  streamWatchdogPhase = "streaming"
)

type streamWatchdogConfig struct {
	ConnectTimeout      time.Duration
	FirstTokenTimeout   time.Duration
	IdleTimeout         time.Duration
	MaxThinkingDuration time.Duration
	MaxTotalDuration    time.Duration
}

func envDurationMs(name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		return time.Duration(n) * time.Millisecond
	}
	return fallback
}

func envDurationSec(name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return fallback
}

func effectiveStreamWatchdogConfig(firstTokenTimeoutMs int, idleOverride time.Duration) streamWatchdogConfig {
	firstToken := time.Duration(firstTokenTimeoutMs) * time.Millisecond
	if firstToken <= 0 {
		firstToken = 30 * time.Second
	}

	connect := envDurationMs("SWITCHYARD_STREAM_CONNECT_TIMEOUT_MS", streamConnectTimeout)
	if connect <= 0 {
		connect = 15 * time.Second
	}
	// Never let connect phase exceed the caller's first-token budget.
	if connect > firstToken {
		connect = firstToken
	}

	idle := idleOverride
	if idle <= 0 {
		idle = envDurationMs("SWITCHYARD_STREAM_IDLE_TIMEOUT_MS", streamIdleChunkTimeout)
	}
	if idle <= 0 {
		idle = 20 * time.Second
	}

	maxThinking := envDurationSec("SWITCHYARD_STREAM_MAX_THINKING_SEC", streamMaxPreCommitThinking)
	if maxThinking <= 0 {
		maxThinking = 90 * time.Second
	}

	maxTotal := envDurationSec("SWITCHYARD_STREAM_MAX_DURATION_SEC", streamMaxTotalDuration)
	if maxTotal <= 0 {
		maxTotal = 10 * time.Minute
	}

	return streamWatchdogConfig{
		ConnectTimeout:      connect,
		FirstTokenTimeout:   firstToken,
		IdleTimeout:         idle,
		MaxThinkingDuration: maxThinking,
		MaxTotalDuration:    maxTotal,
	}
}

// streamWatchdog implements a 4-phase sliding-window timeout state machine
// inspired by GemLatch's delegate watchdog:
//
//  1. connect     — waiting for upstream HTTP response headers
//  2. first_token — HTTP 200 received, waiting for first reasoning/content delta
//  3. thinking    — reasoning deltas flowing; slides idle timer under hard MaxThinkingDuration cap
//  4. streaming   — committed live response; slides idle timer under hard MaxTotalDuration cap
type streamWatchdog struct {
	mu      sync.Mutex
	cfg     streamWatchdogConfig
	started time.Time
	phase   streamWatchdogPhase
	timer   *time.Timer
	onFire  func(phase streamWatchdogPhase, reason string)

	stopped     bool
	fired       bool
	firedPhase  streamWatchdogPhase
	firedReason string
}

func newStreamWatchdog(cfg streamWatchdogConfig, started time.Time, onFire func(phase streamWatchdogPhase, reason string)) *streamWatchdog {
	w := &streamWatchdog{
		cfg:     cfg,
		started: started,
		phase:   watchdogPhaseConnect,
		onFire:  onFire,
	}
	w.armLocked(cfg.ConnectTimeout, fmt.Sprintf("upstream stream timed out in phase=connect (%v)", cfg.ConnectTimeout))
	return w
}

func (w *streamWatchdog) armLocked(d time.Duration, reason string) {
	if w.stopped || w.fired {
		return
	}
	if d < time.Millisecond {
		d = time.Millisecond
	}
	expectedPhase := w.phase
	if w.timer != nil {
		w.timer.Stop()
	}
	w.timer = time.AfterFunc(d, func() {
		w.mu.Lock()
		if w.stopped || w.fired || w.phase != expectedPhase {
			w.mu.Unlock()
			return
		}
		w.fired = true
		w.firedPhase = expectedPhase
		w.firedReason = reason
		cb := w.onFire
		w.mu.Unlock()
		if cb != nil {
			cb(expectedPhase, reason)
		}
	})
}

// OnConnected transitions Phase 1 (connect) -> Phase 2 (first_token), arming
// the remaining first-token deadline.
func (w *streamWatchdog) OnConnected() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fired {
		return fmt.Errorf("%s", w.firedReason)
	}
	if w.stopped {
		return nil
	}
	w.phase = watchdogPhaseFirstToken
	remaining := w.cfg.FirstTokenTimeout - time.Since(w.started)
	if remaining <= 0 {
		w.fireNowLocked(watchdogPhaseFirstToken, fmt.Sprintf("upstream stream timed out in phase=first_token (%v)", w.cfg.FirstTokenTimeout))
		return fmt.Errorf("%s", w.firedReason)
	}
	w.armLocked(remaining, fmt.Sprintf("upstream stream timed out in phase=first_token (%v)", w.cfg.FirstTokenTimeout))
	return nil
}

// OnThinkingDelta transitions to (or slides) Phase 3 (thinking), extending the
// idle window while strictly enforcing MaxThinkingDuration.
func (w *streamWatchdog) OnThinkingDelta() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fired {
		return fmt.Errorf("%s", w.firedReason)
	}
	if w.stopped {
		return nil
	}
	w.phase = watchdogPhaseThinking
	remaining := w.cfg.MaxThinkingDuration - time.Since(w.started)
	if remaining <= 0 {
		w.fireNowLocked(watchdogPhaseThinking, fmt.Sprintf("upstream exceeded pre-commit thinking cap in phase=thinking (%v)", w.cfg.MaxThinkingDuration))
		return fmt.Errorf("%s", w.firedReason)
	}
	wait := w.cfg.IdleTimeout
	reason := fmt.Sprintf("upstream stream stalled in phase=thinking (idle %v)", w.cfg.IdleTimeout)
	if remaining < wait {
		wait = remaining
		reason = fmt.Sprintf("upstream exceeded pre-commit thinking cap in phase=thinking (%v)", w.cfg.MaxThinkingDuration)
	}
	w.armLocked(wait, reason)
	return nil
}

// OnCommit transitions to Phase 4 (streaming) on first real content/tool_call
// delta, arming the post-commit sliding idle window bounded by MaxTotalDuration.
func (w *streamWatchdog) OnCommit() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fired {
		return fmt.Errorf("%s", w.firedReason)
	}
	if w.stopped {
		return nil
	}
	w.phase = watchdogPhaseStreaming
	return w.slideStreamingLocked()
}

// OnStreamChunk slides the Phase 4 idle window forward on each received chunk
// while enforcing MaxTotalDuration.
func (w *streamWatchdog) OnStreamChunk() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fired {
		return fmt.Errorf("%s", w.firedReason)
	}
	if w.stopped {
		return nil
	}
	return w.slideStreamingLocked()
}

func (w *streamWatchdog) slideStreamingLocked() error {
	remaining := w.cfg.MaxTotalDuration - time.Since(w.started)
	if remaining <= 0 {
		w.fireNowLocked(watchdogPhaseStreaming, fmt.Sprintf("upstream exceeded max total stream duration in phase=streaming (%v)", w.cfg.MaxTotalDuration))
		return fmt.Errorf("%s", w.firedReason)
	}
	wait := w.cfg.IdleTimeout
	reason := fmt.Sprintf("upstream stream stalled in phase=streaming (idle %v)", w.cfg.IdleTimeout)
	if remaining < wait {
		wait = remaining
		reason = fmt.Sprintf("upstream exceeded max total stream duration in phase=streaming (%v)", w.cfg.MaxTotalDuration)
	}
	w.armLocked(wait, reason)
	return nil
}

func (w *streamWatchdog) fireNowLocked(phase streamWatchdogPhase, reason string) {
	if w.timer != nil {
		w.timer.Stop()
	}
	w.fired = true
	w.firedPhase = phase
	w.firedReason = reason
	cb := w.onFire
	if cb != nil {
		go cb(phase, reason)
	}
}

func (w *streamWatchdog) Stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	if w.timer != nil {
		w.timer.Stop()
	}
}

func (w *streamWatchdog) Fired() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.fired
}

func (w *streamWatchdog) FiredInfo() (streamWatchdogPhase, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.firedPhase, w.firedReason
}
