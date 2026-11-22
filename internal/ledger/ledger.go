// Package ledger records every admitted request's cost in Postgres.
package ledger

import (
	"context"
	"embed"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abmbodj/allowance/internal/budget"
)

// Migrations holds the schema, applied by hand in file order. The gateway never runs DDL.
//
//go:embed migrations/*.sql
var Migrations embed.FS

// Row is one admitted chat completion: a request that passed Admit and was forwarded.
// Refusals and unbudgeted requests are not rows.
type Row struct {
	ID          string    // hold id, 32 hex chars
	StartedAt   time.Time // handler entry
	BudgetMonth time.Time // month the Redis counters charged, from the hold
	App         string
	EndUser     string
	Tier        string
	// Route is what the client sent as model. Model is the model whose price the row is
	// charged at: the served one, else the last one attempted.
	Route    string
	Model    string
	Provider string
	// Attempts counts every attempt, including unbilled ones; 0 when every breaker was open.
	Attempts int
	// TargetIndex is Model's position in the route; above 0 is a fallback.
	TargetIndex   int
	Stream        bool
	Status        int    // HTTP status sent to the client, 0 if none
	Outcome       string // ok | client_gone | upstream_unavailable | upstream_truncated | upstream_no_response
	Charge        string // actual | nothing | reserved
	Settle        string // settled | overran | expired | unconfirmed
	Usage         *budget.Usage
	CostNanos     *budget.Nanos // nil when Usage is nil
	ReservedNanos budget.Nanos
	ChargedNanos  budget.Nanos
	Duration      time.Duration  // handler entry to last byte relayed
	TTFB          *time.Duration // upstream request sent to first upstream body byte; nil if no response
	Overhead      time.Duration
}

type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// insert writes one batch in one statement and one round trip. Retrying a batch whose
// commit was ambiguous is a no-op for rows already present.
func insert(ctx context.Context, q querier, rows []Row) (written int64, err error) {
	tag, err := q.Exec(ctx, insertSQL, columns(rows)...)
	return tag.RowsAffected(), err
}

// columns transposes rows into one slice per column for unnest.
func columns(rows []Row) []any {
	n := len(rows)
	var (
		id, app, endUser, tier, model = make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n)
		route, provider               = make([]string, n), make([]string, n)
		attempts, index               = make([]int16, n), make([]int16, n)
		outcome, charge, settle       = make([]string, n), make([]string, n), make([]string, n)
		month                         = make([]string, n)
		started                       = make([]time.Time, n)
		stream                        = make([]bool, n)
		status                        = make([]int16, n)
		input, cached, output, cost   = make([]*int64, n), make([]*int64, n), make([]*int64, n), make([]*int64, n)
		write                         = make([]*int64, n)
		reserved, charged             = make([]int64, n), make([]int64, n)
		duration, overhead            = make([]int32, n), make([]int32, n)
		ttfb                          = make([]*int32, n)
	)
	for i, r := range rows {
		id[i], app[i], endUser[i], tier[i], model[i] = r.ID, r.App, r.EndUser, r.Tier, r.Model
		route[i], provider[i], attempts[i], index[i] = r.Route, r.Provider, int16(r.Attempts), int16(r.TargetIndex)
		outcome[i], charge[i], settle[i] = r.Outcome, r.Charge, r.Settle
		// A date string, not a time.Time: a timestamptz cast to date depends on the session time zone.
		month[i] = r.BudgetMonth.UTC().Format(time.DateOnly)
		started[i], stream[i], status[i] = r.StartedAt, r.Stream, int16(r.Status)
		if r.Usage != nil {
			input[i], cached[i], write[i], output[i] = &r.Usage.Input, &r.Usage.CachedInput, &r.Usage.CacheWriteInput, &r.Usage.Output
		}
		if r.CostNanos != nil {
			c := int64(*r.CostNanos)
			cost[i] = &c
		}
		reserved[i], charged[i] = int64(r.ReservedNanos), int64(r.ChargedNanos)
		duration[i], overhead[i] = int32(r.Duration.Milliseconds()), int32(r.Overhead.Microseconds())
		if r.TTFB != nil {
			ms := int32(r.TTFB.Milliseconds())
			ttfb[i] = &ms
		}
	}
	return []any{id, started, month, app, endUser, tier, model, stream, status, outcome, charge, settle,
		input, cached, output, cost, reserved, charged, duration, ttfb, overhead,
		route, provider, attempts, index, write}
}

const insertSQL = `
insert into allowance.requests (id, started_at, budget_month, app, end_user, tier, model,
  stream, status, outcome, charge, settle, input_tokens, cached_input_tokens, output_tokens,
  cost_nanos, reserved_nanos, charged_nanos, duration_ms, ttfb_ms, overhead_us,
  route, provider, attempts, target_index, cache_write_input_tokens)
select * from unnest($1::uuid[], $2::timestamptz[], $3::date[], $4::text[], $5::text[],
  $6::text[], $7::text[], $8::bool[], $9::int2[], $10::text[], $11::text[], $12::text[],
  $13::int8[], $14::int8[], $15::int8[], $16::int8[], $17::int8[], $18::int8[],
  $19::int4[], $20::int4[], $21::int4[], $22::text[], $23::text[], $24::int2[], $25::int2[],
  $26::int8[])
on conflict (id) do nothing`
