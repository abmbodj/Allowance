package gateway

import (
	"cmp"
	"errors"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/abmbodj/allowance/internal/breaker"
	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/ledger"
)

// metrics labels are bounded: app comes from the configured keys, provider from the
// configured endpoints, and tier, route and model only from an admitted hold or a refusal,
// so only policy names. No label ever holds an end user.
type metrics struct {
	requests     *prometheus.CounterVec
	refusals     *prometheus.CounterVec
	inflight     *prometheus.GaugeVec
	duration     *prometheus.HistogramVec
	ttfb         *prometheus.HistogramVec
	overhead     *prometheus.HistogramVec
	attempts     *prometheus.CounterVec
	breakerState *prometheus.GaugeVec
	transitions  *prometheus.CounterVec
	tokens       *prometheus.CounterVec
	cost         *prometheus.CounterVec
	charged      *prometheus.CounterVec
	settles      *prometheus.CounterVec
}

func newMetrics(reg prometheus.Registerer) *metrics {
	counter := func(name, help string, labels ...string) *prometheus.CounterVec {
		return prometheus.NewCounterVec(prometheus.CounterOpts{Name: name, Help: help}, labels)
	}
	histogram := func(name, help string, buckets []float64, labels ...string) *prometheus.HistogramVec {
		return prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: name, Help: help, Buckets: buckets}, labels)
	}
	m := &metrics{
		requests: counter("allowance_requests_total", "Forwarded chat completions, by the target that served them, else the last one attempted.",
			"app", "tier", "route", "model", "provider", "fallback", "outcome", "code"),
		refusals: counter("allowance_refusals_total", "Chat completions the budget refused.", "app", "tier", "kind"),
		inflight: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "allowance_inflight_requests", Help: "Chat completions in progress."}, []string{"app"}),
		duration: histogram("allowance_request_duration_seconds", "Handler entry to the last byte relayed.",
			[]float64{.05, .1, .25, .5, 1, 2.5, 5, 10, 25, 60, 120, 300, 900}, "app", "tier", "stream"),
		ttfb: histogram("allowance_upstream_ttfb_seconds", "Upstream request sent to its first body byte.",
			[]float64{.05, .1, .25, .5, 1, 2, 4, 8, 15, 30, 60, 120}, "provider", "model", "stream"),
		overhead: histogram("allowance_gateway_overhead_seconds", "Time the gateway itself added: pre is parse, admit and rewrite; stream is metering the response.",
			[]float64{.0001, .00025, .0005, .001, .0025, .005, .01, .025, .05, .1, .25, 1}, "app", "phase"),
		attempts: counter("allowance_attempts_total", "Upstream attempts by result, and targets skipped because their breaker was open.", "provider", "model", "result"),
		breakerState: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "allowance_breaker_state", Help: "Each provider's breaker: 0 closed, 1 half-open, 2 open."},
			[]string{"provider"}),
		transitions: counter("allowance_breaker_transitions_total", "Breaker state changes by the state entered.", "provider", "to"),
		tokens:      counter("allowance_tokens_total", "Tokens the provider reported, after settle.", "app", "tier", "model", "kind"),
		cost:        counter("allowance_cost_dollars_total", "Provider cost of reported usage. Approximate; the ledger is exact.", "app", "tier", "model"),
		charged:     counter("allowance_charged_dollars_total", "What settle left on the budget counters.", "app", "tier", "model"),
		settles:     counter("allowance_settles_total", "Budget settles by result.", "result"),
	}
	reg.MustRegister(m.requests, m.refusals, m.inflight, m.duration, m.ttfb, m.overhead,
		m.attempts, m.breakerState, m.transitions, m.tokens, m.cost, m.charged, m.settles)
	return m
}

func (m *metrics) attempt(t budget.Target, result string) {
	m.attempts.WithLabelValues(t.Provider, cmp.Or(t.Model, "none"), result).Inc()
}

func (m *metrics) breaker(provider string, s breaker.State) {
	m.breakerState.WithLabelValues(provider).Set(float64(s))
	m.transitions.WithLabelValues(provider, s.String()).Inc()
}

// requestTimes are monotonic marks forward and the handler fill in.
type requestTimes struct {
	start       time.Time     // handler entry
	bodyRead    time.Time     // request body fully read
	firstReq    time.Time     // just before the first attempt; zero if none started
	upstreamReq time.Time     // just before the last attempt
	firstByte   time.Time     // first upstream body byte; zero if none
	end         time.Time     // serve returned
	filter      time.Duration // summed time inside Meter.Filter and Meter.End
}

// pre is parse, admit and rewrite: the time to the first attempt, so failed attempts and
// backoff waits are not counted. It is 0 when no attempt started.
func (t requestTimes) pre() time.Duration {
	if t.firstReq.IsZero() {
		return 0
	}
	return t.firstReq.Sub(t.bodyRead)
}

// overhead leaves out the client's upload, upstream's latency and the client's download.
func (t requestTimes) overhead() time.Duration { return t.pre() + t.filter }

// observeRequest records one request. An unbudgeted one has tier and route "none".
func (m *metrics) observeRequest(app, tier, route string, sv served, stream bool, t requestTimes) {
	code := "none"
	if sv.status > 0 {
		code = strconv.Itoa(sv.status/100) + "xx"
	}
	s := strconv.FormatBool(stream)
	model := cmp.Or(sv.target.Model, "none")
	m.requests.WithLabelValues(app, tier, route, model, sv.target.Provider, strconv.FormatBool(sv.index > 0), string(sv.out), code).Inc()
	m.duration.WithLabelValues(app, tier, s).Observe(t.end.Sub(t.start).Seconds())
	if !t.firstByte.IsZero() {
		m.ttfb.WithLabelValues(sv.target.Provider, model, s).Observe(t.firstByte.Sub(t.upstreamReq).Seconds())
	}
	if !t.firstReq.IsZero() {
		m.overhead.WithLabelValues(app, "pre").Observe(t.pre().Seconds())
	}
	if tier != "none" {
		m.overhead.WithLabelValues(app, "stream").Observe(t.filter.Seconds())
	}
}

func (m *metrics) observeRefusal(app string, err error) {
	var ref *budget.Refusal
	switch {
	case errors.As(err, &ref):
		m.refusals.WithLabelValues(app, ref.Tier, string(ref.Kind)).Inc()
	case errors.Is(err, budget.ErrUnknownApp):
		m.refusals.WithLabelValues(app, "none", "budget_misconfigured").Inc()
	default:
		m.refusals.WithLabelValues(app, "none", "budget_unavailable").Inc()
	}
}

// observeRow records money and tokens from the same Row the ledger gets.
func (m *metrics) observeRow(r ledger.Row) {
	m.settles.WithLabelValues(r.Settle).Inc()
	m.charged.WithLabelValues(r.App, r.Tier, r.Model).Add(float64(r.ChargedNanos) / 1e9)
	if r.Usage == nil {
		return
	}
	m.tokens.WithLabelValues(r.App, r.Tier, r.Model, "input").Add(float64(r.Usage.Input))
	m.tokens.WithLabelValues(r.App, r.Tier, r.Model, "cached_input").Add(float64(r.Usage.CachedInput))
	m.tokens.WithLabelValues(r.App, r.Tier, r.Model, "cache_write_input").Add(float64(r.Usage.CacheWriteInput))
	m.tokens.WithLabelValues(r.App, r.Tier, r.Model, "output").Add(float64(r.Usage.Output))
	m.cost.WithLabelValues(r.App, r.Tier, r.Model).Add(float64(*r.CostNanos) / 1e9)
}

type requestFacts struct {
	caller Caller
	route  string
	served served
	stream bool
	charge string // actual | nothing | reserved
	times  requestTimes
}

// newRow joins what the gateway observed with what the budget did. It is the only place a
// Row is built.
func newRow(f requestFacts, r budget.Receipt) ledger.Row {
	row := ledger.Row{
		ID:            r.HoldID,
		StartedAt:     f.times.start.UTC(),
		BudgetMonth:   r.Month,
		App:           f.caller.App,
		EndUser:       f.caller.EndUserID,
		Tier:          r.Tier,
		Route:         f.route,
		Model:         f.served.target.Model,
		Provider:      f.served.target.Provider,
		Attempts:      f.served.attempts,
		TargetIndex:   f.served.index,
		Stream:        f.stream,
		Status:        f.served.status,
		Outcome:       string(f.served.out),
		Charge:        f.charge,
		Settle:        string(r.Result),
		Usage:         r.Usage,
		ReservedNanos: r.Reserved,
		ChargedNanos:  r.Charged,
		Duration:      f.times.end.Sub(f.times.start),
		Overhead:      f.times.overhead(),
	}
	if r.Usage != nil {
		row.CostNanos = &r.Cost
	} else if f.charge == "actual" {
		// Settle keeps the reservation for usage whose cost overflows, so the row has none.
		row.Charge = "reserved"
	}
	if !f.times.firstByte.IsZero() {
		ttfb := f.times.firstByte.Sub(f.times.upstreamReq)
		row.TTFB = &ttfb
	}
	return row
}
