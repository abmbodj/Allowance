package gateway_test

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/abmbodj/allowance/internal/gateway"
	"github.com/abmbodj/allowance/internal/mockprovider"
)

// sample finds the series of name whose labels include want. A histogram's count and sum
// come back as its value pair; a counter or gauge has count 0.
func sample(t *testing.T, reg *prometheus.Registry, name string, want map[string]string) (value float64, count uint64) {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
	series:
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if v, ok := want[l.GetName()]; ok && v != l.GetValue() {
					continue series
				}
			}
			if h := m.GetHistogram(); h != nil {
				return h.GetSampleSum(), h.GetSampleCount()
			}
			return m.GetCounter().GetValue() + m.GetGauge().GetValue(), 0
		}
	}
	t.Fatalf("no %s series with labels %v", name, want)
	return 0, 0
}

// attempted sums a provider's attempts over every result but skipped_open.
func attempted(t *testing.T, reg *prometheus.Registry, provider string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var n float64
	for _, f := range families {
		if f.GetName() != "allowance_attempts_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["provider"] == provider && labels["result"] != "skipped_open" {
				n += m.GetCounter().GetValue()
			}
		}
	}
	return n
}

func TestMetrics_RecordSpendPerTierFromSettledUsage(t *testing.T) {
	rdb := newRedis(t, redisURL(t))
	reg := prometheus.NewRegistry()
	cfg := budgetConfig(t, mockprovider.New(mockprovider.Config{TTFB: 200 * time.Millisecond, Chunks: 3}), rdb)
	cfg.Metrics = reg
	gw := gateway.New(cfg)
	srv := serve(t, gw)

	free, supporter := newUser(t), newUser(t)
	pushTier(t, srv, appKey, supporter["X-End-User-ID"], `{"tier":"supporter","version":1}`, http.StatusOK)
	const body = `{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}]`
	for _, req := range []struct {
		user map[string]string
		body string
	}{{free, body + `,"stream":true}`}, {supporter, body + `}`}} {
		resp := post(t, t.Context(), srv, req.body, req.user)
		io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
	resp := post(t, t.Context(), srv, `{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}]}`, free)
	io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("free request for gpt-5.4: status %d, want 403", resp.StatusCode)
	}
	if err := gw.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}

	for _, tier := range []string{"free", "supporter"} {
		series := map[string]string{"app": "riven", "tier": tier, "model": "gpt-5.4-mini"}
		tokens := map[string]float64{}
		for _, kind := range []string{"input", "cached_input", "output"} {
			series["kind"] = kind
			tokens[kind], _ = sample(t, reg, "allowance_tokens_total", series)
		}
		delete(series, "kind")
		// The mock sends one output token per chunk and no cached input.
		if tokens["input"] < 1 || tokens["cached_input"] != 0 || tokens["output"] != 3 {
			t.Errorf("%s tokens %v, want the mock's usage", tier, tokens)
		}
		cost := (tokens["input"]*1000 + tokens["output"]*2000) / 1e9
		if got, _ := sample(t, reg, "allowance_cost_dollars_total", series); got != cost {
			t.Errorf("%s cost %v, want %v from the usage at policy prices", tier, got, cost)
		}
		if got, _ := sample(t, reg, "allowance_charged_dollars_total", series); got != cost {
			t.Errorf("%s charged %v, want %v", tier, got, cost)
		}
		series = map[string]string{"app": "riven", "tier": tier, "outcome": "ok", "code": "2xx"}
		if got, _ := sample(t, reg, "allowance_requests_total", series); got != 1 {
			t.Errorf("%s requests %v, want 1", tier, got)
		}
	}
	if got, _ := sample(t, reg, "allowance_settles_total", map[string]string{"result": "settled"}); got != 2 {
		t.Errorf("settled %v, want 2", got)
	}
	if got, _ := sample(t, reg, "allowance_refusals_total", map[string]string{"tier": "free", "kind": "model_not_in_tier"}); got != 1 {
		t.Errorf("model refusals %v, want 1", got)
	}

	ttfb, n := sample(t, reg, "allowance_upstream_ttfb_seconds", map[string]string{"stream": "true"})
	if n != 1 || ttfb < 0.2 {
		t.Errorf("stream TTFB %vs over %d samples, want the mock's 200ms", ttfb, n)
	}
	for _, phase := range []string{"pre", "stream"} {
		overhead, n := sample(t, reg, "allowance_gateway_overhead_seconds", map[string]string{"phase": phase})
		if n != 2 || overhead > 0.1 {
			t.Errorf("%s overhead %vs over %d requests, want 2 samples that leave out the 200ms TTFB", phase, overhead, n)
		}
	}
	if got, _ := sample(t, reg, "allowance_inflight_requests", map[string]string{"app": "riven"}); got != 0 {
		t.Errorf("inflight %v after every request returned, want 0", got)
	}

	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "end_user" || l.GetValue() == free["X-End-User-ID"] || l.GetValue() == supporter["X-End-User-ID"] {
					t.Fatalf("%s carries an end user in label %s=%s", f.GetName(), l.GetName(), l.GetValue())
				}
			}
		}
	}
}

func TestMetrics_UnbudgetedRequestsUseTierNone(t *testing.T) {
	reg := prometheus.NewRegistry()
	cfg := config(serve(t, mockprovider.New(mockprovider.Config{Chunks: 2})).URL)
	cfg.Metrics = reg
	srv := serve(t, gateway.New(cfg))
	resp := post(t, t.Context(), srv, chatBody, authed)
	io.ReadAll(resp.Body)

	series := map[string]string{"app": "riven", "tier": "none", "model": "none", "outcome": "ok", "code": "2xx"}
	if got, _ := sample(t, reg, "allowance_requests_total", series); got != 1 {
		t.Fatalf("requests %v, want 1", got)
	}
	var none []*dto.MetricFamily
	families, _ := reg.Gather()
	for _, f := range families {
		if f.GetName() == "allowance_cost_dollars_total" || f.GetName() == "allowance_tokens_total" {
			none = append(none, f)
		}
	}
	if len(none) != 0 {
		t.Fatalf("an unbudgeted request recorded spend: %v", none)
	}
}
