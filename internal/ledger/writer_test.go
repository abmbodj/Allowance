package ledger

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"
)

// fakeDB stands in for Postgres. It records which ids were inserted and lets a test fail
// or stall any call.
type fakeDB struct {
	mu    sync.Mutex
	ids   map[string]bool
	calls int
	fail  func(ctx context.Context, call int, ids []string) error
}

func (f *fakeDB) Exec(ctx context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	ids := args[0].([]string)
	f.mu.Lock()
	f.calls++
	call, fail := f.calls, f.fail
	f.mu.Unlock()
	if fail != nil {
		if err := fail(ctx, call, ids); err != nil {
			return pgconn.CommandTag{}, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, id := range ids {
		if !f.ids[id] {
			f.ids[id] = true
			n++
		}
	}
	return pgconn.NewCommandTag(fmt.Sprintf("INSERT 0 %d", n)), nil
}

func (f *fakeDB) written() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.ids)
}

var fast = options{buffer: 100, batch: 10, interval: 10 * time.Millisecond,
	minBackoff: time.Millisecond, backoff: 5 * time.Millisecond, statementTimeout: time.Second}

func fakeWriter(t *testing.T, opt options, fail func(context.Context, int, []string) error) (*Writer, *fakeDB, *prometheus.Registry) {
	t.Helper()
	db := &fakeDB{ids: map[string]bool{}, fail: fail}
	reg := prometheus.NewRegistry()
	return newWriter(db, func() {}, reg, opt), db, reg
}

// metric reads one sample from reg: a counter or gauge value, or a histogram's count.
func metric(t *testing.T, reg *prometheus.Registry, name, result string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			if f.GetName() == name && (result == "" || m.GetLabel()[0].GetValue() == result) {
				return m.GetCounter().GetValue() + m.GetGauge().GetValue() + float64(m.GetHistogram().GetSampleCount())
			}
		}
	}
	return 0
}

type logLines struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// captureDrops returns a func that lists the "ledger row dropped" log lines so far. Tests
// that call it must not run in parallel.
func captureDrops(t *testing.T) func() []string {
	l := &logLines{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(l, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func() []string {
		l.mu.Lock()
		defer l.mu.Unlock()
		var out []string
		for line := range strings.Lines(l.buf.String()) {
			if strings.Contains(line, "ledger row dropped") {
				out = append(out, line)
			}
		}
		return out
	}
}

func closeWithin(t *testing.T, w *Writer, d time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return w.Close(ctx)
}

func TestWriter_RetriesTransientErrorsUntilWritten(t *testing.T) {
	w, db, reg := fakeWriter(t, fast, func(_ context.Context, call int, _ []string) error {
		if call <= 3 {
			return &pgconn.PgError{Code: "08006", Message: "connection failure"}
		}
		return nil
	})
	for range 10 {
		w.Add(fullRow())
	}
	if err := closeWithin(t, w, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if db.written() != 10 || metric(t, reg, "allowance_ledger_rows_total", "written") != 10 {
		t.Fatalf("wrote %d rows, want 10", db.written())
	}
	if got := metric(t, reg, "allowance_ledger_flush_seconds", "retry"); got != 3 {
		t.Fatalf("%v retried statements, want 3", got)
	}
}

func TestWriter_MissingGrantIsRetriedLoudlyNotDropped(t *testing.T) {
	logs := &logLines{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	w, db, reg := fakeWriter(t, fast, func(_ context.Context, call int, _ []string) error {
		if call <= 3 {
			return &pgconn.PgError{Code: "42501", Message: "permission denied for table requests"}
		}
		return nil
	})
	for range 10 {
		w.Add(fullRow())
	}
	if err := closeWithin(t, w, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if db.written() != 10 || metric(t, reg, "allowance_ledger_rows_total", "dropped") != 0 {
		t.Fatalf("wrote %d rows, dropped %v, want all 10 written once the grant exists", db.written(), metric(t, reg, "allowance_ledger_rows_total", "dropped"))
	}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	if out := logs.buf.String(); !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "grant usage on schema allowance") || strings.Contains(out, "ledger row dropped") {
		t.Fatalf("logs %q, want an ERROR naming the grant and no dropped row", out)
	}
}

func TestWriter_FullBufferDropsAndLogsTheRow(t *testing.T) {
	drops := captureDrops(t)
	started, release := make(chan struct{}), make(chan struct{})
	opt := fast
	opt.buffer, opt.batch = 2, 1
	w, db, reg := fakeWriter(t, opt, func(_ context.Context, call int, _ []string) error {
		if call == 1 {
			close(started)
			<-release
		}
		return nil
	})
	w.Add(fullRow())
	<-started
	lost := fullRow()
	w.Add(fullRow())
	w.Add(fullRow())
	w.Add(lost)
	if got := metric(t, reg, "allowance_ledger_buffered_rows", ""); got != 3 {
		t.Fatalf("buffered gauge %v while the flusher is stalled, want 3", got)
	}
	close(release)
	if err := closeWithin(t, w, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if db.written() != 3 || metric(t, reg, "allowance_ledger_rows_total", "dropped") != 1 {
		t.Fatalf("wrote %d rows and dropped %v, want 3 and 1", db.written(), metric(t, reg, "allowance_ledger_rows_total", "dropped"))
	}
	lines := drops()
	if len(lines) != 1 {
		t.Fatalf("drop log lines %q, want 1", lines)
	}
	for _, col := range []string{`reason="buffer full"`, lost.ID, `\"EndUser\":\"u_123\"`, `\"CostNanos\":130000`, `\"ChargedNanos\":130000`, `\"BudgetMonth\":\"2026-11-01T00:00:00Z\"`} {
		if !strings.Contains(lines[0], col) {
			t.Fatalf("drop log line lacks %s, so the row can't be replayed:\n%s", col, lines[0])
		}
	}
}

func TestWriter_PoisonRowIsDroppedAlone(t *testing.T) {
	drops := captureDrops(t)
	poison := fullRow()
	w, db, reg := fakeWriter(t, fast, func(_ context.Context, _ int, ids []string) error {
		for _, id := range ids {
			if id == poison.ID {
				return &pgconn.PgError{Code: "23514", Message: "check constraint"}
			}
		}
		return nil
	})
	w.Add(fullRow())
	w.Add(fullRow())
	w.Add(poison)
	w.Add(fullRow())
	if err := closeWithin(t, w, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if db.written() != 3 || db.ids[poison.ID] {
		t.Fatalf("wrote %d rows (poison written: %v), want the 3 good rows", db.written(), db.ids[poison.ID])
	}
	if lines := drops(); len(lines) != 1 || !strings.Contains(lines[0], poison.ID) || !strings.Contains(lines[0], "reason=rejected") {
		t.Fatalf("drop log lines %q, want one for the poison row", lines)
	}
	if got := metric(t, reg, "allowance_ledger_rows_total", "dropped"); got != 1 {
		t.Fatalf("dropped %v, want 1", got)
	}
}

func TestWriter_CloseFlushesWithoutWaitingForTheInterval(t *testing.T) {
	opt := fast
	opt.interval = time.Hour
	w, db, reg := fakeWriter(t, opt, nil)
	for range 3 {
		w.Add(fullRow())
	}
	if err := closeWithin(t, w, time.Second); err != nil {
		t.Fatal(err)
	}
	if db.written() != 3 {
		t.Fatalf("wrote %d rows, want 3", db.written())
	}
	if got := metric(t, reg, "allowance_ledger_buffered_rows", ""); got != 0 {
		t.Fatalf("buffered gauge %v after Close, want 0", got)
	}
}

func TestWriter_CloseGivesUpAtItsDeadline(t *testing.T) {
	drops := captureDrops(t)
	w, _, reg := fakeWriter(t, fast, func(ctx context.Context, _ int, _ []string) error {
		<-ctx.Done()
		return ctx.Err()
	})
	for range 3 {
		w.Add(fullRow())
	}
	if err := closeWithin(t, w, 100*time.Millisecond); err == nil {
		t.Fatal("Close returned nil with 3 rows unwritten")
	}
	w.Add(fullRow())
	if n := len(drops()); n != 4 || metric(t, reg, "allowance_ledger_rows_total", "dropped") != 4 {
		t.Fatalf("logged %d drops, want 3 at close and 1 for the Add after it", n)
	}
}

func TestWriter_NilIsANoOp(t *testing.T) {
	var w *Writer
	w.Add(fullRow())
	if err := w.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}
