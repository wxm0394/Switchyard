package gateway

import (
	"math"
	"testing"
)

func TestLookupModelPriceFreeSuffix(t *testing.T) {
	// Kilo serves Ultra under the :free id; it must price at the base
	// model's LiteLLM rate (66M+ tokens/week ride on this one mapping).
	p, ok := LookupModelPrice("nvidia/nemotron-3-ultra-550b-a55b:free")
	if !ok {
		t.Fatalf("expected ok=true for Ultra :free variant")
	}
	if p.InputCostPerToken != 0.0000006 || p.OutputCostPerToken != 0.0000024 {
		t.Fatalf("expected Ultra base prices (6e-07/2.4e-06), got %v/%v",
			p.InputCostPerToken, p.OutputCostPerToken)
	}
	if p.Estimated {
		t.Fatalf("expected Estimated=false for an exact base-model price")
	}
	// Base id itself is unchanged.
	base, ok := LookupModelPrice("nvidia/nemotron-3-ultra-550b-a55b")
	if !ok || base != p {
		t.Fatalf("base Ultra lookup changed: ok=%v base=%+v free=%+v", ok, base, p)
	}
}

func TestLookupModelPriceAliases(t *testing.T) {
	cases := []struct {
		modelID   string
		wantIn    float64
		wantOut   float64
		estimated bool
	}{
		{"mistralai/codestral-2508", 0.0000003, 0.0000009, false},
		{"glm-4.7", 0.0000006, 0.0000022, false},
		{"moonshotai/Kimi-K3.1-Pro", 0.000002, 0.00001, false},
		// 14B has no LiteLLM listing: nearest hosted Qwen coder (Hyperbolic 32B), estimated.
		{"qwen2.5-coder-14b", 0.00000012, 0.0000003, true},
	}
	for _, tc := range cases {
		p, ok := LookupModelPrice(tc.modelID)
		if !ok {
			t.Fatalf("expected ok=true for %s", tc.modelID)
		}
		if p.InputCostPerToken != tc.wantIn || p.OutputCostPerToken != tc.wantOut {
			t.Fatalf("%s: expected %v/%v, got %v/%v",
				tc.modelID, tc.wantIn, tc.wantOut, p.InputCostPerToken, p.OutputCostPerToken)
		}
		if p.Estimated != tc.estimated {
			t.Fatalf("%s: expected Estimated=%v, got %v", tc.modelID, tc.estimated, p.Estimated)
		}
	}
}

func TestLookupModelPriceStillUnknown(t *testing.T) {
	// No LiteLLM listing exists for these at any key: they must stay
	// price-unknown (NULL), never priced on a guess.
	for _, id := range []string{
		"poolside/laguna-xs-2.1:free",
		"poolside/laguna-xs-2.1",
		"cohere/north-mini-code:free",
		"Qwen/Qwen3.5-397B-A17B",
		"Qwen/Qwen3.8-27B",
		"Qwen/Qwen3.8-Flash-Next",
		"TEMP-probe-1794447805",
		"kilo-auto/free",
		"",
	} {
		if _, ok := LookupModelPrice(id); ok {
			t.Fatalf("expected ok=false for %q", id)
		}
	}
}

func TestCostForFreeSuffixAndAlias(t *testing.T) {
	// Ultra :free, 1M in + 500K out: 1.0*0.6 + 0.5*2.4 = $1.80
	cost, ok := CostFor("nvidia/nemotron-3-ultra-550b-a55b:free", 1_000_000, 500_000)
	if !ok {
		t.Fatalf("expected ok=true for Ultra :free")
	}
	if math.Abs(cost-1.80) > 0.001 {
		t.Fatalf("expected cost ~1.80, got %.6f", cost)
	}
	// Qwen 14B estimate, 1M in + 500K out: 0.12 + 0.15 = $0.27
	cost, ok = CostFor("qwen2.5-coder-14b", 1_000_000, 500_000)
	if !ok {
		t.Fatalf("expected ok=true for qwen2.5-coder-14b")
	}
	if math.Abs(cost-0.27) > 0.001 {
		t.Fatalf("expected cost ~0.27, got %.6f", cost)
	}
}

func TestLookupModelPriceGPT6Luna(t *testing.T) {
	// Coarena's only free model; LiteLLM lists the bare id exactly
	// (gpt-6-luna: 1e-07 in / 5e-07 out), so this is an exact price,
	// not an estimate. It must price so Luna traffic shows in /cost/.
	p, ok := LookupModelPrice("gpt-6-luna")
	if !ok {
		t.Fatalf("expected ok=true for gpt-6-luna")
	}
	if p.InputCostPerToken != 0.0000001 || p.OutputCostPerToken != 0.0000005 {
		t.Fatalf("expected Luna prices (1e-07/5e-07), got %v/%v",
			p.InputCostPerToken, p.OutputCostPerToken)
	}
	if p.Estimated {
		t.Fatalf("expected Estimated=false for an exact LiteLLM listing")
	}
	// 1M in + 500K out: 0.10 + 0.25 = $0.35
	cost, ok := CostFor("gpt-6-luna", 1_000_000, 500_000)
	if !ok {
		t.Fatalf("expected ok=true for gpt-6-luna cost")
	}
	if math.Abs(cost-0.35) > 0.001 {
		t.Fatalf("expected cost ~0.35, got %.6f", cost)
	}
}

func TestLookupModelPriceXing(t *testing.T) {
	// Tianyi Xing4.1-Preview: no LiteLLM listing, priced at the
	// Alibaba Cloud Model Studio Beijing market rate (CNY 1.50/M in /
	// CNY 6.00/M out, 1 USD = 6.6655 CNY on 2026-12-06) => $0.225/M
	// in / $0.90/M out. Estimated=true (non-LiteLLM source). The
	// user's 10B-token pack is free, so FreeRoute=true, but the price
	// is the market rate, never $0: the cost panel prices every token
	// at market, free or not.
	p, ok := LookupModelPrice("Xing4.1-Preview")
	if !ok {
		t.Fatalf("expected ok=true for Xing4.1-Preview")
	}
	if p.InputCostPerToken != 0.000000225 || p.OutputCostPerToken != 0.0000009 {
		t.Fatalf("expected Xing prices (2.25e-07/9e-07), got %v/%v",
			p.InputCostPerToken, p.OutputCostPerToken)
	}
	if !p.Estimated {
		t.Fatalf("expected Estimated=true for a non-LiteLLM price source")
	}
	if !p.FreeRoute {
		t.Fatalf("expected FreeRoute=true for the free 10B-token pack")
	}
	// 1M in + 500K out: 0.225 + 0.45 = $0.675
	cost, ok := CostFor("Xing4.1-Preview", 1_000_000, 500_000)
	if !ok {
		t.Fatalf("expected ok=true for Xing4.1-Preview cost")
	}
	if math.Abs(cost-0.675) > 0.001 {
		t.Fatalf("expected cost ~0.675, got %.6f", cost)
	}
}

func TestLookupModelPriceFlint(t *testing.T) {
	// Recursive Flint 1.1: no LiteLLM listing for the :free variant,
	// priced at the PayPerQ market rate for the paid model
	// (recursive/flint-v1.1 API: $0.3165/M in / $1.055/M out,
	// checked 2026-12-07) => $0.3165/M in / $1.055/M out.
	// Estimated=true (non-LiteLLM source). The :free route costs $0
	// in practice, so FreeRoute=true, but the price is the market
	// rate, never $0: the cost panel prices every token at market,
	// free or not.
	p, ok := LookupModelPrice("recursive/flint-v1.1:free")
	if !ok {
		t.Fatalf("expected ok=true for recursive/flint-v1.1:free")
	}
	if p.InputCostPerToken != 0.0000003165 || p.OutputCostPerToken != 0.000001055 {
		t.Fatalf("expected Flint prices (3.165e-07/1.055e-06), got %v/%v",
			p.InputCostPerToken, p.OutputCostPerToken)
	}
	if !p.Estimated {
		t.Fatalf("expected Estimated=true for a non-LiteLLM price source")
	}
	if !p.FreeRoute {
		t.Fatalf("expected FreeRoute=true for the free Kilo route")
	}
	// 1M in + 500K out: 0.3165 + 0.5275 = $0.844
	cost, ok := CostFor("recursive/flint-v1.1:free", 1_000_000, 500_000)
	if !ok {
		t.Fatalf("expected ok=true for recursive/flint-v1.1:free cost")
	}
	if math.Abs(cost-0.844) > 0.001 {
		t.Fatalf("expected cost ~0.844, got %.6f", cost)
	}
}

func TestLookupModelPriceQwen4Max(t *testing.T) {
	// Alibaba Qwen4-Max: no LiteLLM listing yet, priced at the
	// Alibaba Cloud Model Studio official rate ($1.50/M in /
	// $4.50/M out, checked 2026-12-07) => $1.50/M in / $4.50/M
	// out. Estimated=true (non-LiteLLM source). This is a paid
	// route (user's $105 you.com credit, 60 days), so
	// FreeRoute=false: the panel cost is the actual spend.
	p, ok := LookupModelPrice("qwen4-max")
	if !ok {
		t.Fatalf("expected ok=true for qwen4-max")
	}
	if p.InputCostPerToken != 0.0000015 || p.OutputCostPerToken != 0.0000045 {
		t.Fatalf("expected Qwen4-Max prices (1.5e-06/4.5e-06), got %v/%v",
			p.InputCostPerToken, p.OutputCostPerToken)
	}
	if !p.Estimated {
		t.Fatalf("expected Estimated=true for a non-LiteLLM price source")
	}
	if p.FreeRoute {
		t.Fatalf("expected FreeRoute=false for the paid you.com route")
	}
	// 1M in + 500K out: 1.50 + 2.25 = $3.75
	cost, ok := CostFor("qwen4-max", 1_000_000, 500_000)
	if !ok {
		t.Fatalf("expected ok=true for qwen4-max cost")
	}
	if math.Abs(cost-3.75) > 0.001 {
		t.Fatalf("expected cost ~3.75, got %.6f", cost)
	}
}

func TestLookupModelPriceNumes(t *testing.T) {
	// Numes $0 models (2026-11-16): 5 priced exactly from the live LiteLLM
	// file, 4 third-party fine-tunes priced at their base model's rate as
	// an estimate. All 9 must resolve so Numes traffic shows in /cost/.
	exact := map[string][2]float64{
		"deepseek/deepseek-v4.1-flash": {0.0000003, 0.0000012},
		"z-ai/glm-5.3":                 {0.0000014, 0.0000044},
		"z-ai/glm-5.3-flash":           {0.00000015, 0.0000005},
		"moonshotai/kimi-k3.1-pro":     {0.000002, 0.00001},
		"nvidia/nemotron-3-ultra":      {0.0000006, 0.0000024},
	}
	for id, want := range exact {
		p, ok := LookupModelPrice(id)
		if !ok {
			t.Fatalf("expected ok=true for %s", id)
		}
		if p.InputCostPerToken != want[0] || p.OutputCostPerToken != want[1] {
			t.Fatalf("expected %s prices (%v/%v), got %v/%v", id, want[0], want[1], p.InputCostPerToken, p.OutputCostPerToken)
		}
		if p.Estimated {
			t.Fatalf("expected Estimated=false for %s (exact price)", id)
		}
	}
	estimated := map[string][2]float64{
		"dealignai/deepseek-v4.1-flash-uncensored-fp8": {0.0000003, 0.0000012},
		"dealignai/glm-5.3-flash-uncensored-fp8":       {0.00000015, 0.0000005},
		"dealignai/glm-5.3-uncensored-fp8":             {0.0000014, 0.0000044},
		"uniboshi/kimi-k3-abliterated-v1":              {0.000003, 0.000015},
	}
	for id, want := range estimated {
		p, ok := LookupModelPrice(id)
		if !ok {
			t.Fatalf("expected ok=true for %s", id)
		}
		if p.InputCostPerToken != want[0] || p.OutputCostPerToken != want[1] {
			t.Fatalf("expected %s prices (%v/%v), got %v/%v", id, want[0], want[1], p.InputCostPerToken, p.OutputCostPerToken)
		}
		if !p.Estimated {
			t.Fatalf("expected Estimated=true for %s (base-model estimate)", id)
		}
	}
	// Spot-check CostFor: glm-5.3-flash 1M in + 500K out = 0.15 + 0.25 = $0.40
	cost, ok := CostFor("z-ai/glm-5.3-flash", 1_000_000, 500_000)
	if !ok {
		t.Fatalf("expected ok=true for z-ai/glm-5.3-flash cost")
	}
	if math.Abs(cost-0.40) > 0.001 {
		t.Fatalf("expected cost ~0.40, got %.6f", cost)
	}
}

func TestLookupModelPrice100milionseek(t *testing.T) {
	// 100milionseek serves DeepSeek V4.1 Flash under the bare id
	// (no deepseek/ prefix, hyphenated -free suffix). LiteLLM lists
	// it as deepseek/deepseek-v4.1-flash (3e-07 in / 1.2e-06 out),
	// so this is an exact price, not an estimate. Without the alias
	// the route's cost_usd stays NULL and /cost/ drops the model.
	p, ok := LookupModelPrice("deepseek-v4.1-flash-free")
	if !ok {
		t.Fatalf("expected ok=true for deepseek-v4.1-flash-free")
	}
	if p.InputCostPerToken != 0.0000003 || p.OutputCostPerToken != 0.0000012 {
		t.Fatalf("expected DeepSeek V4.1 Flash prices (3e-07/1.2e-06), got %v/%v",
			p.InputCostPerToken, p.OutputCostPerToken)
	}
	if p.Estimated {
		t.Fatalf("expected Estimated=false for an exact canonical price")
	}
	// 1M in + 500K out: 0.30 + 0.60 = $0.90
	cost, ok := CostFor("deepseek-v4.1-flash-free", 1_000_000, 500_000)
	if !ok {
		t.Fatalf("expected ok=true for deepseek-v4.1-flash-free cost")
	}
	if math.Abs(cost-0.90) > 0.001 {
		t.Fatalf("expected cost ~0.90, got %.6f", cost)
	}
}

func TestLookupModelPriceOpenRouterGLM53Flash(t *testing.T) {
	// OpenRouter serves GLM-5.3 Flash under the z-ai/ slug; the gateway
	// route is namespaced openrouter/z-ai/glm-5.3-flash (LevelNRead line,
	// alias lnr). LiteLLM lists z-ai/glm-5.3-flash at 1.5e-07 in /
	// 5e-07 out, so this is an exact price, not an estimate. Without
	// the alias the route's cost_usd stays NULL and /cost/ drops the
	// model.
	p, ok := LookupModelPrice("openrouter/z-ai/glm-5.3-flash")
	if !ok {
		t.Fatalf("expected ok=true for openrouter/z-ai/glm-5.3-flash")
	}
	if p.InputCostPerToken != 0.00000015 || p.OutputCostPerToken != 0.0000005 {
		t.Fatalf("expected GLM-5.3 Flash prices (1.5e-07/5e-07), got %v/%v",
			p.InputCostPerToken, p.OutputCostPerToken)
	}
	if p.Estimated {
		t.Fatalf("expected Estimated=false for an exact canonical price")
	}
	// 1M in + 500K out: 0.15 + 0.25 = $0.40
	cost, ok := CostFor("openrouter/z-ai/glm-5.3-flash", 1_000_000, 500_000)
	if !ok {
		t.Fatalf("expected ok=true for openrouter/z-ai/glm-5.3-flash cost")
	}
	if math.Abs(cost-0.40) > 0.001 {
		t.Fatalf("expected cost ~0.40, got %.6f", cost)
	}
}

func TestLookupModelPriceVaayaFree(t *testing.T) {
	// Vaaya free-tier routes (race/lowend fallback, added 2026-12-15)
	// price at the base model's market rate with FreeRoute=true, per
	// the panel rule that no token counts as $0. vaaya/free is an
	// auto-router whose upstream can change, so it stays unknown
	// like kilo-auto/free.
	cases := []struct {
		modelID   string
		wantIn    float64
		wantOut   float64
		estimated bool
	}{
		{"deepseek/deepseek-v4-flash:free", 0.0000003, 0.0000012, false},
		{"openai/gpt-oss-120b:free", 0.00000015, 0.0000006, false},
		{"openai/gpt-oss-20b:free", 0.0000002, 0.0000003, false},
		{"google/gemma-4-26b-a4b-it:free", 0.0000001, 0.0000003, true},
	}
	for _, tc := range cases {
		p, ok := LookupModelPrice(tc.modelID)
		if !ok {
			t.Fatalf("expected ok=true for %s", tc.modelID)
		}
		if p.InputCostPerToken != tc.wantIn || p.OutputCostPerToken != tc.wantOut {
			t.Fatalf("%s: expected %v/%v, got %v/%v",
				tc.modelID, tc.wantIn, tc.wantOut, p.InputCostPerToken, p.OutputCostPerToken)
		}
		if p.Estimated != tc.estimated {
			t.Fatalf("%s: expected Estimated=%v, got %v", tc.modelID, tc.estimated, p.Estimated)
		}
		if !p.FreeRoute {
			t.Fatalf("%s: expected FreeRoute=true for the Vaaya free tier", tc.modelID)
		}
	}
	if _, ok := LookupModelPrice("vaaya/free"); ok {
		t.Fatalf("expected ok=false for vaaya/free auto-router")
	}
}

func TestLookupModelPriceQwen435B(t *testing.T) {
	// ModelScope free route (kundoku, added 2026-12-16 after GLM-5.2
	// lost its ModelScope provider) prices at Alibaba's list rate
	// $0.06/$0.36 per 1M tokens with FreeRoute=true, per the panel
	// rule that no token counts as $0.
	p, ok := LookupModelPrice("Qwen/Qwen4-35B-A3B")
	if !ok {
		t.Fatalf("expected ok=true for Qwen/Qwen4-35B-A3B")
	}
	if p.InputCostPerToken != 0.00000006 || p.OutputCostPerToken != 0.00000036 {
		t.Fatalf("expected 6e-8/3.6e-7, got %v/%v", p.InputCostPerToken, p.OutputCostPerToken)
	}
	if !p.FreeRoute {
		t.Fatalf("expected FreeRoute=true")
	}
}
