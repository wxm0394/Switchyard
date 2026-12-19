package gateway

import (
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	defaultMCPCompactMaxBytes = 12 * 1024
	minMCPCompactMaxBytes     = 512
	maxMCPCompactMaxBytes     = 512 * 1024
	noiseFoldMinRun           = 3
)

var ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

// CompactedOutput holds the result and statistics of semantic tool output compaction.
type CompactedOutput struct {
	Text           string
	Compacted      bool
	Framework      string
	OriginalBytes  int
	CompactedBytes int
	FoldedLines    int
	TrimmedBytes   int
}

// SavedBytes returns the net byte reduction achieved by compaction (never negative).
func (c CompactedOutput) SavedBytes() int {
	if c.OriginalBytes > c.CompactedBytes {
		return c.OriginalBytes - c.CompactedBytes
	}
	return 0
}

type mcpCompactOptions struct {
	Enabled  bool
	MaxBytes int
}

type mcpCompactSummary struct {
	Compacted       bool
	BlocksCompacted int
	OriginalBytes   int
	CompactedBytes  int
	FoldedLines     int
	TrimmedBytes    int
	Framework       string
}

func (s mcpCompactSummary) SavedBytes() int {
	if s.OriginalBytes > s.CompactedBytes {
		return s.OriginalBytes - s.CompactedBytes
	}
	return 0
}

func parseCompactBool(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	default:
		return false, false
	}
}

func clampCompactMaxBytes(v int) int {
	if v <= 0 {
		return defaultMCPCompactMaxBytes
	}
	if v < minMCPCompactMaxBytes {
		return minMCPCompactMaxBytes
	}
	if v > maxMCPCompactMaxBytes {
		return maxMCPCompactMaxBytes
	}
	return v
}

// mcpCompactOptionsFromRequest resolves effective MCP compaction settings from
// environment defaults and per-request HTTP headers.
func mcpCompactOptionsFromRequest(r *http.Request) mcpCompactOptions {
	opts := mcpCompactOptions{
		Enabled:  true,
		MaxBytes: defaultMCPCompactMaxBytes,
	}
	if v, ok := parseCompactBool(os.Getenv("SWITCHYARD_MCP_COMPACT")); ok {
		opts.Enabled = v
	}
	if rawMax := strings.TrimSpace(os.Getenv("SWITCHYARD_MCP_COMPACT_MAX_BYTES")); rawMax != "" {
		if n, err := strconv.Atoi(rawMax); err == nil && n > 0 {
			opts.MaxBytes = clampCompactMaxBytes(n)
		}
	}
	if r != nil {
		if v, ok := parseCompactBool(r.Header.Get("X-Switchyard-Compact")); ok {
			opts.Enabled = v
		}
		if rawMax := strings.TrimSpace(r.Header.Get("X-Switchyard-Compact-Max-Bytes")); rawMax != "" {
			if n, err := strconv.Atoi(rawMax); err == nil && n > 0 {
				opts.MaxBytes = clampCompactMaxBytes(n)
			}
		}
	}
	return opts
}

// CompactToolOutput semantically folds noisy build/test progress lines (Cargo,
// pytest, go test, Jest/Vitest/TypeScript) and bounds oversized outputs using
// a UTF-8- and redaction-marker-safe 30% head / 70% tail window.
// If neither folding nor bounding applies, the original text is returned verbatim.
func CompactToolOutput(raw string, maxBytes int) CompactedOutput {
	limit := clampCompactMaxBytes(maxBytes)
	origBytes := len(raw)

	clean := normalizeCompactText(raw)
	framework := detectCompactFramework(clean)

	folded, foldedLines := foldNoiseRuns(clean, framework)
	bounded, trimmedBytes := boundHeadTail(folded, limit)

	if foldedLines == 0 && trimmedBytes == 0 {
		return CompactedOutput{
			Text:           raw,
			Compacted:      false,
			Framework:      framework,
			OriginalBytes:  origBytes,
			CompactedBytes: origBytes,
		}
	}

	return CompactedOutput{
		Text:           bounded,
		Compacted:      true,
		Framework:      framework,
		OriginalBytes:  origBytes,
		CompactedBytes: len(bounded),
		FoldedLines:    foldedLines,
		TrimmedBytes:   trimmedBytes,
	}
}

func normalizeCompactText(raw string) string {
	s := ansiEscapeRe.ReplaceAllString(raw, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

func detectCompactFramework(text string) string {
	if strings.Contains(text, "test result:") ||
		strings.Contains(text, "error[E") ||
		strings.Contains(text, "Running unittests") {
		return "cargo"
	}
	if strings.Contains(text, "=== test session starts ===") ||
		strings.Contains(text, "=== FAILURES ===") ||
		strings.Contains(text, "=== short test summary info ===") {
		return "pytest"
	}
	if strings.Contains(text, "--- PASS:") ||
		strings.Contains(text, "--- FAIL:") ||
		strings.Contains(text, "=== RUN   ") {
		return "go_test"
	}
	if strings.Contains(text, "error TS") {
		return "js_test"
	}

	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Compiling ") ||
			strings.HasPrefix(trimmed, "Checking ") ||
			strings.HasPrefix(trimmed, "Finished ") {
			return "cargo"
		}
		if strings.HasSuffix(trimmed, " PASSED") ||
			strings.HasSuffix(trimmed, " FAILED") ||
			strings.Contains(trimmed, " PASSED [") ||
			strings.Contains(trimmed, " FAILED [") {
			return "pytest"
		}
		if strings.HasPrefix(line, "ok  \t") || strings.HasPrefix(line, "FAIL\t") {
			return "go_test"
		}
		if strings.HasPrefix(trimmed, "PASS ") ||
			strings.HasPrefix(trimmed, "FAIL ") ||
			strings.HasPrefix(trimmed, "✓ ") ||
			strings.HasPrefix(trimmed, "√ ") ||
			strings.HasPrefix(trimmed, "Test Files ") {
			return "js_test"
		}
	}

	return "generic"
}

func isHighSignalLine(line string) bool {
	lower := strings.ToLower(strings.TrimSpace(line))
	if lower == "" {
		return false
	}
	signals := []string{
		"error[",
		"error:",
		"error ",
		"failed",
		"failures:",
		"panicked at",
		"test result:",
		"assertionerror",
		"traceback",
		"fail ",
		"fail\t",
		"--- fail:",
		"warning:",
		"=== failures",
		"=== errors",
		"=== short test summary",
	}
	for _, sig := range signals {
		if strings.Contains(lower, sig) {
			return true
		}
	}
	return false
}

func isFoldableNoiseLine(framework, line string) bool {
	if isHighSignalLine(line) {
		return false
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	switch framework {
	case "cargo":
		prefixes := []string{
			"Compiling ",
			"Checking ",
			"Downloading ",
			"Downloaded ",
			"Updating ",
			"Locking ",
			"Fresh ",
			"Blocking waiting for file lock",
		}
		for _, p := range prefixes {
			if strings.HasPrefix(trimmed, p) {
				return true
			}
		}
		if strings.HasPrefix(trimmed, "test ") &&
			(strings.HasSuffix(trimmed, " ... ok") || strings.HasSuffix(trimmed, " ... ignored")) {
			return true
		}
	case "pytest":
		if strings.HasSuffix(trimmed, " PASSED") ||
			strings.HasSuffix(trimmed, " SKIPPED") ||
			strings.HasSuffix(trimmed, " XFAIL") ||
			strings.Contains(trimmed, " PASSED [") ||
			strings.Contains(trimmed, " SKIPPED [") ||
			strings.Contains(trimmed, " XFAIL [") {
			return true
		}
	case "go_test":
		if strings.HasPrefix(trimmed, "=== RUN ") ||
			strings.HasPrefix(trimmed, "=== PAUSE ") ||
			strings.HasPrefix(trimmed, "=== CONT ") ||
			strings.HasPrefix(trimmed, "--- PASS:") ||
			strings.HasPrefix(trimmed, "--- SKIP:") ||
			strings.HasPrefix(line, "ok  \t") {
			return true
		}
	case "js_test":
		if strings.HasPrefix(trimmed, "✓ ") ||
			strings.HasPrefix(trimmed, "√ ") ||
			strings.HasPrefix(trimmed, "PASS ") {
			return true
		}
	}
	return false
}

func foldNoiseRuns(text, framework string) (string, int) {
	if framework == "generic" {
		return text, 0
	}
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	foldedTotal := 0

	var run []string
	flushRun := func() {
		if len(run) == 0 {
			return
		}
		if len(run) >= noiseFoldMinRun {
			firstPreview := strings.TrimSpace(run[0])
			if len(firstPreview) > 72 {
				firstPreview = truncateUTF8(firstPreview, 72) + "..."
			}
			out = append(out, fmt.Sprintf("[... %d passing/progress lines folded; first: %q]", len(run), firstPreview))
			foldedTotal += len(run)
		} else {
			out = append(out, run...)
		}
		run = run[:0]
	}

	for _, line := range lines {
		if isFoldableNoiseLine(framework, line) {
			run = append(run, line)
		} else {
			flushRun()
			out = append(out, line)
		}
	}
	flushRun()

	if foldedTotal == 0 {
		return text, 0
	}
	return strings.Join(out, "\n"), foldedTotal
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	idx := clampUTF8Floor(s, maxBytes)
	return s[:idx]
}

func clampUTF8Floor(s string, idx int) int {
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

func clampUTF8Ceil(s string, idx int) int {
	if idx <= 0 {
		return 0
	}
	if idx >= len(s) {
		return len(s)
	}
	for idx < len(s) && !utf8.RuneStart(s[idx]) {
		idx++
	}
	return idx
}

// adjustCutOutsideRedaction moves a byte cut index outside any `[REDACTED...]`
// placeholder so redaction tokens are never torn in half.
func adjustCutOutsideRedaction(s string, idx int, moveBackward bool) int {
	const prefix = "[REDACTED"
	searchStart := 0
	for {
		pos := strings.Index(s[searchStart:], prefix)
		if pos < 0 {
			return idx
		}
		start := searchStart + pos
		endRel := strings.IndexByte(s[start:], ']')
		if endRel < 0 {
			return idx
		}
		end := start + endRel + 1
		if idx > start && idx < end {
			if moveBackward {
				return start
			}
			return end
		}
		searchStart = end
		if start >= idx {
			return idx
		}
	}
}

func boundHeadTail(text string, maxBytes int) (string, int) {
	if len(text) <= maxBytes {
		return text, 0
	}

	// Reserve budget for the omission marker.
	const markerReserve = 80
	budget := maxBytes - markerReserve
	if budget < 64 {
		budget = 64
	}

	headBudget := (budget * 30) / 100
	tailBudget := budget - headBudget

	headCut := clampUTF8Floor(text, headBudget)
	if nl := strings.LastIndexByte(text[:headCut], '\n'); nl > headBudget/2 {
		headCut = nl
	}
	headCut = adjustCutOutsideRedaction(text, headCut, true)
	headCut = clampUTF8Floor(text, headCut)

	tailStart := clampUTF8Ceil(text, len(text)-tailBudget)
	if tailStart < headCut {
		tailStart = headCut
	}
	if nl := strings.IndexByte(text[tailStart:], '\n'); nl >= 0 && tailStart+nl+1 < len(text) && nl < tailBudget/2 {
		tailStart = tailStart + nl + 1
	}
	tailStart = adjustCutOutsideRedaction(text, tailStart, false)
	tailStart = clampUTF8Ceil(text, tailStart)
	if tailStart < headCut {
		tailStart = headCut
	}

	omitted := tailStart - headCut
	if omitted <= 0 {
		return text, 0
	}

	marker := fmt.Sprintf("\n[... %d bytes omitted by Switchyard MCP compactor ...]\n", omitted)
	head := strings.TrimRight(text[:headCut], "\n")
	tail := strings.TrimLeft(text[tailStart:], "\n")
	combined := head + marker + tail

	// Final safety clamp if marker pushed slightly over maxBytes.
	if len(combined) > maxBytes && len(tail) > 32 {
		excess := len(combined) - maxBytes
		if excess < len(tail)-16 {
			trimStart := clampUTF8Ceil(tail, excess)
			trimStart = adjustCutOutsideRedaction(tail, trimStart, false)
			trimStart = clampUTF8Ceil(tail, trimStart)
			if trimStart < len(tail) {
				omitted += trimStart
				marker = fmt.Sprintf("\n[... %d bytes omitted by Switchyard MCP compactor ...]\n", omitted)
				combined = head + marker + tail[trimStart:]
			}
		}
	}

	return combined, omitted
}

// compactMCPToolResult mutates an MCP tools/call result object in place,
// compacting any `content[].text` blocks where `type == "text"` and attaching
// compaction metrics under `_meta.switchyard_compaction` when reduction occurs.
func compactMCPToolResult(res interface{}, maxBytes int) mcpCompactSummary {
	var summary mcpCompactSummary
	obj, ok := res.(map[string]interface{})
	if !ok || obj == nil {
		return summary
	}
	contentRaw, ok := obj["content"].([]interface{})
	if !ok || len(contentRaw) == 0 {
		return summary
	}

	frameworksSeen := map[string]bool{}
	for _, itemRaw := range contentRaw {
		item, ok := itemRaw.(map[string]interface{})
		if !ok || item == nil {
			continue
		}
		if typ, _ := item["type"].(string); typ != "text" {
			continue
		}
		text, ok := item["text"].(string)
		if !ok || text == "" {
			continue
		}

		out := CompactToolOutput(text, maxBytes)
		if !out.Compacted {
			continue
		}

		item["text"] = out.Text
		summary.Compacted = true
		summary.BlocksCompacted++
		summary.OriginalBytes += out.OriginalBytes
		summary.CompactedBytes += out.CompactedBytes
		summary.FoldedLines += out.FoldedLines
		summary.TrimmedBytes += out.TrimmedBytes
		if out.Framework != "" {
			frameworksSeen[out.Framework] = true
			if summary.Framework == "" || (summary.Framework == "generic" && out.Framework != "generic") {
				summary.Framework = out.Framework
			}
		}
	}

	if !summary.Compacted {
		return summary
	}

	meta, ok := obj["_meta"].(map[string]interface{})
	if !ok || meta == nil {
		meta = map[string]interface{}{}
		obj["_meta"] = meta
	}
	meta["switchyard_compaction"] = map[string]interface{}{
		"compacted":        true,
		"framework":        summary.Framework,
		"blocks_compacted": summary.BlocksCompacted,
		"original_bytes":   summary.OriginalBytes,
		"compacted_bytes":  summary.CompactedBytes,
		"saved_bytes":      summary.SavedBytes(),
		"folded_lines":     summary.FoldedLines,
		"trimmed_bytes":    summary.TrimmedBytes,
	}

	return summary
}
