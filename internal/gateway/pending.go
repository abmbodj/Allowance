package gateway

import (
	"context"
	"fmt"
	"sync"
)

// pending counts budgeted requests from the moment Admit returns a hold until its settle
// has finished. A sync.WaitGroup can't do this job: after a Shutdown timeout, Wait runs
// while handlers the server gave up on may still add, and an Add from zero racing Wait is
// misuse.
type pending struct {
	mu   sync.Mutex
	n    int
	zero chan struct{}
}

func (p *pending) add() {
	p.mu.Lock()
	p.n++
	p.mu.Unlock()
}

func (p *pending) done() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n--
	if p.n == 0 && p.zero != nil {
		close(p.zero)
		p.zero = nil
	}
}

// wait returns nil once no request is pending, or an error naming how many are when ctx ends.
func (p *pending) wait(ctx context.Context) error {
	for {
		p.mu.Lock()
		n := p.n
		if n == 0 {
			p.mu.Unlock()
			return nil
		}
		if p.zero == nil {
			p.zero = make(chan struct{})
		}
		zero := p.zero
		p.mu.Unlock()
		select {
		case <-zero:
		case <-ctx.Done():
			return fmt.Errorf("%d budgeted requests have not settled: %w", n, ctx.Err())
		}
	}
}
