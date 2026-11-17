# M4: the ledger and metrics

## Synthesis

Two runners (Opus and Sonnet) designed M4 independently. A third runner (Fable) could not run: the account is out of Fable credits. No cross-judge ran, because every available judge is the same vendor as the parent. Both candidates converged on the same core: a settle receipt, one row per admitted request feeding both sinks, the hold id as primary key, an `unnest ... on conflict do nothing` batch insert under `QueryExecModeExec`, a bounded in-memory buffer that drops loudly, hand-applied migrations, a separate metrics listener, and shutdown that waits for detached settles. This file is the Opus candidate with three grafts from the Sonnet candidate: a nil-safe `Writer.Add`, row-by-row isolation of poison batches, and overhead split by `phase` label. Rejected from Sonnet: per-boot `gateway_id` plus dense `seq` columns (logged drops already make loss visible) and a schema version table (the missing-table check covers the one migration that exists).

One sentence: **settlement returns a receipt, and the receipt is the ledger row and the cost metric.** Budget settlement already knows the tier, the reservation, the provider cost and what the counters kept. M4 makes `Hold.Settle` say so in a value instead of an error. The gateway joins that receipt with the request facts it owns into one `ledger.Row`. The same row then goes to Prometheus and to a batched Postgres writer. Nothing is computed twice, so the dashboard, the ledger and the Redis counters can't drift.

## 1. Usage

### Operator's README

```sh
# Ledger (optional). Requires budgets: the ledger records budget charges.
DATABASE_URL=postgres://allowance_writer:...@aws-0-eu-west-1.pooler.supabase.com:6543/postgres
# Metrics listener, kept off the public port. Default :9464. "off" disables it.
METRICS_ADDR=:9464
```

Before you set `DATABASE_URL` against a database, apply the schema once, by hand. The gateway never runs DDL.

```sh
psql "$DATABASE_URL_DIRECT" -v ON_ERROR_STOP=1 -f internal/ledger/migrations/0001_requests.sql
```

The migration creates no grants, because roles are cluster-level and the migration can't know the name of yours. Create the writer role yourself and grant it what the gateway uses:

```sql
grant usage on schema allowance to allowance_writer;
grant insert on allowance.requests to allowance_writer;
```

Without them every insert fails with SQLSTATE 42501 (insufficient privilege). The gateway treats that as retryable, not as a bad row: it logs an ERROR naming the grants on every retry, keeps the rows in memory, and writes them once the grant exists.

Every file under `internal/ledger/migrations/` is idempotent (`create ... if not exists`), numbered, and applied in order. If the table is missing, the gateway refuses to start and names the file. If Postgres is merely unreachable at startup, the gateway starts anyway and buffers.

"What did user X of app Y cost us this month, per model?"

```sql
select model,
       count(*)                                  as requests,
       sum(cost_nanos) / 1e9                     as provider_usd,
       sum(charged_nanos) / 1e9                  as charged_usd,
       count(*) filter (where cost_nanos is null) as cost_unknown
from allowance.requests
where app = 'riven' and end_user = 'u_123'
  and budget_month = date_trunc('month', now() at time zone 'utc')::date
group by model order by provider_usd desc nulls last;
```

`provider_usd` is the invoice-matching number. `cost_unknown` counts requests whose usage report never arrived (truncated upstream, oversized meter). For those, `charged_nanos` (the full reservation) is the upper bound, and the reconciliation gap against the invoice is at most their sum.

Local proof:

```sh
docker compose -f deploy/compose.yaml up -d --build
go run ./cmd/loadgen -gateway http://localhost:8080 -db postgres://... -metrics http://localhost:9464/metrics
open http://localhost:3000/d/allowance   # "Spend per tier" panels
```

### Call site 1: gateway, end of `chatCompletions`

```go
status, out, err := g.forward(w, r, body, meter, &t)   // t: requestTimes, filled by forward
if hold == nil {
    g.metrics.observeRequest(caller.App, "none", "none", false, status, out, t)
} else {
    g.metrics.observeRequest(caller.App, hold.Tier(), chat.Model, chat.Stream, status, out, t)
    charge, label := settlement(status, out, meter)
    facts := requestFacts{caller: caller, model: chat.Model, stream: chat.Stream,
        status: status, out: out, charge: label, times: t}
    go func() { defer g.pending.done(); g.finish(hold, charge, facts) }()
}
```

### Call site 2: gateway, the settle goroutine

```go
func (g *Gateway) finish(h *budget.Hold, c budget.Charge, f requestFacts) {
    ctx, cancel := context.WithTimeout(context.Background(), settleTimeout)
    defer cancel()
    rec := h.Settle(ctx, c)            // never an error return; the result is in the receipt
    logReceipt(f, rec)                 // ERROR on overran, WARN on unconfirmed
    row := newRow(f, rec)              // pure
    g.metrics.observeRow(row)          // tokens, cost, charged, settle result
    g.ledger.Add(row)                  // never blocks; a nil *Writer is a no-op
}
```

### Call site 3: main, startup and shutdown

```go
reg := prometheus.NewRegistry()
if dbURL != "" {
    ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
    cfg.Ledger, err = ledger.Open(ctx, dbURL, reg)   // fails only on bad URL or missing schema
    cancel()
}
cfg.Metrics = reg
gw := gateway.New(cfg)
// ... serve gw on GATEWAY_ADDR, promhttp on METRICS_ADDR ...
// On SIGTERM, in this order. The three budgets sum to 55s, so the platform's stop grace
// period must be at least that: deploy/compose.yaml sets 60s, and Kubernetes needs
// terminationGracePeriodSeconds: 60. Docker's 10s and Kubernetes' 30s defaults kill the process
// before Wait or Close run.
srv.Shutdown(ctx30s)     // in-flight requests finish, unless a stream outlasts the 30s
gw.Wait(ctx15s)          // every admitted request has settled and handed its row to the ledger
cfg.Ledger.Close(ctx10s) // flush; rows still unwritten at the deadline are logged as dropped
```

## 2. Types and signatures

### `internal/budget` (changed)

```go
// Hold gains the facts the record needs. All are fixed at Admit.
type Hold struct {
    b                *Budget
    id               string    // 32 hex chars, 16 random bytes; also the ledger primary key
    key              string
    dayKey, monthKey string
    month            time.Time // first instant (UTC) of the month this hold is charged to
    tier             string    // the tier reserve.lua admitted under
    reserved         Nanos     // that tier's quote amount
    price            price
    maxOut           int64
}

func (h *Hold) ID() string    { panic("not implemented") }
func (h *Hold) Tier() string  { panic("not implemented") }

// SettleResult is what the budget counters did with a hold. It is closed: every Settle
// outcome is one of these four.
type SettleResult string

const (
    // Settled: the counters now hold Charged in place of the reservation.
    Settled SettleResult = "settled"
    // Overran: settled, but Charged > Reserved. The excess is charged. The price model
    // under-reserved, which M3 treats as a bug to log loudly.
    Overran SettleResult = "overran"
    // Expired: settle found no hold, so expiry already kept the full reservation. A hold
    // that already settled is never Expired: it answers with its first Result.
    Expired SettleResult = "expired"
    // Unconfirmed: every settle attempt failed. If the hold is still in Redis, expiry will
    // keep the full reservation; if one attempt actually ran, Charged is wrong by
    // Reserved - Cost. Charged assumes expiry, the conservative side. A lost reply on
    // one attempt is not this case: the next attempt replays and returns the first result.
    Unconfirmed SettleResult = "unconfirmed"
)

// Receipt is everything a settled hold knows. It replaces Settle's error return, so the
// caller cannot drop the "what was charged" half of the answer.
type Receipt struct {
    HoldID   string
    Tier     string
    Month    time.Time
    Reserved Nanos
    // Usage is nil when the charge had no usage report (Reserved or Nothing).
    Usage *Usage
    // Cost is price.cost(*Usage). Meaningful only when Usage != nil.
    Cost    Nanos
    Charged Nanos
    Result  SettleResult
    // Err is the last Redis error, set only when Result is Unconfirmed.
    Err error
}

// Settle replaces the reservation with c and reports what the counters kept.
// Idempotent: a second call, or a retry after a lost reply, changes nothing and returns
// the first call's Result and Charged. A call after expiry returns Expired.
func (h *Hold) Settle(ctx context.Context, c Charge) Receipt { panic("not implemented") }
// ErrBoundViolated is removed: Overran carries it.
```

`Admit` fills `tier`, `maxOut` and `reserved` from reserve.lua's reply (`res[1]`, `res[2]`, `res[4]`), not from its own quotes. A reserve replayed after a lost reply, with a tier push in between, then keeps the tier and amount the hold was created with.

The two scripts change so that the receipt is exact on every path:

- `reserve.lua` stores the hold as a hash `{a: amount, t: tier, m: max_out}` and returns the stored values when the hold already exists.
- `settle.lua` no longer deletes the hold. The first settle adds `s` (charged) and `v` (bound violated) to the hash, which keeps its TTL, and returns `{1, charged, violated}`. A replay finds `s` and returns `{2, charged, violated}` without touching a counter. `{0, 0, 0}` means the hold is gone: it expired. Go sets `Charged` from the reply, so a retried settle, whether Settle's own loop or go-redis's internal retry re-sent it after a lost reply, reports what the counters kept.

`Settle` also keeps the reservation when `Actual` usage prices above 2^53 nano-dollars (or is negative), as for an inconsistent report, and logs it. That keeps `Cost` non-negative for the ledger's `check (cost_nanos >= 0)` and the counters exact in Lua.

### `internal/ledger` (new, about 250 lines plus tests)

```go
package ledger

// Row is one admitted chat completion: a request that passed Admit and was forwarded.
// Refusals and unbudgeted requests are not rows. Field order is the column order.
type Row struct {
    ID          string    // hold id, 32 hex chars
    StartedAt   time.Time // handler entry, UTC
    BudgetMonth time.Time // month the Redis counters charged, from the hold
    App, EndUser, Tier, Model string
    Stream      bool
    Status      int    // HTTP status sent to the client, 0 if none
    Outcome     string // ok | client_gone | upstream_unavailable | upstream_truncated
    Charge      string // actual | nothing | reserved
    Settle      string // settled | overran | expired | unconfirmed
    Usage       *budget.Usage
    CostNanos   *budget.Nanos // nil when Usage is nil
    ReservedNanos, ChargedNanos budget.Nanos
    Duration    time.Duration  // handler entry to last byte relayed
    TTFB        *time.Duration // upstream request sent to first upstream body byte; nil if no response
    Overhead    time.Duration  // see "Gateway overhead" below
}

//go:embed migrations/*.sql
var Migrations embed.FS

type Writer struct {
    pool    *pgxpool.Pool
    rows    chan Row      // the buffer; cap 20,000 rows (~10 MB)
    closing chan struct{}
    done    chan struct{}
    m       writerMetrics
}

// Open parses url, forces QueryExecModeExec (no named prepared statements, so Supabase's
// transaction pooler works), checks the schema, and starts the flusher. It fails on a bad
// URL or on a definitely missing table (SQLSTATE 42P01 / 3F000), naming the migration to
// apply. An unreachable database is logged and not an error: the writer buffers.
func Open(ctx context.Context, url string, reg prometheus.Registerer) (*Writer, error) {
    panic("not implemented")
}

// Add queues r and never blocks. A nil *Writer is a valid no-op, so the ledger-off
// configuration needs no branch at the call site. When the buffer is full it drops r: it logs the whole
// row as a "ledger row dropped" ERROR line (every column, so it can be replayed from logs)
// and counts allowance_ledger_rows_total{result="dropped"}.
func (w *Writer) Add(r Row) { panic("not implemented") }

// Close stops intake, flushes what is buffered until ctx ends, then logs each unwritten
// row as dropped. Safe to call once; Add after Close drops.
func (w *Writer) Close(ctx context.Context) error { panic("not implemented") }

// run is the single flusher goroutine. One writer, so no batch races another.
func (w *Writer) run() {
    // TODO: batch := up to 500 rows; flush when full or 1s after the batch's first row.
    // TODO: on transient error (net error, SQLSTATE class 08, 40, 53, 57, ctx timeout, or
    //       42501 insufficient privilege, which gets an ERROR log naming the grants):
    //       keep the batch, back off 0.5s doubling to 30s, retry. Rows keep queueing
    //       behind it in w.rows; the channel is the backpressure.
    // TODO: on any other error (class 22/23/42 except 42501, the data and not the network): retry the
    //       batch row by row so one poison row can't take 499 good rows with it. Log each
    //       rejected row in full as dropped, write the rest.
    // TODO: each attempt has a 10s statement context.
    panic("not implemented")
}

// insert writes one batch in one statement and one round trip. Retrying a batch whose
// commit was ambiguous is a no-op for rows already present.
func insert(ctx context.Context, q querier, rows []Row) (written int64, err error) {
    panic("not implemented")
}

// columns transposes rows into one slice per column for unnest. Pure.
func columns(rows []Row) []any { panic("not implemented") }

const insertSQL = `
insert into allowance.requests (id, started_at, budget_month, app, end_user, tier, model,
  stream, status, outcome, charge, settle, input_tokens, cached_input_tokens, output_tokens,
  cost_nanos, reserved_nanos, charged_nanos, duration_ms, ttfb_ms, overhead_us)
select * from unnest($1::uuid[], $2::timestamptz[], $3::date[], $4::text[], $5::text[],
  $6::text[], $7::text[], $8::bool[], $9::int2[], $10::text[], $11::text[], $12::text[],
  $13::int8[], $14::int8[], $15::int8[], $16::int8[], $17::int8[], $18::int8[],
  $19::int4[], $20::int4[], $21::int4[])
on conflict (id) do nothing`
```

### `internal/gateway` (changed)

```go
type Config struct {
    // ... existing fields ...
    // Metrics receives the gateway's collectors. Required; tests pass prometheus.NewRegistry().
    Metrics prometheus.Registerer
    // Ledger records every admitted request. Nil disables the ledger. Requires Budget.
    Ledger *ledger.Writer
}

// Gateway replaces the bare http.Handler New returned, because shutdown must wait for
// detached settles: today a SIGTERM can exit before a settle runs.
type Gateway struct {
    mux     *http.ServeMux
    pending pending // admitted requests, from Admit returning a hold to the end of their settle
    metrics *metrics
    ledger  *ledger.Writer
    // ... existing gateway fields ...
}

func New(cfg Config) *Gateway                                     { panic("not implemented") }
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) { panic("not implemented") }
// Wait blocks until every admitted request has settled and handed off its row, or ctx
// ends. It counts from Admit, not from the start of a settle, so a stream that Shutdown
// gave up on is still waited for. When ctx ends, the error says how many are unsettled.
func (g *Gateway) Wait(ctx context.Context) error                 { panic("not implemented") }

// requestTimes are monotonic marks forward and the handler fill in.
type requestTimes struct {
    start       time.Time     // handler entry
    bodyRead    time.Time     // request body fully read
    upstreamReq time.Time     // just before client.Do
    firstByte   time.Time     // first upstream body byte returned by Read; zero if none
    end         time.Time     // forward returned
    filter      time.Duration // summed time inside Meter.Filter and Meter.End
}

// overhead is the time the gateway itself added. Pure.
func (t requestTimes) overhead() time.Duration { return t.upstreamReq.Sub(t.bodyRead) + t.filter }

type requestFacts struct {
    caller  Caller
    model   string
    stream  bool
    status  int
    out     outcome
    charge  string // actual | nothing | reserved; a Receipt can't tell nothing from reserved
    times   requestTimes
}

// newRow joins what the gateway observed with what the budget did. Pure; the only place a
// Row is built.
func newRow(f requestFacts, r budget.Receipt) ledger.Row { panic("not implemented") }

// metrics.go
type metrics struct {
    requests      *prometheus.CounterVec   // allowance_requests_total
    refusals      *prometheus.CounterVec   // allowance_refusals_total
    duration      *prometheus.HistogramVec // allowance_request_duration_seconds
    ttfb          *prometheus.HistogramVec // allowance_upstream_ttfb_seconds
    overhead      *prometheus.HistogramVec // allowance_gateway_overhead_seconds
    providerErrs  *prometheus.CounterVec   // allowance_provider_errors_total
    tokens        *prometheus.CounterVec   // allowance_tokens_total
    cost          *prometheus.CounterVec   // allowance_cost_dollars_total
    charged       *prometheus.CounterVec   // allowance_charged_dollars_total
    settles       *prometheus.CounterVec   // allowance_settles_total
}

func newMetrics(reg prometheus.Registerer) *metrics                                   { panic("not implemented") }
// tier and model are "none" for unbudgeted requests. A Hold doesn't know its model.
func (m *metrics) observeRequest(app, tier, model string, stream bool, status int, out outcome, t requestTimes) { panic("not implemented") }
// observeRefusal takes Admit's error, so it also counts budget_unavailable and budget_misconfigured.
func (m *metrics) observeRefusal(app string, err error)                               { panic("not implemented") }
// observeRow records money and tokens from the same Row the ledger gets.
func (m *metrics) observeRow(r ledger.Row)                                            { panic("not implemented") }
```

### Gateway overhead, defined

`overhead = (upstreamReq - bodyRead) + filter`

- Counted: parse, `Admit` (the Redis round trip) and rewrite, which is `upstreamReq - bodyRead`; and on the response side the time spent in `Meter.Filter`/`Meter.End` across every chunk. Auth runs before the body read, takes microseconds, and is left out so the start mark sits after the client upload.
- Not counted: reading the request body (client upload speed), connecting to and waiting on upstream (`client.Do` to first byte is TTFB, its own histogram), upstream inter-chunk gaps, and `Write`/`Flush` to the client (a slow client's socket, not the gateway).
- For streaming this is the same definition: the per-chunk filter time is summed, so a 2,000-chunk stream reports its total relay cost, not a per-chunk average. Unbudgeted requests have no meter, so their overhead is only the (near zero) pre-upstream gap.
- Cost: four `time.Now()` calls per request plus two per chunk. Measured, not sampled.

## 3. SQL schema

`internal/ledger/migrations/0001_requests.sql`

```sql
-- Non-public schema: Supabase's Data API exposes `public`, and this table holds end-user IDs.
create schema if not exists allowance;

create table if not exists allowance.requests (
  id                  uuid        primary key,          -- the budget hold id
  started_at          timestamptz not null,
  budget_month        date        not null,             -- month the Redis counters charged
  app                 text        not null,
  end_user            text        not null,
  tier                text        not null,
  model               text        not null,
  stream              boolean     not null,
  status              smallint    not null,             -- 0 = no response sent
  outcome             text        not null check (outcome in ('ok','client_gone','upstream_unavailable','upstream_truncated')),
  charge              text        not null check (charge  in ('actual','nothing','reserved')),
  settle              text        not null check (settle  in ('settled','overran','expired','unconfirmed')),
  input_tokens        bigint      check (input_tokens >= 0),          -- null = no usage report
  cached_input_tokens bigint      check (cached_input_tokens >= 0),
  output_tokens       bigint      check (output_tokens >= 0),
  cost_nanos          bigint      check (cost_nanos >= 0),            -- provider cost; null = unknown
  reserved_nanos      bigint      not null check (reserved_nanos >= 0),
  charged_nanos       bigint      not null check (charged_nanos >= 0),
  duration_ms         integer     not null,
  ttfb_ms             integer,
  overhead_us         integer     not null,
  check ((input_tokens is null) = (cost_nanos is null))
);

create index if not exists requests_user_month
  on allowance.requests (app, end_user, budget_month);
create index if not exists requests_month_tier
  on allowance.requests (budget_month, tier);
```

One row = one request that passed `Admit` and was forwarded, written once after settle. Rows are never updated. Money is exact integer nano-dollars, the same unit as Redis.

## 4. Metrics

All on the `METRICS_ADDR` listener (default `:9464`), via a private `prometheus.Registry` plus the Go and process collectors. Labels are bounded: `app` from `GATEWAY_APP_KEYS`, `tier` and `model` only from an admitted hold (so only policy names), `outcome` from the four constants. Unbudgeted requests use `tier="none"`, `model="none"`. No end-user ID in any label.

| Name | Type | Labels | Buckets | Recorded where |
| --- | --- | --- | --- | --- |
| `allowance_requests_total` | counter | app, tier, model, outcome, code (`2xx`/`4xx`/`5xx`/`none`) | | `observeRequest`, handler after `forward` |
| `allowance_refusals_total` | counter | app, tier, kind (`rate`,`day`,`month`,`model_not_in_tier`,`exceeds_period`,`budget_unavailable`,`budget_misconfigured`) | | `observeRefusal`, after `Admit` fails in `chatCompletions` (`writeBudgetError` also serves tier pushes) |
| `allowance_request_duration_seconds` | histogram | app, tier, stream | .05 .1 .25 .5 1 2.5 5 10 25 60 120 300 900 | `observeRequest` (`end - start`) |
| `allowance_upstream_ttfb_seconds` | histogram | model, stream | .05 .1 .25 .5 1 2 4 8 15 30 60 120 | `observeRequest` (`firstByte - upstreamReq`), only when a response arrived |
| `allowance_gateway_overhead_seconds` | histogram | app, phase (`pre`, `stream`) | .0001 .00025 .0005 .001 .0025 .005 .01 .025 .05 .1 .25 1 | `observeRequest`: `pre` is `upstreamReq - bodyRead`, `stream` is `filter` (budgeted requests only); they sum to `times.overhead()` |
| `allowance_inflight_requests` | gauge | app | | `chatCompletions` inc on entry, dec on return |
| `allowance_provider_errors_total` | counter | model, kind (`unavailable`,`truncated`,`429`,`4xx`,`5xx`) | | `observeRequest`; non-2xx upstream status or an upstream outcome |
| `allowance_tokens_total` | counter | app, tier, model, kind (`input`,`cached_input`,`output`) | | `observeRow`, after settle |
| `allowance_cost_dollars_total` | counter | app, tier, model | | `observeRow`; `CostNanos/1e9`, only when known |
| `allowance_charged_dollars_total` | counter | app, tier, model | | `observeRow`; `ChargedNanos/1e9` |
| `allowance_settles_total` | counter | result (`settled`,`overran`,`expired`,`unconfirmed`) | | `observeRow` |
| `allowance_ledger_rows_total` | counter | result (`written`,`duplicate`,`dropped`) | | `ledger.Writer` |
| `allowance_ledger_buffered_rows` | gauge | | | `ledger.Writer` (`len(w.rows)` + batch) |
| `allowance_ledger_oldest_unwritten_seconds` | gauge | | | `ledger.Writer`; age of the oldest row not yet committed, 0 when empty. The alert. |
| `allowance_ledger_flush_seconds` | histogram | result (`ok`,`retry`,`dropped`) | .005 .01 .025 .05 .1 .25 .5 1 2.5 10 | `ledger.Writer` per statement |

Dollars in Prometheus are float and approximate; exact money lives only in Postgres. Prometheus is for rates and alerts, Postgres is the record.

## 5. Budgets off, ledger off

| REDIS_URL | DATABASE_URL | Behaviour |
| --- | --- | --- |
| set | set | Full M4. |
| set | unset | Startup WARN `LEDGER DISABLED`. Metrics include tokens and cost. No rows. |
| unset | unset | As today (WARN `BUDGETS DISABLED`). Metrics record requests, latency, overhead, TTFB, provider errors with `tier="none"`. No tokens, no cost: there is no parse and no meter. |
| unset | set | **Startup error.** "DATABASE_URL requires budgets: the ledger records budget charges." A ledger of unmetered requests with no cost is a table of nulls that looks like a record. |

## 6. Loss: exactly when rows are lost

| Event | Loss | Observable as |
| --- | --- | --- |
| Postgres down < buffer time | none; rows wait in memory | `oldest_unwritten_seconds` climbs, `flush_seconds{result="retry"}` |
| Postgres down long enough to fill 20,000 rows | newest rows past the cap | `rows_total{result="dropped"}`, and each row in full in an ERROR log line (replayable) |
| Graceful shutdown with Postgres down | rows unwritten at Close's 10s deadline | same ERROR lines and counter |
| The writer role lacks its grants (SQLSTATE 42501) | none; rows wait in memory until the grant exists, then the buffer rules above apply | ERROR `ledger insert denied` on every retry, `flush_seconds{result="retry"}`, `oldest_unwritten_seconds` |
| A non-transient insert error (a bug) | only the rows Postgres rejects, after a row-by-row retry | same ERROR lines and counter |
| A stream still running at Wait's deadline (it outlived Shutdown's 30s and Wait's 15s) | its row, and its hold is charged in full when it expires | ERROR `shutdown left budget holds unsettled`, with the count |
| Process crash / OOM / SIGKILL | buffered rows (normally under 1s of traffic) plus settles in flight | not by the gateway. By reconciliation only: the provider invoice, or Redis month counters versus `sum(charged_nanos)` per user |

No row is ever double counted: the primary key is the hold id and every insert is `on conflict (id) do nothing`.

## 7. PR stack

Each PR passes CI on its own and ends in a check.

1. **docs: M4 design** (this file).
2. **budget: Settle returns a Receipt** (~200 lines). `Hold.ID/Tier`, `Receipt`, `SettleResult`, `Admit` records tier, month and reserved amount. Gateway's `settle` logs from the receipt. Differential test gains a receipt check (Charged equals the counter delta). Check: `go test -race ./internal/budget`.
3. **gateway: wait for settles on shutdown** (~200). `New` returns `*Gateway`, `Wait` counting from Admit, main's `drain` (Shutdown, then Wait). Check: a test that shuts down mid-stream and sees the hold settled, one where Shutdown times out and Wait reports the open stream until it settles, and a test of `drain`'s order.
4. **ledger: schema, Row and insert** (~300). Migration, `Row`, `columns`, `insert`, testcontainers Postgres test: insert a batch twice, assert one copy; NULL and CHECK cases; insert through `QueryExecModeExec`.
5. **ledger: the writer** (~430). Buffer, single flusher, batching, drop logging, `Close`, nil-safe `Add`, its metrics. A failed insert drops its batch, loudly. Check: fake-querier tests for overflow, Close flush and Close's deadline.
5b. **ledger: retry and poison isolation** (~130). Retry classes with backoff, row-by-row poison isolation. Check: fake-querier tests for retry and poison rows.
6. **gateway: metrics** (~380). `metrics.go`, `requestTimes` in `forward`, `newRow`, `observeRequest/observeRow/observeRefusal`, `METRICS_ADDR` listener. Check: registry scraped with `testutil` after mock-provider requests, including overhead that excludes a 200ms mock TTFB, and a test that fails on any `end_user` label.
7. **wiring: DATABASE_URL** (~300). `ledger.Open` with its testcontainers outage and missing-table tests (moved here from PR 5 to keep PRs near 400 lines), called from main, the config matrix, `finish` calls `ledger.Add`. Check: the outage test, and an end-to-end test with Redis and Postgres containers: N requests, then `sum(cost_nanos)` equals the cost from the mock's usage.
8. **deploy: compose, Grafana, loadgen** (~350 hand-written plus dashboard JSON). `deploy/compose.yaml` (gateway, mockprovider, redis with noeviction, postgres:17 with migrations mounted into `/docker-entrypoint-initdb.d`, prometheus, grafana with provisioned Prometheus and Postgres datasources and `allowance.json`), `cmd/loadgen`. Check: loadgen pushes tiers for 30 users across `free`/`supporter`, runs a mixed stream and non-stream load with some disconnects, waits until settles match its admitted count and the ledger's buffer gauges read 0, then asserts per tier: ledger `sum(cost_nanos)` == `allowance_cost_dollars_total` (to 1e-6, scraped from the gateway's `/metrics` before and after so Prometheus's scrape lag doesn't matter) == loadgen's own tally from the usage it read. The mock sends its usage in an `X-Mock-Usage` header ahead of the body, so a client that disconnects mid-stream still reads it. Then a screenshot of the dashboard.

Dashboard panels: "Spend per tier this month" (Postgres, the headline, bar), "Spend rate per tier" (Prometheus, `sum by (tier) (rate(allowance_cost_dollars_total[5m]))`), requests by outcome, refusals by kind, p50/p99 gateway overhead, p50/p99 TTFB, provider errors, ledger lag and drops.
