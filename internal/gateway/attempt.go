package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/abmbodj/allowance/internal/breaker"
	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/openai"
	"github.com/abmbodj/allowance/internal/provider"
)

// Resilience tunes the attempt loop. The zero value means the defaults.
type Resilience struct {
	// StreamHeaderTimeout bounds request to 2xx headers for a stream, and for any target
	// that streams upstream whatever the client asked. Default 30s.
	StreamHeaderTimeout time.Duration
	// HeaderTimeout is the same for a non-stream to an upstream that answers in the
	// client's format, which sends headers only after generation.
	// Default 10m, the OpenAI SDK's request timeout.
	HeaderTimeout time.Duration
	// IdleTimeout bounds each upstream body read after commit. Default 2m, since a
	// reasoning model can stream nothing for over a minute.
	IdleTimeout time.Duration
	// RetryWindow is how long after the first attempt a new one may start. Default 20s.
	RetryWindow time.Duration
	// MaxAttempts counts across all targets. Default 4.
	MaxAttempts int
	// TriesPerTarget defaults to 2.
	TriesPerTarget int
	Breaker        breaker.Config
}

func (r Resilience) withDefaults() Resilience {
	r.StreamHeaderTimeout = cmp.Or(r.StreamHeaderTimeout, 30*time.Second)
	r.HeaderTimeout = cmp.Or(r.HeaderTimeout, 10*time.Minute)
	r.IdleTimeout = cmp.Or(r.IdleTimeout, 2*time.Minute)
	r.RetryWindow = cmp.Or(r.RetryWindow, 20*time.Second)
	r.MaxAttempts = cmp.Or(r.MaxAttempts, 4)
	r.TriesPerTarget = cmp.Or(r.TriesPerTarget, 2)
	return r
}

// served is how the attempt loop ended. At most one attempt can have been billed: the
// committed one, or the unanswered one that ended the loop.
type served struct {
	// target is the committed target, else the last one attempted, else the first planned.
	target   budget.Target
	index    int
	attempts int
	// status is what the client got, 0 if nothing.
	status  int
	out     outcome
	decoder openai.Decoder
	err     error
	// committedToClient is set once the status line went to the client, with the first
	// response byte. Before that a truncated answer can still become a clean 502.
	committedToClient bool
}

// class is what one attempt's result allows next.
type class int

const (
	// committed is 2xx headers: relay it, and never attempt again.
	committed class = iota
	// final is the client's own error: relay it and charge nothing. From a fallback it
	// may be the fallback's own, so the loop moves on instead.
	final
	// retry is proven unbilled: no connection, a 5xx, or an auth error.
	retry
	// shed is a 429: proven unbilled. Block the endpoint if the 429 says it is throttled,
	// and take the next target.
	shed
	// noResponse means the request was written and no headers came: it may be billed, so
	// the loop stops.
	noResponse
)

func classify(wrote bool, resp *http.Response, err error) class {
	switch {
	case err != nil && wrote && !closedIdle(err):
		return noResponse
	case err != nil:
		return retry
	case resp.StatusCode >= 200 && resp.StatusCode <= 299:
		return committed
	case resp.StatusCode == http.StatusTooManyRequests:
		return shed
	case resp.StatusCode >= 500, resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return retry
	}
	return final
}

// result names an attempt for allowance_attempts_total.
func result(c class, resp *http.Response) string {
	switch {
	case c == committed:
		return "ok"
	case c == noResponse:
		return "no_response"
	case c == final:
		return "client_4xx"
	case c == shed:
		return "429"
	case resp == nil:
		return "connect_error"
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return "auth_error"
	}
	return "5xx"
}

// closedIdle is net/http's error for a pooled connection the server closed before the
// request was sent, so the server never read it. net/http does not replay a POST on it,
// and the error is unexported, so it is matched by its text.
func closedIdle(err error) bool {
	return strings.Contains(err.Error(), "http: server closed idle connection")
}

// throttled is a 429 that says the endpoint is over its limit, so every caller would get
// one: it gives Retry-After, or reports a request or token limit spent. Any other 429 is
// about its own request, such as one too large for the tokens-per-minute limit.
func throttled(h http.Header) bool {
	return h.Get("Retry-After") != "" || h.Get("X-Ratelimit-Remaining-Requests") == "0" || h.Get("X-Ratelimit-Remaining-Tokens") == "0"
}

// retryAfter parses Retry-After as seconds or an HTTP date, capped at a minute. It is 0
// when absent or unparsable.
func retryAfter(h http.Header, now time.Time) time.Duration {
	v := h.Get("Retry-After")
	var d time.Duration
	if s, err := strconv.ParseInt(v, 10, 64); err == nil {
		d = time.Duration(min(s, 60)) * time.Second
	} else if t, err := http.ParseTime(v); err == nil {
		d = t.Sub(now)
	}
	return min(max(d, 0), time.Minute)
}

// backoff is full jitter: random in [0, min(1s, 100ms * 2^try)).
func backoff(try int) time.Duration {
	return rand.N(min(time.Second, 100*time.Millisecond<<min(try, 10)))
}

// maxErrorBody bounds what the gateway keeps of an upstream error to relay it.
const maxErrorBody = 64 << 10

// serve runs the attempt loop and, on commit, relays the response.
func (g *Gateway) serve(w http.ResponseWriter, r *http.Request, p plan, maxOut int64, stream bool, t *requestTimes) (s served) {
	defer func() { t.end = time.Now() }()
	// Attempts outlive a departed client, so a committed response is still read for usage.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), requestLifetime)
	defer cancel()
	res := g.resilience
	first, allOpen := time.Now(), true
	var last struct {
		call   provider.Call
		status int
		header http.Header
		body   []byte
		// hidden is an answer about the gateway rather than the client's request: an auth
		// error on the gateway's own key, or a fallback's client error, which can name the
		// fallback's model and need not hold for the model the client asked for.
		hidden bool
	}
	s.target, s.index = p[0].target, p[0].index
targets:
	for i, pl := range p {
		br := g.breakers[pl.target.Provider]
		for try := range res.TriesPerTarget {
			if s.attempts == res.MaxAttempts || (s.attempts > 0 && time.Since(first) > res.RetryWindow) {
				break targets
			}
			if r.Context().Err() != nil {
				s.out = outcomeClientGone
				return s
			}
			ticket, ok := br.Allow()
			if !ok {
				g.metrics.attempt(pl.target, "skipped_open")
				break
			}
			allOpen = false
			s.attempts++
			s.target, s.index = pl.target, pl.index
			t.upstreamReq = time.Now()
			if t.firstReq.IsZero() {
				t.firstReq = t.upstreamReq
			}
			timeout := res.HeaderTimeout
			if stream || pl.call.StreamsUpstream() {
				timeout = res.StreamHeaderTimeout
			}
			resp, wrote, timer, err := g.do(ctx, pl.call, r.Header.Get("Accept"), maxOut, timeout)
			c := classify(wrote, resp, err)
			if c == committed && !timer.Stop() {
				// The header timer fired as the headers came, so the body is already cut off.
				resp.Body.Close()
				c, err = noResponse, context.DeadlineExceeded
			}
			g.metrics.attempt(pl.target, result(c, resp))
			switch c {
			case committed:
				if ticket.Probe() {
					// A probe holds every other attempt off the endpoint until it is reported.
					ticket.Report(breaker.Success)
				}
				defer resp.Body.Close()
				defer timer.Stop()
				copyResponseHeaders(w.Header(), pl.call.Header(resp.Header))
				w.Header().Set("X-Allowance-Provider", pl.target.Provider)
				if pl.target.Model != "" {
					w.Header().Set("X-Allowance-Model", pl.target.Model)
				} else {
					w.Header().Del("X-Allowance-Model")
				}
				s.status, s.decoder = resp.StatusCode, pl.call.NewDecoder()
				s.out, s.committedToClient, s.err = relay(w, r, resp.StatusCode, idleBody{resp.Body, timer, res.IdleTimeout}, s.decoder, t)
				// A refusal in the body before any message began is proven unbilled, and
				// nothing reached the client, so the next target may serve.
				unbilled := s.out == outcomeUpstreamTruncated && !s.committedToClient && errors.Is(s.err, provider.ErrNotStarted)
				if s.out == outcomeUpstreamTruncated && !s.committedToClient && !unbilled {
					// Nothing reached the client yet, as with an aggregated answer, so it
					// gets a clean error instead of a broken connection.
					clear(w.Header())
					errUpstream.write(w)
					s.status = errUpstream.status
				}
				// Headers alone do not show a healthy provider: a body cut short is a failure,
				// and one read to its end, even for a departed client, is a success.
				switch {
				case s.out != outcomeUpstreamTruncated:
					ticket.Report(breaker.Success)
				case ticket.Probe():
					br.Failure()
				default:
					ticket.Report(breaker.Failure)
				}
				if unbilled {
					clear(w.Header())
					s.status, s.decoder = 0, nil
					continue targets
				}
				return s
			case noResponse:
				timer.Stop()
				ticket.Report(breaker.Failure)
				errNoResponse.write(w)
				s.status, s.out, s.err = errNoResponse.status, outcomeUpstreamNoResponse, err
				return s
			}
			if resp != nil {
				// The attempt's timer still runs, so an error body that stalls ends with it.
				body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
				if err != nil {
					body = nil
				}
				resp.Body.Close()
				keyRejected := c == final && pl.call.KeyRejected(resp.StatusCode, body)
				if keyRejected {
					c = retry
				}
				last.call, last.status, last.header, last.body = pl.call, resp.StatusCode, resp.Header, body
				last.hidden = resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || keyRejected || (c == final && pl.index > 0)
			}
			timer.Stop()
			switch c {
			case final:
				ticket.Report(breaker.Neutral)
				if !last.hidden {
					return g.relayError(w, s, last.call, last.status, last.header, last.body)
				}
				continue targets
			case shed:
				ticket.Report(breaker.Neutral)
				if throttled(resp.Header) {
					br.Block(time.Now().Add(max(retryAfter(resp.Header, time.Now()), time.Second)))
				}
				continue targets
			}
			s.err = err
			fallback := g.ready(p[i+1:])
			// A connect error is most often a stale pooled connection, and the primary model
			// is worth one quick retry. That retry's own report counts the request, so the
			// breaker counts it once. A probe is reported at once: its breaker allows no retry.
			quick := fallback && resp == nil && try == 0
			if quick && !ticket.Probe() {
				ticket.Report(breaker.Neutral)
			} else {
				ticket.Report(breaker.Failure)
			}
			if fallback {
				if quick && sleep(r, backoff(0)) {
					continue
				}
				continue targets
			}
			wait := backoff(try)
			if resp != nil {
				wait = max(wait, retryAfter(resp.Header, time.Now()))
			}
			if try == res.TriesPerTarget-1 || wait > 5*time.Second || time.Since(first)+wait > res.RetryWindow {
				break targets
			}
			if !sleep(r, wait) {
				s.out = outcomeClientGone
				return s
			}
		}
	}
	switch {
	case allOpen:
		var wait time.Duration
		for i, pl := range p {
			if d := time.Until(g.breakers[pl.target.Provider].Until()); i == 0 || d < wait {
				wait = d
			}
		}
		setRetryAfter(w, max(wait, time.Second))
		errProvidersUnavailable.write(w)
		s.attempts, s.status, s.out = 0, errProvidersUnavailable.status, outcomeUpstreamUnavailable
		return s
	case last.status > 0 && !last.hidden:
		return g.relayError(w, s, last.call, last.status, last.header, last.body)
	case last.status > 0:
		s.err = fmt.Errorf("upstream answered %d", last.status)
	}
	errUpstream.write(w)
	s.status, s.out = errUpstream.status, outcomeUpstreamUnavailable
	return s
}

// ready is true when some target in rest would take an attempt now.
func (g *Gateway) ready(rest plan) bool {
	for _, pl := range rest {
		if g.breakers[pl.target.Provider].Ready() {
			return true
		}
	}
	return false
}

// do sends one attempt. Its context ends when the returned timer fires, which the caller
// re-arms for each body read after commit.
func (g *Gateway) do(ctx context.Context, call provider.Call, accept string, maxOut int64, timeout time.Duration) (*http.Response, bool, *time.Timer, error) {
	ctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(timeout, cancel)
	// wrote never goes back to false: a failed internal retry does not unsend a request.
	var began, wrote atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteHeaders: func() { began.Store(true) },
		WroteRequest: func(i httptrace.WroteRequestInfo) {
			if i.Err == nil {
				wrote.Store(true)
			}
		},
	})
	req, err := call.NewRequest(ctx, maxOut)
	if err != nil {
		return nil, false, timer, err
	}
	// The client's Accept reaches an upstream that speaks the client's format. A
	// translating adapter sets its own.
	if accept != "" && req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := g.client.Do(req)
	// A cancel can end an HTTP/2 RoundTrip before WroteRequest reports a request that went
	// out, so once the headers were sent a fired timer counts the request as written.
	return resp, wrote.Load() || (err != nil && ctx.Err() != nil && began.Load()), timer, err
}

// relayError sends the client an upstream's error answer, which charges nothing.
func (g *Gateway) relayError(w http.ResponseWriter, s served, call provider.Call, status int, header http.Header, body []byte) served {
	copyResponseHeaders(w.Header(), call.Header(header))
	w.WriteHeader(status)
	w.Write(call.ErrorBody(status, body))
	s.status, s.out = status, outcomeOK
	return s
}

func sleep(r *http.Request, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-r.Context().Done():
		return false
	case <-t.C:
		return true
	}
}

// idleBody arms the attempt's timer around each upstream read only, so a stalled upstream
// ends the stream and a client slow to take it does not.
type idleBody struct {
	io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (b idleBody) Read(p []byte) (int, error) {
	b.timer.Reset(b.idle)
	defer b.timer.Stop()
	return b.Reader.Read(p)
}
