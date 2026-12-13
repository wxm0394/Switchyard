package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/upstream"
)

// streamIdleChunkTimeout is the per-chunk idle watchdog timeout once a
// stream has committed its first valid content chunk. As long as the
// upstream keeps emitting tokens within this window, long generations
// will never be killed by a fixed total-request timeout.
var streamIdleChunkTimeout = 20 * time.Second

// streamMaxPreCommitThinking caps total wall-clock time a streaming candidate
// may spend emitting reasoning_content/reasoning deltas before producing its
// first real content or tool_call delta. Prevents runaway thinking loops from
// resetting the idle watchdog indefinitely without failing over.
var streamMaxPreCommitThinking = 90 * time.Second

// sharedUpstreamTransport pools connections across upstream calls with a
// higher per-host idle limit than http.DefaultTransport (which defaults to 2),
// avoiding repeated TLS handshakes during concurrent streaming or fan-out.
var sharedUpstreamTransport = func() *http.Transport {
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		tr := dt.Clone()
		tr.MaxIdleConns = 128
		tr.MaxIdleConnsPerHost = 32
		tr.IdleConnTimeout = 90 * time.Second
		return tr
	}
	return &http.Transport{
		MaxIdleConns:        128,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
	}
}()

// sharedStreamHTTPClient has Timeout: 0 because streaming timeouts are
// enforced via the pre-commit first-token deadline and post-commit
// chunk-level idle watchdog (plus r.Context() cancellation).
var sharedStreamHTTPClient = &http.Client{
	Transport: sharedUpstreamTransport,
}

func pooledHTTPClient(timeoutMs int) *http.Client {
	return &http.Client{
		Transport: sharedUpstreamTransport,
		Timeout:   time.Duration(timeoutMs) * time.Millisecond,
	}
}

type streamResult struct {
	committed        bool
	ttft             time.Duration
	ttftMs           int
	promptTokens     int
	completionTokens int
	totalTokens      int
	hasUsageSplit    bool
	emptyStream      bool
	upstreamErr      *upstream.Error
	statusCode       int
	clientAborted    bool
}

// inspectSSELine parses one SSE "data:" line and reports whether it carries
// non-whitespace assistant content/tool_call, thinking/reasoning deltas, and any
// usage numbers.
func inspectSSELine(line string) (hasContent, hasReasoning bool, promptTok, compTok, totalTok int, hasUsage bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "data:") {
		return false, false, 0, 0, 0, false
	}
	payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
	if payload == "" || payload == "[DONE]" {
		return false, false, 0, 0, 0, false
	}
	var chunk struct {
		Choices []struct {
			Delta struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				Reasoning        string `json:"reasoning"`
				ToolCalls        []struct {
					ID string `json:"id"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
		Usage *struct {
			TotalTokens      int `json:"total_tokens"`
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
		return false, false, 0, 0, 0, false
	}
	for _, ch := range chunk.Choices {
		if strings.TrimSpace(ch.Delta.Content) != "" || len(ch.Delta.ToolCalls) > 0 {
			hasContent = true
		}
		if strings.TrimSpace(ch.Delta.ReasoningContent) != "" || strings.TrimSpace(ch.Delta.Reasoning) != "" {
			hasReasoning = true
		}
	}
	if chunk.Usage != nil {
		hasUsage = true
		promptTok = chunk.Usage.PromptTokens
		compTok = chunk.Usage.CompletionTokens
		if chunk.Usage.TotalTokens > 0 {
			totalTok = chunk.Usage.TotalTokens
		} else if promptTok > 0 || compTok > 0 {
			totalTok = promptTok + compTok
		}
	}
	return hasContent, hasReasoning, promptTok, compTok, totalTok, hasUsage
}

// callUpstreamStream implements two-phase commit-on-first-content SSE streaming:
//
//   - Phase 1 (Pre-Commit): reads SSE lines from upstream while holding only
//     the tiny preamble before the first valid content/tool_call delta. If the
//     upstream returns an HTTP error, times out before first content, or closes
//     with an empty stream, nothing has been written to w and committed=false
//     is returned so serveChat can fail over cleanly to the next candidate.
//   - Phase 2 (Post-Commit Live Pipe): on the first valid content/tool_call
//     chunk, records real TTFT, writes HTTP 200 + SSE headers + X-Gateway-TTFT-Ms,
//     flushes the preamble and first chunk immediately, and pipes every
//     subsequent line live with a chunk-level idle watchdog (and incremental
//     Anthropic SSE translation when format == "anthropic"). Client disconnect
//     immediately cancels the upstream request and closes resp.Body.
func (g *Gateway) callUpstreamStream(
	ctx context.Context,
	w http.ResponseWriter,
	cand scheduler.Candidate,
	origBody []byte,
	format string,
	displayModel string,
	estPromptTokens int,
	firstTokenTimeoutMs int,
	idleChunkTimeout time.Duration,
) streamResult {
	reqStart := time.Now()
	key, err := g.decrypt(cand.Key.EncryptedKey)
	if err != nil {
		return streamResult{
			upstreamErr: &upstream.Error{Category: upstream.CategoryAuthInvalid, Message: "stored key could not be decrypted"},
		}
	}
	nativeGemini := isNativeGeminiProvider(cand.Route.ProviderType) || isNativeGeminiProvider(cand.Key.ProviderType)
	var fwd []byte
	var url string
	if nativeGemini {
		var convErr error
		fwd, convErr = openAIToGeminiRequest(origBody)
		if convErr != nil {
			return streamResult{
				statusCode:  400,
				upstreamErr: &upstream.Error{Category: upstream.CategoryBadRequest, Message: convErr.Error()},
			}
		}
		url = geminiEndpointURL(cand.Route.BaseURL, cand.Route.UpstreamModel, true)
	} else {
		reqBody := map[string]interface{}{}
		_ = json.Unmarshal(origBody, &reqBody)
		reqBody["model"] = cand.Route.UpstreamModel
		delete(reqBody, "metadata")
		delete(reqBody, "thinking_budget_tokens")
		ensureStreamUsage(reqBody)
		fwd, _ = json.Marshal(reqBody)

		base := strings.TrimRight(cand.Route.BaseURL, "/")
		url = base + "/chat/completions"
		if strings.HasSuffix(base, "/chat/completions") {
			url = base
		}
	}

	reqCtx, cancelReq := context.WithCancel(ctx)
	defer cancelReq()

	firstTokenTimeout := time.Duration(firstTokenTimeoutMs) * time.Millisecond
	if firstTokenTimeout <= 0 {
		firstTokenTimeout = 30 * time.Second
	}
	if idleChunkTimeout <= 0 {
		idleChunkTimeout = streamIdleChunkTimeout
	}

	var watchdogFired atomic.Bool
	var respBodyToClose atomic.Pointer[io.ReadCloser]
	watchdog := time.AfterFunc(firstTokenTimeout, func() {
		watchdogFired.Store(true)
		cancelReq()
		if bp := respBodyToClose.Load(); bp != nil && *bp != nil {
			_ = (*bp).Close()
		}
	})
	defer watchdog.Stop()

	req, err := http.NewRequestWithContext(reqCtx, "POST", url, bytes.NewReader(fwd))
	if err != nil {
		return streamResult{
			upstreamErr: &upstream.Error{Category: upstream.CategoryServerError, Message: err.Error()},
		}
	}
	req.Header.Set("Content-Type", "application/json")
	if nativeGemini {
		req.Header.Set("x-goog-api-key", key)
	} else {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := sharedStreamHTTPClient.Do(req)
	if err == nil && resp != nil {
		g.ObserveUpstreamRateLimitHeaders(cand.Key.ID, resp.Header)
	}
	if err != nil {
		if ctx.Err() != nil && !watchdogFired.Load() {
			return streamResult{clientAborted: true}
		}
		if watchdogFired.Load() || errors.Is(err, context.DeadlineExceeded) {
			return streamResult{
				upstreamErr: &upstream.Error{Category: upstream.CategoryTimeout, Message: fmt.Sprintf("upstream stream timed out before first content (%v)", firstTokenTimeout)},
			}
		}
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			return streamResult{
				upstreamErr: &upstream.Error{Category: upstream.CategoryTimeout, Message: err.Error()},
			}
		}
		return streamResult{
			upstreamErr: &upstream.Error{Category: upstream.CategoryServerError, Message: err.Error()},
		}
	}
	rc := resp.Body
	respBodyToClose.Store(&rc)
	defer resp.Body.Close()

	// Ensure client disconnect immediately unblocks any pending ReadString.
	stopCancelWatch := context.AfterFunc(ctx, func() {
		_ = resp.Body.Close()
	})
	defer stopCancelWatch()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		var parsed struct {
			Error struct {
				Param string `json:"param"`
				Code  string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &parsed)
		uerr := upstream.Normalize(resp.StatusCode, string(body), resp.Header, strings.ToLower(parsed.Error.Param), strings.ToLower(parsed.Error.Code))
		return streamResult{statusCode: resp.StatusCode, upstreamErr: uerr}
	}

	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}

	reader := bufio.NewReaderSize(resp.Body, 64*1024)
	var pendingLines []string
	var tr *anthropicStreamTranslator
	res := streamResult{statusCode: resp.StatusCode}
	gemStreamID := ""
	gemToolSeq := 0
	if nativeGemini {
		gemStreamID = newGeminiChatID()
	}

	commit := func() {
		res.committed = true
		res.ttft = time.Since(reqStart)
		res.ttftMs = int(res.ttft.Milliseconds())
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.Header().Set("X-Gateway-TTFT-Ms", strconv.Itoa(res.ttftMs))
		w.WriteHeader(200)
		// Switch watchdog from first-token deadline to per-chunk idle timeout.
		watchdog.Reset(idleChunkTimeout)

		if format == "anthropic" {
			tr = newAnthropicStreamTranslator(displayModel, estPromptTokens)
			_, _ = w.Write(tr.Start())
			for _, pl := range pendingLines {
				if out := tr.FeedLine(pl); len(out) > 0 {
					_, _ = w.Write(out)
				}
			}
		} else {
			for _, pl := range pendingLines {
				_, _ = w.Write([]byte(pl))
			}
		}
		pendingLines = nil
		flush()
	}

	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			if nativeGemini {
				translated, ok := geminiSSELineToOpenAI(line, cand.Route.UpstreamModel, gemStreamID, &gemToolSeq)
				if !ok {
					goto checkReadErr
				}
				line = translated
			}
			hasContent, hasReasoning, pTok, cTok, totTok, hasUsage := inspectSSELine(line)
			if hasUsage {
				if totTok > 0 {
					res.totalTokens = totTok
				}
				if pTok > 0 || cTok > 0 {
					res.promptTokens = pTok
					res.completionTokens = cTok
					res.hasUsageSplit = true
				}
			}

			if !res.committed {
				pendingLines = append(pendingLines, line)
				if hasContent {
					commit()
				} else if hasReasoning {
					// Thinking/reasoning models emit reasoning_content/reasoning
					// deltas before final content. Reset the idle watchdog so active
					// thinking is not killed by firstTokenTimeout, while enforcing a
					// hard total pre-commit thinking cap (default 90s) so runaway
					// reasoning loops fail over cleanly to the next candidate.
					thinkingCap := streamMaxPreCommitThinking
					if thinkingCap <= 0 {
						thinkingCap = 90 * time.Second
					}
					remaining := thinkingCap - time.Since(reqStart)
					if remaining <= 0 {
						cancelReq()
						_ = resp.Body.Close()
						res.upstreamErr = &upstream.Error{
							Category: upstream.CategoryTimeout,
							Message:  fmt.Sprintf("upstream exceeded pre-commit thinking cap (%v) without emitting content", thinkingCap),
						}
						return res
					}
					nextWait := idleChunkTimeout
					if remaining < nextWait {
						nextWait = remaining
					}
					watchdog.Reset(nextWait)
				}
			} else {
				// Reset per-chunk idle watchdog on every received line.
				watchdog.Reset(idleChunkTimeout)
				if format == "anthropic" {
					if out := tr.FeedLine(line); len(out) > 0 {
						_, _ = w.Write(out)
						flush()
					}
				} else {
					_, _ = w.Write([]byte(line))
					if strings.HasPrefix(strings.TrimSpace(line), "data:") || strings.TrimSpace(line) == "" {
						flush()
					}
				}
			}
		}

	checkReadErr:
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if !res.committed {
					res.emptyStream = true
					return res
				}
				if format == "anthropic" && tr != nil {
					_, _ = w.Write(tr.Finish())
					flush()
				} else if nativeGemini {
					_, _ = w.Write([]byte("data: [DONE]\n\n"))
					flush()
				}
				return res
			}
			// Non-EOF read error.
			if !res.committed {
				if ctx.Err() != nil && !watchdogFired.Load() {
					res.clientAborted = true
					return res
				}
				if watchdogFired.Load() {
					res.upstreamErr = &upstream.Error{Category: upstream.CategoryTimeout, Message: fmt.Sprintf("upstream stream timed out before first content (%v)", firstTokenTimeout)}
					return res
				}
				res.upstreamErr = &upstream.Error{Category: upstream.CategoryServerError, Message: readErr.Error()}
				return res
			}
			// Already committed: cannot fail over. Close Anthropic stream cleanly
			// if client is still connected.
			if ctx.Err() != nil && !watchdogFired.Load() {
				res.clientAborted = true
			} else if format == "anthropic" && tr != nil {
				_, _ = w.Write(tr.Finish())
				flush()
			}
			return res
		}
	}
}
