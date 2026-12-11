package gateway

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
)

// TestTwoPhaseStreamFlushesBeforeUpstreamFinishes proves true live streaming:
// the upstream sends chunk 1 and blocks on a gate channel until the HTTP
// client has actually received chunk 1. A buffered io.ReadAll proxy would
// deadlock this test.
func TestTwoPhaseStreamFlushesBeforeUpstreamFinishes(t *testing.T) {
	gate := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		// Preamble (role-only) + first content chunk.
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"))
		flusher.Flush()

		// Block until the client confirms it received "hello".
		select {
		case <-gate:
		case <-time.After(3 * time.Second):
			return
		}
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\" world\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":8,\"total_tokens\":20}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
	}))
	defer up.Close()

	gw, mem := testGateway(t, up.URL+"/v1")
	srv := httptest.NewServer(http.HandlerFunc(gw.HandleChat))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"coder","stream":true,"messages":[{"role":"user","content":"say hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("client do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if resp.Header.Get("X-Gateway-TTFT-Ms") == "" {
		t.Fatalf("expected X-Gateway-TTFT-Ms header to be set")
	}

	reader := bufio.NewReader(resp.Body)
	sawHello := false
	for {
		line, err := reader.ReadString('\n')
		if strings.Contains(line, `"content":"hello"`) {
			sawHello = true
			// Release upstream to send chunk 2!
			close(gate)
			break
		}
		if err != nil {
			t.Fatalf("stream ended before receiving first live chunk: %v", err)
		}
	}
	if !sawHello {
		t.Fatalf("did not receive first chunk before upstream closed")
	}

	rest, _ := io.ReadAll(reader)
	if !strings.Contains(string(rest), `"content":" world"`) {
		t.Fatalf("expected second chunk after gate opened, got: %s", string(rest))
	}

	// Wait briefly for server handler to finish writing audit row.
	time.Sleep(30 * time.Millisecond)
	logs, _ := mem.ListAudit(10, 0)
	if len(logs) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(logs))
	}
	if logs[0].BilledTokens != 20 || logs[0].UsageSource != "upstream" {
		t.Fatalf("audit usage = (%d, %s), want (20, upstream)", logs[0].BilledTokens, logs[0].UsageSource)
	}
	if logs[0].TTFTMs == nil {
		t.Fatalf("expected audit TTFTMs to be recorded")
	}
}

// TestTwoPhaseStreamAnthropicLiveFlush verifies incremental OpenAI->Anthropic
// SSE translation flushes content_block_delta before upstream completes.
func TestTwoPhaseStreamAnthropicLiveFlush(t *testing.T) {
	gate := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"ping\"}}]}\n\n"))
		flusher.Flush()
		select {
		case <-gate:
		case <-time.After(3 * time.Second):
			return
		}
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"pong\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
	}))
	defer up.Close()

	gw, _ := testGateway(t, up.URL+"/v1")
	srv := httptest.NewServer(http.HandlerFunc(gw.HandleAnthropicMessages))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/messages",
		strings.NewReader(`{"model":"coder","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("x-api-key", "sk-portal-test")
	req.Header.Set("anthropic-version", "2023-06-01")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("client do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if strings.Contains(line, `"text":"ping"`) {
			close(gate)
			break
		}
		if err != nil {
			t.Fatalf("anthropic stream did not flush first delta live: %v", err)
		}
	}
	rest, _ := io.ReadAll(reader)
	if !strings.Contains(string(rest), `"text":"pong"`) || !strings.Contains(string(rest), "event: message_stop") {
		t.Fatalf("expected second delta and message_stop, got: %s", string(rest))
	}
}

// TestTwoPhaseStreamClientDisconnectCancelsUpstream verifies that cancelling
// the client request immediately cancels the upstream HTTP request.
func TestTwoPhaseStreamClientDisconnectCancelsUpstream(t *testing.T) {
	var upstreamCancelled atomic.Bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"start\"}}]}\n\n"))
		flusher.Flush()
		select {
		case <-r.Context().Done():
			upstreamCancelled.Store(true)
		case <-time.After(3 * time.Second):
		}
	}))
	defer up.Close()

	gw, _ := testGateway(t, up.URL+"/v1")
	srv := httptest.NewServer(http.HandlerFunc(gw.HandleChat))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"coder","stream":true,"messages":[{"role":"user","content":"long"}]}`))
	req.Header.Set("Authorization", "Bearer sk-portal-test")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("client do: %v", err)
	}
	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if strings.Contains(line, `"content":"start"`) {
			break
		}
		if err != nil {
			t.Fatalf("unexpected read err: %v", err)
		}
	}
	// Client hits Stop.
	cancel()
	_ = resp.Body.Close()

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if upstreamCancelled.Load() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("expected upstream request context to cancel promptly after client disconnect")
}

// TestTwoPhaseStreamIdleWatchdogAndReset verifies that:
// 1. A steady stream whose total duration exceeds streamIdleChunkTimeout completes cleanly.
// 2. A stream that stalls mid-generation is terminated by the idle watchdog.
func TestTwoPhaseStreamIdleWatchdogAndReset(t *testing.T) {
	origIdle := streamIdleChunkTimeout
	streamIdleChunkTimeout = 100 * time.Millisecond
	defer func() { streamIdleChunkTimeout = origIdle }()

	// Case 1: 5 chunks spaced 35ms apart = 175ms > 100ms idle timeout -> must complete all 5.
	steadyUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for i := 0; i < 5; i++ {
			_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"))
			flusher.Flush()
			time.Sleep(35 * time.Millisecond)
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
	}))
	defer steadyUp.Close()

	gw1, _ := testGateway(t, steadyUp.URL+"/v1")
	rec1 := httptest.NewRecorder()
	gw1.HandleChat(rec1, streamChatRequest(`{"model":"coder","stream":true,"messages":[{"role":"user","content":"steady"}]}`))
	if rec1.Code != 200 || strings.Count(rec1.Body.String(), `"content":"x"`) != 5 {
		t.Fatalf("steady stream failed: code=%d body=%s", rec1.Code, rec1.Body.String())
	}

	// Case 2: sends 1 chunk then stalls -> idle watchdog terminates around ~100ms.
	stallUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n"))
		flusher.Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	defer stallUp.Close()

	gw2, _ := testGateway(t, stallUp.URL+"/v1")
	start := time.Now()
	rec2 := httptest.NewRecorder()
	gw2.HandleChat(rec2, streamChatRequest(`{"model":"coder","stream":true,"messages":[{"role":"user","content":"stall"}]}`))
	elapsed := time.Since(start)
	if rec2.Code != 200 || !strings.Contains(rec2.Body.String(), `"content":"first"`) {
		t.Fatalf("stall stream should have committed first chunk: code=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if elapsed > 1*time.Second {
		t.Fatalf("idle watchdog should have terminated stalled stream quickly, took %v", elapsed)
	}
}

// TestTwoPhaseStreamReasoningResetsWatchdogThenCommits verifies that thinking
// models emitting delta.reasoning_content / delta.reasoning reset the pre-commit
// watchdog so active thinking beyond firstTokenTimeout is not killed, and then
// commit cleanly once actual content arrives.
func TestTwoPhaseStreamReasoningResetsWatchdogThenCommits(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		// 5 reasoning chunks spaced 35ms apart = 175ms > 100ms firstTokenTimeout.
		for i := 0; i < 5; i++ {
			if i%2 == 0 {
				_, _ = w.Write([]byte("data: {\"id\":\"r1\",\"choices\":[{\"delta\":{\"reasoning_content\":\"step\"}}]}\n\n"))
			} else {
				_, _ = w.Write([]byte("data: {\"id\":\"r1\",\"choices\":[{\"delta\":{\"reasoning\":\"thought\"}}]}\n\n"))
			}
			flusher.Flush()
			time.Sleep(35 * time.Millisecond)
		}
		_, _ = w.Write([]byte("data: {\"id\":\"r1\",\"choices\":[{\"delta\":{\"content\":\"final answer\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
	}))
	defer up.Close()

	gw, mem := testGateway(t, up.URL+"/v1")
	routes, _ := mem.ListRoutes()
	keys, _ := mem.ListKeys()
	cand := scheduler.Candidate{Route: routes[0], Key: keys[0]}

	rec := httptest.NewRecorder()
	res := gw.callUpstreamStream(
		context.Background(),
		rec,
		cand,
		[]byte(`{"model":"coder","stream":true,"messages":[{"role":"user","content":"think"}]}`),
		"openai",
		"coder",
		10,
		100,                  // firstTokenTimeoutMs = 100ms (< 175ms thinking phase)
		100*time.Millisecond, // idleChunkTimeout = 100ms (> 35ms chunk spacing)
	)
	if !res.committed || res.upstreamErr != nil {
		t.Fatalf("expected reasoning stream to survive and commit, got committed=%v err=%+v", res.committed, res.upstreamErr)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"reasoning_content":"step"`) || !strings.Contains(body, `"content":"final answer"`) {
		t.Fatalf("expected both reasoning preamble and final content in stream, got: %s", body)
	}
}

// TestTwoPhaseStreamReasoningOnlyStillFailsOver verifies that a stream that only
// emits reasoning deltas and closes without any content/tool_calls stays
// uncommitted and cleanly fails over to the next candidate.
func TestTwoPhaseStreamReasoningOnlyStillFailsOver(t *testing.T) {
	reasoningOnlyUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"r1\",\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking forever...\"}}]}\n\n"))
		flusher.Flush()
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
	}))
	defer reasoningOnlyUp.Close()

	healthyUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"r2\",\"choices\":[{\"delta\":{\"content\":\"recovered\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
	}))
	defer healthyUp.Close()

	gw, _ := testGatewayTwoRoutes(t, reasoningOnlyUp.URL+"/v1", healthyUp.URL+"/v1")
	rec := httptest.NewRecorder()
	gw.HandleChat(rec, streamChatRequest(`{"model":"coder","stream":true,"messages":[{"role":"user","content":"solve"}]}`))
	if rec.Code != 200 {
		t.Fatalf("expected HTTP 200 after failover from reasoning-only stream, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"content":"recovered"`) {
		t.Fatalf("expected failover response from second candidate, got: %s", rec.Body.String())
	}
}
