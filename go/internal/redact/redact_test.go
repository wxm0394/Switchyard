package redact

import (
	"strings"
	"testing"
)

func TestPEM_MultilineUnterminatedSingleLineAndHeadless(t *testing.T) {
	r := Default()

	// 1. Full multi-line PEM with stable line count and idempotency.
	multiline := "intro\n-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA0Z3VS5JJcds3xmn2KQ\nsecond\n-----END RSA PRIVATE KEY-----\nafter\n"
	out, hits := r.RedactCounted(TextKindSource, multiline)
	if hits != 1 {
		t.Fatalf("expected 1 hit for multiline PEM, got %d", hits)
	}
	want := "intro\n-----BEGIN RSA PRIVATE KEY-----\n[REDACTED:PRIVATE_KEY]\n[REDACTED:PRIVATE_KEY]\n-----END RSA PRIVATE KEY-----\nafter\n"
	if out != want {
		t.Fatalf("multiline PEM mismatch:\ngot:\n%s\nwant:\n%s", out, want)
	}
	if strings.Count(out, "\n") != strings.Count(multiline, "\n") {
		t.Fatalf("newline count changed: got %d want %d", strings.Count(out, "\n"), strings.Count(multiline, "\n"))
	}
	// Idempotent second pass.
	out2, hits2 := r.RedactCounted(TextKindSource, out)
	if hits2 != 0 || out2 != out {
		t.Fatalf("second pass not idempotent: hits=%d out=%q", hits2, out2)
	}

	// 2. Unterminated PEM redacts through end of text.
	unterm := "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC\nK8R9QkqY\n"
	outU, hitsU := r.RedactCounted(TextKindSource, unterm)
	if hitsU != 1 || outU != "-----BEGIN PRIVATE KEY-----\n[REDACTED:PRIVATE_KEY]\n[REDACTED:PRIVATE_KEY]\n" {
		t.Fatalf("unterminated PEM mismatch: hits=%d out=%q", hitsU, outU)
	}

	// 3. Single-line JSON-escaped PEM keeps both markers.
	single := `key = "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC\n-----END PRIVATE KEY-----"`
	outS, hitsS := r.RedactCounted(TextKindSource, single)
	if hitsS != 1 || !strings.Contains(outS, "-----BEGIN PRIVATE KEY-----[REDACTED:PRIVATE_KEY]-----END PRIVATE KEY-----") {
		t.Fatalf("single-line PEM mismatch: hits=%d out=%q", hitsS, outS)
	}

	// 4. Truncated single-line PEM preserves closing punctuation.
	trunc := `{"k":"-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC"}`
	outT, hitsT := r.RedactCounted(TextKindSource, trunc)
	if hitsT != 1 || outT != `{"k":"-----BEGIN PRIVATE KEY-----[REDACTED:PRIVATE_KEY]"}` {
		t.Fatalf("truncated PEM mismatch: hits=%d out=%q", hitsT, outT)
	}

	// 5. Headless PEM tail (streamed output whose BEGIN was cut off).
	headless := "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC\n-----END RSA PRIVATE KEY-----\n"
	outH, hitsH := r.RedactCounted(TextKindSource, headless)
	if hitsH != 1 || outH != "[REDACTED:PRIVATE_KEY]\n-----END RSA PRIVATE KEY-----\n" {
		t.Fatalf("headless PEM mismatch: hits=%d out=%q", hitsH, outH)
	}

	// 6. Prose merely mentioning marker is not redacted.
	prose := "Check that the file starts with -----BEGIN PRIVATE KEY----- before parsing."
	outP, hitsP := r.RedactCounted(TextKindSource, prose)
	if hitsP != 0 || outP != prose {
		t.Fatalf("prose mentioning PEM should not be redacted: hits=%d out=%q", hitsP, outP)
	}
}

func TestHighConfidencePlatformTokens(t *testing.T) {
	r := Default()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"aws", "key=AKIAIOSFODNN7EXAMPLE", "key=[REDACTED:AWS_ACCESS_KEY_ID]"},
		{"github_classic", "ghp_1234567890abcdefghijklmnopqrstuvwxyzABCD", "[REDACTED:GITHUB_TOKEN]"},
		{"github_pat", "github_pat_" + strings.Repeat("a", 82), "[REDACTED:GITHUB_TOKEN]"},
		{"openai", "sk-proj-1234567890abcdefghij1234567890", "[REDACTED:API_KEY]"},
		{"anthropic", "sk-ant-api03-1234567890abcdefghij123456", "[REDACTED:API_KEY]"},
		{"stripe", "sk_live_51H8example1234567890", "[REDACTED:STRIPE_KEY]"},
		{"google", "AIza" + strings.Repeat("B", 35), "[REDACTED:GOOGLE_API_KEY]"},
		{"slack", "xoxb-1234567890-abcdefghij", "[REDACTED:SLACK_TOKEN]"},
		{"auth_header", "Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig", "Authorization: Bearer [REDACTED:AUTH]"},
		{"url_creds", "postgres://admin:s3cr3tPass@db.internal:5432/prod", "postgres://[REDACTED]:[REDACTED]@db.internal:5432/prod"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, hits := r.RedactCounted(TextKindSource, tc.in)
			if hits == 0 || got != tc.want {
				t.Fatalf("got (%q, %d), want (%q, >=1)", got, hits, tc.want)
			}
		})
	}
}

func TestContextAwareTextKinds(t *testing.T) {
	r := Default()

	// Short literal in source code stays readable; strict config redacts it.
	short := `token = "abc123"`
	if out, hits := r.RedactCounted(TextKindSource, short); hits != 0 || out != short {
		t.Fatalf("short source literal should not be redacted: (%q, %d)", out, hits)
	}
	if out, hits := r.RedactCounted(TextKindConfig, short); hits != 1 || out != `token = [REDACTED]` {
		t.Fatalf("config should redact short literal: (%q, %d)", out, hits)
	}

	// Long literal (>= 16 chars) in source code IS redacted.
	longLit := `client_secret = "0123456789abcdef_secret"`
	if out, hits := r.RedactCounted(TextKindSource, longLit); hits != 1 || out != `client_secret = "[REDACTED]"` {
		t.Fatalf("long source literal should be redacted: (%q, %d)", out, hits)
	}

	// Structural YAML/TOML literals are preserved even in Config mode.
	structural := "api_key: null\npassword: false\nsecret: ~\ntoken: None\n"
	if out, hits := r.RedactCounted(TextKindConfig, structural); hits != 0 || out != structural {
		t.Fatalf("structural non-secrets should stay readable: (%q, %d)", out, hits)
	}

	// Space-separated (.netrc) only redacted in Config.
	netrc := "machine api.example.com login alice password hunter2"
	if out, hits := r.RedactCounted(TextKindConfig, netrc); hits != 1 || out != "machine api.example.com login alice password [REDACTED]" {
		t.Fatalf("config space-separated secret failed: (%q, %d)", out, hits)
	}
	if _, hits := r.RedactCounted(TextKindSource, netrc); hits != 0 {
		t.Fatalf("source mode should not redact space-separated words")
	}

	// Output mode redacts column-zero env dumps.
	envOut := "PATH=/usr/bin\nexport DB_PASSWORD=supersecret\nAPI_TOKEN=abcd9876\n"
	outE, hitsE := r.RedactCounted(TextKindOutput, envOut)
	if hitsE != 2 || !strings.Contains(outE, "DB_PASSWORD=[REDACTED]") || !strings.Contains(outE, "API_TOKEN=[REDACTED]") || !strings.Contains(outE, "PATH=/usr/bin") {
		t.Fatalf("output env redaction mismatch: (%q, %d)", outE, hitsE)
	}
}

func TestExactSecretDiffValueAndPlaceholderGuard(t *testing.T) {
	r := Default().WithExactSecret("sk-portal-my-real-token-9999").WithExactSecret("short")

	// Exact secret erased; short secret ignored.
	out, hits := r.RedactCounted(TextKindSource, "using sk-portal-my-real-token-9999 and short")
	if hits != 1 || out != "using [REDACTED:LITERAL] and short" {
		t.Fatalf("exact secret mismatch: (%q, %d)", out, hits)
	}

	// Unified diff switches between Config (.env) and Source (main.go).
	diff := strings.Join([]string{
		"--- a/.env",
		"+++ b/.env",
		"+DB_PASSWORD=tiny",
		"--- a/main.go",
		"+++ b/main.go",
		`+token := "tiny"`,
	}, "\n")
	diffOut, diffHits := r.RedactDiff(diff)
	if diffHits != 1 {
		t.Fatalf("expected 1 hit in diff (.env only), got %d:\n%s", diffHits, diffOut)
	}
	if !strings.Contains(diffOut, "+DB_PASSWORD=[REDACTED]") || !strings.Contains(diffOut, `+token := "tiny"`) {
		t.Fatalf("unexpected diff redaction:\n%s", diffOut)
	}

	// Recursive JSON value redaction.
	payload := map[string]interface{}{
		"nested": []interface{}{
			map[string]interface{}{"msg": "key is AKIAIOSFODNN7EXAMPLE"},
		},
	}
	_, valHits := r.RedactValue(TextKindSource, payload)
	if valHits != 1 {
		t.Fatalf("expected 1 hit in JSON value, got %d", valHits)
	}

	// Path & command inference.
	if TextKindForPath("/app/.env.production") != TextKindConfig {
		t.Fatalf("expected Config for .env.production")
	}
	if TextKindForPath("go/internal/gateway/mcp.go") != TextKindSource {
		t.Fatalf("expected Source for mcp.go")
	}
	if TextKindForCommand("printenv") != TextKindConfig || TextKindForCommand("cat config.yaml") != TextKindConfig {
		t.Fatalf("expected Config for printenv and cat config.yaml")
	}
	if TextKindForCommand("go test ./...") != TextKindOutput {
		t.Fatalf("expected Output for go test")
	}

	// Placeholder echo guard.
	if !IntroducesPlaceholder("password = \"real\"", "password = \"[REDACTED]\"") {
		t.Fatalf("expected IntroducesPlaceholder=true when new marker added")
	}
	if IntroducesPlaceholder("password = \"[REDACTED]\"", "password = \"[REDACTED]\"") {
		t.Fatalf("expected IntroducesPlaceholder=false when marker already existed")
	}

	// Custom extra pattern.
	custom, err := New(Config{Enabled: true, ExtraPatterns: []string{`CORP_SECRET_[0-9]{4}`}})
	if err != nil {
		t.Fatalf("New custom redactor: %v", err)
	}
	cOut, cHits := custom.RedactCounted(TextKindSource, "val=corp_secret_1234")
	if cHits != 1 || cOut != "val=[REDACTED]" {
		t.Fatalf("custom extra pattern failed: (%q, %d)", cOut, cHits)
	}
}
