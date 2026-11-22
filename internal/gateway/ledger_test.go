package gateway_test

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/abmbodj/allowance/internal/gateway"
	"github.com/abmbodj/allowance/internal/ledger"
	"github.com/abmbodj/allowance/internal/mockprovider"
)

// migratedPostgres starts a Postgres container with every migration applied.
func migratedPostgres(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	c, err := tcpostgres.Run(ctx, "postgres:17", tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Terminate(context.Background()) })
	url, err := c.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	files, _ := fs.Glob(ledger.Migrations, "migrations/*.sql")
	for _, f := range files {
		sql, _ := ledger.Migrations.ReadFile(f)
		if _, err := conn.Exec(ctx, string(sql), pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatal(err)
		}
	}
	return url
}

func TestLedger_EveryAdmittedRequestIsARowWithItsCost(t *testing.T) {
	ctx := context.Background()
	dbURL := migratedPostgres(t)
	rdb := newRedis(t, redisURL(t))
	reg := prometheus.NewRegistry()
	cfg := budgetConfig(t, mockprovider.New(mockprovider.Config{Chunks: 4}), rdb)
	cfg.Metrics = reg
	w, err := ledger.Open(ctx, dbURL, reg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Ledger = w
	gw := gateway.New(cfg)
	srv := serve(t, gw)

	const n = 6
	var users []string
	for i := range n {
		user := newUser(t)
		users = append(users, user["X-End-User-ID"])
		pushTier(t, srv, appKey, user["X-End-User-ID"], `{"tier":"supporter","version":1}`, http.StatusOK)
		body := fmt.Sprintf(`{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"%s"}],"stream":%t}`, users[i], i%2 == 0)
		resp := post(t, ctx, srv, body, user)
		io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d: status %d", i, resp.StatusCode)
		}
	}
	if err := gw.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	closeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := w.Close(closeCtx); err != nil {
		t.Fatal(err)
	}

	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var rows, actual, routed int
	var cost, charged, tokens int64
	err = conn.QueryRow(ctx, `
select count(*), count(*) filter (where charge = 'actual' and settle = 'settled' and tier = 'supporter'),
  count(*) filter (where route = 'gpt-5.4-mini' and provider = 'openai' and attempts = 1 and target_index = 0),
  sum(cost_nanos), sum(charged_nanos), sum(input_tokens * 1000 + output_tokens * 2000)
from allowance.requests where end_user = any($1)`, users).Scan(&rows, &actual, &routed, &cost, &charged, &tokens)
	if err != nil {
		t.Fatal(err)
	}
	if rows != n || actual != n || routed != n {
		t.Fatalf("%d rows, %d settled to actual usage on supporter, %d served first try by the route's openai target, want %d", rows, actual, routed, n)
	}
	if cost != tokens || charged != cost {
		t.Fatalf("ledger cost %d and charged %d nano-dollars, want both %d from the usage at policy prices", cost, charged, tokens)
	}
	metric, _ := sample(t, reg, "allowance_cost_dollars_total", map[string]string{"tier": "supporter"})
	if diff := metric - float64(cost)/1e9; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("Prometheus cost $%v, ledger $%v", metric, float64(cost)/1e9)
	}
	if got, _ := sample(t, reg, "allowance_ledger_rows_total", map[string]string{"result": "written"}); got != n {
		t.Fatalf("ledger written counter %v, want %d", got, n)
	}
}
