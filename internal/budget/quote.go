package budget

import (
	"errors"
	"fmt"
	"slices"
)

// Demand is the worst case of one request, independent of the provider's wire format.
type Demand struct {
	Model string
	// InputTokens is an upper bound on the input tokens.
	InputTokens int64
	// MaxOutputTokens is the per-choice output limit the request asked for, or nil.
	MaxOutputTokens *int64
	// N is the number of choices. Zero means one.
	N int64
}

// Usage is what the provider reported. The three counts are disjoint, so Input excludes
// cached input tokens.
type Usage struct {
	Input       int64
	CachedInput int64
	Output      int64
}

// unaffordable stands for an amount above every cap. Lua's doubles hold a power of two exactly.
const unaffordable Nanos = 1 << 62

// quote is one tier's row of reserve.lua's ARGV, in its field order.
type quote struct {
	tier                    string
	emissionUS, toleranceUS int64
	dayCap, monthCap        Nanos
	// amount is -1 when the tier doesn't allow the model.
	amount Nanos
	maxOut int64
}

// ErrUnknownApp means the policy has no entry for the app, a configuration error.
var ErrUnknownApp = errors.New("budget: unknown app")

// quote prices d under every tier of the app, in a stable order.
func (p *Policy) quote(appName string, d Demand) ([]quote, error) {
	a, ok := p.apps[appName]
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownApp, appName)
	}
	if d.InputTokens < 0 || d.N < 0 || (d.MaxOutputTokens != nil && *d.MaxOutputTokens < 0) {
		return nil, fmt.Errorf("budget: negative token count or choice count in %+v", d)
	}
	n := max(d.N, 1)
	pr, priced := p.prices[d.Model]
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
		if priced && slices.Contains(t.models, d.Model) {
			q.maxOut = t.defaultOut
			if d.MaxOutputTokens != nil {
				q.maxOut = min(*d.MaxOutputTokens, t.maxOut)
			}
			q.amount = reservation(pr, d.InputTokens, q.maxOut, n)
		}
		quotes = append(quotes, q)
	}
	return quotes, nil
}

func reservation(pr price, input, maxOut, n int64) Nanos {
	in, ok1 := mul(input, int64(pr.input))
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
	out, ok3 := mul(u.Output, int64(pr.output))
	if !ok1 || !ok2 || !ok3 || Nanos(in) > maxCap || Nanos(cached) > maxCap || Nanos(out) > maxCap || Nanos(in+cached+out) > maxCap {
		return 0, false
	}
	return Nanos(in + cached + out), true
}
