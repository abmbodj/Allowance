package gateway_test

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/gateway"
	"github.com/abmbodj/allowance/internal/ledger"
	"github.com/abmbodj/allowance/internal/mockprovider"
	"github.com/abmbodj/allowance/internal/provider"
)

// The route of the M2 proof: OpenAI, then Anthropic, then Gemini, each at its own price.
// Gemini is Pro, which always thinks, so thinking is charged.
const proofPolicy = `
models:
  gpt-5.4-mini: {input: "1", cached_input: "0.5", output: "2", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
  claude-haiku-4-5: {provider: anthropic, input: "1", cached_input: "0.1", cache_write_input: "1.25", output: "5", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
  gemini-2.5-pro: {provider: gemini, input: "0.3", cached_input: "0.03", output: "2.5", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
routes:
  gpt-5.4-mini: [gpt-5.4-mini, claude-haiku-4-5, gemini-2.5-pro]
apps:
  riven:
    default_tier: free
    tiers:
      free:
        rate: {requests: 100000, per: 1s, burst: 100000}
        daily_cap: "10"
        monthly_cap: "100"
        completion_tokens: {default: 100, max: 100}
        models: [gpt-5.4-mini]
`

// TestFallback_KillTwoProviders kills OpenAI mid-run, then Anthropic. Requests keep
// succeeding, first through Anthropic and then through Gemini, half of them buffered so the
// translated streams are also aggregated. No request reaches a second provider once one
// read it, each dead provider's breaker stops its dials, each served row records the usage
// its mock reported and is priced at its own model, cache reads, cache writes and thinking
// included, each maybe-billed row without usage keeps its reservation, and the ledger and Redis
// agree on every charge.
func TestFallback_KillTwoProviders(t *testing.T) {
	ctx := context.Background()
	dbURL := migratedPostgres(t)
	rdb := newRedis(t, redisURL(t))
	policy, err := budget.ParsePolicy([]byte(proofPolicy))
	if err != nil {
		t.Fatal(err)
	}
	// Each TTFB leaves requests read but not yet answered at that provider's kill. The
	// fallbacks answer up to the tier's 100-token limit, so a reservation that left out a
	// dearer fallback's worst case would be overrun.
	mocks := map[string]*reads{
		"openai":    newReads(mockprovider.New(mockprovider.Config{TTFB: 20 * time.Millisecond, Chunks: 8, ChunkDelay: 5 * time.Millisecond})),
		"anthropic": newReads(mockprovider.New(mockprovider.Config{TTFB: 20 * time.Millisecond, Chunks: 100, ChunkDelay: 200 * time.Microsecond, CacheRead: 2, CacheWrite: 3})),
		"gemini":    newReads(mockprovider.New(mockprovider.Config{Chunks: 100, ChunkDelay: 200 * time.Microsecond, CacheRead: 2, Thoughts: 5})),
	}
	openai, anthropic := httptest.NewServer(mocks["openai"]), httptest.NewServer(mocks["anthropic"])
	t.Cleanup(openai.Close)
	t.Cleanup(anthropic.Close)
	gemini := serve(t, mocks["gemini"])
	cfg := config(openai.URL)
	cfg.Providers["anthropic"] = provider.Endpoint{Kind: provider.Anthropic, BaseURL: anthropic.URL, Key: "sk-ant"}
	cfg.Providers["gemini"] = provider.Endpoint{Kind: provider.Gemini, BaseURL: gemini.URL, Key: "g-key"}
	cfg.Policy, cfg.Budget = policy, budget.New(budget.Config{Redis: rdb, Policy: policy})
	const failures = 5
	cfg.Resilience.Breaker.Failures = failures
	reg := prometheus.NewRegistry()
	cfg.Metrics = reg
	w, err := ledger.Open(ctx, dbURL, cfg.Metrics)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Ledger = w
	gw := gateway.New(cfg)
	dialed := countDials(gw)
	srv := serve(t, gw)

	const workers, run = 16, 2600 * time.Millisecond
	start := time.Now()
	users, wait := load(srv.URL, "proof", workers, run, true)
	kill := func(at time.Duration, s *httptest.Server, name string) (time.Time, float64) {
		time.Sleep(time.Until(start.Add(at)))
		before := attempted(t, reg, name)
		killed := time.Now()
		s.CloseClientConnections()
		s.Close()
		return killed, before
	}
	killedOpenAI, beforeOpenAI := kill(700*time.Millisecond, openai, "openai")
	killedAnthropic, beforeAnthropic := kill(1600*time.Millisecond, anthropic, "anthropic")
	results := wait()

	// A stale pooled connection can still take a write right at a kill, so a request counts
	// as after it once the client side has seen the connections close. A request that spans
	// a kill may fail as a broken stream, a 502 when the body broke before the first byte, or
	// a 504 when the provider read it and never answered. Every other request must succeed.
	const settle = 50 * time.Millisecond
	var ok, inFlight, afterOpenAI, afterAnthropic int
	for _, r := range results {
		if r.ok() {
			ok++
		}
		spans := false
		for _, k := range []time.Time{killedOpenAI, killedAnthropic} {
			spans = spans || (r.start.Before(k.Add(settle)) && r.end.After(k))
		}
		switch {
		case spans:
			inFlight++
			if !r.ok() && r.err == nil && r.status != http.StatusBadGateway && r.status != http.StatusGatewayTimeout {
				t.Errorf("request in flight at a kill: status %d, want ok, a broken stream, 502 or 504", r.status)
			}
			continue
		case !r.ok():
			t.Errorf("request started %v into the run spans no kill: status %d, err %v", r.start.Sub(start), r.status, r.err)
		}
		if r.start.After(killedAnthropic.Add(settle)) {
			afterAnthropic++
		} else if r.start.After(killedOpenAI.Add(settle)) {
			afterOpenAI++
		}
	}
	if afterOpenAI == 0 || afterAnthropic == 0 {
		t.Fatalf("%d requests ran between the kills and %d after both, want some of each", afterOpenAI, afterAnthropic)
	}
	t.Logf("%d requests, %d between the kills, %d after both, %d in flight at one; success ratio %.2f%%",
		len(results), afterOpenAI, afterAnthropic, inFlight, 100*float64(ok)/float64(len(results)))

	readOnce(t, mocks)
	checkKilled(t, reg, "openai", dialed.to(openai), beforeOpenAI, failures, workers, afterOpenAI+afterAnthropic)
	checkKilled(t, reg, "anthropic", dialed.to(anthropic), beforeAnthropic, failures, workers, afterAnthropic)
	if got := attempted(t, reg, "gemini"); got != float64(dialed.to(gemini)) {
		t.Errorf("allowance_attempts_total counts %v gemini attempts, the transport saw %d", got, dialed.to(gemini))
	}
	if state, _ := sample(t, reg, "allowance_breaker_state", map[string]string{"provider": "gemini"}); state != 0 {
		t.Errorf("the gemini breaker is in state %v, want closed", state)
	}

	served := checkLedger(t, gw, w, dbURL, rdb, users, len(results), []target{
		{"gpt-5.4-mini", "openai", [4]int64{1000, 500, 0, 2000}, 0, 0},
		{"claude-haiku-4-5", "anthropic", [4]int64{1000, 100, 1250, 5000}, 2, 3},
		{"gemini-2.5-pro", "gemini", [4]int64{300, 30, 0, 2500}, 2, 0},
	}, mocks)
	if served["claude-haiku-4-5"] < afterOpenAI || served["gemini-2.5-pro"] < afterAnthropic {
		t.Errorf("rows charged per model %v, want at least %d at Anthropic's price and %d at Gemini's", served, afterOpenAI, afterAnthropic)
	}
}

// A client that leaves mid-stream still has its request read to the end, so the usage
// that arrives in a later read than the one it left on is charged. Each adapter's mock
// streams its usage last, after chunks spaced apart.
func TestFallback_ClientGoneStillDrainsEveryAdapter(t *testing.T) {
	for _, tc := range []struct{ name, route string }{
		{"openai", "[gpt-5.4-mini]"},
		{"anthropic", "[claude-haiku-4-5]"},
		{"gemini", "[gemini-2.5-pro]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			rdb := newRedis(t, redisURL(t))
			policy, err := budget.ParsePolicy([]byte(strings.Replace(proofPolicy, "[gpt-5.4-mini, claude-haiku-4-5, gemini-2.5-pro]", tc.route, 1)))
			if err != nil {
				t.Fatal(err)
			}
			mock := serve(t, mockprovider.New(mockprovider.Config{Chunks: 10, ChunkDelay: 30 * time.Millisecond}))
			cfg := config(mock.URL)
			cfg.Providers["anthropic"] = provider.Endpoint{Kind: provider.Anthropic, BaseURL: mock.URL, Key: "sk-ant"}
			cfg.Providers["gemini"] = provider.Endpoint{Kind: provider.Gemini, BaseURL: mock.URL, Key: "g-key"}
			cfg.Policy, cfg.Budget = policy, budget.New(budget.Config{Redis: rdb, Policy: policy})
			gw := serve(t, gateway.New(cfg))

			ctx, cancel := context.WithCancel(t.Context())
			resp := post(t, ctx, gw, `{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}],"stream":true}`, newUser(t))
			if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
				t.Fatal(err)
			}
			cancel()
			attrs, _ := logs.completion(t)
			if attrs["outcome"] != "client_gone" || attrs["charge"] != "actual" || attrs["provider"] != tc.name {
				t.Fatalf("logged provider=%q outcome=%q charge=%q, want %s client_gone actual", attrs["provider"], attrs["outcome"], attrs["charge"], tc.name)
			}
		})
	}
}
