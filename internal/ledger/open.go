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
// URL or a missing table. An unreachable database is logged, not an error: the writer
// buffers until it answers.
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
	_, err = pool.Exec(ctx, "select 1 from allowance.requests limit 0")
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "3F000"):
		pool.Close()
		return nil, errors.New("DATABASE_URL: table allowance.requests is missing; apply internal/ledger/migrations/0001_requests.sql")
	case err != nil:
		slog.Warn("ledger database unreachable at startup; rows are buffered until it answers", "err", err)
	}
	return newWriter(pool, pool.Close, reg, defaults), nil
}
