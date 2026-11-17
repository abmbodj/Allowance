package budget

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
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
	price            price
	maxOut           int64
}

// MaxOutputTokens is the per-choice output limit the upstream request must carry.
func (h *Hold) MaxOutputTokens() int64 { return h.maxOut }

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
		price:    b.policy.prices[d.Model],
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
		h.maxOut = res[2].(int64)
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
	usage Usage
}

type chargeKind int

const (
	chargeReserved chargeKind = iota
	chargeNothing
	chargeActual
)

// Actual charges the cost of the usage the provider reported.
func Actual(u Usage) Charge { return Charge{chargeActual, u} }

// Nothing refunds the whole reservation.
func Nothing() Charge { return Charge{kind: chargeNothing} }

// Reserved keeps the whole reservation, for when the real cost is unknown.
func Reserved() Charge { return Charge{kind: chargeReserved} }

// ErrBoundViolated means the actual cost exceeded the reservation. The excess is charged.
var ErrBoundViolated = errors.New("budget: actual cost exceeded the reservation")

const settleAttempts = 3

// Settle replaces the reservation with c. A hold settles at most once, so a repeat or a
// settle after the hold expired changes nothing and returns nil.
func (h *Hold) Settle(ctx context.Context, c Charge) error {
	actual := Nanos(-1)
	switch c.kind {
	case chargeNothing:
		actual = 0
	case chargeActual:
		actual = h.price.cost(c.usage)
	}
	var res []any
	var err error
	for attempt := range settleAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("budget: settle: %w", err)
			case <-time.After(time.Duration(attempt) * 700 * time.Millisecond):
			}
		}
		res, err = settleScript.Run(ctx, h.b.rdb, []string{h.key, h.dayKey, h.monthKey}, int64(actual)).Slice()
		if err == nil {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("budget: settle: %w", err)
	}
	if res[1].(int64) == 1 {
		return fmt.Errorf("%w: hold %s cost %d nano-dollars", ErrBoundViolated, h.id, actual)
	}
	return nil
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
		return TierState{}, fmt.Errorf("%w %q", errUnknownApp, acct.App)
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
