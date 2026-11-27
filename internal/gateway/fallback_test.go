package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/gateway"
	"github.com/abmbodj/allowance/internal/ledger"
	"github.com/abmbodj/allowance/internal/mockprovider"
	"github.com/abmbodj/allowance/internal/provider"
)

// The route falls back from the primary endpoint to a second OpenAI-compatible account,
// whose model costs three times as much input and twice as much output.
const fallbackPolicy = `
models:
  gpt-5.4-mini: {input: "1", cached_input: "0.5", output: "2", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
  mini-b: {provider: openai-b, input: "3", cached_input: "1", output: "4", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
routes:
  gpt-5.4-mini: [gpt-5.4-mini, mini-b]
apps:
  riven:
    default_tier: free
    tiers:
      free:
        rate: {requests: 100000, per: 1s, burst: 100000}
        daily_cap: "10"
        monthly_cap: "100"
        completion_tokens: {default: 100, max: 100}
        models: [gpt-5.4-mini]
`

func fallbackConfig(t *testing.T, primary, backup string, rdb *redis.Client) gateway.Config {
	t.Helper()
	policy, err := budget.ParsePolicy([]byte(fallbackPolicy))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config(primary)
	cfg.Providers["openai-b"] = provider.Endpoint{Kind: provider.OpenAI, BaseURL: backup, Key: upstreamKey}
	cfg.Policy, cfg.Budget = policy, budget.New(budget.Config{Redis: rdb, Policy: policy})
	return cfg
}

// counting counts the requests h receives.
type counting struct {
	calls atomic.Int32
	h     http.HandlerFunc
}

func (c *counting) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.calls.Add(1)
	c.h(w, r)
}

func status(code int, header ...string) *counting {
	return &counting{h: func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		for i := 0; i < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(code)
		fmt.Fprintf(w, `{"error":{"message":"status %d","type":"server_error","code":"x"}}`, code)
	}}
}

const fallbackStream = `{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}],"stream":true}`

// fallbackReservation is mini-b's worst case, the dearer of the two targets.
var fallbackReservation = (int64(len(fallbackStream))+4+3)*3000 + 100*4000

func TestRoute_ReservesTheDearestTargetsWorstCase(t *testing.T) {
	rdb := newRedis(t, redisURL(t))
	models := make(chan any, 1)
	truncate := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		models <- req["model"]
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n")
		http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	})
	gw := serve(t, gateway.New(fallbackConfig(t, serve(t, truncate).URL, "http://unused.test", rdb)))
	user := newUser(t)

	resp := post(t, t.Context(), gw, fallbackStream, user)
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("client read a truncated stream without an error")
	}
	if got := <-models; got != "gpt-5.4-mini" {
		t.Fatalf("primary got model %v", got)
	}
	// A truncated stream keeps the whole reservation, which shows what the hold reserved.
	waitCounter(t, rdb, user, fallbackReservation)
}

func TestFallback_ProvenUnbilledFailuresMoveToTheBackupAtItsPrice(t *testing.T) {
	for _, tc := range []struct {
		name         string
		primary      *counting
		primaryCalls int32
		result       string
		skipped      float64
		requests     int
	}{
		{"5xx takes the fallback at once", status(503), 2, "5xx", 0, 2},
		{"401 means the gateway's key is bad there", status(401), 2, "auth_error", 0, 2},
		{"429 blocks the primary until Retry-After", status(429, "Retry-After", "30"), 1, "429", 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rdb := newRedis(t, redisURL(t))
			backup := newUsageUpstream()
			cfg := fallbackConfig(t, serve(t, tc.primary).URL, serve(t, backup).URL, rdb)
			reg := prometheus.NewRegistry()
			cfg.Metrics = reg
			gw := serve(t, gateway.New(cfg))
			user := newUser(t)
			for range tc.requests {
				resp := post(t, t.Context(), gw, fallbackStream, user)
				if _, err := io.ReadAll(resp.Body); err != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("status %d, read error %v", resp.StatusCode, err)
				}
				if body := <-backup.bodies; body["model"] != "mini-b" {
					t.Fatalf("backup got model %v, want its own model id", body["model"])
				}
				if p, m := resp.Header.Get("X-Allowance-Provider"), resp.Header.Get("X-Allowance-Model"); p != "openai-b" || m != "mini-b" {
					t.Fatalf("served by %q %q, want the headers to name openai-b mini-b", p, m)
				}
			}
			if got := tc.primary.calls.Load(); got != tc.primaryCalls {
				t.Fatalf("primary got %d attempts, want %d", got, tc.primaryCalls)
			}
			// usageEvent's 20 input, 100 cached and 30 output tokens at mini-b's prices.
			waitCounter(t, rdb, user, int64(tc.requests)*(20*3000+100*1000+30*4000))
			for _, m := range []struct {
				labels map[string]string
				want   float64
			}{
				{map[string]string{"provider": "openai", "model": "gpt-5.4-mini", "result": tc.result}, float64(tc.primaryCalls)},
				{map[string]string{"provider": "openai-b", "model": "mini-b", "result": "ok"}, float64(tc.requests)},
			} {
				if got, _ := sample(t, reg, "allowance_attempts_total", m.labels); got != m.want {
					t.Errorf("attempts %v = %v, want %v", m.labels, got, m.want)
				}
			}
			if tc.skipped > 0 {
				if got, _ := sample(t, reg, "allowance_attempts_total", map[string]string{"provider": "openai", "result": "skipped_open"}); got != tc.skipped {
					t.Errorf("skipped the blocked primary %v times, want %v", got, tc.skipped)
				}
			}
			served := map[string]string{"route": "gpt-5.4-mini", "model": "mini-b", "provider": "openai-b", "fallback": "true", "outcome": "ok", "code": "2xx"}
			if got, _ := sample(t, reg, "allowance_requests_total", served); got != float64(tc.requests) {
				t.Errorf("requests served by the fallback %v, want %d", got, tc.requests)
			}
		})
	}
}

func TestFallback_UnansweredAttemptIsChargedAndNeverRetried(t *testing.T) {
	logs := captureLogs(t)
	rdb := newRedis(t, redisURL(t))
	release := make(chan struct{})
	hang := &counting{h: func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-release
	}}
	backup := status(200)
	cfg := fallbackConfig(t, serve(t, hang).URL, serve(t, backup).URL, rdb)
	t.Cleanup(func() { close(release) })
	cfg.Resilience.StreamHeaderTimeout = 200 * time.Millisecond
	gw := serve(t, gateway.New(cfg))
	user := newUser(t)

	resp := post(t, t.Context(), gw, fallbackStream, user)
	if resp.StatusCode != http.StatusGatewayTimeout || decodeError(t, resp).Error.Code != "upstream_no_response" {
		t.Fatalf("status %d, want 504 upstream_no_response", resp.StatusCode)
	}
	if hang.calls.Load() != 1 || backup.calls.Load() != 0 {
		t.Fatalf("primary got %d and backup %d attempts, want one possibly billed attempt only", hang.calls.Load(), backup.calls.Load())
	}
	if attrs, _ := logs.completion(t); attrs["outcome"] != "upstream_no_response" || attrs["charge"] != "reserved" {
		t.Fatalf("logged outcome=%q charge=%q", attrs["outcome"], attrs["charge"])
	}
	waitCounter(t, rdb, user, fallbackReservation)
}

func TestFallback_ClientErrorIsFinal(t *testing.T) {
	rdb := newRedis(t, redisURL(t))
	primary, backup := status(400), status(200)
	gw := serve(t, gateway.New(fallbackConfig(t, serve(t, primary).URL, serve(t, backup).URL, rdb)))
	user := newUser(t)

	resp := post(t, t.Context(), gw, fallbackStream, user)
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "status 400") {
		t.Fatalf("status %d body %s, want the primary's 400 relayed", resp.StatusCode, body)
	}
	if backup.calls.Load() != 0 {
		t.Fatal("a client error fell back")
	}
	waitCounter(t, rdb, user, 0)
}

// An auth error describes the gateway's own upstream key, and a fallback's client error
// can name the fallback's model id and need not hold for the model the client asked for.
// Neither reaches the client.
func TestFallback_UpstreamErrorsAboutTheGatewayAreNotRelayed(t *testing.T) {
	for _, tc := range []struct {
		name            string
		primary, backup *counting
	}{
		{"401 on every target", status(401), status(401)},
		{"403 on every target", status(403), status(403)},
		{"the fallback's 404 after the primary's 503", status(503), status(404)},
		{"the fallback's 400 after the primary's 429", status(429), status(400)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rdb := newRedis(t, redisURL(t))
			gw := serve(t, gateway.New(fallbackConfig(t, serve(t, tc.primary).URL, serve(t, tc.backup).URL, rdb)))
			user := newUser(t)

			resp := post(t, t.Context(), gw, fallbackStream, user)
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusBadGateway || strings.Contains(string(body), "status 4") || !strings.Contains(string(body), "upstream_unavailable") {
				t.Fatalf("status %d body %s, want the gateway's own 502 upstream_unavailable", resp.StatusCode, body)
			}
			waitCounter(t, rdb, user, 0)
		})
	}
}

func TestFallback_OverheadLeavesOutFailedAttempts(t *testing.T) {
	rdb := newRedis(t, redisURL(t))
	slow := &counting{h: func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusServiceUnavailable)
	}}
	cfg := fallbackConfig(t, serve(t, slow).URL, serve(t, newUsageUpstream()).URL, rdb)
	reg := prometheus.NewRegistry()
	cfg.Metrics = reg
	gw := serve(t, gateway.New(cfg))

	resp := post(t, t.Context(), gw, fallbackStream, newUser(t))
	if _, err := io.ReadAll(resp.Body); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, read error %v", resp.StatusCode, err)
	}
	if sum, n := sample(t, reg, "allowance_gateway_overhead_seconds", map[string]string{"phase": "pre"}); n != 1 || sum < 0 || sum >= 0.3 {
		t.Fatalf("pre overhead %vs over %d requests, want the gateway's own time without the failed 300ms attempt", sum, n)
	}
}

func TestFallback_StalledErrorBodyEndsAtTheHeaderTimeout(t *testing.T) {
	rdb := newRedis(t, redisURL(t))
	release := make(chan struct{})
	stall := &counting{h: func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"error":`))
		http.NewResponseController(w).Flush()
		<-release
	}}
	backup := newUsageUpstream()
	cfg := fallbackConfig(t, serve(t, stall).URL, serve(t, backup).URL, rdb)
	cfg.Resilience.StreamHeaderTimeout = 200 * time.Millisecond
	gw := serve(t, gateway.New(cfg))
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	start := time.Now()
	resp := post(t, ctx, gw, fallbackStream, newUser(t))
	if _, err := io.ReadAll(resp.Body); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, read error %v, want the backup's 200", resp.StatusCode, err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("took %v, want the 200ms header timeout to end the stalled error body", took)
	}
	if body := <-backup.bodies; body["model"] != "mini-b" {
		t.Fatalf("backup got model %v", body["model"])
	}
}

// A provider that sends 2xx headers and then always dies mid-stream is failing, however
// healthy its headers look, so it trips its breaker and traffic moves to the backup.
func TestFallback_StreamsThatAlwaysBreakOpenTheBreaker(t *testing.T) {
	rdb := newRedis(t, redisURL(t))
	truncate := &counting{h: func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n")
		http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}}
	backup := newUsageUpstream()
	cfg := fallbackConfig(t, serve(t, truncate).URL, serve(t, backup).URL, rdb)
	cfg.Resilience.Breaker.Failures = 3
	gw := serve(t, gateway.New(cfg))
	user := newUser(t)

	for i := range 3 {
		resp := post(t, t.Context(), gw, fallbackStream, user)
		if _, err := io.ReadAll(resp.Body); err == nil {
			t.Fatalf("request %d read a truncated stream without an error", i)
		}
	}
	resp := post(t, t.Context(), gw, fallbackStream, user)
	if _, err := io.ReadAll(resp.Body); err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("X-Allowance-Provider") != "openai-b" {
		t.Fatalf("status %d from %q, read error %v, want the backup to serve once the primary's breaker opened", resp.StatusCode, resp.Header.Get("X-Allowance-Provider"), err)
	}
	if got := truncate.calls.Load(); got != 3 {
		t.Fatalf("primary got %d attempts, want 3 before its breaker opened", got)
	}
}

// A 429 blocks the endpoint for everyone only when it says the endpoint is throttled. A
// 429 about one request, such as one too large for the tokens-per-minute limit, is that
// request's answer alone.
func TestFallback_OneRequestsRateLimitDoesNotBlockOthers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		header  []string
		blocked bool
	}{
		{"a 429 about the request", nil, false},
		{"a 429 with Retry-After", []string{"Retry-After", "30"}, true},
		{"a 429 with the request limit spent", []string{"X-Ratelimit-Remaining-Requests", "0"}, true},
		{"a 429 with the token limit spent", []string{"X-Ratelimit-Remaining-Tokens", "0"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var n atomic.Int32
			up := &counting{h: func(w http.ResponseWriter, r *http.Request) {
				if n.Add(1) == 1 {
					status(http.StatusTooManyRequests, tc.header...).h(w, r)
					return
				}
				mockprovider.New(mockprovider.Config{Chunks: 1}).ServeHTTP(w, r)
			}}
			gw := serve(t, gateway.New(config(serve(t, up).URL)))

			if resp := post(t, t.Context(), gw, chatBody, authed); resp.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("first user got %d, want its 429 relayed", resp.StatusCode)
			}
			other := map[string]string{"Authorization": "Bearer " + appKey, "X-End-User-ID": "user-2"}
			resp := post(t, t.Context(), gw, chatBody, other)
			if blocked := resp.StatusCode == http.StatusServiceUnavailable; blocked != tc.blocked || (!blocked && resp.StatusCode != http.StatusOK) {
				t.Fatalf("second user got %d after %d upstream calls, want blocked %v", resp.StatusCode, up.calls.Load(), tc.blocked)
			}
		})
	}
}

func TestFallback_EveryBreakerOpenIs503WithoutAnAttempt(t *testing.T) {
	rdb := newRedis(t, redisURL(t))
	primary, backup := status(503), status(503)
	cfg := fallbackConfig(t, serve(t, primary).URL, serve(t, backup).URL, rdb)
	cfg.Resilience.Breaker.Failures = 1
	reg := prometheus.NewRegistry()
	cfg.Metrics = reg
	gw := serve(t, gateway.New(cfg))
	user := newUser(t)

	if resp := post(t, t.Context(), gw, fallbackStream, user); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want the backup's 503 relayed", resp.StatusCode)
	}
	calls := primary.calls.Load() + backup.calls.Load()
	resp := post(t, t.Context(), gw, fallbackStream, user)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "10" || decodeError(t, resp).Error.Code != "providers_unavailable" {
		t.Fatalf("status %d Retry-After %q, want 503 providers_unavailable after 10s", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if got := primary.calls.Load() + backup.calls.Load(); got != calls {
		t.Fatalf("%d attempts while every breaker was open", got-calls)
	}
	if sum, n := sample(t, reg, "allowance_gateway_overhead_seconds", map[string]string{"phase": "pre"}); n != 1 || sum < 0 {
		t.Fatalf("pre overhead %vs over %d requests, want only the request that made attempts observed", sum, n)
	}
	// The first request's retry of the last target found it open too, so the backup was
	// skipped by both requests and the primary by the second only.
	for p, skips := range map[string]float64{"openai": 1, "openai-b": 2} {
		if got, _ := sample(t, reg, "allowance_breaker_state", map[string]string{"provider": p}); got != 2 {
			t.Errorf("%s breaker state %v, want 2 (open)", p, got)
		}
		if got, _ := sample(t, reg, "allowance_breaker_transitions_total", map[string]string{"provider": p, "to": "open"}); got != 1 {
			t.Errorf("%s opened %v times, want 1", p, got)
		}
		if got, _ := sample(t, reg, "allowance_attempts_total", map[string]string{"provider": p, "result": "skipped_open"}); got != skips {
			t.Errorf("%s skipped %v times, want %v", p, got, skips)
		}
	}
	waitCounter(t, rdb, user, 0)
}

// requestID finds a request's id in its prompt, where it travels as req:<id> because the
// translated providers drop the user field.
var requestID = regexp.MustCompile(`req:([A-Za-z0-9-]+)`)

// reads records the request ids that reached a mock's handler, and the usage the mock
// reported for each in X-Mock-Usage. A provider that read a request may have billed it.
type reads struct {
	mu    sync.Mutex
	ids   map[string]int
	usage map[string]string
	h     http.Handler
}

func newReads(h http.Handler) *reads {
	return &reads{ids: map[string]int{}, usage: map[string]string{}, h: h}
}

func (s *reads) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var id string
	if m := requestID.FindSubmatch(raw); m != nil {
		id = string(m[1])
	}
	s.mu.Lock()
	s.ids[id]++
	s.mu.Unlock()
	r.Body = io.NopCloser(bytes.NewReader(raw))
	s.h.ServeHTTP(w, r)
	s.mu.Lock()
	s.usage[id] = w.Header().Get("X-Mock-Usage")
	s.mu.Unlock()
}

// reported is the prompt and output tokens the mock reported for id.
func (s *reads) reported(id string) (prompt, output int64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := fmt.Sscanf(s.usage[id], "%d,%d", &prompt, &output)
	return prompt, output, err == nil
}

func (s *reads) counts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.ids)
}

// readOnce fails the test when a request id reached the mocks more than once in all. Once
// a provider read a request it may have billed it, so no other attempt may follow.
func readOnce(t *testing.T, mocks map[string]*reads) {
	t.Helper()
	by := map[string]map[string]int{}
	for name, m := range mocks {
		for id, n := range m.counts() {
			if by[id] == nil {
				by[id] = map[string]int{}
			}
			by[id][name] = n
		}
	}
	for id, at := range by {
		var n int
		for _, k := range at {
			n += k
		}
		if n > 1 {
			t.Errorf("request %s was read %v, want once at most", id, at)
		}
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// dials counts the requests the gateway's transport sends to each host.
type dials struct {
	mu sync.Mutex
	n  map[string]int64
}

func countDials(gw *gateway.Gateway) *dials {
	d := &dials{n: map[string]int64{}}
	gateway.WrapTransport(gw, func(rt http.RoundTripper) http.RoundTripper {
		return roundTripper(func(r *http.Request) (*http.Response, error) {
			d.mu.Lock()
			d.n[r.URL.Host]++
			d.mu.Unlock()
			return rt.RoundTrip(r)
		})
	})
	return d
}

func (d *dials) to(srv *httptest.Server) int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.n[strings.TrimPrefix(srv.URL, "http://")]
}

type result struct {
	start, end time.Time
	status     int
	err        error
}

func (r result) ok() bool { return r.err == nil && r.status == http.StatusOK }

// load runs workers that each send requests as their own end user until run has elapsed.
// With mixed set, every other request is buffered rather than streamed. It returns the
// users and a wait that blocks until the workers stop and returns every result.
func load(srv, prefix string, workers int, run time.Duration, mixed bool) ([]string, func() []result) {
	var (
		mu      sync.Mutex
		results []result
		users   []string
		wg      sync.WaitGroup
	)
	begin := time.Now()
	for i := range workers {
		user := fmt.Sprintf("%s-%d-%d", prefix, i, begin.UnixNano())
		users = append(users, user)
		wg.Go(func() {
			for n := 0; time.Since(begin) < run; n++ {
				r := result{start: time.Now()}
				body := fmt.Sprintf(`{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"req:%s-%d"}],"stream":%v}`, user, n, !mixed || n%2 == 0)
				req, _ := http.NewRequest(http.MethodPost, srv+"/v1/chat/completions", strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+appKey)
				req.Header.Set("X-End-User-ID", user)
				resp, err := http.DefaultClient.Do(req)
				if r.err = err; err == nil {
					r.status = resp.StatusCode
					_, r.err = io.ReadAll(resp.Body)
					resp.Body.Close()
				}
				r.end = time.Now()
				mu.Lock()
				results = append(results, r)
				mu.Unlock()
			}
		})
	}
	return users, func() []result {
		wg.Wait()
		return results
	}
}

// target is a route target as the ledger records it, with its prices in nano-dollars per
// token (input, cached input, cache write and output), and the cache reads and writes its
// mock reports.
type target struct {
	model, provider string
	prices          [4]int64
	cached, write   int64
}

// checkLedger drains the gateway and the ledger, then checks the rows of the users'
// requests: one per request, none charged above its reservation or left unsettled, each
// naming the route, a target at its position and one or two attempts per target, every
// actual charge priced at the served model from the exact usage its mock reported, every
// request that may have been billed without usage charged its reservation, and the ledger
// equal to each user's Redis day counter. mocks are keyed by provider. It returns the rows
// charged actual usage per model.
func checkLedger(t *testing.T, gw *gateway.Gateway, w *ledger.Writer, dbURL string, rdb *redis.Client, users []string, requests int, route []target, mocks map[string]*reads) map[string]int {
	t.Helper()
	ctx := context.Background()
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
	var rows, over, overran int
	if err := conn.QueryRow(ctx, `select count(*), count(*) filter (where charged_nanos > reserved_nanos), count(*) filter (where settle <> 'settled')
from allowance.requests where end_user = any($1)`, users).Scan(&rows, &over, &overran); err != nil {
		t.Fatal(err)
	}
	if rows != requests || over != 0 || overran != 0 {
		t.Fatalf("%d ledger rows for %d requests, %d charged above their reservation, %d not settled cleanly", rows, requests, over, overran)
	}
	var models, providers []string
	var positions []int32
	targets := map[string]target{}
	for i, tg := range route {
		models, providers, positions = append(models, tg.model), append(providers, tg.provider), append(positions, int32(i))
		targets[tg.model] = tg
	}
	var misrouted int
	if err := conn.QueryRow(ctx, `select count(*) from allowance.requests where end_user = any($1) and (route <> 'gpt-5.4-mini'
  or (model, provider, target_index) not in (select * from unnest($2::text[], $3::text[], $4::int[])) or attempts not between 1 and $5)`,
		users, models, providers, positions, 2*len(route)).Scan(&misrouted); err != nil {
		t.Fatal(err)
	}
	if misrouted != 0 {
		t.Errorf("%d ledger rows do not name the route, the served target and its position, or 1 to %d attempts", misrouted, 2*len(route))
	}
	// Each user sends one request at a time, so its rows in start order are its requests
	// in order, which load numbers in each prompt.
	all, err := conn.Query(ctx, `select end_user, model, provider, charge, outcome, input_tokens, cached_input_tokens,
  cache_write_input_tokens, output_tokens, reserved_nanos, charged_nanos
from allowance.requests where end_user = any($1) order by end_user, started_at`, users)
	if err != nil {
		t.Fatal(err)
	}
	served := map[string]int{}
	seq := map[string]int{}
	for all.Next() {
		var user, model, provider, charge, outcome string
		var in, cached, write, out *int64
		var reserved, charged int64
		if err := all.Scan(&user, &model, &provider, &charge, &outcome, &in, &cached, &write, &out, &reserved, &charged); err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprintf("%s-%d", user, seq[user])
		seq[user]++
		if (outcome == "upstream_truncated" || outcome == "upstream_no_response") && charge != "actual" && (charge != "reserved" || charged != reserved) {
			t.Errorf("request %s ended %s and was charged %s %d, want its reservation %d", id, outcome, charge, charged, reserved)
		}
		if charge != "actual" {
			continue
		}
		tg, known := targets[model]
		u := [4]int64{*in, *cached, *write, *out}
		if want := u[0]*tg.prices[0] + u[1]*tg.prices[1] + u[2]*tg.prices[2] + u[3]*tg.prices[3]; !known || charged != want {
			t.Errorf("row served by %s with usage %v charged %d, want %d at its own price", model, u, charged, want)
		}
		prompt, output, ok := mocks[provider].reported(id)
		if !ok || u[0]+u[1]+u[2] != prompt || u[1] != tg.cached || u[2] != tg.write || u[3] != output {
			t.Errorf("request %s served by %s recorded usage %v, its mock reported %d prompt tokens (%d cached, %d cache writes) and %d output",
				id, provider, u, prompt, tg.cached, tg.write, output)
		}
		served[model]++
	}
	if err := all.Err(); err != nil {
		t.Fatal(err)
	}
	for _, user := range users {
		var charged int64
		if err := conn.QueryRow(ctx, `select coalesce(sum(charged_nanos), 0) from allowance.requests where end_user = $1`, user).Scan(&charged); err != nil {
			t.Fatal(err)
		}
		if got, _ := dayCounter(t, rdb, "riven", map[string]string{"X-End-User-ID": user}); got != charged {
			t.Errorf("user %s: Redis day counter %d, ledger charged %d", user, got, charged)
		}
	}
	return served
}

// killBound is the most attempts a provider can take after it dies. Until its breaker
// opens, each request makes at most a dial and its quick retry, and at most one request per
// worker is out when the count reaches the threshold. Each worker's attempt in flight at the
// kill also counts after it. The 10s cooldown sends no probe before a run ends.
// outage is how long a test server took to die. Its listener closes first, as a dead
// process's would, but closing its connections and waiting out its handlers takes a while
// under -race on a busy machine, and a client that saw its connection drop meanwhile may
// have redialed. So the whole window is the kill, plus the time the client side needs to
// see its pooled connections close.
type outage struct{ from, to time.Time }

const outageSettle = 50 * time.Millisecond

func killServer(s *httptest.Server) outage {
	from := time.Now()
	s.Listener.Close()
	s.CloseClientConnections()
	s.Close()
	return outage{from, time.Now()}
}

// spans reports whether r was in flight during the outage or its settle.
func (o outage) spans(r result) bool {
	return r.start.Before(o.to.Add(outageSettle)) && r.end.After(o.from)
}

// after reports whether r started once the outage and its settle were over.
func (o outage) after(r result) bool { return r.start.After(o.to.Add(outageSettle)) }

func killBound(failures, workers int) float64 { return float64(2*(failures+workers) + workers) }

// checkKilled checks that a provider killed mid-run took at most killBound attempts after
// the kill, that the transport's dials match the attempts the metric counts, that its
// breaker opened once, and that most requests after the kill skipped it.
func checkKilled(t *testing.T, reg *prometheus.Registry, name string, dialed int64, beforeKill float64, failures, workers, afterKill int) {
	t.Helper()
	total := attempted(t, reg, name)
	if total != float64(dialed) {
		t.Errorf("allowance_attempts_total counts %v %s attempts, the transport saw %d", total, name, dialed)
	}
	if got, bound := total-beforeKill, killBound(failures, workers); got > bound {
		t.Errorf("%v %s attempts after its kill, want at most %v: the breaker never stopped them", got, name, bound)
	} else {
		t.Logf("%v %s attempts after its kill, bound %v", got, name, bound)
	}
	if opened, _ := sample(t, reg, "allowance_breaker_transitions_total", map[string]string{"provider": name, "to": "open"}); opened != 1 {
		t.Errorf("the %s breaker opened %v times, want once", name, opened)
	}
	if skipped, _ := sample(t, reg, "allowance_attempts_total", map[string]string{"provider": name, "result": "skipped_open"}); skipped < float64(afterKill)/2 {
		t.Errorf("%v requests skipped the open %s, want most of the %d after its kill", skipped, name, afterKill)
	}
}

// TestFallback_KillPrimary kills the primary mid-run, as a dead process looks: in-flight
// streams break and new dials are refused. Requests keep succeeding through the backup,
// no request is sent to the backup once the primary read it, the primary's breaker stops
// the dials, each served row is priced at its own model, and the ledger and Redis agree
// on every charge.
func TestFallback_KillPrimary(t *testing.T) {
	ctx := context.Background()
	dbURL := migratedPostgres(t)
	rdb := newRedis(t, redisURL(t))
	// The primary's TTFB leaves requests it has read but not yet answered at the kill.
	primaryReads := newReads(mockprovider.New(mockprovider.Config{TTFB: 20 * time.Millisecond, Chunks: 8, ChunkDelay: 5 * time.Millisecond}))
	backupReads := newReads(mockprovider.New(mockprovider.Config{Chunks: 8, ChunkDelay: 5 * time.Millisecond}))
	primary := httptest.NewServer(primaryReads)
	t.Cleanup(primary.Close)
	cfg := fallbackConfig(t, primary.URL, serve(t, backupReads).URL, rdb)
	const failures = 5
	cfg.Resilience.Breaker.Failures = failures
	reg := prometheus.NewRegistry()
	cfg.Metrics = reg
	w, err := ledger.Open(ctx, dbURL, cfg.Metrics)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Ledger = w
	gw := gateway.New(cfg)
	dialed := countDials(gw)
	srv := serve(t, gw)

	const workers, run, killAt = 16, 2 * time.Second, 700 * time.Millisecond
	users, wait := load(srv.URL, "kill", workers, run, false)
	time.Sleep(killAt)
	beforeKill := attempted(t, reg, "openai")
	killed := killServer(primary)
	results := wait()

	var ok, afterKill, inFlight int
	for _, r := range results {
		if r.ok() {
			ok++
		}
		switch {
		case killed.after(r):
			afterKill++
			if !r.ok() {
				t.Errorf("request started %v after the kill: status %d, err %v", r.start.Sub(killed.to), r.status, r.err)
			}
		case killed.spans(r):
			inFlight++
			if !r.ok() && r.err == nil && r.status != http.StatusGatewayTimeout {
				t.Errorf("request in flight at the kill: status %d, want ok, a broken stream or 504", r.status)
			}
		}
	}
	if afterKill == 0 {
		t.Fatal("no request started after the kill")
	}
	t.Logf("%d requests, %d after the kill, %d in flight at it; success ratio %.2f%%", len(results), afterKill, inFlight, 100*float64(ok)/float64(len(results)))

	mocks := map[string]*reads{"openai": primaryReads, "openai-b": backupReads}
	readOnce(t, mocks)
	checkKilled(t, reg, "openai", dialed.to(primary), beforeKill, failures, workers, afterKill)

	served := checkLedger(t, gw, w, dbURL, rdb, users, len(results), []target{
		{"gpt-5.4-mini", "openai", [4]int64{1000, 500, 0, 2000}, 0, 0},
		{"mini-b", "openai-b", [4]int64{3000, 1000, 0, 4000}, 0, 0},
	}, mocks)
	if served["mini-b"] < afterKill {
		t.Errorf("%d rows charged at the backup's price, want at least the %d requests after the kill", served["mini-b"], afterKill)
	}
}
