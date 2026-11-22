package ledger

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
)

// proxy forwards TCP to target until it is cut, which then also kills open connections.
type proxy struct {
	ln     net.Listener
	target string
	mu     sync.Mutex
	down   bool
	conns  []net.Conn
}

func startProxy(t *testing.T, target string) *proxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{ln: ln, target: target}
	t.Cleanup(func() { ln.Close(); p.cut(true) })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			up, err := net.Dial("tcp", target)
			if p.down || err != nil {
				c.Close()
				p.mu.Unlock()
				continue
			}
			p.conns = append(p.conns, c, up)
			p.mu.Unlock()
			go func() { io.Copy(up, c); up.Close() }()
			go func() { io.Copy(c, up); c.Close() }()
		}
	}()
	return p
}

func (p *proxy) cut(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
	if down {
		for _, c := range p.conns {
			c.Close()
		}
		p.conns = nil
	}
}

func TestWriter_PostgresOutageBuffersThenWrites(t *testing.T) {
	ctx := context.Background()
	pool := execPool(t)
	u, err := url.Parse(databaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	p := startProxy(t, u.Host)
	u.Host = p.ln.Addr().String()

	p.cut(true)
	reg := prometheus.NewRegistry()
	w, err := Open(ctx, u.String(), reg)
	if err != nil {
		t.Fatalf("Open with Postgres unreachable: %v, want it to start and buffer", err)
	}
	var ids []string
	for range 5 {
		r := fullRow()
		ids = append(ids, r.ID)
		w.Add(r)
	}
	time.Sleep(1500 * time.Millisecond)
	if got := metric(t, reg, "allowance_ledger_oldest_unwritten_seconds", ""); got < 1 {
		t.Fatalf("oldest unwritten %vs during the outage, want over 1s", got)
	}
	if got := metric(t, reg, "allowance_ledger_buffered_rows", ""); got != 5 {
		t.Fatalf("buffered %v during the outage, want 5", got)
	}

	p.cut(false)
	count := func() (n int) {
		pool.QueryRow(ctx, "select count(*) from allowance.requests where replace(id::text, '-', '') = any($1)", ids).Scan(&n)
		return n
	}
	deadline := time.Now().Add(30 * time.Second)
	for count() != 5 {
		if time.Now().After(deadline) {
			t.Fatalf("%d of 5 rows written 30s after Postgres came back", count())
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := closeWithin(t, w, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if got := metric(t, reg, "allowance_ledger_oldest_unwritten_seconds", ""); got != 0 {
		t.Fatalf("oldest unwritten %vs after recovery, want 0", got)
	}
}

func TestOpen_RefusesAMissingTable(t *testing.T) {
	ctx := context.Background()
	pool := execPool(t)
	if _, err := pool.Exec(ctx, "drop database if exists empty"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "create database empty"); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(databaseURL(t))
	u.Path = "/empty"
	_, err := Open(ctx, u.String(), prometheus.NewRegistry())
	if err == nil || !strings.Contains(err.Error(), "migrations/0001_requests.sql") {
		t.Fatalf("Open on a database without the table: %v, want an error naming the migration", err)
	}
}

// Without 0002 every upstream_no_response row fails the outcome check and is dropped as
// poison, and without 0003 every insert fails, so Open refuses either schema rather than
// lose rows.
func TestOpen_RefusesASchemaMissingAMigration(t *testing.T) {
	ctx := context.Background()
	pool := execPool(t)
	files, err := fs.Glob(Migrations, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for applied := 1; applied < len(files); applied++ {
		t.Run(files[applied], func(t *testing.T) {
			db := fmt.Sprintf("v%d", applied)
			if _, err := pool.Exec(ctx, "drop database if exists "+db); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, "create database "+db); err != nil {
				t.Fatal(err)
			}
			u, _ := url.Parse(databaseURL(t))
			u.Path = "/" + db
			conn, err := pgx.Connect(ctx, u.String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(ctx)
			for _, f := range files[:applied] {
				sql, err := Migrations.ReadFile(f)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := conn.Exec(ctx, string(sql), pgx.QueryExecModeSimpleProtocol); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = Open(ctx, u.String(), prometheus.NewRegistry()); err == nil || !strings.Contains(err.Error(), files[applied]) {
				t.Fatalf("Open on a database with migrations before %s: %v, want an error naming it", files[applied], err)
			}
		})
	}
}

func TestOpen_RefusesATableMissingOne0003Column(t *testing.T) {
	ctx := context.Background()
	pool := execPool(t)
	if _, err := pool.Exec(ctx, "drop database if exists partial"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "create database partial"); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(databaseURL(t))
	u.Path = "/partial"
	if err := migrate(ctx, u.String()); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "alter table allowance.requests drop column target_index"); err != nil {
		t.Fatal(err)
	}
	if _, err = Open(ctx, u.String(), prometheus.NewRegistry()); err == nil || !strings.Contains(err.Error(), "0003_routes.sql") {
		t.Fatalf("Open on a table without target_index: %v, want an error naming 0003", err)
	}
}
