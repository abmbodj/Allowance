package budget

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

var (
	//go:embed reserve.lua
	reserveLua string
	//go:embed settle.lua
	settleLua string
	//go:embed settier.lua
	settierLua string

	reserveScript = redis.NewScript(reserveLua)
	settleScript  = redis.NewScript(settleLua)
	settierScript = redis.NewScript(settierLua)
)

// DefaultHoldTTL is the 15 minute request lifetime plus the settle retry window and a margin.
const DefaultHoldTTL = 20 * time.Minute

type Config struct {
	Redis  redis.Scripter
	Policy *Policy
	// HoldTTL is how long an unsettled hold lives. Zero means DefaultHoldTTL.
	HoldTTL time.Duration
	// Now picks the UTC day and month a request is charged to. Nil means time.Now.
	Now func() time.Time
}

type Budget struct {
	rdb     redis.Scripter
	policy  *Policy
	holdTTL time.Duration
	now     func() time.Time
}

func New(cfg Config) *Budget {
	b := &Budget{rdb: cfg.Redis, policy: cfg.Policy, holdTTL: cfg.HoldTTL, now: cfg.Now}
	if b.holdTTL == 0 {
		b.holdTTL = DefaultHoldTTL
	}
	if b.now == nil {
		b.now = time.Now
	}
	return b
}

// Ping makes one round trip to Redis. A nil *Budget, which means budgets are off, answers nil.
func (b *Budget) Ping(ctx context.Context) error {
	if b == nil {
		return nil
	}
	return reserveScript.Exists(ctx, b.rdb).Err()
}

// Account is one end user of one app. M1 guarantees User has no ':', '{' or '}'.
type Account struct{ App, User string }

func (a Account) key(suffix string) string {
	return "alw:{" + a.App + ":" + a.User + "}:" + suffix
}

type RefusalKind string

const (
	RateLimited    RefusalKind = "rate"
	DayCap         RefusalKind = "day"
	MonthCap       RefusalKind = "month"
	ModelNotInTier RefusalKind = "model_not_in_tier"
	ExceedsPeriod  RefusalKind = "exceeds_period"
)

// Refusal is the error Admit returns when the account may not spend on this request.
type Refusal struct {
	Kind RefusalKind
	Tier string
	// RetryAfter is zero when waiting never helps.
	RetryAfter time.Duration
}

func (r *Refusal) Error() string {
	return fmt.Sprintf("budget: refused (%s) under tier %q, retry after %s", r.Kind, r.Tier, r.RetryAfter)
}

// Hold is an admitted request's reservation, charged to the day and month it was admitted in.
type Hold struct {
	b                *Budget
	id               string
	key              string
	dayKey, monthKey string
	// month is the first instant (UTC) of the month this hold is charged to.
	month    time.Time
	tier     string
	reserved Nanos
	// prices are those of the Demand's targets, the only models the hold can be charged at.
	prices map[string]price
	maxOut int64
}

// MaxOutputTokens is the per-choice output limit the upstream request must carry.
func (h *Hold) MaxOutputTokens() int64 { return h.maxOut }

// ID is 32 hex characters, unique per hold.
func (h *Hold) ID() string { return h.id }

// Tier is the tier the hold was admitted under.
func (h *Hold) Tier() string { return h.tier }

// Admit reserves d's worst case under the account's tier, or returns a *Refusal.
func (b *Budget) Admit(ctx context.Context, acct Account, d Demand) (*Hold, error) {
	quotes, err := b.policy.quote(acct.App, d)
	if err != nil {
		return nil, err
	}
	now := b.now().UTC()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	nextDay := dayStart.AddDate(0, 0, 1)
	nextMonth := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	var id [16]byte
	rand.Read(id[:])
	h := &Hold{
		b:        b,
		id:       hex.EncodeToString(id[:]),
		dayKey:   acct.key("d:" + now.Format(time.DateOnly)),
		monthKey: acct.key("m:" + now.Format("2006-01")),
		month:    time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC),
		prices:   map[string]price{},
	}
	for _, t := range d.Targets {
		h.prices[t.Model] = b.policy.prices[t.Model]
	}
	h.key = acct.key("h:" + h.id)
	keys := []string{acct.key("tier"), acct.key("rate"), h.dayKey, h.monthKey, h.key}
	args := []any{
		b.policy.apps[acct.App].defaultTier,
		nextDay.AddDate(0, 0, 2).UnixMilli(),
		nextMonth.AddDate(0, 0, 35).UnixMilli(),
		b.holdTTL.Milliseconds(),
		len(quotes),
	}
	for _, q := range quotes {
		args = append(args, q.tier, q.emissionUS, q.toleranceUS, int64(q.dayCap), int64(q.monthCap), int64(q.amount), q.maxOut)
	}

	res, err := reserveScript.Run(ctx, b.rdb, keys, args...).Slice()
	var reply redis.Error
	if err != nil && !errors.As(err, &reply) && ctx.Err() == nil {
		// Reserve is idempotent on the hold id, so a retry after an ambiguous failure
		// can't charge twice.
		res, err = reserveScript.Run(ctx, b.rdb, keys, args...).Slice()
	}
	if err != nil {
		return nil, fmt.Errorf("budget: reserve: %w", err)
	}
	code, tierName, retryMS := res[0].(int64), res[1].(string), res[3].(int64)
	switch code {
	case 0:
		// A replay reports what the first attempt reserved, which a tier push since may
		// no longer match this request's quote.
		h.tier, h.maxOut, h.reserved = tierName, res[2].(int64), Nanos(res[4].(int64))
		return h, nil
	case 1:
		return nil, &Refusal{RateLimited, tierName, time.Duration(retryMS) * time.Millisecond}
	case 2:
		return nil, &Refusal{DayCap, tierName, nextDay.Sub(now)}
	case 3:
		return nil, &Refusal{MonthCap, tierName, nextMonth.Sub(now)}
	case 4:
		return nil, &Refusal{ModelNotInTier, tierName, 0}
	case 5:
		return nil, &Refusal{ExceedsPeriod, tierName, 0}
	}
	return nil, fmt.Errorf("budget: reserve returned unknown code %d", code)
}

// Charge is what a settled hold costs. The zero Charge keeps the full reservation.
type Charge struct {
	kind  chargeKind
	model string
	usage Usage
}

type chargeKind int

const (
	chargeReserved chargeKind = iota
	chargeNothing
	chargeActual
)

// Actual charges usage at the price of the model that served it. Settle keeps the
// reservation, and logs an error, when model is not one the hold reserved for.
func Actual(model string, u Usage) Charge { return Charge{chargeActual, model, u} }

// Nothing refunds the whole reservation.
func Nothing() Charge { return Charge{kind: chargeNothing} }

// Reserved keeps the whole reservation, for when the real cost is unknown.
func Reserved() Charge { return Charge{kind: chargeReserved} }

// SettleResult is what the budget counters did with a hold. Every Settle ends in one of
// these four.
type SettleResult string

const (
	// Settled means the counters now hold Charged in place of the reservation.
	Settled SettleResult = "settled"
	// Overran means settled, but Charged > Reserved. The excess is charged: the price model
	// under-reserved, which is a bug to log loudly.
	Overran SettleResult = "overran"
	// Expired means settle found no hold, so expiry already kept the full reservation and
	// nothing changed.
	Expired SettleResult = "expired"
	// Unconfirmed means every settle attempt failed. Charged assumes the hold expires with
	// the full reservation; if an attempt actually ran, it is off by Reserved - Cost.
	Unconfirmed SettleResult = "unconfirmed"
)

// Receipt is everything a settled hold knows.
type Receipt struct {
	HoldID   string
	Tier     string
	Month    time.Time
	Reserved Nanos
	// Usage is nil when the charge had no usage report (Reserved or Nothing).
	Usage *Usage
	// Cost is the price of *Usage. Meaningful only when Usage != nil.
	Cost    Nanos
	Charged Nanos
	Result  SettleResult
	// Err is the last Redis error, set only when Result is Unconfirmed.
	Err error
}

const settleAttempts = 3

// Settle replaces the reservation with c and reports what the counters kept. A hold
// settles at most once. A repeat, including a retry after a lost reply, changes nothing
// and returns the first settle's Result and Charged, whatever c is. A settle after the
// hold expired changes nothing and returns Expired. Usage and Cost always describe c.
func (h *Hold) Settle(ctx context.Context, c Charge) Receipt {
	rec := Receipt{HoldID: h.id, Tier: h.tier, Month: h.month, Reserved: h.reserved, Charged: h.reserved}
	actual := Nanos(-1)
	switch c.kind {
	case chargeNothing:
		actual = 0
	case chargeActual:
		u := c.usage
		pr, reserved := h.prices[c.model]
		cost, ok := pr.cost(u)
		switch {
		case !reserved:
			slog.Error("budget: usage is for a model the hold did not reserve for, so the reservation is kept", "hold", h.id, "model", c.model, "usage", u)
		case !ok:
			slog.Error("budget: reported usage costs more than 2^53 nano-dollars, so the reservation is kept", "hold", h.id, "usage", u)
		default:
			rec.Usage, rec.Cost, actual = &u, cost, cost
		}
	}
	var res []any
	var err error
	for attempt := range settleAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(time.Duration(attempt) * 700 * time.Millisecond):
			}
			if ctx.Err() != nil {
				break
			}
		}
		res, err = settleScript.Run(ctx, h.b.rdb, []string{h.key, h.dayKey, h.monthKey}, int64(actual)).Slice()
		if err == nil {
			break
		}
	}
	switch {
	case err != nil:
		rec.Result, rec.Err = Unconfirmed, fmt.Errorf("budget: settle: %w", err)
	case res[0].(int64) == 0:
		rec.Result = Expired
	default:
		rec.Result, rec.Charged = Settled, Nanos(res[1].(int64))
		if res[2].(int64) == 1 {
			rec.Result = Overran
		}
	}
	return rec
}

// TierPush is an app's statement that a user is on Tier as of Version.
type TierPush struct {
	Tier    string
	Version int64
}

// TierState is the stored tier after a push. Applied is false when a newer or equal
// version was already stored.
type TierState struct {
	Tier    string
	Version int64
	Applied bool
}

var (
	ErrUnknownTier    = errors.New("budget: unknown tier")
	ErrInvalidVersion = errors.New("budget: tier version must be between 1 and 2^53")
)

func (b *Budget) SetTier(ctx context.Context, acct Account, p TierPush) (TierState, error) {
	a, ok := b.policy.apps[acct.App]
	if !ok {
		return TierState{}, fmt.Errorf("%w %q", ErrUnknownApp, acct.App)
	}
	known := false
	for _, t := range a.tiers {
		known = known || t.name == p.Tier
	}
	if !known {
		return TierState{}, fmt.Errorf("%w %q for app %q", ErrUnknownTier, p.Tier, acct.App)
	}
	if p.Version < 1 || p.Version > 1<<53 {
		return TierState{}, ErrInvalidVersion
	}
	res, err := settierScript.Run(ctx, b.rdb, []string{acct.key("tier")}, p.Tier, p.Version).Slice()
	if err != nil {
		return TierState{}, fmt.Errorf("budget: set tier: %w", err)
	}
	version, err := strconv.ParseInt(res[2].(string), 10, 64)
	if err != nil {
		return TierState{}, fmt.Errorf("budget: stored tier version: %w", err)
	}
	return TierState{Tier: res[1].(string), Version: version, Applied: res[0].(int64) == 1}, nil
}
