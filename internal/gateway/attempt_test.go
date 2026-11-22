package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/abmbodj/allowance/internal/breaker"
	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/provider"
)

// roundTrip stands in for the transport where a real server cannot pin the timing: it
// fires the trace hooks itself, as net/http would.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func wroteHeaders(r *http.Request) {
	if h := httptrace.ContextClientTrace(r.Context()).WroteHeaders; h != nil {
		h()
	}
}

func wroteRequest(r *http.Request, err error) {
	if h := httptrace.ContextClientTrace(r.Context()).WroteRequest; h != nil {
		h(httptrace.WroteRequestInfo{Err: err})
	}
}

// newLoop is a gateway whose plan falls back from provider openai, at primary.test, to
// openai-b, at backup.test. Every attempt goes through rt.
func newLoop(res Resilience, rt roundTrip) (*Gateway, plan) {
	primary := provider.Endpoint{Kind: provider.OpenAI, BaseURL: "http://primary.test"}
	backup := provider.Endpoint{Kind: provider.OpenAI, BaseURL: "http://backup.test"}
	g := New(Config{Providers: map[string]provider.Endpoint{"openai": primary, "openai-b": backup}, Resilience: res, Metrics: prometheus.NewRegistry()})
	g.client.Transport = rt
	return g, plan{
		{target: budget.Target{Provider: "openai", Model: "a"}, call: provider.Passthrough(primary, []byte(`{}`))},
		{target: budget.Target{Provider: "openai-b", Model: "b"}, index: 1, call: provider.Passthrough(backup, []byte(`{}`))},
	}
}

func serveOnce(g *Gateway, p plan) (*httptest.ResponseRecorder, served) {
	w := httptest.NewRecorder()
	s := g.serve(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), p, 0, true, &requestTimes{})
	return w, s
}

// serveVia runs one request through a new loop and counts its attempts.
func serveVia(t *testing.T, res Resilience, rt roundTrip) (*httptest.ResponseRecorder, served, int32) {
	t.Helper()
	var calls atomic.Int32
	g, p := newLoop(res, func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return rt(r)
	})
	w, s := serveOnce(g, p)
	return w, s, calls.Load()
}

func reply(code int) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}
}

// A 5xx on the primary moves on only to a fallback that would take the attempt. With the
// backup's breaker open, the primary gets its retry instead.
func TestServe_APrimary5xxStaysWhenTheFallbackIsOpen(t *testing.T) {
	var primary, backup atomic.Int32
	g, p := newLoop(Resilience{}, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "backup.test" {
			backup.Add(1)
			return reply(http.StatusOK), nil
		}
		if primary.Add(1) == 1 {
			return reply(http.StatusServiceUnavailable), nil
		}
		return reply(http.StatusOK), nil
	})
	g.breakers["openai-b"].Block(time.Now().Add(time.Minute))
	if w, s := serveOnce(g, p); w.Code != http.StatusOK || s.target.Provider != "openai" || primary.Load() != 2 || backup.Load() != 0 {
		t.Fatalf("status %d from %s after %d primary and %d backup attempts, want the primary's retry to serve", w.Code, s.target.Provider, primary.Load(), backup.Load())
	}
}

// The quick retry of a refused dial is one request's failure, so it counts once toward
// opening the breaker.
func TestServe_AQuickConnectRetryCountsOneFailure(t *testing.T) {
	var primary atomic.Int32
	g, p := newLoop(Resilience{Breaker: breaker.Config{Failures: 2}}, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "backup.test" {
			return reply(http.StatusOK), nil
		}
		primary.Add(1)
		return nil, errors.New("dial tcp: connection refused")
	})
	for i := range 2 {
		if w, _ := serveOnce(g, p); w.Code != http.StatusOK {
			t.Fatalf("request %d: status %d, want the backup's 200", i, w.Code)
		}
	}
	if got := primary.Load(); got != 4 {
		t.Fatalf("primary got %d attempts over two requests, want a dial and its quick retry for each", got)
	}
}

// ctxBody reads as a real response body does once its request's context ends.
type ctxBody struct{ ctx context.Context }

func (b ctxBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (ctxBody) Close() error { return nil }

func TestServe_HeadersAsTheHeaderTimerFiresAreNoResponse(t *testing.T) {
	w, s, calls := serveVia(t, Resilience{StreamHeaderTimeout: 20 * time.Millisecond}, func(r *http.Request) (*http.Response, error) {
		wroteHeaders(r)
		wroteRequest(r, nil)
		<-r.Context().Done()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: ctxBody{r.Context()}}, nil
	})
	if w.Code != http.StatusGatewayTimeout || s.out != outcomeUpstreamNoResponse || calls != 1 {
		t.Fatalf("status %d outcome %s after %d attempts, want one attempt ending 504 upstream_no_response", w.Code, s.out, calls)
	}
}

// Once request bytes went out, an attempt the transport cannot vouch for is charged and
// never retried, so a request is billed at most once.
func TestServe_AnAttemptThatMayHaveBeenSentIsNeverRetried(t *testing.T) {
	for _, tc := range []struct {
		name string
		rt   roundTrip
	}{
		// HTTP/2 RoundTrip returns on cancel without waiting for its writer to report.
		{"the timer fired before WroteRequest was reported", func(r *http.Request) (*http.Response, error) {
			wroteHeaders(r)
			<-r.Context().Done()
			return nil, r.Context().Err()
		}},
		{"a later failed write after a complete one", func(r *http.Request) (*http.Response, error) {
			wroteHeaders(r)
			wroteRequest(r, nil)
			wroteRequest(r, errors.New("broken pipe"))
			return nil, errors.New("connection reset")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, s, calls := serveVia(t, Resilience{StreamHeaderTimeout: 20 * time.Millisecond}, tc.rt)
			if w.Code != http.StatusGatewayTimeout || s.out != outcomeUpstreamNoResponse || calls != 1 {
				t.Fatalf("status %d outcome %s after %d attempts, want one attempt ending 504 upstream_no_response", w.Code, s.out, calls)
			}
		})
	}
}

// Only retry and shed lead to another attempt, and both are proven unbilled: nothing was
// written, or the provider answered with an error status.
func TestClassify(t *testing.T) {
	status := func(code int) *http.Response { return &http.Response{StatusCode: code} }
	broken := errors.New("connection reset")
	for _, tc := range []struct {
		name   string
		wrote  bool
		resp   *http.Response
		err    error
		want   class
		result string
	}{
		{"dial refused", false, nil, broken, retry, "connect_error"},
		{"written, then the connection broke", true, nil, broken, noResponse, "no_response"},
		{"written, then the header timer fired", true, nil, errors.New("context canceled"), noResponse, "no_response"},
		// net/http's own word that the server had closed the pooled connection before the
		// request, so it never read it. Go does not replay a POST on that error.
		{"written to a connection the server had closed while idle", true, nil,
			&url.Error{Op: "Post", URL: "http://upstream.test", Err: errors.New("http: server closed idle connection")}, retry, "connect_error"},
		{"2xx", true, status(200), nil, committed, "ok"},
		{"429", true, status(429), nil, shed, "429"},
		{"500", true, status(500), nil, retry, "5xx"},
		{"529", true, status(529), nil, retry, "5xx"},
		{"401", true, status(401), nil, retry, "auth_error"},
		{"403", true, status(403), nil, retry, "auth_error"},
		{"400", true, status(400), nil, final, "client_4xx"},
		{"404", true, status(404), nil, final, "client_4xx"},
		{"413", true, status(413), nil, final, "client_4xx"},
	} {
		got := classify(tc.wrote, tc.resp, tc.err)
		if got != tc.want {
			t.Errorf("%s: class %d, want %d", tc.name, got, tc.want)
		}
		if r := result(got, tc.resp); r != tc.result {
			t.Errorf("%s: attempt result %q, want %q", tc.name, r, tc.result)
		}
	}
}

// A non-stream gets headers only after generation, so it keeps M3's 10 minutes, the
// OpenAI SDK's request timeout. A reasoning model can stream nothing for over a minute.
func TestResilience_DefaultsLeaveRoomForLongGenerations(t *testing.T) {
	got := Resilience{}.withDefaults()
	if got.HeaderTimeout != 10*time.Minute || got.IdleTimeout != 2*time.Minute || got.StreamHeaderTimeout != 30*time.Second {
		t.Fatalf("header %v, idle %v, stream header %v; want 10m, 2m and 30s", got.HeaderTimeout, got.IdleTimeout, got.StreamHeaderTimeout)
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2096, 1, 1, 0, 0, 0, 0, time.UTC)
	for v, want := range map[string]time.Duration{
		"":                              0,
		"7":                             7 * time.Second,
		"3600":                          time.Minute,
		"-5":                            0,
		"soon":                          0,
		"Tue, 01 Jan 2096 00:00:30 GMT": 30 * time.Second,
		"Tue, 31 Dec 2095 23:59:00 GMT": 0,
	} {
		if got := retryAfter(http.Header{"Retry-After": {v}}, now); got != want {
			t.Errorf("Retry-After %q: %v, want %v", v, got, want)
		}
	}
}
