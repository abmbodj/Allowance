package gateway_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/gateway"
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
		requests     int
	}{
		{"5xx takes the fallback at once", status(503), 2, 2},
		{"401 means the gateway's key is bad there", status(401), 2, 2},
		{"429 takes the fallback at once", status(429, "Retry-After", "30"), 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rdb := newRedis(t, redisURL(t))
			backup := newUsageUpstream()
			gw := serve(t, gateway.New(fallbackConfig(t, serve(t, tc.primary).URL, serve(t, backup).URL, rdb)))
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
