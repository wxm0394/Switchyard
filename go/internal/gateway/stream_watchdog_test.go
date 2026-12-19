package gateway

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestStreamWatchdog_FourPhasesAndCaps(t *testing.T) {
	// 1. Phase 1: connect timeout fires with phase=connect
	{
		var fired atomic.Bool
		var gotPhase atomic.Value
		wd := newStreamWatchdog(streamWatchdogConfig{
			ConnectTimeout:      40 * time.Millisecond,
			FirstTokenTimeout:   200 * time.Millisecond,
			IdleTimeout:         100 * time.Millisecond,
			MaxThinkingDuration: 200 * time.Millisecond,
			MaxTotalDuration:    500 * time.Millisecond,
		}, time.Now(), func(phase streamWatchdogPhase, reason string) {
			gotPhase.Store(phase)
			fired.Store(true)
		})
		defer wd.Stop()
		time.Sleep(80 * time.Millisecond)
		if !fired.Load() || gotPhase.Load() != watchdogPhaseConnect {
			t.Fatalf("expected connect phase timeout, fired=%v phase=%v", fired.Load(), gotPhase.Load())
		}
	}

	// 2. Phase 2: first_token timeout fires after OnConnected
	{
		var fired atomic.Bool
		var gotPhase atomic.Value
		wd := newStreamWatchdog(streamWatchdogConfig{
			ConnectTimeout:      50 * time.Millisecond,
			FirstTokenTimeout:   60 * time.Millisecond,
			IdleTimeout:         100 * time.Millisecond,
			MaxThinkingDuration: 200 * time.Millisecond,
			MaxTotalDuration:    500 * time.Millisecond,
		}, time.Now(), func(phase streamWatchdogPhase, reason string) {
			gotPhase.Store(phase)
			fired.Store(true)
		})
		defer wd.Stop()
		if err := wd.OnConnected(); err != nil {
			t.Fatalf("OnConnected unexpected err: %v", err)
		}
		time.Sleep(90 * time.Millisecond)
		if !fired.Load() || gotPhase.Load() != watchdogPhaseFirstToken {
			t.Fatalf("expected first_token phase timeout, fired=%v phase=%v", fired.Load(), gotPhase.Load())
		}
	}

	// 3. Phase 3: thinking slides idle timer but respects MaxThinkingDuration cap
	{
		var fired atomic.Bool
		wd := newStreamWatchdog(streamWatchdogConfig{
			ConnectTimeout:      100 * time.Millisecond,
			FirstTokenTimeout:   100 * time.Millisecond,
			IdleTimeout:         60 * time.Millisecond,
			MaxThinkingDuration: 90 * time.Millisecond,
			MaxTotalDuration:    500 * time.Millisecond,
		}, time.Now(), func(phase streamWatchdogPhase, reason string) {
			fired.Store(true)
		})
		defer wd.Stop()
		_ = wd.OnConnected()
		var capErr error
		for i := 0; i < 6; i++ {
			time.Sleep(25 * time.Millisecond)
			if err := wd.OnThinkingDelta(); err != nil {
				capErr = err
				break
			}
		}
		if capErr == nil && !fired.Load() {
			t.Fatalf("expected MaxThinkingDuration cap to trigger")
		}
		phase, reason := wd.FiredInfo()
		if phase != watchdogPhaseThinking || !strings.Contains(reason, "phase=thinking") {
			t.Fatalf("expected phase=thinking, got phase=%q reason=%q", phase, reason)
		}
	}

	// 4. Phase 4: streaming slides idle timer but respects MaxTotalDuration cap
	{
		var fired atomic.Bool
		wd := newStreamWatchdog(streamWatchdogConfig{
			ConnectTimeout:      100 * time.Millisecond,
			FirstTokenTimeout:   100 * time.Millisecond,
			IdleTimeout:         60 * time.Millisecond,
			MaxThinkingDuration: 200 * time.Millisecond,
			MaxTotalDuration:    90 * time.Millisecond,
		}, time.Now(), func(phase streamWatchdogPhase, reason string) {
			fired.Store(true)
		})
		defer wd.Stop()
		_ = wd.OnConnected()
		_ = wd.OnCommit()
		var capErr error
		for i := 0; i < 6; i++ {
			time.Sleep(25 * time.Millisecond)
			if err := wd.OnStreamChunk(); err != nil {
				capErr = err
				break
			}
		}
		if capErr == nil && !fired.Load() {
			t.Fatalf("expected MaxTotalDuration cap to trigger")
		}
		phase, reason := wd.FiredInfo()
		if phase != watchdogPhaseStreaming || !strings.Contains(reason, "phase=streaming") {
			t.Fatalf("expected phase=streaming, got phase=%q reason=%q", phase, reason)
		}
	}
}
