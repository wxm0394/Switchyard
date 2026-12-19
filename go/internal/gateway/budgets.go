package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Hard byte budgets modeled after GemLatch's budgets.rs / guard.rs.
// Every ingress and upstream read enforces limit+1 fail-closed checking so
// oversized payloads return an explicit error instead of silent truncation
// or unbounded memory allocation.
const (
	defaultMaxChatBodyBytes     int64 = 10 * 1024 * 1024 // 10 MiB
	defaultMaxUpstreamBodyBytes int64 = 16 * 1024 * 1024 // 16 MiB
	defaultMaxUpstreamErrBytes  int64 = 256 * 1024       // 256 KiB
	defaultMaxMCPBodyBytes      int64 = 4 * 1024 * 1024  // 4 MiB
	defaultMaxBatchReportBytes  int64 = 4 * 1024 * 1024  // 4 MiB
	defaultMaxCacheEntryBytes   int64 = 512 * 1024       // 512 KiB
)

var errByteBudgetExceeded = errors.New("byte budget exceeded")

type byteBudgetError struct {
	Resource string
	Limit    int64
}

func (e *byteBudgetError) Error() string {
	return fmt.Sprintf("resource_limit: %s exceeds %d bytes", e.Resource, e.Limit)
}

func (e *byteBudgetError) Unwrap() error {
	return errByteBudgetExceeded
}

func isByteBudgetError(err error) bool {
	return errors.Is(err, errByteBudgetExceeded)
}

func envByteBudget(name string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
		return n
	}
	return fallback
}

func maxChatBodyBytes() int64 {
	return envByteBudget("SWITCHYARD_MAX_CHAT_BODY_BYTES", defaultMaxChatBodyBytes)
}

func maxUpstreamBodyBytes() int64 {
	return envByteBudget("SWITCHYARD_MAX_UPSTREAM_BODY_BYTES", defaultMaxUpstreamBodyBytes)
}

func maxMCPBodyBytes() int64 {
	return envByteBudget("SWITCHYARD_MAX_MCP_BODY_BYTES", defaultMaxMCPBodyBytes)
}

// readBounded reads up to limit bytes from r. If r yields more than limit
// bytes, it stops immediately at limit+1 and returns a *byteBudgetError rather
// than silently truncating.
func readBounded(r io.Reader, limit int64, resource string) ([]byte, error) {
	if limit <= 0 {
		return nil, &byteBudgetError{Resource: resource, Limit: limit}
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, &byteBudgetError{Resource: resource, Limit: limit}
	}
	return data, nil
}

// cappedBufferWriter enforces a hard byte ceiling while encoding JSON so an
// oversized object cannot allocate an unbounded buffer before size-checking.
type cappedBufferWriter struct {
	buf      bytes.Buffer
	limit    int64
	resource string
}

func (w *cappedBufferWriter) Write(p []byte) (int, error) {
	if int64(w.buf.Len())+int64(len(p)) > w.limit {
		return 0, &byteBudgetError{Resource: w.resource, Limit: w.limit}
	}
	return w.buf.Write(p)
}

// encodeJSONBounded marshals v into JSON while enforcing a hard byte budget.
func encodeJSONBounded(v interface{}, limit int64, resource string) ([]byte, error) {
	if limit <= 0 {
		return nil, &byteBudgetError{Resource: resource, Limit: limit}
	}
	w := &cappedBufferWriter{limit: limit, resource: resource}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	out := w.buf.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return out, nil
}

// truncateUTF8WithHint truncates input to at most maxBytes at a valid UTF-8
// rune boundary and appends hint within the same byte budget (ported from
// GemLatch guard.rs `truncate_utf8`).
func truncateUTF8WithHint(input string, maxBytes int, hint string) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(input) <= maxBytes {
		return input
	}
	hintLimit := len(hint)
	if hintLimit > maxBytes {
		hintLimit = maxBytes
	}
	hintEnd := floorUTF8Boundary(hint, hintLimit)
	safeHint := hint[:hintEnd]

	inputBudget := maxBytes - len(safeHint)
	if inputBudget > len(input) {
		inputBudget = len(input)
	}
	inputEnd := floorUTF8Boundary(input, inputBudget)
	return input[:inputEnd] + safeHint
}

func floorUTF8Boundary(s string, idx int) int {
	if idx <= 0 {
		return 0
	}
	if idx >= len(s) {
		return len(s)
	}
	for idx > 0 && !utf8.RuneStart(s[idx]) {
		idx--
	}
	return idx
}
