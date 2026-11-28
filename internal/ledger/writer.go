package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"
)

type options struct {
	buffer, batch       int
	interval            time.Duration
	minBackoff, backoff time.Duration // backoff is the ceiling
	statementTimeout    time.Duration
}

var defaults = options{
	buffer:           20_000,
	batch:            500,
	interval:         time.Second,
	minBackoff:       500 * time.Millisecond,
	backoff:          30 * time.Second,
	statementTimeout: 10 * time.Second,
}

// Writer batches rows into Postgres from one goroutine. A nil *Writer records nothing.
type Writer struct {
	q       querier
	closeDB func()
	opt     options

	mu      sync.RWMutex
	closed  bool
	rows    chan entry
	closing chan struct{}
	// stopped ends when Close's deadline passes, so the flusher stops retrying.
	stopped context.Context
	stop    context.CancelFunc
	done    chan struct{}

	batched atomic.Int64 // rows taken off the channel and not yet committed
	oldest  atomic.Int64 // unix nanos of the oldest uncommitted row in the batch, 0 if none
	lost    atomic.Int64 // rows dropped by the flusher after Close

	rowsTotal *prometheus.CounterVec
	flushes   *prometheus.HistogramVec
}

type entry struct {
	Row
	at time.Time
}

func newWriter(q querier, closeDB func(), reg prometheus.Registerer, opt options) *Writer {
	w := &Writer{
		q:       q,
		closeDB: closeDB,
		opt:     opt,
		rows:    make(chan entry, opt.buffer),
		closing: make(chan struct{}),
		done:    make(chan struct{}),
		rowsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "allowance_ledger_rows_total",
			Help: "Ledger rows by result: written, duplicate (already present) or dropped.",
		}, []string{"result"}),
		flushes: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "allowance_ledger_flush_seconds",
			Help:    "Ledger insert statements by result.",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 10},
		}, []string{"result"}),
	}
	w.stopped, w.stop = context.WithCancel(context.Background())
	reg.MustRegister(w.rowsTotal, w.flushes,
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "allowance_ledger_buffered_rows",
			Help: "Ledger rows in memory, not yet committed.",
		}, func() float64 { return float64(len(w.rows)) + float64(w.batched.Load()) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "allowance_ledger_oldest_unwritten_seconds",
			Help: "Age of the oldest ledger row not yet committed, 0 when none.",
		}, func() float64 {
			if o := w.oldest.Load(); o != 0 {
				return time.Since(time.Unix(0, o)).Seconds()
			}
			return 0
		}))
	for _, r := range []string{"written", "duplicate", "dropped"} {
		w.rowsTotal.WithLabelValues(r)
	}
	go w.run()
	return w
}

// Add queues r and never blocks. When the buffer is full, or after Close, it drops r and
// logs the whole row so it can be replayed.
func (w *Writer) Add(r Row) {
	if w == nil {
		return
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		w.drop(r, "writer closed", nil)
		return
	}
	select {
	case w.rows <- entry{r, time.Now()}:
	default:
		w.drop(r, "buffer full", nil)
	}
}

// Ping runs one statement against the database. A nil *Writer answers nil.
func (w *Writer) Ping(ctx context.Context) error {
	if w == nil {
		return nil
	}
	_, err := w.q.Exec(ctx, "select 1")
	return err
}

// Close stops intake and flushes what is buffered until ctx ends. Rows still unwritten
// then are logged as dropped. Call it once.
func (w *Writer) Close(ctx context.Context) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	w.closed = true
	close(w.closing)
	w.mu.Unlock()
	select {
	case <-w.done:
	case <-ctx.Done():
		w.stop()
		<-w.done
	}
	w.stop()
	w.closeDB()
	if n := w.lost.Load(); n > 0 {
		return fmt.Errorf("ledger: %d rows unwritten at close", n)
	}
	return nil
}

func (w *Writer) run() {
	defer close(w.done)
	for {
		batch, open := w.collect()
		left := w.flush(batch)
		w.batched.Store(0)
		w.oldest.Store(0)
		if !open || left != nil {
			for _, e := range left {
				w.drop(e.Row, "writer closed", nil)
			}
			// Close holds intake shut, so this drains the channel for good.
			for len(w.rows) > 0 {
				w.drop((<-w.rows).Row, "writer closed", nil)
				w.lost.Add(1)
			}
			w.lost.Add(int64(len(left)))
			return
		}
	}
}

// collect waits for a first row, then gathers rows until the batch is full or the interval
// since that first row passes. Once closing, it takes only what is already buffered, and
// reports false when nothing is.
func (w *Writer) collect() ([]entry, bool) {
	var batch []entry
	var deadline <-chan time.Time
	take := func(e entry) {
		if batch == nil {
			deadline = time.After(w.opt.interval)
			w.oldest.Store(e.at.UnixNano())
		}
		batch = append(batch, e)
		w.batched.Store(int64(len(batch)))
	}
	for len(batch) < w.opt.batch {
		select {
		case e := <-w.rows:
			take(e)
		case <-deadline:
			return batch, true
		case <-w.closing:
			for len(batch) < w.opt.batch {
				select {
				case e := <-w.rows:
					take(e)
				default:
					return batch, len(batch) > 0
				}
			}
		}
	}
	return batch, true
}

// flush writes batch, retrying transient errors with backoff until it succeeds or Close's
// deadline passes. It returns the rows left unwritten, which is nil unless stopped.
func (w *Writer) flush(batch []entry) []entry {
	if len(batch) == 0 {
		return nil
	}
	rows := make([]Row, len(batch))
	for i, e := range batch {
		rows[i] = e.Row
	}
	backoff := w.opt.minBackoff
	for {
		ctx, cancel := context.WithTimeout(w.stopped, w.opt.statementTimeout)
		start := time.Now()
		written, err := insert(ctx, w.q, rows)
		cancel()
		switch {
		case err == nil:
			w.flushes.WithLabelValues("ok").Observe(time.Since(start).Seconds())
			w.rowsTotal.WithLabelValues("written").Add(float64(written))
			w.rowsTotal.WithLabelValues("duplicate").Add(float64(int64(len(rows)) - written))
			return nil
		case w.stopped.Err() != nil:
			return batch
		case transient(err):
			w.flushes.WithLabelValues("retry").Observe(time.Since(start).Seconds())
			if isMissingGrant(err) {
				slog.Error("ledger insert denied: grant usage on schema allowance and insert on allowance.requests to the DATABASE_URL role; rows wait in memory until then", "rows", len(rows), "backoff", backoff, "err", err)
			} else {
				slog.Warn("ledger insert failed; retrying", "rows", len(rows), "backoff", backoff, "err", err)
			}
			select {
			case <-time.After(backoff):
			case <-w.stopped.Done():
				return batch
			}
			backoff = min(backoff*2, w.opt.backoff)
		case len(batch) == 1:
			w.flushes.WithLabelValues("dropped").Observe(time.Since(start).Seconds())
			w.drop(rows[0], "rejected", err)
			return nil
		default:
			// The data, not the network: retry row by row so one bad row can't take the
			// rest of the batch with it.
			w.flushes.WithLabelValues("dropped").Observe(time.Since(start).Seconds())
			var left []entry
			for _, e := range batch {
				left = append(left, w.flush([]entry{e})...)
			}
			return left
		}
	}
}

// transient errors are worth retrying: anything that isn't the server rejecting the
// statement, plus the server's connection, transaction, resource and operator classes. A
// missing grant (SQLSTATE 42501) is also transient: it rejects every row alike, so it is
// the operator's to fix, and dropping rows one by one would lose all of them.
func transient(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return true
	}
	if isMissingGrant(err) {
		return true
	}
	switch pgErr.Code[:2] {
	case "08", "40", "53", "57":
		return true
	}
	return false
}

func isMissingGrant(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501"
}

func (w *Writer) drop(r Row, reason string, err error) {
	w.rowsTotal.WithLabelValues("dropped").Inc()
	// Every column as JSON, so the row can be replayed from the log line.
	row, _ := json.Marshal(r)
	slog.Error("ledger row dropped", "reason", reason, "row", string(row), "err", err)
}
