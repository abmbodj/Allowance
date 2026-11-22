package budget

import (
	"errors"
	"math"
	"slices"
	"testing"
)

func ptr(n int64) *int64 { return &n }

// one is the demand of a request for a priced model with no route of its own.
func one(model string, in int64) Demand {
	return Demand{Route: model, Targets: []TargetDemand{{model, in}}}
}

func TestQuote_RowsForEveryTier(t *testing.T) {
	p := mustPolicy(t, testPolicy)
	const (
		freeEmission      = 6_000_000 // 1m / 10
		supporterEmission = 8_571_429 // 1m / 7, rounded up to the microsecond
		supporterMonthCap = 1 << 53
	)
	free := func(amount Nanos, maxOut int64) quote {
		return quote{"free", freeEmission, 4 * freeEmission, 500_000_000, 5_000_000_000, amount, maxOut}
	}
	supporter := func(amount Nanos, maxOut int64) quote {
		return quote{"supporter", supporterEmission, 2 * supporterEmission, 5_000_000_000, supporterMonthCap, amount, maxOut}
	}
	for _, tc := range []struct {
		name   string
		demand Demand
		want   []quote
	}{
		{
			"request above the tier max is clamped, output times n",
			Demand{Route: "gpt-5.4-mini", Targets: []TargetDemand{{"gpt-5.4-mini", 1000}}, MaxOutputTokens: ptr(8000), N: 2},
			[]quote{
				free(1000*750+4096*2*4500, 4096),
				supporter(1000*750+8000*2*4500, 8000),
			},
		},
		{
			"no requested limit uses the tier default, zero n means one",
			one("gpt-5.4-mini", 10),
			[]quote{
				free(10*750+1024*4500, 1024),
				supporter(10*750+2048*4500, 2048),
			},
		},
		{
			"a request below the tier max keeps its limit",
			Demand{Route: "gpt-5.4-mini", Targets: []TargetDemand{{"gpt-5.4-mini", 0}}, MaxOutputTokens: ptr(5), N: 1},
			[]quote{free(5*4500, 5), supporter(5*4500, 5)},
		},
		{
			"model outside a tier gets amount -1",
			one("gpt-5.4", 100),
			[]quote{free(-1, 0), supporter(100*2500+2048*15_000, 2048)},
		},
		{
			"unpriced model is in no tier",
			one("gpt-9", 100),
			[]quote{free(-1, 0), supporter(-1, 0)},
		},
		{
			"a route reserves its dearest target's worst case, priced at its dearest input",
			Demand{Route: "fast", Targets: []TargetDemand{{"gpt-5.4-mini", 1000}, {"claude-haiku-4-5", 1200}}, MaxOutputTokens: ptr(100)},
			[]quote{free(-1, 0), supporter(1200*1250+100*5000, 100)},
		},
		{
			"the dearest target depends on each target's input bound",
			Demand{Route: "fast", Targets: []TargetDemand{{"gpt-5.4-mini", 10_000}, {"claude-haiku-4-5", 100}}, MaxOutputTokens: ptr(100)},
			[]quote{free(-1, 0), supporter(10_000*750+100*4500, 100)},
		},
		{
			"an unpriced target refuses the route",
			Demand{Route: "fast", Targets: []TargetDemand{{"gpt-5.4-mini", 1}, {"gpt-9", 1}}},
			[]quote{free(-1, 0), supporter(-1, 0)},
		},
		{
			"no targets refuses the route",
			Demand{Route: "fast"},
			[]quote{free(-1, 0), supporter(-1, 0)},
		},
		{
			"an amount past 2^53 nanos becomes unaffordable instead of overflowing",
			one("gpt-5.4-mini", math.MaxInt64),
			[]quote{free(unaffordable, 1024), supporter(unaffordable, 2048)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := p.quote("riven", tc.demand)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestQuote_Rejects(t *testing.T) {
	p := mustPolicy(t, testPolicy)
	if _, err := p.quote("locy", one("gpt-5.4-mini", 0)); !errors.Is(err, ErrUnknownApp) {
		t.Errorf("unknown app: got %v", err)
	}
	for _, d := range []Demand{
		one("gpt-5.4-mini", -1),
		{Route: "fast", Targets: []TargetDemand{{"gpt-5.4-mini", 1}, {"claude-haiku-4-5", -1}}},
		{Route: "gpt-5.4-mini", MaxOutputTokens: ptr(-1)},
		{Route: "gpt-5.4-mini", N: -1},
	} {
		if _, err := p.quote("riven", d); err == nil {
			t.Errorf("%+v: got no error", d)
		}
	}
}
