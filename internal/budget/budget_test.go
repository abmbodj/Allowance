package budget

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"
)

const proTier = `
      pro:
        rate: {requests: 1000, per: 1s, burst: 1000}
        daily_cap: "0.1"
        monthly_cap: "10"
        completion_tokens: {default: 500, max: 1000}
        models: [small, big]`

// small costs 1000 nano-dollars per input token and 2000 per output token, so the free
// tier's default demand of 100 input tokens reserves 300,000 and its daily cap fits 10.
const redisPolicyHead = `
models:
  small: {input: "1", cached_input: "0.5", output: "2", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
  big: {input: "10", output: "20", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
apps:
  locy:
    default_tier: slow
    tiers:
      slow:
        rate: {requests: 5, per: 1s, burst: 3}
        daily_cap: "1"
        monthly_cap: "1"
        completion_tokens: {default: 100, max: 100}
        models: [small]
  riven:
    default_tier: free
    tiers:
      free:
        rate: {requests: 1000, per: 1s, burst: 1000}
        daily_cap: "0.003"
        monthly_cap: "1"
        completion_tokens: {default: 100, max: 100}
        models: [small]`

const (
	freeAmount   = 100*1000 + 100*2000
	freeDailyCap = 3_000_000
)

var small = one("small", 100)

// noon is today at 12:00 UTC. Period keys expire on real time, so a fixed past date
// would make Redis drop every counter on creation.
var noon = func() time.Time {
	n := time.Now().UTC()
	return time.Date(n.Year(), n.Month(), n.Day(), 12, 0, 0, 0, time.UTC)
}()

var (
	today      = "d:" + noon.Format(time.DateOnly)
	thisMonth  = "m:" + noon.Format("2006-01")
	monthStart = time.Date(noon.Year(), noon.Month(), 1, 0, 0, 0, 0, time.UTC)
	nextMonth  = monthStart.AddDate(0, 1, 0)
)

var container struct {
	once sync.Once
	c    *tcredis.RedisContainer
	addr string
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if container.c != nil {
		container.c.Terminate(context.Background())
	}
	os.Exit(code)
}

func newClient(t *testing.T) *redis.Client {
	t.Helper()
	container.once.Do(func() {
		ctx := context.Background()
		container.c, container.err = tcredis.Run(ctx, "redis:7.4")
		if container.err == nil {
			container.addr, container.err = container.c.ConnectionString(ctx)
		}
	})
	if container.err != nil {
		t.Fatal(container.err)
	}
	opt, err := redis.ParseURL(container.addr)
	if err != nil {
		t.Fatal(err)
	}
	c := redis.NewClient(opt)
	t.Cleanup(func() { c.Close() })
	return c
}

type fakeClock struct{ ns atomic.Int64 }

func clockAt(t time.Time) *fakeClock {
	c := &fakeClock{}
	c.set(t)
	return c
}
func (c *fakeClock) set(t time.Time) { c.ns.Store(t.UnixNano()) }
func (c *fakeClock) now() time.Time  { return time.Unix(0, c.ns.Load()).UTC() }

func newBudget(t *testing.T, rdb redis.Scripter, yaml string, clock *fakeClock) *Budget {
	t.Helper()
	return New(Config{Redis: rdb, Policy: mustPolicy(t, yaml), Now: clock.now})
}

// counter reads a period counter, failing the test when it doesn't exist.
func counter(t *testing.T, rdb *redis.Client, key string) int64 {
	t.Helper()
	n, err := rdb.Get(context.Background(), key).Int64()
	if err != nil {
		t.Fatalf("GET %s: %v", key, err)
	}
	return n
}

// account is unique per call, so runs sharing the container never share counters.
func account(t *testing.T, app string) Account {
	return Account{App: app, User: fmt.Sprintf("%s-%d", t.Name(), time.Now().UnixNano())}
}

// docKey is the key layout from docs/design/m3-budgets.md.
func docKey(a Account, suffix string) string {
	return fmt.Sprintf("alw:{%s:%s}:%s", a.App, a.User, suffix)
}

func mustAdmit(t *testing.T, b *Budget, acct Account, d Demand) *Hold {
	t.Helper()
	h, err := b.Admit(context.Background(), acct, d)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func wantRefusal(t *testing.T, err error, kind RefusalKind) *Refusal {
	t.Helper()
	var r *Refusal
	if !errors.As(err, &r) || r.Kind != kind {
		t.Fatalf("got %v, want a %s refusal", err, kind)
	}
	return r
}

func TestContention_100ParallelAtEdge(t *testing.T) {
	ctx := context.Background()
	clock := clockAt(noon)
	var budgets []*Budget
	for range 3 {
		budgets = append(budgets, newBudget(t, newClient(t), redisPolicyHead, clock))
	}
	acct := account(t, "riven")
	dayKey := docKey(acct, today)
	reader := newClient(t)

	var peak int64
	stop := make(chan struct{})
	polled := make(chan struct{})
	go func() {
		defer close(polled)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if n, err := reader.Get(ctx, dayKey).Int64(); err == nil {
				peak = max(peak, n)
			}
		}
	}()

	var (
		mu       sync.Mutex
		admitted = map[int]*Hold{}
		refused  []*Refusal
		ready    sync.WaitGroup
		done     sync.WaitGroup
	)
	start := make(chan struct{})
	for i := range 100 {
		ready.Add(1)
		done.Add(1)
		go func() {
			defer done.Done()
			ready.Done()
			<-start
			h, err := budgets[i%3].Admit(ctx, acct, small)
			mu.Lock()
			defer mu.Unlock()
			var r *Refusal
			switch {
			case err == nil:
				admitted[i] = h
			case errors.As(err, &r):
				refused = append(refused, r)
			default:
				t.Error(err)
			}
		}()
	}
	ready.Wait()
	close(start)
	done.Wait()
	close(stop)
	<-polled

	if len(admitted) != 10 || len(refused) != 90 {
		t.Fatalf("admitted %d and refused %d, want 10 and 90", len(admitted), len(refused))
	}
	for _, r := range refused {
		if r.Kind != DayCap || r.RetryAfter != 12*time.Hour {
			t.Fatalf("refusal %+v, want day cap with 12h until UTC midnight", r)
		}
	}
	if peak > freeDailyCap {
		t.Fatalf("poller saw the day counter at %d, above the cap %d", peak, freeDailyCap)
	}
	if got := counter(t, reader, dayKey); got != freeDailyCap {
		t.Fatalf("day counter after admission %d, want %d", got, freeDailyCap)
	}

	var want int64
	for i, h := range admitted {
		u := Usage{Input: int64(i), CachedInput: 3, Output: int64(i % 7)}
		want += int64(i)*1000 + 3*500 + int64(i%7)*2000
		if rec := h.Settle(ctx, Actual("small", u)); rec.Result != Settled {
			t.Fatalf("settle %+v, want settled", rec)
		}
	}
	if got := counter(t, reader, dayKey); got != want {
		t.Fatalf("day counter after settling %d, want the sum of actual costs %d", got, want)
	}
	if got := counter(t, reader, docKey(acct, thisMonth)); got != want {
		t.Fatalf("month counter after settling %d, want %d", got, want)
	}
}

func TestSettle(t *testing.T) {
	ctx := context.Background()
	rdb := newClient(t)
	b := newBudget(t, rdb, redisPolicyHead, clockAt(noon))
	settled := func(t *testing.T, c Charge) (int64, Receipt) {
		acct := account(t, "riven")
		rec := mustAdmit(t, b, acct, small).Settle(ctx, c)
		return counter(t, rdb, docKey(acct, today)), rec
	}

	t.Run("actual, then repeats return the first charge and change nothing", func(t *testing.T) {
		acct := account(t, "riven")
		h := mustAdmit(t, b, acct, small)
		rec := h.Settle(ctx, Actual("small", Usage{Output: 10}))
		want := Receipt{HoldID: h.ID(), Tier: "free", Month: monthStart,
			Reserved: freeAmount, Usage: &Usage{Output: 10}, Cost: 20_000, Charged: 20_000, Result: Settled}
		if rec.Usage == nil || *rec.Usage != *want.Usage {
			t.Fatalf("receipt usage %v, want %v", rec.Usage, want.Usage)
		}
		rec.Usage = want.Usage
		if rec != want {
			t.Fatalf("receipt %+v, want %+v", rec, want)
		}
		if len(h.ID()) != 32 {
			t.Fatalf("hold id %q, want 32 hex characters", h.ID())
		}
		if ttl := rdb.PTTL(ctx, h.key).Val(); ttl <= 0 || ttl > DefaultHoldTTL {
			t.Fatalf("settled hold has ttl %s, want it to expire within the hold lifetime", ttl)
		}
		for _, c := range []Charge{Actual("small", Usage{Output: 50}), Nothing(), Reserved()} {
			if rec := h.Settle(ctx, c); rec.Result != Settled || rec.Charged != 20_000 {
				t.Fatalf("repeat settle %+v, want the first settle's result and charge 20000", rec)
			}
			if got := counter(t, rdb, docKey(acct, today)); got != 20_000 {
				t.Fatalf("day counter %d after %+v, want the first settle's 20000", got, c)
			}
		}
	})
	t.Run("a repeat of an overrun is still an overrun", func(t *testing.T) {
		h := mustAdmit(t, b, account(t, "riven"), small)
		first := h.Settle(ctx, Actual("small", Usage{Output: 1000}))
		again := h.Settle(ctx, Nothing())
		if first.Result != Overran || again.Result != Overran || again.Charged != 2_000_000 {
			t.Fatalf("first %+v, repeat %+v, want both overran with charge 2000000", first, again)
		}
	})
	t.Run("nothing refunds", func(t *testing.T) {
		if got, rec := settled(t, Nothing()); rec.Result != Settled || rec.Charged != 0 || rec.Usage != nil || got != 0 {
			t.Fatalf("counter %d, receipt %+v, want 0 charged and no usage", got, rec)
		}
	})
	t.Run("reserved keeps the reservation", func(t *testing.T) {
		if got, rec := settled(t, Reserved()); rec.Result != Settled || rec.Charged != freeAmount || got != freeAmount {
			t.Fatalf("counter %d, receipt %+v, want %d", got, rec, freeAmount)
		}
	})
	t.Run("overrun charges the excess and reports it", func(t *testing.T) {
		got, rec := settled(t, Actual("small", Usage{Output: 1000}))
		if rec.Result != Overran || rec.Charged != 2_000_000 || got != 2_000_000 {
			t.Fatalf("counter %d, receipt %+v, want 2000000 overran", got, rec)
		}
	})
	t.Run("usage that overflows keeps the reservation", func(t *testing.T) {
		got, rec := settled(t, Actual("small", Usage{Output: 1 << 62}))
		if rec.Result != Settled || rec.Usage != nil || rec.Charged != freeAmount || got != freeAmount {
			t.Fatalf("counter %d, receipt %+v, want the reservation %d charged and no usage", got, rec, freeAmount)
		}
	})
	t.Run("usage at a model the hold did not reserve for keeps the reservation", func(t *testing.T) {
		got, rec := settled(t, Actual("big", Usage{Output: 1}))
		if rec.Result != Settled || rec.Usage != nil || rec.Charged != freeAmount || got != freeAmount {
			t.Fatalf("counter %d, receipt %+v, want the reservation %d charged and no usage", got, rec, freeAmount)
		}
	})
	t.Run("after expiry keeps the full charge", func(t *testing.T) {
		short := New(Config{Redis: rdb, Policy: b.policy, HoldTTL: 50 * time.Millisecond, Now: b.now})
		acct := account(t, "riven")
		h := mustAdmit(t, short, acct, small)
		time.Sleep(200 * time.Millisecond)
		if rec := h.Settle(ctx, Nothing()); rec.Result != Expired || rec.Charged != freeAmount {
			t.Fatalf("receipt %+v, want expired with the full reservation", rec)
		}
		if got := counter(t, rdb, docKey(acct, today)); got != freeAmount {
			t.Fatalf("counter %d, want the full reservation %d", got, freeAmount)
		}
	})
	t.Run("unreachable Redis is unconfirmed", func(t *testing.T) {
		h := mustAdmit(t, b, account(t, "riven"), small)
		dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
		defer dead.Close()
		h.b = New(Config{Redis: dead, Policy: b.policy, Now: b.now})
		rec := h.Settle(ctx, Nothing())
		if rec.Result != Unconfirmed || rec.Err == nil || rec.Charged != freeAmount {
			t.Fatalf("receipt %+v, want unconfirmed with the reservation as the charge", rec)
		}
	})
}

func TestSetTier(t *testing.T) {
	ctx := context.Background()
	rdb := newClient(t)
	clock := clockAt(noon)
	b := newBudget(t, rdb, redisPolicyHead+proTier, clock)

	t.Run("newer applies, older and equal return the winner", func(t *testing.T) {
		acct := account(t, "riven")
		for _, step := range []struct {
			push TierPush
			want TierState
		}{
			{TierPush{"pro", 10}, TierState{"pro", 10, true}},
			{TierPush{"free", 5}, TierState{"pro", 10, false}},
			{TierPush{"free", 10}, TierState{"pro", 10, false}},
			{TierPush{"free", 11}, TierState{"free", 11, true}},
		} {
			got, err := b.SetTier(ctx, acct, step.push)
			if err != nil || got != step.want {
				t.Fatalf("push %+v: got %+v, %v, want %+v", step.push, got, err, step.want)
			}
		}
	})
	t.Run("invalid pushes are rejected", func(t *testing.T) {
		acct := account(t, "riven")
		if _, err := b.SetTier(ctx, acct, TierPush{"gold", 1}); !errors.Is(err, ErrUnknownTier) {
			t.Errorf("unknown tier: got %v", err)
		}
		if _, err := b.SetTier(ctx, acct, TierPush{"slow", 1}); !errors.Is(err, ErrUnknownTier) {
			t.Errorf("another app's tier: got %v", err)
		}
		if _, err := b.SetTier(ctx, acct, TierPush{"pro", 0}); !errors.Is(err, ErrInvalidVersion) {
			t.Errorf("version 0: got %v", err)
		}
	})
	t.Run("admission uses the pushed tier", func(t *testing.T) {
		acct := account(t, "riven")
		large := one("small", 5000)
		_, err := b.Admit(ctx, acct, large)
		wantRefusal(t, err, ExceedsPeriod)
		_, err = b.Admit(ctx, acct, one("big", 0))
		wantRefusal(t, err, ModelNotInTier)

		if _, err := b.SetTier(ctx, acct, TierPush{"pro", 1}); err != nil {
			t.Fatal(err)
		}
		if h := mustAdmit(t, b, acct, large); h.MaxOutputTokens() != 500 {
			t.Fatalf("max output %d, want pro's default 500", h.MaxOutputTokens())
		}
		mustAdmit(t, b, acct, one("big", 0))
		if got := counter(t, rdb, docKey(acct, today)); got != 5000*1000+500*2000+500*20_000 {
			t.Fatalf("day counter %d, want both pro reservations", got)
		}
	})
	t.Run("a stored tier missing from the config falls back to the default", func(t *testing.T) {
		acct := account(t, "riven")
		if _, err := b.SetTier(ctx, acct, TierPush{"pro", 1}); err != nil {
			t.Fatal(err)
		}
		withoutPro := newBudget(t, rdb, redisPolicyHead, clock)
		if h := mustAdmit(t, withoutPro, acct, small); h.MaxOutputTokens() != 100 {
			t.Fatalf("max output %d, want free's 100", h.MaxOutputTokens())
		}
	})
}

func TestRate_BurstThenOneSlotPerInterval(t *testing.T) {
	ctx := context.Background()
	b := newBudget(t, newClient(t), redisPolicyHead, clockAt(noon))
	acct := account(t, "locy")
	for range 3 {
		mustAdmit(t, b, acct, small)
	}
	var wait time.Duration
	for range 10 {
		_, err := b.Admit(ctx, acct, small)
		wait = wantRefusal(t, err, RateLimited).RetryAfter
		if wait <= 0 || wait > 200*time.Millisecond {
			t.Fatalf("retry after %s, want within one 200ms interval", wait)
		}
	}
	time.Sleep(wait + 20*time.Millisecond)
	mustAdmit(t, b, acct, small)
	_, err := b.Admit(ctx, acct, small)
	wantRefusal(t, err, RateLimited)
}

func TestSettle_AcrossMidnightUsesTheAdmissionPeriod(t *testing.T) {
	ctx := context.Background()
	rdb := newClient(t)
	clock := clockAt(nextMonth.Add(-time.Second))
	b := newBudget(t, rdb, redisPolicyHead, clock)
	acct := account(t, "riven")

	h := mustAdmit(t, b, acct, small)
	clock.set(nextMonth.Add(5 * time.Second))
	if rec := h.Settle(ctx, Actual("small", Usage{Output: 7})); rec.Result != Settled || !rec.Month.Equal(monthStart) {
		t.Fatalf("receipt %+v, want settled to November", rec)
	}
	for _, key := range []string{"d:" + nextMonth.AddDate(0, 0, -1).Format(time.DateOnly), thisMonth} {
		if got := counter(t, rdb, docKey(acct, key)); got != 14_000 {
			t.Fatalf("%s %d, want the actual cost 14000", key, got)
		}
	}
	for _, key := range []string{"d:" + nextMonth.Format(time.DateOnly), "m:" + nextMonth.Format("2006-01")} {
		if n, _ := rdb.Exists(ctx, docKey(acct, key)).Result(); n != 0 {
			t.Fatalf("%s exists, want the settle to leave the new period alone", key)
		}
	}
}

func TestAdmit_RetryAfterAmbiguousFailureChargesOnce(t *testing.T) {
	rdb := newClient(t)
	var evals atomic.Int64
	flaky := newClient(t)
	flaky.AddHook(lostReply{n: &evals})
	b := newBudget(t, flaky, redisPolicyHead, clockAt(noon))
	acct := account(t, "riven")

	mustAdmit(t, b, acct, small)
	if evals.Load() != 2 {
		t.Fatalf("reserve succeeded %d times in Redis, want the ambiguous attempt and one retry", evals.Load())
	}
	if got := counter(t, rdb, docKey(acct, today)); got != freeAmount {
		t.Fatalf("day counter %d, want one reservation %d", got, freeAmount)
	}
	mustAdmit(t, b, acct, small)
	if got := counter(t, rdb, docKey(acct, today)); got != 2*freeAmount {
		t.Fatalf("day counter %d, want a second hold to charge again", got)
	}
}

// lostReply lets the first script call with the given number of keys (any, when zero)
// succeed in Redis, runs between, then reports a network error, the way a connection that
// drops after the write looks to the caller.
type lostReply struct {
	n       *atomic.Int64
	keys    int
	between func()
}

func (l lostReply) DialHook(next redis.DialHook) redis.DialHook { return next }
func (l lostReply) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (l lostReply) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if name := cmd.Name(); err != nil || (name != "evalsha" && name != "eval") {
			return err
		}
		if l.keys != 0 && cmd.Args()[2] != l.keys {
			return err
		}
		if l.n.Add(1) == 1 {
			if l.between != nil {
				l.between()
			}
			err = fmt.Errorf("read tcp: connection reset by peer")
			cmd.SetErr(err)
		}
		return err
	}
}

func TestSettle_RetryAfterLostReplyReturnsTheFirstResult(t *testing.T) {
	ctx := context.Background()
	rdb := newClient(t)
	var evals atomic.Int64
	flaky := newClient(t)
	flaky.AddHook(lostReply{n: &evals, keys: 3})
	b := newBudget(t, rdb, redisPolicyHead, clockAt(noon))
	acct := account(t, "riven")
	h := mustAdmit(t, b, acct, small)
	h.b = New(Config{Redis: flaky, Policy: b.policy, Now: b.now})

	rec := h.Settle(ctx, Actual("small", Usage{Output: 1000}))
	if evals.Load() != 2 {
		t.Fatalf("settle ran %d times in Redis, want the lost attempt and one retry", evals.Load())
	}
	day := counter(t, rdb, docKey(acct, today))
	if rec.Result != Overran || rec.Charged != 2_000_000 || Nanos(day) != rec.Charged {
		t.Fatalf("receipt %+v with day counter %d, want overran charging what the counter kept, 2000000", rec, day)
	}
}

// dropReply reads the reply to the armed command and then reports EOF, so the command ran
// in Redis and the driver, not Settle, sees the failure and retries it.
type dropReply struct {
	net.Conn
	armed, dropped *atomic.Bool
}

func (c dropReply) Read(p []byte) (int, error) {
	if !c.armed.CompareAndSwap(true, false) {
		return c.Conn.Read(p)
	}
	_, err := c.Conn.Read(p)
	c.Conn.Close()
	c.dropped.Store(true)
	if err != nil {
		return 0, err
	}
	return 0, io.EOF
}

func TestSettle_DriverRetryAfterLostReplyReturnsTheFirstResult(t *testing.T) {
	ctx := context.Background()
	rdb := newClient(t)
	var armed, dropped atomic.Bool
	opt := *rdb.Options()
	opt.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return dropReply{c, &armed, &dropped}, nil
	}
	driver := redis.NewClient(&opt)
	defer driver.Close()
	b := newBudget(t, driver, redisPolicyHead, clockAt(noon))
	acct := account(t, "riven")
	h := mustAdmit(t, b, acct, small)
	if err := settleScript.Load(ctx, driver).Err(); err != nil {
		t.Fatal(err)
	}

	armed.Store(true)
	rec := h.Settle(ctx, Actual("small", Usage{Output: 10}))
	if !dropped.Load() {
		t.Fatal("the reply was never dropped, so the test proved nothing")
	}
	day := counter(t, rdb, docKey(acct, today))
	if rec.Result != Settled || rec.Charged != 20_000 || Nanos(day) != rec.Charged || rec.Err != nil {
		t.Fatalf("receipt %+v with day counter %d, want settled charging what the counter kept, 20000", rec, day)
	}
}

func TestAdmit_ReplayAfterTierPushKeepsTheFirstTierAndAmount(t *testing.T) {
	ctx := context.Background()
	rdb := newClient(t)
	acct := account(t, "riven")
	pusher := newBudget(t, rdb, redisPolicyHead+proTier, clockAt(noon))
	var evals atomic.Int64
	flaky := newClient(t)
	flaky.AddHook(lostReply{n: &evals, between: func() {
		if _, err := pusher.SetTier(ctx, acct, TierPush{"pro", 1}); err != nil {
			t.Error(err)
		}
	}})
	b := newBudget(t, flaky, redisPolicyHead+proTier, clockAt(noon))

	h := mustAdmit(t, b, acct, small)
	if evals.Load() != 2 {
		t.Fatalf("script ran %d times, want the reserve and its replay", evals.Load())
	}
	if h.Tier() != "free" || h.MaxOutputTokens() != 100 {
		t.Fatalf("hold under tier %q with max output %d, want the first attempt's free and 100", h.Tier(), h.MaxOutputTokens())
	}
	rec := h.Settle(ctx, Reserved())
	if rec.Tier != "free" || rec.Reserved != freeAmount || rec.Charged != freeAmount {
		t.Fatalf("receipt %+v, want free tier reserving %d", rec, freeAmount)
	}
	if got := counter(t, rdb, docKey(acct, today)); got != freeAmount {
		t.Fatalf("day counter %d, want the one reservation %d", got, freeAmount)
	}
}
