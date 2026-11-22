package budget

import (
	"math"
	"slices"
	"strings"
	"testing"
)

const testPolicy = `
models:
  gpt-5.4-mini:
    input: "0.75"
    cached_input: "0.075"
    output: "4.50"
    image_token_cap: 6000
    segment_overhead_tokens: 4
    base_overhead_tokens: 3
  gpt-5.4:
    input: 2.5
    output: "15"
    image_token_cap: 9000
    segment_overhead_tokens: 0
    base_overhead_tokens: 3
  claude-haiku-4-5:
    provider: anthropic
    input: "1"
    cached_input: "0.1"
    cache_write_input: "1.25"
    output: "5"
    image_token_cap: 1600
    segment_overhead_tokens: 8
    base_overhead_tokens: 16
routes:
  fast: [gpt-5.4-mini, claude-haiku-4-5]
apps:
  riven:
    default_tier: free
    tiers:
      free:
        rate: {requests: 10, per: 1m, burst: 5}
        daily_cap: "0.50"
        monthly_cap: "5"
        completion_tokens: {default: 1024, max: 4096}
        models: [gpt-5.4-mini]
      supporter:
        rate: {requests: 7, per: 1m, burst: 3}
        daily_cap: "5"
        monthly_cap: "9007199.254740992"
        completion_tokens: {default: 2048, max: 16384}
        models: [gpt-5.4-mini, gpt-5.4, fast]
`

func mustPolicy(t *testing.T, yaml string) *Policy {
	t.Helper()
	p, err := ParsePolicy([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParsePolicy_PricesAreExactNanosPerToken(t *testing.T) {
	p := mustPolicy(t, testPolicy)
	for _, tc := range []struct {
		model string
		usage Usage
		want  Nanos
	}{
		{"gpt-5.4-mini", Usage{Input: 1000}, 750_000},
		{"gpt-5.4-mini", Usage{CachedInput: 1000}, 75_000},
		{"gpt-5.4-mini", Usage{Output: 1000}, 4_500_000},
		{"gpt-5.4-mini", Usage{Input: 1000, CachedInput: 2000, Output: 300}, 750_000 + 150_000 + 1_350_000},
		{"gpt-5.4", Usage{Input: 1}, 2500},
		{"gpt-5.4", Usage{CachedInput: 1}, 2500},
		{"gpt-5.4", Usage{Output: 1}, 15_000},
		{"gpt-5.4", Usage{CacheWriteInput: 1}, 2500},
		{"claude-haiku-4-5", Usage{Input: 10, CachedInput: 10, CacheWriteInput: 10, Output: 10}, 10_000 + 1000 + 12_500 + 50_000},
	} {
		if got, ok := p.prices[tc.model].cost(tc.usage); !ok || got != tc.want {
			t.Errorf("%s %+v cost %d, %t, want %d", tc.model, tc.usage, got, ok, tc.want)
		}
	}
	for _, u := range []Usage{
		{Output: 1 << 62},
		{Input: math.MaxInt64},
		{Output: 1 << 50},
		{Input: 1 << 52, CachedInput: 1 << 52, Output: 1 << 52},
		{Output: -1},
	} {
		if got, ok := p.prices["gpt-5.4-mini"].cost(u); ok {
			t.Errorf("%+v cost %d, want it rejected as overflowing or negative", u, got)
		}
	}
}

func TestParsePolicy_RejectsWithFieldName(t *testing.T) {
	for _, tc := range []struct {
		name, old, new, field string
	}{
		{"price below a nano-dollar per token", `input: "0.75"`, `input: "0.0001"`, "models.gpt-5.4-mini.input"},
		{"price in exponent form", `input: "0.75"`, `input: "7.5e-1"`, "models.gpt-5.4-mini.input"},
		{"negative price", `output: "15"`, `output: "-15"`, "models.gpt-5.4.output"},
		{"missing price", `output: "15"`, ``, "models.gpt-5.4.output"},
		{"unknown default tier", `default_tier: free`, `default_tier: gold`, "apps.riven.default_tier"},
		{"cap above 2^53 nanos", `monthly_cap: "9007199.254740992"`, `monthly_cap: "9007199.254740993"`, "apps.riven.tiers.supporter.monthly_cap"},
		{"cap below a nano-dollar", `daily_cap: "0.50"`, `daily_cap: "0.0000000001"`, "apps.riven.tiers.free.daily_cap"},
		{"max completion over the daily cap", `daily_cap: "0.50"`, `daily_cap: "0.018431999"`, "apps.riven.tiers.free.completion_tokens.max"},
		{"max completion over the monthly cap", `monthly_cap: "5"`, `monthly_cap: "0.01"`, "apps.riven.tiers.free.completion_tokens.max"},
		{"default above max", `{default: 1024, max: 4096}`, `{default: 4097, max: 4096}`, "apps.riven.tiers.free.completion_tokens"},
		{"unpriced model", `models: [gpt-5.4-mini]`, `models: [gpt-5.4-mini, gpt-6]`, "apps.riven.tiers.free.models"},
		{"no models", `models: [gpt-5.4-mini]`, `models: []`, "apps.riven.tiers.free.models"},
		{"zero burst", `burst: 5`, `burst: 0`, "apps.riven.tiers.free.rate"},
		{"zero period", `per: 1m, burst: 5`, `per: 0s, burst: 5`, "apps.riven.tiers.free.rate"},
		{"missing image token cap", `image_token_cap: 6000`, ``, "models.gpt-5.4-mini.image_token_cap"},
		{"zero image token cap", `image_token_cap: 6000`, `image_token_cap: 0`, "models.gpt-5.4-mini.image_token_cap"},
		{"huge image token cap", `image_token_cap: 9000`, `image_token_cap: 1048577`, "models.gpt-5.4.image_token_cap"},
		{"negative segment overhead", `segment_overhead_tokens: 4`, `segment_overhead_tokens: -1`, "models.gpt-5.4-mini.segment_overhead_tokens"},
		{"missing base overhead", `base_overhead_tokens: 3
  gpt-5.4:`, `
  gpt-5.4:`, "models.gpt-5.4-mini.base_overhead_tokens"},
		{"app name breaks the key hash tag", `  riven:`, `  "riven:x":`, "apps.riven:x"},
		{"misspelled field", `daily_cap: "0.50"`, `daily_cpa: "0.50"`, "daily_cpa"},
		{"provider name not lowercase", `provider: anthropic`, `provider: Anthropic`, "models.claude-haiku-4-5.provider"},
		{"cache write price below a nano-dollar", `cache_write_input: "1.25"`, `cache_write_input: "1.2345"`, "models.claude-haiku-4-5.cache_write_input"},
		{"route with no targets", `fast: [gpt-5.4-mini, claude-haiku-4-5]`, `fast: []`, "routes.fast"},
		{"route with five targets", `fast: [gpt-5.4-mini, claude-haiku-4-5]`, `fast: [gpt-5.4-mini, claude-haiku-4-5, gpt-5.4, gpt-5.4-mini, gpt-5.4]`, "routes.fast"},
		{"route target listed twice", `fast: [gpt-5.4-mini, claude-haiku-4-5]`, `fast: [gpt-5.4-mini, gpt-5.4-mini]`, "routes.fast"},
		{"route target unpriced", `fast: [gpt-5.4-mini, claude-haiku-4-5]`, `fast: [gpt-5.4-mini, gpt-6]`, "routes.fast"},
		{"a route's fallback target costs more than the cap", `output: "5"`, `output: "400"`, "apps.riven.tiers.supporter.completion_tokens.max"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			yaml := strings.Replace(testPolicy, tc.old, tc.new, 1)
			if yaml == testPolicy {
				t.Fatalf("%q not found in the test policy", tc.old)
			}
			_, err := ParsePolicy([]byte(yaml))
			if err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("got error %v, want one naming %s", err, tc.field)
			}
		})
	}
}

func TestParsePolicy_CapExactlyAtLimitAndMaxCompletionExactlyAtCap(t *testing.T) {
	// 4096 output tokens at 4500 nanos each cost exactly 0.018432 dollars.
	mustPolicy(t, strings.Replace(testPolicy, `daily_cap: "0.50"`, `daily_cap: "0.018432"`, 1))
}

func TestPolicy_Routes(t *testing.T) {
	mini, haiku := Target{"openai", "gpt-5.4-mini"}, Target{"anthropic", "claude-haiku-4-5"}
	p := mustPolicy(t, testPolicy)
	for name, want := range map[string][]Target{"fast": {mini, haiku}, "gpt-5.4-mini": {mini}, "gpt-6": nil} {
		if got := p.Route(name); !slices.Equal(got, want) {
			t.Errorf("Route(%q) = %v, want %v", name, got, want)
		}
	}
	if got := p.Providers(); !slices.Equal(got, []string{"anthropic", "openai"}) {
		t.Errorf("Providers() = %v", got)
	}

	// A route named like a priced model replaces its implicit route, and other routes
	// still mean the model itself.
	p = mustPolicy(t, strings.Replace(testPolicy, "  fast: [gpt-5.4-mini, claude-haiku-4-5]", "  fast: [gpt-5.4-mini]\n  gpt-5.4-mini: [claude-haiku-4-5, gpt-5.4-mini]", 1))
	if got := p.Route("gpt-5.4-mini"); !slices.Equal(got, []Target{haiku, mini}) {
		t.Errorf("overridden route = %v", got)
	}
	if got := p.Route("fast"); !slices.Equal(got, []Target{mini}) {
		t.Errorf("route through an overridden name = %v", got)
	}
}

func TestPolicy_InputBounds(t *testing.T) {
	p := mustPolicy(t, testPolicy)
	if got, want := p.InputBounds("gpt-5.4-mini"), (InputBounds{ImageTokens: 6000, SegmentTokens: 4, BaseTokens: 3}); got != want {
		t.Errorf("gpt-5.4-mini bounds = %+v, want %+v", got, want)
	}
	if got := p.InputBounds("gpt-6"); got != (InputBounds{}) {
		t.Errorf("unpriced model bounds = %+v, want zeros", got)
	}
}
