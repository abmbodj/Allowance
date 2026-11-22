// Package breaker is a per-process circuit breaker for one provider endpoint. Several
// gateway copies each keep their own, so each one learns of an outage from its own
// failures and none waits on shared state to stop calling a dead provider.
package breaker

import (
	"cmp"
	"sync"
	"sync/atomic"
	"time"
)

type State int

const (
	Closed State = iota
	HalfOpen
	Open
)

type Config struct {
	// Failures is how many consecutive failures open the breaker. Zero means 5.
	Failures int
	// Cooldown is the first open period. Zero means 10 seconds.
	Cooldown time.Duration
	// MaxCooldown caps the doubling after each failed probe. Zero means 60 seconds.
	MaxCooldown time.Duration
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
	// OnChange, if set, gets the new state on every transition. It runs under the
	// breaker's lock, so it must not call back into the breaker.
	OnChange func(State)
}

type Breaker struct {
	mu    sync.Mutex
	cfg   Config
	state State
	// gen changes on every state change, so a ticket from an earlier state reports nothing.
	gen      uint64
	failures int
	// until is when an Open breaker may probe. Block also sets it in any state.
	until    time.Time
	cooldown time.Duration
	probing  bool
}

func New(cfg Config) *Breaker {
	cfg.Failures = cmp.Or(cfg.Failures, 5)
	cfg.Cooldown = cmp.Or(cfg.Cooldown, 10*time.Second)
	cfg.MaxCooldown = max(cmp.Or(cfg.MaxCooldown, time.Minute), cfg.Cooldown)
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Breaker{cfg: cfg, cooldown: cfg.Cooldown}
}

type Result int

const (
	// Success is a response the provider served.
	Success Result = iota
	// Failure is a connect error, a 5xx, an auth error, no response or a body cut short.
	Failure
	// Neutral is a sane answer that says nothing about the provider's health: a client
	// 4xx or a 429.
	Neutral
)

// Ticket is permission for one attempt. Report it exactly once; later Reports do nothing.
type Ticket struct {
	b     *Breaker
	gen   uint64
	probe bool
	done  *atomic.Bool
}

// Allow returns a ticket, or false while the breaker is Open or blocked, or while a
// half-open probe is already out. The first Allow after an Open breaker's until passes
// moves it to HalfOpen and returns the probe ticket.
func (b *Breaker) Allow() (Ticket, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cfg.Now().Before(b.until) {
		return Ticket{}, false
	}
	switch b.state {
	case Open:
		b.set(HalfOpen)
	case HalfOpen:
		if b.probing {
			return Ticket{}, false
		}
	}
	b.probing = b.state == HalfOpen
	return Ticket{b, b.gen, b.probing, new(atomic.Bool)}, true
}

// Probe is true for the half-open probe. It holds every other attempt off the endpoint
// until it is reported, so a caller reports it as soon as the provider answers, and any
// other ticket only once its response has ended.
func (t Ticket) Probe() bool { return t.probe }

// Report applies r if the ticket's state is still current. A probe's Success or Neutral
// closes the breaker and resets the cooldown; its Failure reopens it with the cooldown
// doubled up to MaxCooldown. In Closed, a Failure counts and a Success resets the count.
func (t Ticket) Report(r Result) {
	if t.b == nil || t.done.Swap(true) {
		return
	}
	b := t.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if t.gen != b.gen {
		return
	}
	switch {
	case t.probe && r == Failure:
		b.cooldown = min(2*b.cooldown, b.cfg.MaxCooldown)
		b.open()
	case t.probe:
		b.cooldown = b.cfg.Cooldown
		b.set(Closed)
	case r == Failure:
		b.fail()
	case r == Success:
		b.failures = 0
	}
}

// Block keeps the breaker from allowing attempts until at least until, without counting a
// failure. A 429's Retry-After uses it. It never changes State.
func (b *Breaker) Block(until time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if until.After(b.until) {
		b.until = until
	}
}

// Failure counts a failure outside any ticket, such as a probe's stream that broke
// mid-body after the probe was reported. It counts only in Closed, so it never reopens a breaker from HalfOpen.
func (b *Breaker) Failure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == Closed {
		b.fail()
	}
}

// Ready is true when Allow would return a ticket now. It takes none.
func (b *Breaker) Ready() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.cfg.Now().Before(b.until) && !(b.state == HalfOpen && b.probing)
}

// State is for metrics.
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// Until is the earliest time Allow can return a ticket again, for a 503's Retry-After. It
// is in the past when Allow would succeed now, unless a probe is out.
func (b *Breaker) Until() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.until
}

func (b *Breaker) fail() {
	b.failures++
	if b.failures >= b.cfg.Failures {
		b.open()
	}
}

func (b *Breaker) open() {
	if until := b.cfg.Now().Add(b.cooldown); until.After(b.until) {
		b.until = until
	}
	b.set(Open)
}

func (b *Breaker) set(s State) {
	b.state, b.gen, b.failures, b.probing = s, b.gen+1, 0, false
	if b.cfg.OnChange != nil {
		b.cfg.OnChange(s)
	}
}

func (s State) String() string {
	switch s {
	case Closed:
		return "closed"
	case HalfOpen:
		return "half_open"
	}
	return "open"
}
