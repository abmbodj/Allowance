package budget

import (
	"errors"
	"fmt"
	"slices"
)

// Demand is the worst case of one request across the targets that may serve it,
// independent of any provider's wire format.
type Demand struct {
	// Route is what the client sent as model, the name tier allowlists check.
	Route string
	// Targets are the models that may serve the request. Admit reserves the largest of
	// their worst cases. Empty refuses as ModelNotInTier.
	Targets []TargetDemand
	// MaxOutputTokens is the per-choice output limit the request asked for, or nil.
	MaxOutputTokens *int64
	// N is the number of choices. Zero means one.
	N int64
}

// TargetDemand is one model's bound on the request's input, which differs per model.
type TargetDemand struct {
	Model string
	// InputTokens is an upper bound on the input tokens under Model's bounds.
	InputTokens int64
}

// Usage is what the provider reported. The four counts are disjoint, so Input excludes
// cached input and cache write tokens.
type Usage struct {
	Input           int64
	CachedInput     int64
	CacheWriteInput int64
	Output          int64
}

// unaffordable stands for an amount above every cap. Lua's doubles hold a power of two exactly.
const unaffordable Nanos = 1 << 62

// quote is one tier's row of reserve.lua's ARGV, in its field order.
type quote struct {
	tier                    string
	emissionUS, toleranceUS int64
	dayCap, monthCap        Nanos
	// amount is -1 when the tier doesn't allow the route or a target is unpriced.
	amount Nanos
	maxOut int64
}

// ErrUnknownApp means the policy has no entry for the app, a configuration error.
var ErrUnknownApp = errors.New("budget: unknown app")

// quote prices d under every tier of the app, in a stable order. Each amount is the
// largest target's worst case, so for every target t of the hold, any usage t can bill
// under the hold's output limit costs at most the reservation.
func (p *Policy) quote(appName string, d Demand) ([]quote, error) {
	a, ok := p.apps[appName]
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownApp, appName)
	}
	priced := len(d.Targets) > 0
	for _, t := range d.Targets {
		if t.InputTokens < 0 {
			return nil, fmt.Errorf("budget: negative input token count in %+v", d)
		}
		_, ok := p.prices[t.Model]
		priced = priced && ok
	}
	if d.N < 0 || (d.MaxOutputTokens != nil && *d.MaxOutputTokens < 0) {
		return nil, fmt.Errorf("budget: negative token count or choice count in %+v", d)
	}
	n := max(d.N, 1)
	quotes := make([]quote, 0, len(a.tiers))
	for _, t := range a.tiers {
		q := quote{
			tier:        t.name,
			emissionUS:  t.emission.Microseconds(),
			toleranceUS: t.tolerance.Microseconds(),
			dayCap:      t.dayCap,
			monthCap:    t.monthCap,
			amount:      -1,
		}
		if priced && slices.Contains(t.models, d.Route) {
			q.maxOut = t.defaultOut
			if d.MaxOutputTokens != nil {
				q.maxOut = min(*d.MaxOutputTokens, t.maxOut)
			}
			for _, target := range d.Targets {
				q.amount = max(q.amount, reservation(p.prices[target.Model], target.InputTokens, q.maxOut, n))
			}
		}
		quotes = append(quotes, q)
	}
	return quotes, nil
}

// reservation prices every input token at the model's dearest input price, so how the
// provider splits input between fresh, cached and cache-write tokens can't overrun it.
func reservation(pr price, input, maxOut, n int64) Nanos {
	in, ok1 := mul(input, int64(max(pr.input, pr.cachedInput, pr.cacheWriteInput)))
	outTokens, ok2 := mul(maxOut, n)
	out, ok3 := mul(outTokens, int64(pr.output))
	if !ok1 || !ok2 || !ok3 || Nanos(in) > maxCap || Nanos(out) > maxCap || Nanos(in+out) > maxCap {
		return unaffordable
	}
	return Nanos(in + out)
}

// cost prices u exactly. It reports false when a count is negative or the total passes
// 2^53 nano-dollars, which Lua's doubles can't add exactly.
func (pr price) cost(u Usage) (Nanos, bool) {
	in, ok1 := mul(u.Input, int64(pr.input))
	cached, ok2 := mul(u.CachedInput, int64(pr.cachedInput))
	write, ok3 := mul(u.CacheWriteInput, int64(pr.cacheWriteInput))
	out, ok4 := mul(u.Output, int64(pr.output))
	if !ok1 || !ok2 || !ok3 || !ok4 || Nanos(in) > maxCap || Nanos(cached) > maxCap || Nanos(write) > maxCap || Nanos(out) > maxCap || Nanos(in+cached+write+out) > maxCap {
		return 0, false
	}
	return Nanos(in + cached + write + out), true
}
