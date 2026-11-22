package budget

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

var (
	diffSeed = flag.Uint64("diff.seed", 1, "seed for TestDifferential")
	diffOps  = flag.Int("diff.ops", 10_000, "number of operations TestDifferential runs")
)

// The rates never bind: GCRA runs on the Redis clock, which the model can't see.
const (
	diffFree = `
      free:
        rate: {requests: 1000000, per: 1s, burst: 1000000}
        daily_cap: "0.003"
        monthly_cap: "0.02"
        completion_tokens: {default: 100, max: 100}
        models: [small]`
	diffPro = `
      pro:
        rate: {requests: 1000000, per: 1s, burst: 1000000}
        daily_cap: "0.05"
        monthly_cap: "0.3"
        completion_tokens: {default: 500, max: 1000}
        models: [small, big, both]`
	// team's monthly cap is below its daily cap, so a check that skips either cap shows.
	diffTeam = `
      team:
        rate: {requests: 1000000, per: 1s, burst: 1000000}
        daily_cap: "0.2"
        monthly_cap: "0.15"
        completion_tokens: {default: 200, max: 2000}
        models: [small, big, both]`
	// both reserves for two targets whose input bounds differ, and big's cache writes cost
	// more than its fresh input.
	diffHead = `
models:
  small: {input: "1", cached_input: "0.5", output: "2", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
  big: {provider: other, input: "10", cache_write_input: "12.5", output: "20", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
routes:
  both: [small, big]
apps:
  riven:
    default_tier: free
    tiers:`
)

// The model's tiers and prices restate the YAML above by hand, so a pricing or clamping
// bug in quote.go shows up as a mismatch instead of being copied into the model.
type modelTier struct {
	dayCap, monthCap   Nanos
	defaultOut, maxOut int64
	models             []string
}

var modelTiers = map[string]modelTier{
	"free": {3_000_000, 20_000_000, 100, 100, []string{"small"}},
	"pro":  {50_000_000, 300_000_000, 500, 1000, []string{"small", "big", "both"}},
	"team": {200_000_000, 150_000_000, 200, 2000, []string{"small", "big", "both"}},
}

var modelRoutes = map[string][]string{"small": {"small"}, "big": {"big"}, "both": {"small", "big"}, "unpriced": {"unpriced"}}

// reserve is each model's dearest input price, which every input token is reserved at.
var modelPrices = map[string]struct{ input, cached, write, reserve, output Nanos }{
	"small": {1000, 500, 1000, 1000, 2000},
	"big":   {10_000, 10_000, 12_500, 12_500, 20_000},
}

// view is one replica's Budget. Replicas can run different configs during a rollout.
type view struct {
	name  string
	b     *Budget
	tiers []string
}

type holdState int

const (
	live holdState = iota
	settled
	expired
)

func (s holdState) String() string { return [...]string{"live", "settled", "expired"}[s] }

type modelHold struct {
	id         string
	real       *Hold
	demand     Demand
	tier       string
	amount     Nanos
	maxOut     int64
	day, month string
	state      holdState
	actual     Nanos
	violated   bool
}

// charged is what the hold contributes to its periods: the reservation until it settles,
// and forever if it expires unsettled.
func (h *modelHold) charged() Nanos {
	if h.state == settled {
		return h.actual
	}
	return h.amount
}

// modelAccount is a ledger of holds. Counters are derived from it, so comparing them with
// Redis checks the invariant: counter == settled actuals + unsettled reservations.
type modelAccount struct {
	acct  Account
	tier  *TierState
	holds []*modelHold
	// ceiling is the largest cap any admission into the period was checked against, and
	// excess the sum of bound violations charged to it. Together they bound the counter.
	ceiling map[string]Nanos
	excess  map[string]Nanos
	// expireAt is when each period key must expire: 2 days after a day ends, 35 days after
	// a month ends. A counter that dies early would let settle skip it.
	expireAt map[string]time.Time
}

func (a *modelAccount) counters() map[string]Nanos {
	c := map[string]Nanos{}
	for _, h := range a.holds {
		c[h.day] += h.charged()
		c[h.month] += h.charged()
	}
	return c
}

func (a *modelAccount) live() []*modelHold {
	var out []*modelHold
	for _, h := range a.holds {
		if h.state == live {
			out = append(out, h)
		}
	}
	return out
}

type admitResult struct {
	Kind       RefusalKind
	Tier       string
	RetryAfter time.Duration
	MaxOut     int64
}

func periodKeys(acct Account, now time.Time) (day, month string) {
	return docKey(acct, fmt.Sprintf("d:%04d-%02d-%02d", now.Year(), now.Month(), now.Day())),
		docKey(acct, fmt.Sprintf("m:%04d-%02d", now.Year(), now.Month()))
}

func startOfNextDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
}

func startOfNextMonth(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
}

// tierFor is the tier v admits under: the stored one, or the default when nothing is
// stored or v's config no longer has it.
func (a *modelAccount) tierFor(v view) string {
	if a.tier != nil && slices.Contains(v.tiers, a.tier.Tier) {
		return a.tier.Tier
	}
	return "free"
}

func (a *modelAccount) admit(v view, d Demand, now time.Time) (admitResult, *modelHold) {
	name := a.tierFor(v)
	t := modelTiers[name]
	if !slices.Contains(t.models, d.Route) {
		return admitResult{Kind: ModelNotInTier, Tier: name}, nil
	}
	out := t.defaultOut
	if d.MaxOutputTokens != nil {
		out = min(*d.MaxOutputTokens, t.maxOut)
	}
	var amount Nanos
	for _, target := range d.Targets {
		pr := modelPrices[target.Model]
		amount = max(amount, Nanos(target.InputTokens)*pr.reserve+Nanos(out*max(d.N, 1))*pr.output)
	}
	if amount > t.dayCap || amount > t.monthCap {
		return admitResult{Kind: ExceedsPeriod, Tier: name}, nil
	}
	day, month := periodKeys(a.acct, now)
	c := a.counters()
	if c[day]+amount > t.dayCap {
		return admitResult{Kind: DayCap, Tier: name, RetryAfter: startOfNextDay(now).Sub(now)}, nil
	}
	if c[month]+amount > t.monthCap {
		return admitResult{Kind: MonthCap, Tier: name, RetryAfter: startOfNextMonth(now).Sub(now)}, nil
	}
	h := &modelHold{demand: d, tier: name, amount: amount, maxOut: out, day: day, month: month}
	a.holds = append(a.holds, h)
	a.ceiling[day] = max(a.ceiling[day], t.dayCap)
	a.ceiling[month] = max(a.ceiling[month], t.monthCap)
	a.expireAt[day] = startOfNextDay(now).AddDate(0, 0, 2)
	a.expireAt[month] = startOfNextMonth(now).AddDate(0, 0, 35)
	return admitResult{MaxOut: out}, h
}

type settleKind int

const (
	settleActual settleKind = iota
	settleNothing
	settleReserved
)

func (k settleKind) String() string { return [...]string{"actual", "nothing", "reserved"}[k] }

func (k settleKind) charge(model string, u Usage) Charge {
	return [...]Charge{Actual(model, u), Nothing(), Reserved()}[k]
}

// settle returns whether the actual cost exceeded the reservation. A hold that already
// settled answers with its first settle's outcome, and an expired one changes nothing.
func (a *modelAccount) settle(h *modelHold, k settleKind, model string, u Usage) bool {
	if h.state != live {
		return h.state == settled && h.violated
	}
	h.state = settled
	switch k {
	case settleActual:
		pr := modelPrices[model]
		h.actual = Nanos(u.Input)*pr.input + Nanos(u.CachedInput)*pr.cached + Nanos(u.CacheWriteInput)*pr.write + Nanos(u.Output)*pr.output
	case settleNothing:
		h.actual = 0
	case settleReserved:
		h.actual = h.amount
	}
	if h.actual <= h.amount {
		return false
	}
	h.violated = true
	a.excess[h.day] += h.actual - h.amount
	a.excess[h.month] += h.actual - h.amount
	return true
}

func (a *modelAccount) setTier(v view, p TierPush) (TierState, error) {
	if !slices.Contains(v.tiers, p.Tier) {
		return TierState{}, ErrUnknownTier
	}
	if p.Version < 1 {
		return TierState{}, ErrInvalidVersion
	}
	if a.tier != nil && a.tier.Version >= p.Version {
		return TierState{a.tier.Tier, a.tier.Version, false}, nil
	}
	a.tier = &TierState{p.Tier, p.Version, true}
	return *a.tier, nil
}

type differential struct {
	t        *testing.T
	ctx      context.Context
	rdb      *redis.Client
	rng      *rand.Rand
	clock    *fakeClock
	full     view
	noPro    view
	shortTTL view
	accounts []*modelAccount
	seed     uint64
	stream   int
	op       int
	trace    []string
	seen     map[string]int
}

const traceLen = 25

func (d *differential) log(format string, args ...any) {
	line := fmt.Sprintf("#%d %s ", d.op, d.clock.now().Format("2006-01-02T15:04:05.000")) + fmt.Sprintf(format, args...)
	d.trace = append(d.trace, line)
	if len(d.trace) > traceLen {
		d.trace = d.trace[1:]
	}
}

func (d *differential) fail(format string, args ...any) {
	d.t.Helper()
	d.t.Fatalf("seed %d, stream %d, op %d: %s\nlast %d ops:\n  %s\nrerun: go test ./internal/budget -run 'TestDifferential/streams/%d$' -diff.seed=%d",
		d.seed, d.stream, d.op, fmt.Sprintf(format, args...), len(d.trace), strings.Join(d.trace, "\n  "), d.stream, d.seed)
}

// The operations are split across independent streams. They share only Redis, and each
// account has its own hash tag, so they run in parallel and a run waits on one stream's
// round trips instead of all of them.
const diffStreams = 4

func TestDifferential(t *testing.T) {
	var (
		mu   sync.Mutex
		seen = map[string]int{}
		ran  int
	)
	t.Run("streams", func(t *testing.T) {
		for s := range diffStreams {
			t.Run(strconv.Itoa(s), func(t *testing.T) {
				t.Parallel()
				d := newDifferential(t, *diffSeed, s)
				d.run(*diffOps / diffStreams)
				mu.Lock()
				defer mu.Unlock()
				ran++
				for k, v := range d.seen {
					seen[k] += v
				}
			})
		}
	})
	if t.Failed() || ran < diffStreams {
		return
	}

	t.Logf("seed %d, %d ops: %v", *diffSeed, *diffOps, seen)
	var missing []string
	for _, k := range []string{
		"admitted", "admitted exactly to a cap", "refused " + string(DayCap), "refused " + string(MonthCap), "refused " + string(ModelNotInTier),
		"refused " + string(ExceedsPeriod), "admitted under default after stored tier left config",
		"settle actual", "settle actual at a fallback target", "settle at a target's worst case", "settle nothing", "settle reserved", "settle bound violated", "settle after settle",
		"settle after expiry", "settle in a later day", "settle in a later month", "expired by delete", "expired by ttl",
		"tier applied", "tier stale", "tier equal", "tier unknown", "tier invalid version",
	} {
		if seen[k] == 0 {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		t.Errorf("seed %d never exercised %q; tune the generator", *diffSeed, missing)
	}
}

func newDifferential(t *testing.T, seed uint64, stream int) *differential {
	rdb := newClient(t)
	clock := clockAt(time.Date(2096, 1, 30, 22, 0, 0, 0, time.UTC))
	fullPolicy := mustPolicy(t, diffHead+diffFree+diffPro+diffTeam)
	d := &differential{
		t:     t,
		ctx:   context.Background(),
		rdb:   rdb,
		rng:   rand.New(rand.NewPCG(seed, uint64(stream))),
		clock: clock,
		full:  view{"full", New(Config{Redis: rdb, Policy: fullPolicy, Now: clock.now}), []string{"free", "pro", "team"}},
		noPro: view{"no-pro", newBudget(t, rdb, diffHead+diffFree+diffTeam, clock), []string{"free", "team"}},
		shortTTL: view{"short-ttl", New(Config{Redis: rdb, Policy: fullPolicy, HoldTTL: 10 * time.Millisecond, Now: clock.now}),
			[]string{"free", "pro", "team"}},
		seed:   seed,
		stream: stream,
		seen:   map[string]int{},
	}
	for i := range 3 {
		d.accounts = append(d.accounts, &modelAccount{
			acct:     Account{App: "riven", User: fmt.Sprintf("diff-%d-%d-%d", time.Now().UnixNano(), stream, i)},
			ceiling:  map[string]Nanos{},
			excess:   map[string]Nanos{},
			expireAt: map[string]time.Time{},
		})
	}
	return d
}

func (d *differential) run(ops int) {
	for d.op = range ops {
		a := d.accounts[d.rng.IntN(len(d.accounts))]
		switch r := d.rng.IntN(100); {
		case r < 45:
			d.admit(a)
		case r < 75:
			d.settle(a)
		case r < 80:
			d.expire(a)
		case r < 88:
			d.setTier(a)
		default:
			d.moveClock()
			a = nil
		}
		// Every op touches at most one account. Sweeping all of them now and then would
		// catch a script that wrote outside its own hash tag.
		switch {
		case d.op%100 == 99:
			d.check(d.accounts...)
		case a != nil:
			d.check(a)
		}
	}
	d.check(d.accounts...)
}

func (d *differential) demand() Demand {
	dm := Demand{Route: "small", N: d.rng.Int64N(4)}
	switch r := d.rng.IntN(100); {
	case r < 20:
		dm.Route = "big"
	case r < 40:
		dm.Route = "both"
	case r < 45:
		dm.Route = "unpriced"
	}
	for _, m := range modelRoutes[dm.Route] {
		in := d.rng.Int64N(1500)
		switch r := d.rng.IntN(100); {
		case r < 1:
			in = 1<<40 + d.rng.Int64N(1<<40)
		case r < 9:
			in = d.rng.Int64N(200_000)
		}
		dm.Targets = append(dm.Targets, TargetDemand{m, in})
	}
	if d.rng.IntN(100) < 60 {
		dm.MaxOutputTokens = ptr(d.rng.Int64N(2500))
	}
	return dm
}

// edgeDemand asks for exactly the room left in the tighter period, or 1000 nano-dollars
// more. Random amounts almost never land on a cap, so an off-by-one would go unseen.
func (d *differential) edgeDemand(a *modelAccount, v view) Demand {
	t := modelTiers[a.tierFor(v)]
	day, month := periodKeys(a.acct, d.clock.now())
	c := a.counters()
	room := min(t.dayCap-c[day], t.monthCap-c[month])
	// small costs 1000 per input token plus 2000 for the single output token.
	in := max(0, int64(room-2000)/1000) + d.rng.Int64N(2)
	return Demand{Route: "small", Targets: []TargetDemand{{"small", in}}, MaxOutputTokens: ptr(1)}
}

func (d *differential) admit(a *modelAccount) {
	v := d.full
	switch r := d.rng.IntN(100); {
	case r < 1:
		v = d.shortTTL
	case r < 16:
		v = d.noPro
	}
	dm := d.demand()
	if d.rng.IntN(100) < 10 {
		dm = d.edgeDemand(a, v)
	}
	now := d.clock.now()
	want, mh := a.admit(v, dm, now)

	var got admitResult
	h, err := v.b.Admit(d.ctx, a.acct, dm)
	var refusal *Refusal
	switch {
	case err == nil:
		got.MaxOut = h.MaxOutputTokens()
	case errors.As(err, &refusal):
		got = admitResult{Kind: refusal.Kind, Tier: refusal.Tier, RetryAfter: refusal.RetryAfter}
	default:
		d.log("admit %s via %s %s -> error %v", a.acct.User, v.name, fmtDemand(dm), err)
		d.fail("admit returned a non-refusal error: %v", err)
	}
	if mh != nil {
		mh.id = fmt.Sprintf("%s/h%d", a.acct.User[len(a.acct.User)-1:], len(a.holds)-1)
	}
	d.log("admit %s via %s %s -> model %+v, redis %+v%s", a.acct.User[len(a.acct.User)-1:], v.name, fmtDemand(dm), want, got, holdLabel(mh))
	if got != want {
		d.fail("admit decision: redis %+v, model %+v", got, want)
	}
	if mh == nil {
		d.seen["refused "+string(want.Kind)]++
		return
	}
	mh.real = h
	d.seen["admitted"]++
	t, c := modelTiers[a.tierFor(v)], a.counters()
	if c[mh.day] == t.dayCap || c[mh.month] == t.monthCap {
		d.seen["admitted exactly to a cap"]++
	}
	if v.name == "no-pro" && a.tier != nil && a.tier.Tier == "pro" {
		d.seen["admitted under default after stored tier left config"]++
	}
	if v.name == "short-ttl" {
		// Wait for Redis to drop the key rather than for a fixed margin over the TTL, which
		// a loaded machine can overrun.
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if n, err := d.rdb.Exists(d.ctx, h.key).Result(); err == nil && n == 0 {
				break
			} else if time.Now().After(deadline) {
				d.fail("hold %s still exists %s after its 10ms TTL (exists %d, err %v)", mh.id, time.Since(deadline.Add(-5*time.Second)), n, err)
			}
		}
		mh.state = expired
		d.seen["expired by ttl"]++
		d.log("hold %s expired by its 10ms TTL", mh.id)
	}
}

func holdLabel(h *modelHold) string {
	if h == nil {
		return ""
	}
	return " as " + h.id
}

func fmtDemand(dm Demand) string {
	out := "nil"
	if dm.MaxOutputTokens != nil {
		out = strconv.FormatInt(*dm.MaxOutputTokens, 10)
	}
	return fmt.Sprintf("{%s %v out=%s n=%d}", dm.Route, dm.Targets, out, dm.N)
}

func (d *differential) pickHold(a *modelAccount) *modelHold {
	if l := a.live(); len(l) > 0 && d.rng.IntN(100) < 70 {
		return l[d.rng.IntN(len(l))]
	}
	if len(a.holds) == 0 {
		return nil
	}
	return a.holds[d.rng.IntN(len(a.holds))]
}

func (d *differential) settle(a *modelAccount) {
	h := d.pickHold(a)
	if h == nil {
		return
	}
	kind := settleActual
	switch r := d.rng.IntN(100); {
	case r < 20:
		kind = settleNothing
	case r < 40:
		kind = settleReserved
	}
	// Any target of the hold may be the one that served it.
	ti := d.rng.IntN(len(h.demand.Targets))
	target := h.demand.Targets[ti]
	var u Usage
	inBounds := true
	if kind == settleActual {
		in, outMax := target.InputTokens, h.maxOut*max(h.demand.N, 1)
		u.Input = d.rng.Int64N(in + 1)
		u.CachedInput = d.rng.Int64N(in - u.Input + 1)
		u.CacheWriteInput = d.rng.Int64N(in - u.Input - u.CachedInput + 1)
		u.Output = d.rng.Int64N(outMax + 1)
		switch r := d.rng.IntN(100); {
		case r < 7:
			u.Output, inBounds = outMax+1+d.rng.Int64N(100), false
		case r < 17:
			// Cache writes are each model's dearest input here.
			u = Usage{CacheWriteInput: in, Output: outMax}
			d.seen["settle at a target's worst case"]++
		}
	}
	before := h.state
	now := d.clock.now()
	day, month := periodKeys(a.acct, now)
	wantViolated := a.settle(h, kind, target.Model, u)

	monthBefore, _ := d.rdb.Get(d.ctx, h.month).Int64()
	rec := h.real.Settle(d.ctx, kind.charge(target.Model, u))
	if before == live && inBounds && rec.Result == Overran {
		d.fail("usage within %s's bounds overran the reservation", target.Model)
	}
	if kind == settleActual && before == live && ti > 0 {
		d.seen["settle actual at a fallback target"]++
	}
	monthAfter, _ := d.rdb.Get(d.ctx, h.month).Int64()
	d.log("settle %s %s %+v (was %s) -> model violated=%t, redis %s charged=%d err=%v", h.id, kind, u, before, wantViolated, rec.Result, rec.Charged, rec.Err)
	want := Settled
	switch {
	case before == expired:
		want = Expired
	case wantViolated:
		want = Overran
	}
	if rec.Result != want {
		d.fail("settle result: redis %s, model %s", rec.Result, want)
	}
	if rec.HoldID != h.real.ID() || rec.Tier != h.tier || rec.Reserved != h.amount {
		d.fail("receipt names hold %s tier %q reserved %d, want %s %q %d", rec.HoldID, rec.Tier, rec.Reserved, h.real.ID(), h.tier, h.amount)
	}
	if want != Expired && rec.Charged != h.actual {
		d.fail("receipt charged %d, model charged %d", rec.Charged, h.actual)
	}
	wantDelta := rec.Charged - rec.Reserved
	if before != live {
		wantDelta = 0
	}
	if delta := Nanos(monthAfter - monthBefore); delta != wantDelta {
		d.fail("month counter moved %d, but the receipt says charged %d of reserved %d after a %s hold", delta, rec.Charged, rec.Reserved, before)
	}
	switch before {
	case settled:
		d.seen["settle after settle"]++
	case expired:
		d.seen["settle after expiry"]++
	default:
		d.seen["settle "+kind.String()]++
		if wantViolated {
			d.seen["settle bound violated"]++
		}
		if h.day != day {
			d.seen["settle in a later day"]++
		}
		if h.month != month {
			d.seen["settle in a later month"]++
		}
	}
}

// expire deletes a live hold's key, which is all a TTL expiry does.
func (d *differential) expire(a *modelAccount) {
	l := a.live()
	if len(l) == 0 {
		return
	}
	h := l[d.rng.IntN(len(l))]
	h.state = expired
	d.log("expire %s", h.id)
	if err := d.rdb.Del(d.ctx, h.real.key).Err(); err != nil {
		d.fail("DEL %s: %v", h.real.key, err)
	}
	d.seen["expired by delete"]++
}

func (d *differential) setTier(a *modelAccount) {
	v := d.full
	if d.rng.IntN(100) < 15 {
		v = d.noPro
	}
	names := []string{"free", "pro", "pro", "team", "gold"}
	p := TierPush{Tier: names[d.rng.IntN(len(names))], Version: 1 + d.rng.Int64N(5)}
	if a.tier != nil {
		switch r := d.rng.IntN(100); {
		case r < 50:
			p.Version = a.tier.Version + 1 + d.rng.Int64N(3)
		case r < 70:
			p.Version = a.tier.Version
		case r < 97:
			p.Version = max(1, a.tier.Version-1-d.rng.Int64N(3))
		default:
			p.Version = 0
		}
	}
	prev := a.tier
	want, wantErr := a.setTier(v, p)
	got, err := v.b.SetTier(d.ctx, a.acct, p)
	d.log("set tier %s via %s %+v -> model %+v %v, redis %+v %v", a.acct.User[len(a.acct.User)-1:], v.name, p, want, wantErr, got, err)
	switch {
	case wantErr != nil:
		if !errors.Is(err, wantErr) {
			d.fail("set tier error: redis %v, model %v", err, wantErr)
		}
		if errors.Is(wantErr, ErrUnknownTier) {
			d.seen["tier unknown"]++
		} else {
			d.seen["tier invalid version"]++
		}
		return
	case err != nil:
		d.fail("set tier: redis error %v, model %+v", err, want)
	case got != want:
		d.fail("set tier: redis %+v, model %+v", got, want)
	}
	switch {
	case want.Applied:
		d.seen["tier applied"]++
	case prev.Version == p.Version:
		d.seen["tier equal"]++
	default:
		d.seen["tier stale"]++
	}
}

// moveClock walks the gateway clock forward through midnights and month ends, with an
// occasional step back the size of replica clock skew. The start date is far enough in
// the future that the counters' PEXPIREAT, which uses this clock, never deletes them.
func (d *differential) moveClock() {
	now := d.clock.now()
	jitter := func(upTo time.Duration) time.Duration { return time.Duration(d.rng.Int64N(int64(upTo))) }
	var next time.Time
	switch r := d.rng.IntN(100); {
	case r < 45:
		next = now.Add(time.Second + jitter(3*time.Hour))
	case r < 72:
		next = startOfNextDay(now).Add(-time.Millisecond - jitter(2*time.Second))
	case r < 75:
		next = startOfNextMonth(now).Add(-time.Millisecond - jitter(2*time.Second))
	case r < 93:
		next = now.Add(jitter(5 * time.Second))
	default:
		next = now.Add(-jitter(3 * time.Second))
	}
	d.clock.set(next)
	d.log("clock %s -> %s", now.Format(time.RFC3339Nano), next.Format(time.RFC3339Nano))
}

// check reads every key of the accounts in one round trip and compares it with the model.
func (d *differential) check(accounts ...*modelAccount) {
	type reads struct {
		keys    *redis.StringSliceCmd
		tier    *redis.MapStringStringCmd
		periods []string
		values  *redis.SliceCmd
		expires []*redis.DurationCmd
	}
	pipe := d.rdb.Pipeline()
	all := make([]reads, len(accounts))
	for i, a := range accounts {
		r := &all[i]
		r.keys = pipe.Keys(d.ctx, docKey(a.acct, "*"))
		r.tier = pipe.HGetAll(d.ctx, docKey(a.acct, "tier"))
		r.periods = slices.Sorted(maps.Keys(a.counters()))
		if len(r.periods) > 0 {
			r.values = pipe.MGet(d.ctx, r.periods...)
		}
		for _, p := range r.periods {
			r.expires = append(r.expires, pipe.PExpireTime(d.ctx, p))
		}
	}
	if _, err := pipe.Exec(d.ctx); err != nil {
		d.fail("reading Redis state: %v", err)
	}

	for i, a := range accounts {
		r := all[i]
		wantTier := map[string]string{}
		if a.tier != nil {
			wantTier = map[string]string{"name": a.tier.Tier, "version": strconv.FormatInt(a.tier.Version, 10)}
		}
		if got := r.tier.Val(); !maps.Equal(got, wantTier) {
			d.fail("%s stored tier: redis %v, model %v", a.acct.User, got, wantTier)
		}

		var gotPeriods, gotHolds, wantHolds []string
		prefix := docKey(a.acct, "")
		for _, k := range r.keys.Val() {
			suffix := strings.TrimPrefix(k, prefix)
			switch {
			case strings.HasPrefix(suffix, "d:"), strings.HasPrefix(suffix, "m:"):
				gotPeriods = append(gotPeriods, k)
			case strings.HasPrefix(suffix, "h:"):
				gotHolds = append(gotHolds, k)
			case suffix != "tier" && suffix != "rate":
				d.fail("unexpected key %s", k)
			}
		}
		slices.Sort(gotPeriods)
		if !slices.Equal(gotPeriods, r.periods) {
			d.fail("%s period keys: redis %v, model %v", a.acct.User, gotPeriods, r.periods)
		}
		for _, h := range a.holds {
			if h.state != expired {
				wantHolds = append(wantHolds, h.real.key)
			}
		}
		slices.Sort(gotHolds)
		slices.Sort(wantHolds)
		if !slices.Equal(gotHolds, wantHolds) {
			var extra, missing []string
			for _, k := range gotHolds {
				if !slices.Contains(wantHolds, k) {
					for _, h := range a.holds {
						if h.real != nil && h.real.key == k {
							k = fmt.Sprintf("%s (model %s, ttl %s)", h.id, h.state, d.rdb.PTTL(d.ctx, k).Val())
						}
					}
					extra = append(extra, k)
				}
			}
			for _, k := range wantHolds {
				if !slices.Contains(gotHolds, k) {
					missing = append(missing, k)
				}
			}
			d.fail("%s hold keys (live, or settled and kept to answer a replay): only in redis %v, only in the model %v", a.acct.User, extra, missing)
		}

		if r.values == nil {
			continue
		}
		counters := a.counters()
		for j, v := range r.values.Val() {
			p := r.periods[j]
			s, _ := v.(string)
			got, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				d.fail("%s = %v, not an integer", p, v)
			}
			if Nanos(got) != counters[p] {
				d.fail("%s = %d, but settled actuals plus unsettled reservations charged to it are %d", p, got, counters[p])
			}
			if Nanos(got) > a.ceiling[p]+a.excess[p] {
				d.fail("%s = %d is above its cap %d plus reported bound violations %d", p, got, a.ceiling[p], a.excess[p])
			}
			if got := time.UnixMilli(r.expires[j].Val().Milliseconds()).UTC(); !got.Equal(a.expireAt[p]) {
				d.fail("%s expires at %s, want %s", p, got, a.expireAt[p])
			}
		}
	}
}
