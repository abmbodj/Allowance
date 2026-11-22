package ledger

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/abmbodj/allowance/internal/budget"
)

var container struct {
	once sync.Once
	c    *tcpostgres.PostgresContainer
	url  string
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if container.c != nil {
		container.c.Terminate(context.Background())
	}
	os.Exit(code)
}

// databaseURL starts Postgres once and applies every migration twice, which also checks
// that they are idempotent.
func databaseURL(t *testing.T) string {
	t.Helper()
	container.once.Do(func() {
		ctx := context.Background()
		container.c, container.err = tcpostgres.Run(ctx, "postgres:17", tcpostgres.BasicWaitStrategies())
		if container.err != nil {
			return
		}
		if container.url, container.err = container.c.ConnectionString(ctx, "sslmode=disable"); container.err != nil {
			return
		}
		container.err = migrate(ctx, container.url)
	})
	if container.err != nil {
		t.Fatal(container.err)
	}
	return container.url
}

func migrate(ctx context.Context, url string) error {
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	files, err := fs.Glob(Migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	for range 2 {
		for _, f := range files {
			sql, err := Migrations.ReadFile(f)
			if err != nil {
				return err
			}
			if _, err := conn.Exec(ctx, string(sql), pgx.QueryExecModeSimpleProtocol); err != nil {
				return err
			}
		}
	}
	return nil
}

// execPool connects the way production does: no named prepared statements.
func execPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(databaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	// West of UTC, so a month start sent as a timestamp would land on the previous day.
	cfg.ConnConfig.RuntimeParams["timezone"] = "America/Los_Angeles"
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func newID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func ptr[T any](v T) *T { return &v }

func fullRow() Row {
	return Row{
		ID:            newID(),
		StartedAt:     time.Date(2026, 11, 17, 12, 0, 0, 123456000, time.UTC),
		BudgetMonth:   time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		App:           "riven",
		EndUser:       "u_123",
		Tier:          "supporter",
		Route:         "gpt-5.4-mini",
		Model:         "claude-haiku-4-5",
		Provider:      "anthropic",
		Attempts:      2,
		TargetIndex:   1,
		Stream:        true,
		Status:        200,
		Outcome:       "ok",
		Charge:        "actual",
		Settle:        "settled",
		Usage:         &budget.Usage{Input: 20, CachedInput: 100, CacheWriteInput: 40, Output: 30},
		CostNanos:     ptr(budget.Nanos(130_000)),
		ReservedNanos: 300_000,
		ChargedNanos:  130_000,
		Duration:      1500 * time.Millisecond,
		TTFB:          ptr(200 * time.Millisecond),
		Overhead:      750 * time.Microsecond,
	}
}

// readRow reads a row back through the same columns the insert names.
func readRow(t *testing.T, pool *pgxpool.Pool, id string) Row {
	t.Helper()
	var (
		r                            Row
		month                        time.Time
		status, attempts, index      int16
		input, cached, write, output *int64
		cost, ttfb                   *int64
		reserved, charged            int64
		duration, overhead           int64
	)
	err := pool.QueryRow(context.Background(), `
select replace(id::text, '-', ''), started_at, budget_month, app, end_user, tier, model, stream,
  status, outcome, charge, settle, input_tokens, cached_input_tokens, output_tokens, cost_nanos,
  reserved_nanos, charged_nanos, duration_ms, ttfb_ms, overhead_us, route, provider, attempts,
  target_index, cache_write_input_tokens
from allowance.requests where id = $1::uuid`, id).Scan(
		&r.ID, &r.StartedAt, &month, &r.App, &r.EndUser, &r.Tier, &r.Model, &r.Stream,
		&status, &r.Outcome, &r.Charge, &r.Settle, &input, &cached, &output, &cost,
		&reserved, &charged, &duration, &ttfb, &overhead, &r.Route, &r.Provider, &attempts,
		&index, &write)
	if err != nil {
		t.Fatal(err)
	}
	r.StartedAt, r.BudgetMonth, r.Status = r.StartedAt.UTC(), month, int(status)
	r.Attempts, r.TargetIndex = int(attempts), int(index)
	if input != nil {
		r.Usage = &budget.Usage{Input: *input, CachedInput: *cached, CacheWriteInput: *write, Output: *output}
	}
	if cost != nil {
		r.CostNanos = ptr(budget.Nanos(*cost))
	}
	if ttfb != nil {
		r.TTFB = ptr(time.Duration(*ttfb) * time.Millisecond)
	}
	r.ReservedNanos, r.ChargedNanos = budget.Nanos(reserved), budget.Nanos(charged)
	r.Duration, r.Overhead = time.Duration(duration)*time.Millisecond, time.Duration(overhead)*time.Microsecond
	return r
}

func TestInsert_WritesEachRowOnce(t *testing.T) {
	ctx := context.Background()
	pool := execPool(t)

	unknown := fullRow()
	unknown.Stream, unknown.Status, unknown.Outcome, unknown.Charge = false, 0, "upstream_unavailable", "nothing"
	unknown.Usage, unknown.CostNanos, unknown.TTFB, unknown.ChargedNanos = nil, nil, nil, 0
	reserved := fullRow()
	reserved.Outcome, reserved.Charge, reserved.Settle = "upstream_truncated", "reserved", "unconfirmed"
	reserved.Usage, reserved.CostNanos, reserved.ChargedNanos = nil, nil, 300_000
	reserved.BudgetMonth = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	noAnswer := fullRow()
	noAnswer.Status, noAnswer.Outcome, noAnswer.Charge = 504, "upstream_no_response", "reserved"
	noAnswer.Usage, noAnswer.CostNanos, noAnswer.TTFB, noAnswer.ChargedNanos = nil, nil, nil, 300_000
	allOpen := fullRow()
	allOpen.Status, allOpen.Outcome, allOpen.Charge, allOpen.Attempts, allOpen.TargetIndex = 503, "upstream_unavailable", "nothing", 0, 0
	allOpen.Usage, allOpen.CostNanos, allOpen.TTFB, allOpen.ChargedNanos = nil, nil, nil, 0
	batch := []Row{fullRow(), unknown, reserved, noAnswer, allOpen}

	for i, want := range []int64{5, 0} {
		written, err := insert(ctx, pool, batch)
		if err != nil || written != want {
			t.Fatalf("insert %d wrote %d rows, err %v; want %d", i+1, written, err, want)
		}
	}
	for _, want := range batch {
		if got := readRow(t, pool, want.ID); !reflect.DeepEqual(got, want) {
			t.Fatalf("read back\n%+v\nwant\n%+v", got, want)
		}
	}

	again := fullRow()
	written, err := insert(ctx, pool, []Row{batch[0], again})
	if err != nil || written != 1 {
		t.Fatalf("a batch with one new row wrote %d, err %v; want 1", written, err)
	}
}

func TestInsert_RejectsRowsTheChecksForbid(t *testing.T) {
	ctx := context.Background()
	pool := execPool(t)
	for name, tc := range map[string]struct {
		edit       func(*Row)
		code, name string
	}{
		"unknown outcome":           {func(r *Row) { r.Outcome = "lost" }, "23514", "requests_outcome_check"},
		"unknown settle":            {func(r *Row) { r.Settle = "maybe" }, "23514", "requests_settle_check"},
		"usage without a cost":      {func(r *Row) { r.CostNanos = nil }, "23514", "requests_check"},
		"cost without usage":        {func(r *Row) { r.Usage = nil }, "23514", "requests_check"},
		"negative tokens":           {func(r *Row) { r.Usage = &budget.Usage{Output: -1} }, "23514", "requests_output_tokens_check"},
		"negative cost":             {func(r *Row) { r.CostNanos = ptr(budget.Nanos(-5)) }, "23514", "requests_cost_nanos_check"},
		"negative charged":          {func(r *Row) { r.ChargedNanos = -1 }, "23514", "requests_charged_nanos_check"},
		"negative attempts":         {func(r *Row) { r.Attempts = -1 }, "23514", "requests_attempts_check"},
		"target past a route's end": {func(r *Row) { r.TargetIndex = 4 }, "23514", "requests_target_index_check"},
		"hold id that is not a key": {func(r *Row) { r.ID = "not-hex" }, "22P02", ""},
	} {
		t.Run(name, func(t *testing.T) {
			bad := fullRow()
			tc.edit(&bad)
			good := fullRow()
			_, err := insert(ctx, pool, []Row{good, bad})
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != tc.code || pgErr.ConstraintName != tc.name {
				t.Fatalf("insert err %v, want SQLSTATE %s on constraint %q", err, tc.code, tc.name)
			}
			var n int
			if err := pool.QueryRow(ctx, "select count(*) from allowance.requests where id = $1::uuid", good.ID).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Fatal("a rejected batch wrote its good row")
			}
		})
	}
}

// A gateway from before 0003 keeps inserting while 0003 runs and until it is replaced. Its
// rows must land, or the writer drops them as poison while Redis has charged them.
func TestMigrations_AcceptAPre0003Insert(t *testing.T) {
	ctx := context.Background()
	pool := execPool(t)
	id := newID()
	if _, err := pool.Exec(ctx, `
insert into allowance.requests (id, started_at, budget_month, app, end_user, tier, model,
  stream, status, outcome, charge, settle, input_tokens, cached_input_tokens, output_tokens,
  cost_nanos, reserved_nanos, charged_nanos, duration_ms, ttfb_ms, overhead_us)
values ($1::uuid, now(), '2026-11-01', 'riven', 'u_old', 'free', 'gpt-5.4-mini', false, 200,
  'ok', 'actual', 'settled', 10, 0, 5, 100, 200, 100, 12, 3, 40)`, id); err != nil {
		t.Fatalf("pre-0003 insert after 0003: %v", err)
	}
	var (
		route           *string
		provider        string
		attempts, index int16
		write           *int64
	)
	if err := pool.QueryRow(ctx, `select route, provider, attempts, target_index, cache_write_input_tokens
from allowance.requests where id = $1::uuid`, id).Scan(&route, &provider, &attempts, &index, &write); err != nil {
		t.Fatal(err)
	}
	if route != nil || provider != "openai" || attempts != 1 || index != 0 || write != nil {
		t.Fatalf("pre-0003 row reads route %v provider %q attempts %d target %d cache write %v; want nil openai 1 0 nil",
			route, provider, attempts, index, write)
	}
}
