package budget

import (
	"errors"
	"math"
	"slices"
	"testing"
)

func ptr(n int64) *int64 { return &n }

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
			Demand{Model: "gpt-5.4-mini", InputTokens: 1000, MaxOutputTokens: ptr(8000), N: 2},
			[]quote{
				free(1000*750+4096*2*4500, 4096),
				supporter(1000*750+8000*2*4500, 8000),
			},
		},
		{
			"no requested limit uses the tier default, zero n means one",
			Demand{Model: "gpt-5.4-mini", InputTokens: 10},
			[]quote{
				free(10*750+1024*4500, 1024),
				supporter(10*750+2048*4500, 2048),
			},
		},
		{
			"a request below the tier max keeps its limit",
			Demand{Model: "gpt-5.4-mini", MaxOutputTokens: ptr(5), N: 1},
			[]quote{free(5*4500, 5), supporter(5*4500, 5)},
		},
		{
			"model outside a tier gets amount -1",
			Demand{Model: "gpt-5.4", InputTokens: 100},
			[]quote{free(-1, 0), supporter(100*2500+2048*15_000, 2048)},
		},
		{
			"unpriced model is in no tier",
			Demand{Model: "gpt-9", InputTokens: 100},
			[]quote{free(-1, 0), supporter(-1, 0)},
		},
		{
			"an amount past 2^53 nanos becomes unaffordable instead of overflowing",
			Demand{Model: "gpt-5.4-mini", InputTokens: math.MaxInt64},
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
	if _, err := p.quote("locy", Demand{Model: "gpt-5.4-mini"}); !errors.Is(err, errUnknownApp) {
		t.Errorf("unknown app: got %v", err)
	}
	for _, d := range []Demand{
		{Model: "gpt-5.4-mini", InputTokens: -1},
		{Model: "gpt-5.4-mini", MaxOutputTokens: ptr(-1)},
		{Model: "gpt-5.4-mini", N: -1},
	} {
		if _, err := p.quote("riven", d); err == nil {
			t.Errorf("%+v: got no error", d)
		}
	}
}
