// Package redact provides a context-aware, protocol-safe secret redaction engine
// modeled after GemLatch's redact.rs.
//
// Redaction never changes the number of newlines in the input, so line numbers
// remain meaningful in diffs, logs, and source snippets, and every pass is
// idempotent (running Redact twice produces zero additional hits).
package redact

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

const (
	// PlaceholderPrefix is the common prefix of every redaction marker emitted
	// by this package.
	PlaceholderPrefix     = "[REDACTED"
	privateKeyPlaceholder = "[REDACTED:PRIVATE_KEY]"
	valuePlaceholder      = "[REDACTED]"
	literalPlaceholder    = "[REDACTED:LITERAL]"

	// Quoted literals shorter than this are never treated as embedded
	// credentials in source code (`token: "abc"` stays readable).
	sourceLiteralMinLen = 16

	// Shorter exact secrets are ignored so common words cannot be erased.
	exactSecretMinLen = 16
)

// TextKind selects the context-aware rule set applied to a piece of text.
type TextKind int

const (
	// TextKindSource applies high-confidence token rules, PEM redaction, and
	// long (>= 16 chars) quoted literals bound to secret-looking keys.
	TextKindSource TextKind = iota
	// TextKindConfig applies strict rules for `.env`, `*.ini`, `*.toml`,
	// `*.yaml`, `*.yml`, `*.properties`, `*.conf`, `.netrc`, `.git-credentials`:
	// any non-structural value bound to a secret-looking key is redacted.
	TextKindConfig
	// TextKindOutput applies source rules plus column-zero environment-dump
	// style `KEY=value` / `export KEY=value` lines.
	TextKindOutput
)

// String returns the canonical lowercase name of the TextKind.
func (k TextKind) String() string {
	switch k {
	case TextKindConfig:
		return "config"
	case TextKindOutput:
		return "output"
	default:
		return "source"
	}
}

// Config configures a Redactor instance.
type Config struct {
	Enabled       bool
	ExtraPatterns []string
}

// DefaultConfig returns the default enabled configuration.
func DefaultConfig() Config {
	return Config{Enabled: true}
}

type rule struct {
	regex       *regexp.Regexp
	replacement string
	keepValues  map[string]struct{}
}

var nonSecretValues = map[string]struct{}{
	"null":  {},
	"Null":  {},
	"NULL":  {},
	"None":  {},
	"nil":   {},
	"true":  {},
	"false": {},
	"True":  {},
	"False": {},
	"~":     {},
}

const (
	// Secret-looking identifier: `API_KEY`, `clientSecret`, `db-password`,
	// `AWS_SECRET_ACCESS_KEY`, `credentials`, etc.
	keyNamePattern = `(?:[A-Za-z_][A-Za-z0-9_\-]*)?(?:(?:api|access|secret|private|signing|encryption|master|client)[_\-]?key|secret|token|password|passwd|credentials?)`

	// A value never starts with structural YAML/TOML syntax, a variable
	// reference (`$`), or a comment marker.
	valueCharsPattern = `[^\s;{}\[\]&*|>!'"\x60$~]`
)

type ruleSet struct {
	high          []rule
	kvConfig      []rule
	kvLiteral     []rule
	kvEnv         []rule
	kvConfigSpace []rule
}

var (
	staticRulesOnce sync.Once
	staticRulesVal  *ruleSet

	pemBeginRe = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	pemEndRe   = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	markerRe   = regexp.MustCompile(`\[REDACTED(?::[^\]\r\n]+)?\]`)
)

func mustRule(pattern, replacement string, keep map[string]struct{}) rule {
	return rule{
		regex:       regexp.MustCompile(pattern),
		replacement: replacement,
		keepValues:  keep,
	}
}

func getStaticRules() *ruleSet {
	staticRulesOnce.Do(func() {
		makeLiteral := func(quote string) rule {
			pattern := fmt.Sprintf(
				`(?i)(\b%s"?[ \t]*(?::[^=\n"%s']*=[^=\n"%s']*|:=|=|:)[ \t]*)%s([^"\n%s]{%d,})%s`,
				keyNamePattern, quote, quote, quote, quote, sourceLiteralMinLen, quote,
			)
			repl := `${1}"[REDACTED]"`
			if quote == "'" {
				repl = `${1}'[REDACTED]'`
			}
			return mustRule(pattern, repl, nonSecretValues)
		}

		unquoted := fmt.Sprintf(`("[^"\n]+"|'[^'\n]+'|%s+)`, valueCharsPattern)

		staticRulesVal = &ruleSet{
			high: []rule{
				mustRule(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`, "[REDACTED:AWS_ACCESS_KEY_ID]", nil),
				mustRule(`\bgh[pousr]_[A-Za-z0-9]{36,251}\b`, "[REDACTED:GITHUB_TOKEN]", nil),
				mustRule(`\bgithub_pat_[A-Za-z0-9_]{82}`, "[REDACTED:GITHUB_TOKEN]", nil),
				mustRule(`\bsk-(?:ant-[A-Za-z0-9_\-]{0,32})?[A-Za-z0-9_\-]{20,}\b`, "[REDACTED:API_KEY]", nil),
				mustRule(`\b[sr]k_(?:live|test)_[A-Za-z0-9]{16,}\b`, "[REDACTED:STRIPE_KEY]", nil),
				mustRule(`\bAIza[0-9A-Za-z_\-]{35}\b`, "[REDACTED:GOOGLE_API_KEY]", nil),
				mustRule(`\bxox[abprs]-[A-Za-z0-9\-]{10,}\b`, "[REDACTED:SLACK_TOKEN]", nil),
				mustRule(`(?i)(\bauthorization["']?[ \t]*[:=][ \t]*["']?[ \t]*(?:bearer|basic)[ \t]+)[A-Za-z0-9._~+/=\-]{8,}`, "${1}[REDACTED:AUTH]", nil),
				mustRule(`(?i)\b([a-z][a-z0-9+.\-]+://)[^\s/:@"'{}<>\[\]\\|]+:[^\s/:@"'{}<>\[\]\\|]+@`, "${1}[REDACTED]:[REDACTED]@", nil),
			},
			kvConfig: []rule{
				mustRule(fmt.Sprintf(`(?i)(\b%s"?[ \t]*[:=][ \t]*)%s`, keyNamePattern, unquoted), "${1}[REDACTED]", nonSecretValues),
			},
			kvLiteral: []rule{
				makeLiteral(`"`),
				makeLiteral(`'`),
			},
			kvEnv: []rule{
				mustRule(
					fmt.Sprintf(`(?im)^(?:export[ \t]+)?(\b%s"?[ \t]*[:=][ \t]*)("[^"\n]+"|'[^'\n]+'|%s{4,})`, keyNamePattern, valueCharsPattern),
					"${1}[REDACTED]",
					nonSecretValues,
				),
			},
			kvConfigSpace: []rule{
				mustRule(fmt.Sprintf(`(?i)(\b%s"?[ \t]+)(%s{3,})`, keyNamePattern, valueCharsPattern), "${1}[REDACTED]", nonSecretValues),
			},
		}
	})
	return staticRulesVal
}

// Redactor scrubs secrets from text, diffs, and JSON payloads.
// Instances are immutable after construction and safe for concurrent use.
type Redactor struct {
	enabled bool
	extra   []rule
	exact   []string
}

// New constructs a Redactor from Config, compiling any extra case-insensitive
// regex patterns.
func New(cfg Config) (*Redactor, error) {
	extra := make([]rule, 0, len(cfg.ExtraPatterns))
	for i, pat := range cfg.ExtraPatterns {
		p := strings.TrimSpace(pat)
		if p == "" {
			continue
		}
		re, err := regexp.Compile("(?i)" + p)
		if err != nil {
			return nil, fmt.Errorf("invalid redaction extra_patterns[%d]: %w", i, err)
		}
		extra = append(extra, rule{
			regex:       re,
			replacement: valuePlaceholder,
		})
	}
	return &Redactor{
		enabled: cfg.Enabled,
		extra:   extra,
	}, nil
}

// Default returns an enabled Redactor with standard built-in rules.
func Default() *Redactor {
	return &Redactor{enabled: true}
}

// Disabled returns a Redactor that passes all text through unchanged unless
// exact secrets are added.
func Disabled() *Redactor {
	return &Redactor{enabled: false}
}

// Enabled reports whether pattern-based redaction is enabled.
func (r *Redactor) Enabled() bool {
	return r != nil && r.enabled
}

// WithEnabled returns a shallow copy with Enabled set to v.
func (r *Redactor) WithEnabled(v bool) *Redactor {
	if r == nil {
		return &Redactor{enabled: v}
	}
	cp := *r
	cp.enabled = v
	return &cp
}

// WithExactSecret returns a copy that erases secret verbatim wherever it
// appears. Secrets shorter than 16 bytes are ignored so common words cannot
// trigger false positives.
func (r *Redactor) WithExactSecret(secret string) *Redactor {
	s := strings.TrimSpace(secret)
	if len(s) < exactSecretMinLen {
		return r
	}
	if r == nil {
		return &Redactor{enabled: true, exact: []string{s}}
	}
	for _, existing := range r.exact {
		if existing == s {
			return r
		}
	}
	cp := *r
	cp.exact = make([]string, len(r.exact)+1)
	copy(cp.exact, r.exact)
	cp.exact[len(r.exact)] = s
	return &cp
}

// Redact returns the redacted version of text under the given TextKind.
func (r *Redactor) Redact(kind TextKind, text string) string {
	out, _ := r.RedactCounted(kind, text)
	return out
}

// RedactCounted returns the redacted text and the total number of secrets
// scrubbed.
func (r *Redactor) RedactCounted(kind TextKind, text string) (string, int) {
	if r == nil || text == "" || (!r.enabled && len(r.exact) == 0) {
		return text, 0
	}
	stage, hits := r.redactRules(kind, text)
	if !r.enabled {
		return stage, hits
	}
	out, pemHits := redactPEM(stage)
	return out, hits + pemHits
}

func (r *Redactor) redactRules(kind TextKind, text string) (string, int) {
	hits := 0
	stage := text

	for _, secret := range r.exact {
		if strings.Contains(stage, secret) {
			hits += strings.Count(stage, secret)
			stage = replacePreservingLines(stage, secret, literalPlaceholder)
		}
	}
	if !r.enabled {
		return stage, hits
	}

	rules := getStaticRules()
	for i := range r.extra {
		var n int
		stage, n = applyRule(&r.extra[i], stage)
		hits += n
	}
	for i := range rules.high {
		var n int
		stage, n = applyRule(&rules.high[i], stage)
		hits += n
	}

	switch kind {
	case TextKindConfig:
		for i := range rules.kvConfig {
			var n int
			stage, n = applyRule(&rules.kvConfig[i], stage)
			hits += n
		}
		for i := range rules.kvConfigSpace {
			var n int
			stage, n = applyRule(&rules.kvConfigSpace[i], stage)
			hits += n
		}
	case TextKindOutput:
		for i := range rules.kvLiteral {
			var n int
			stage, n = applyRule(&rules.kvLiteral[i], stage)
			hits += n
		}
		for i := range rules.kvEnv {
			var n int
			stage, n = applyRule(&rules.kvEnv[i], stage)
			hits += n
		}
	default: // TextKindSource
		for i := range rules.kvLiteral {
			var n int
			stage, n = applyRule(&rules.kvLiteral[i], stage)
			hits += n
		}
	}

	return stage, hits
}

// RedactValue recursively redacts all string leaves inside a decoded JSON
// structure (maps and slices) in place using the supplied TextKind, returning
// the updated value and total secrets scrubbed.
func (r *Redactor) RedactValue(kind TextKind, v interface{}) (interface{}, int) {
	if r == nil || (!r.enabled && len(r.exact) == 0) {
		return v, 0
	}
	switch val := v.(type) {
	case string:
		return r.RedactCounted(kind, val)
	case []interface{}:
		hits := 0
		for i, item := range val {
			nv, n := r.RedactValue(kind, item)
			val[i] = nv
			hits += n
		}
		return val, hits
	case map[string]interface{}:
		hits := 0
		for k, item := range val {
			nv, n := r.RedactValue(kind, item)
			val[k] = nv
			hits += n
		}
		return val, hits
	default:
		return v, 0
	}
}

// RedactDiff redacts a unified diff, switching automatically between
// TextKindConfig and TextKindSource based on `--- a/` and `+++ b/` headers.
func (r *Redactor) RedactDiff(diff string) (string, int) {
	if r == nil || !r.enabled || diff == "" {
		return r.RedactCounted(TextKindSource, diff)
	}
	kind := TextKindSource
	var b strings.Builder
	b.Grow(len(diff) + 64)
	hits := 0

	for _, line := range splitInclusiveNewline(diff) {
		body, term := stripTrailingNewline(line)
		for _, marker := range []string{"+++ b/", "--- a/"} {
			if strings.HasPrefix(body, marker) {
				p := strings.TrimSuffix(strings.TrimPrefix(body, marker), `"`)
				if p != "/dev/null" {
					kind = TextKindForPath(p)
				}
			}
		}
		redacted, n := r.redactRules(kind, body)
		hits += n
		b.WriteString(redacted)
		b.WriteString(term)
	}
	out, pemHits := redactPEM(b.String())
	return out, hits + pemHits
}

// TextKindForPath infers TextKindConfig for configuration/credential filenames
// and TextKindSource for all other files.
func TextKindForPath(path string) TextKind {
	if isConfigPath(path) {
		return TextKindConfig
	}
	return TextKindSource
}

// TextKindForCommand infers TextKindConfig for env-dump commands or commands
// referencing a config file, and TextKindOutput otherwise.
func TextKindForCommand(command string) TextKind {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return TextKindOutput
	}
	trimToken := func(tok string) string {
		return strings.Trim(tok, "\"'`${}()")
	}
	first := trimToken(fields[0])
	base := first
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	switch strings.ToLower(base) {
	case "env", "printenv", "set", "export":
		return TextKindConfig
	}
	for _, f := range fields {
		if isConfigPath(trimToken(f)) {
			return TextKindConfig
		}
	}
	return TextKindOutput
}

func isConfigPath(path string) bool {
	clean := strings.TrimSpace(path)
	if clean == "" {
		return false
	}
	// Handle both POSIX and Windows separators.
	base := clean
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	lower := strings.ToLower(base)
	if strings.HasPrefix(lower, ".env") || lower == ".netrc" || lower == ".git-credentials" {
		return true
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(lower), "."))
	switch ext {
	case "ini", "toml", "yaml", "yml", "properties", "conf", "cfg", "env":
		return true
	}
	return false
}

// IntroducesPlaceholder reports whether newStr contains any `[REDACTED...]`
// placeholder that was not already present (with equal or greater multiplicity)
// in oldStr. Useful for preventing models from echoing redacted tokens back
// into edits or tool arguments.
func IntroducesPlaceholder(oldStr, newStr string) bool {
	existing := map[string]int{}
	for _, m := range markerRe.FindAllString(oldStr, -1) {
		existing[m]++
	}
	for _, m := range markerRe.FindAllString(newStr, -1) {
		if existing[m] <= 0 {
			return true
		}
		existing[m]--
	}
	return false
}

func applyRule(r *rule, text string) (string, int) {
	matches := r.regex.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text, 0
	}

	var b strings.Builder
	b.Grow(len(text))
	lastEnd := 0
	hits := 0

	for _, m := range matches {
		wholeStart, wholeEnd := m[0], m[1]
		b.WriteString(text[lastEnd:wholeStart])

		// Check capture group 2 against keepValues (structural non-secrets).
		if len(r.keepValues) > 0 && len(m) >= 6 && m[4] >= 0 && m[5] >= 0 {
			val := text[m[4]:m[5]]
			if _, keep := r.keepValues[val]; keep {
				b.WriteString(text[wholeStart:wholeEnd])
				lastEnd = wholeEnd
				continue
			}
		}

		hits++
		expanded := string(r.regex.ExpandString(nil, r.replacement, text, m))
		origNewlines := strings.Count(text[wholeStart:wholeEnd], "\n")
		keptNewlines := strings.Count(expanded, "\n")
		b.WriteString(expanded)
		if origNewlines > keptNewlines {
			b.WriteString(strings.Repeat("\n", origNewlines-keptNewlines))
		}
		lastEnd = wholeEnd
	}
	b.WriteString(text[lastEnd:])
	if hits == 0 {
		return text, 0
	}
	return b.String(), hits
}

func replacePreservingLines(text, needle, marker string) string {
	extraLines := strings.Count(needle, "\n")
	if extraLines == 0 {
		return strings.ReplaceAll(text, needle, marker)
	}
	return strings.ReplaceAll(text, needle, marker+strings.Repeat("\n", extraLines))
}

// pemBlockState tracks multi-line PEM private key redaction state.
type pemBlockState int

const (
	pemOutside pemBlockState = iota
	pemInsideUncounted
	pemInsideCounted
)

// redactPEM scrubs multi-line, single-line (JSON-escaped), truncated, and
// headless PEM private key bodies while preserving exact newline counts.
func redactPEM(text string) (string, int) {
	if !strings.Contains(text, "PRIVATE KEY-----") {
		return text, 0
	}

	var b strings.Builder
	b.Grow(len(text) + 32)
	hits := 0

	// Headless tail: no BEGIN marker, has END marker, first non-empty line looks
	// like base64 key body.
	state := pemOutside
	if !pemBeginRe.MatchString(text) && pemEndRe.MatchString(text) {
		for _, line := range strings.Split(text, "\n") {
			if strings.TrimSpace(line) != "" {
				if looksLikeKeyBody(line) {
					state = pemInsideUncounted
				}
				break
			}
		}
	}

	for _, line := range splitInclusiveNewline(text) {
		body, term := stripTrailingNewline(line)
		b.WriteString(redactPEMLine(body, &state, &hits))
		b.WriteString(term)
	}
	return b.String(), hits
}

func redactPEMLine(body string, state *pemBlockState, hits *int) string {
	if *state != pemOutside {
		if loc := pemEndRe.FindStringIndex(body); loc != nil {
			head := strings.TrimSpace(body[:loc[0]])
			alreadyCounted := *state == pemInsideCounted
			*state = pemOutside
			if head == "" || head == privateKeyPlaceholder {
				return body
			}
			if !alreadyCounted {
				*hits++
			}
			return privateKeyPlaceholder + body[loc[0]:]
		}
		trimmed := strings.TrimSpace(body)
		if trimmed == "" || trimmed == privateKeyPlaceholder {
			return body
		}
		alreadyCounted := *state == pemInsideCounted
		*state = pemInsideCounted
		if !alreadyCounted {
			*hits++
		}
		return privateKeyPlaceholder
	}

	if loc := pemBeginRe.FindStringIndex(body); loc != nil {
		head := body[:loc[1]]
		rest := body[loc[1]:]
		if endLoc := pemEndRe.FindStringIndex(rest); endLoc != nil {
			inner := strings.TrimSpace(rest[:endLoc[0]])
			if inner == "" || inner == privateKeyPlaceholder {
				return body
			}
			*hits++
			return head + privateKeyPlaceholder + rest[endLoc[0]:]
		}
		trimmedRest := strings.TrimRight(rest, " \t\r\"';\\")
		if trimmedRest == "" {
			*state = pemInsideUncounted
			return body
		}
		if looksLikeKeyMaterial(rest) {
			trimmed := strings.TrimRight(rest, " \t\r")
			secretEnd := len(strings.TrimRight(trimmed, `"'}\],;)`))
			*hits++
			return head + privateKeyPlaceholder + trimmed[secretEnd:]
		}
		return body
	}

	return body
}

func looksLikeKeyBody(line string) bool {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < 32 {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if !isBase64Byte(c) {
			return false
		}
	}
	return true
}

func looksLikeKeyMaterial(text string) bool {
	compact := strings.ReplaceAll(strings.ReplaceAll(text, `\n`, ""), `\r`, "")
	var b strings.Builder
	b.Grow(len(compact))
	for i := 0; i < len(compact); i++ {
		c := compact[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '"' || c == '\'' || c == '\\' {
			continue
		}
		b.WriteByte(c)
	}
	s := strings.TrimRight(b.String(), `}],;)`)
	if len(s) < sourceLiteralMinLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isBase64Byte(s[i]) {
			return false
		}
	}
	return true
}

func isBase64Byte(c byte) bool {
	return (c >= 'A' && c <= 'Z') ||
		(c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') ||
		c == '+' || c == '/' || c == '='
}

func splitInclusiveNewline(s string) []string {
	if s == "" {
		return nil
	}
	var parts []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			parts = append(parts, s[start:i+1])
			start = i + 1
		}
	}
	if start < len(s) {
		parts = append(parts, s[start:])
	}
	return parts
}

func stripTrailingNewline(line string) (string, string) {
	if strings.HasSuffix(line, "\n") {
		return line[:len(line)-1], "\n"
	}
	return line, ""
}
