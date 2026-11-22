package ledger

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// Open parses url, forces QueryExecModeExec (no named prepared statements, so Supabase's
// transaction pooler works), checks the schema, and starts the flusher. It fails on a bad
// URL, a missing table, or a table without migrations 0002 and 0003. An unreachable database is
// logged, not an error: the writer buffers until it answers.
func Open(ctx context.Context, url string, reg prometheus.Registerer) (*Writer, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("DATABASE_URL: %w", err)
	}
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("DATABASE_URL: %w", err)
	}
	// Without 0002 the outcome check rejects upstream_no_response, and the writer would
	// drop each of those rows, which are charged in full, as poison.
	// Without 0003 every insert names columns the table lacks.
	var current, routes bool
	err = pool.QueryRow(ctx, `select coalesce((select pg_get_constraintdef(oid) like '%upstream_no_response%' from pg_constraint
  where conrelid = 'allowance.requests'::regclass and conname = 'requests_outcome_check'), false),
  (select count(*) = 5 from information_schema.columns where table_schema = 'allowance' and table_name = 'requests'
    and column_name in ('route', 'provider', 'attempts', 'target_index', 'cache_write_input_tokens'))`).Scan(&current, &routes)
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "3F000"):
		pool.Close()
		return nil, errors.New("DATABASE_URL: table allowance.requests is missing; apply internal/ledger/migrations/0001_requests.sql")
	case err != nil:
		slog.Warn("ledger database unreachable at startup; rows are buffered until it answers", "err", err)
	case !current:
		pool.Close()
		return nil, errors.New("DATABASE_URL: allowance.requests does not accept outcome upstream_no_response; apply internal/ledger/migrations/0002_no_response.sql")
	case !routes:
		pool.Close()
		return nil, errors.New("DATABASE_URL: allowance.requests has no route columns; apply internal/ledger/migrations/0003_routes.sql")
	}
	return newWriter(pool, pool.Close, reg, defaults), nil
}
