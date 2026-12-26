package gateway

import "testing"

func TestClassifyOfferInference(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		apiFormat  string
		wantOK     bool
		wantClass  string
		wantState  string
	}{
		{"verified", 200, `{"model":"m1","choices":[{"message":{"content":"OK"}}]}`, "openai_chat", true, "verified", "active"},
		{"empty", 200, `{"choices":[{"message":{"content":""}}]}`, "openai_chat", false, "empty_reply", "degraded"},
		{"toolcall", 200, `{"choices":[{"message":{"content":"","tool_calls":[{"id":"1"}]}}]}`, "openai_chat", true, "verified", "active"},
		{"withdrawn404", 404, `{"error":{"message":"model not found"}}`, "openai_chat", false, "model_withdrawn", "provider_withdrawn"},
		{"gone410", 410, `gone`, "openai_chat", false, "model_gone", "dead"},
		{"quota402", 402, `{"error":"insufficient_quota"}`, "openai_chat", false, "quota_exhausted", "exhausted"},
		{"rate429", 429, `rate limit`, "openai_chat", false, "rate_limited", "degraded"},
		{"creds401", 401, `unauthorized`, "openai_chat", false, "credentials_rejected", ""},
		{"tools400", 400, `{"error":{"message":"requires a non-empty 'tools' array"}}`, "openai_chat", false, "upstream_error", "degraded"},
		{"gemini", 200, `{"candidates":[{"content":{"parts":[{"text":"OK"}]}}]}`, "gemini_native", true, "verified", "active"},
	}
	for _, tc := range cases {
		ok, _, state, class, _ := classifyOfferInference(tc.status, tc.body, "m1", tc.apiFormat)
		if ok != tc.wantOK || class != tc.wantClass || state != tc.wantState {
			t.Errorf("%s: got ok=%v class=%s state=%s, want ok=%v class=%s state=%s",
				tc.name, ok, class, state, tc.wantOK, tc.wantClass, tc.wantState)
		}
	}
}
