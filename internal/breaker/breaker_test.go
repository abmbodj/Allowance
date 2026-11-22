package breaker

import (
	"slices"
	"sync"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newBreaker(t *testing.T) (*Breaker, *clock) {
	t.Helper()
	c := &clock{time.Date(2096, 1, 1, 0, 0, 0, 0, time.UTC)}
	return New(Config{Failures: 3, Cooldown: 10 * time.Second, MaxCooldown: 35 * time.Second, Now: c.now}), c
}

func allow(t *testing.T, b *Breaker) Ticket {
	t.Helper()
	tk, ok := b.Allow()
	if !ok {
		t.Fatalf("Allow refused in state %v", b.State())
	}
	return tk
}

func refused(t *testing.T, b *Breaker, why string) {
	t.Helper()
	if _, ok := b.Allow(); ok {
		t.Fatalf("Allow granted a ticket %s", why)
	}
}

func fail(t *testing.T, b *Breaker, n int) {
	t.Helper()
	for range n {
		allow(t, b).Report(Failure)
	}
}

func TestBreaker_OnChangeSeesEveryTransition(t *testing.T) {
	c := &clock{time.Date(2096, 1, 1, 0, 0, 0, 0, time.UTC)}
	var seen []string
	b := New(Config{Failures: 2, Cooldown: time.Second, Now: c.now, OnChange: func(s State) { seen = append(seen, s.String()) }})
	fail(t, b, 2)
	c.advance(time.Second)
	allow(t, b).Report(Failure)
	c.advance(2 * time.Second)
	allow(t, b).Report(Success)
	allow(t, b).Report(Success)
	if want := []string{"open", "half_open", "open", "half_open", "closed"}; !slices.Equal(seen, want) {
		t.Fatalf("transitions %v, want %v", seen, want)
	}
}

func TestBreaker_OpensAfterConsecutiveFailures(t *testing.T) {
	b, _ := newBreaker(t)
	fail(t, b, 2)
	allow(t, b).Report(Success)
	allow(t, b).Report(Neutral)
	fail(t, b, 2)
	if b.State() != Closed {
		t.Fatalf("state %v after a success broke the run of failures, want closed", b.State())
	}
	fail(t, b, 1)
	if b.State() != Open {
		t.Fatalf("state %v after 3 consecutive failures, want open", b.State())
	}
	refused(t, b, "while open")
}

func TestBreaker_HalfOpenAllowsOneProbe(t *testing.T) {
	b, c := newBreaker(t)
	fail(t, b, 3)
	c.advance(9 * time.Second)
	refused(t, b, "before the cooldown passed")
	c.advance(time.Second)

	var wg sync.WaitGroup
	var mu sync.Mutex
	var granted []Ticket
	for range 16 {
		wg.Go(func() {
			if tk, ok := b.Allow(); ok {
				mu.Lock()
				granted = append(granted, tk)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(granted) != 1 || b.State() != HalfOpen {
		t.Fatalf("%d tickets in state %v, want 1 probe while half-open", len(granted), b.State())
	}
	granted[0].Report(Success)
	if b.State() != Closed {
		t.Fatalf("state %v after the probe succeeded, want closed", b.State())
	}
	allow(t, b)
}

func TestBreaker_FailedProbesDoubleTheCooldownUpToTheCap(t *testing.T) {
	b, c := newBreaker(t)
	fail(t, b, 3)
	for _, cooldown := range []time.Duration{20 * time.Second, 35 * time.Second, 35 * time.Second} {
		c.advance(b.Until().Sub(c.now()))
		allow(t, b).Report(Failure)
		if b.State() != Open || b.Until().Sub(c.now()) != cooldown {
			t.Fatalf("state %v, open for %v after a failed probe, want open for %v", b.State(), b.Until().Sub(c.now()), cooldown)
		}
	}
	c.advance(35 * time.Second)
	allow(t, b).Report(Neutral)
	if b.State() != Closed {
		t.Fatalf("state %v after a neutral probe, want closed", b.State())
	}
	fail(t, b, 3)
	if got := b.Until().Sub(c.now()); got != 10*time.Second {
		t.Fatalf("open for %v after closing, want the cooldown reset to 10s", got)
	}
}

func TestBreaker_BlockRefusesWithoutCountingAFailure(t *testing.T) {
	b, c := newBreaker(t)
	fail(t, b, 2)
	b.Block(c.now().Add(3 * time.Second))
	b.Block(c.now().Add(time.Second))
	refused(t, b, "while blocked")
	if b.State() != Closed {
		t.Fatalf("state %v while blocked, want closed", b.State())
	}
	c.advance(3 * time.Second)
	allow(t, b).Report(Success)
	fail(t, b, 2)
	if b.State() != Closed {
		t.Fatalf("state %v, want the block to have counted no failure", b.State())
	}
}

func TestBreaker_StaleAndRepeatedReportsDoNothing(t *testing.T) {
	b, c := newBreaker(t)
	// Slow requests from before an outage must not reopen the breaker once it recovered.
	inflight := []Ticket{allow(t, b), allow(t, b), allow(t, b)}
	fail(t, b, 3)
	c.advance(10 * time.Second)
	probe := allow(t, b)
	probe.Report(Success)
	probe.Report(Failure)
	if b.State() != Closed {
		t.Fatalf("state %v, want the probe's second report ignored", b.State())
	}
	for _, tk := range inflight {
		tk.Report(Failure)
	}
	if b.State() != Closed {
		t.Fatalf("state %v, want tickets from before the outage ignored", b.State())
	}
	tk := allow(t, b)
	tk.Report(Failure)
	tk.Report(Failure)
	tk.Report(Failure)
	fail(t, b, 1)
	if b.State() != Closed {
		t.Fatalf("state %v, want one ticket to count one failure", b.State())
	}
	var zero Ticket
	zero.Report(Failure)
}

func TestBreaker_TicketlessFailureCountsOnlyWhenClosed(t *testing.T) {
	b, c := newBreaker(t)
	fail(t, b, 2)
	b.Failure()
	if b.State() != Open {
		t.Fatalf("state %v, want a mid-stream failure to count toward opening", b.State())
	}
	c.advance(10 * time.Second)
	probe := allow(t, b)
	b.Failure()
	if b.State() != HalfOpen {
		t.Fatalf("state %v, want a ticketless failure ignored while half-open", b.State())
	}
	probe.Report(Success)
	if b.State() != Closed {
		t.Fatalf("state %v, want closed", b.State())
	}
}

func TestBreaker_ReadyPredictsAllowWithoutTakingATicket(t *testing.T) {
	b, c := newBreaker(t)
	ready := func(want bool, why string) {
		t.Helper()
		for range 2 {
			if got := b.Ready(); got != want {
				t.Fatalf("Ready %v %s, want %v", got, why, want)
			}
		}
	}
	ready(true, "while closed")
	if allow(t, b).Probe() {
		t.Fatal("a closed breaker's ticket is a probe")
	}
	b.Block(c.now().Add(time.Second))
	ready(false, "while blocked")
	c.advance(time.Second)
	fail(t, b, 3)
	ready(false, "while open")
	c.advance(10 * time.Second)
	ready(true, "once the cooldown passed")
	if b.State() != Open {
		t.Fatalf("state %v, want Ready to leave the breaker open", b.State())
	}
	probe := allow(t, b)
	if !probe.Probe() {
		t.Fatal("the half-open ticket is not a probe")
	}
	ready(false, "while the probe is out")
	refused(t, b, "while the probe is out")
	probe.Report(Success)
	ready(true, "after the probe closed it")
}
