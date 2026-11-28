package gateway_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/gateway"
)

// Prices are 1000, 500 and 2000 nano-dollars per input, cached and output token. A short
// request on the free tier reserves under 300,000 of its 400,000 daily cap, and the fixed
// usage below costs 130,000, so a free user is admitted once a day.
const testPolicy = `
models:
  gpt-5.4-mini: {input: "1", cached_input: "0.5", output: "2", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
  gpt-5.4: {input: "10", output: "20", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
apps:
  riven:
    default_tier: free
    tiers:
      free:
        rate: {requests: 1000, per: 1s, burst: 1000}
        daily_cap: "0.0004"
        monthly_cap: "1"
        completion_tokens: {default: 100, max: 100}
        models: [gpt-5.4-mini]
      supporter:
        rate: {requests: 1000, per: 1s, burst: 1000}
        daily_cap: "1"
        monthly_cap: "10"
        completion_tokens: {default: 100, max: 1000}
        models: [gpt-5.4-mini, gpt-5.4]
  locy:
    default_tier: slow
    tiers:
      slow:
        rate: {requests: 1, per: 1m, burst: 1}
        daily_cap: "1"
        monthly_cap: "1"
        completion_tokens: {default: 100, max: 100}
        models: [gpt-5.4-mini]
`

const (
	usageCost      = 20*1000 + 100*500 + 30*2000
	freeMaxOut     = 100
	freeOutputCost = freeMaxOut * 2000
	ghostKey       = "ghost-app-secret"
)

var container struct {
	once sync.Once
	c    *tcredis.RedisContainer
	addr string
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if container.c != nil {
		container.c.Terminate(context.Background())
	}
	os.Exit(code)
}

// redisURL starts Redis in a container, or uses TEST_REDIS_URL when set, for machines
// without a working Docker.
func redisURL(t *testing.T) string {
	t.Helper()
	if url := os.Getenv("TEST_REDIS_URL"); url != "" {
		return url
	}
	container.once.Do(func() {
		ctx := context.Background()
		container.c, container.err = tcredis.Run(ctx, "redis:7.4")
		if container.err == nil {
			container.addr, container.err = container.c.ConnectionString(ctx)
		}
	})
	if container.err != nil {
		t.Fatal(container.err)
	}
	return container.addr
}

func newRedis(t *testing.T, url string) *redis.Client {
	t.Helper()
	opt, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	c := redis.NewClient(opt)
	t.Cleanup(func() { c.Close() })
	return c
}

// budgetGateway serves a gateway with budgets on rdb in front of upstream.
func budgetGateway(t *testing.T, upstream http.Handler, rdb *redis.Client) *httptest.Server {
	t.Helper()
	return serve(t, gateway.New(budgetConfig(t, upstream, rdb)))
}

func budgetConfig(t *testing.T, upstream http.Handler, rdb *redis.Client) gateway.Config {
	t.Helper()
	policy, err := budget.ParsePolicy([]byte(testPolicy))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config(serve(t, upstream).URL)
	cfg.AppKeys[ghostKey] = "ghost"
	cfg.Policy = policy
	cfg.Budget = budget.New(budget.Config{Redis: rdb, Policy: policy})
	return cfg
}

// newUser is unique per call, so tests sharing the container never share counters.
func newUser(t *testing.T) map[string]string {
	return map[string]string{"Authorization": "Bearer " + appKey, "X-End-User-ID": fmt.Sprintf("u%d", time.Now().UnixNano())}
}

// dayCounter reads the account's counter for today, in the key layout of docs/design/m3-budgets.md.
func dayCounter(t *testing.T, rdb *redis.Client, app string, user map[string]string) (int64, bool) {
	t.Helper()
	key := fmt.Sprintf("alw:{%s:%s}:d:%s", app, user["X-End-User-ID"], time.Now().UTC().Format(time.DateOnly))
	n, err := rdb.Get(context.Background(), key).Int64()
	if errors.Is(err, redis.Nil) {
		return 0, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return n, true
}

// waitCounter waits for the day counter to settle at want, since settling is asynchronous.
func waitCounter(t *testing.T, rdb *redis.Client, user map[string]string, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, ok := dayCounter(t, rdb, "riven", user)
		if ok && got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("day counter = %d (exists %v), want %d", got, ok, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// reservation is the design's worst case for a free-tier request without a token limit.
func reservation(body string) int64 {
	return (int64(len(body))+4+3)*1000 + freeOutputCost
}

const miniBody = `{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}]}`

const usageEvent = `data: {"id":"c","choices":[],"usage":{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150,"prompt_tokens_details":{"cached_tokens":100}}}`

// usageUpstream streams one content event, waits for release if it is non-nil, then
// finishes with the usage event when asked for it. It records each request body.
type usageUpstream struct {
	calls     atomic.Int32
	bodies    chan map[string]any
	release   chan struct{}
	cancelled atomic.Bool
}

func newUsageUpstream() *usageUpstream {
	return &usageUpstream{bodies: make(chan map[string]any, 16)}
}

func (u *usageUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.calls.Add(1)
	var req map[string]any
	json.NewDecoder(r.Body).Decode(&req)
	u.bodies <- req
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}],\"usage\":null}\n\n")
	http.NewResponseController(w).Flush()
	if u.release != nil {
		<-u.release
	}
	fmt.Fprint(w, "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":null}\n\n")
	if opts, _ := req["stream_options"].(map[string]any); opts["include_usage"] == true {
		fmt.Fprint(w, usageEvent+"\n\n")
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	u.cancelled.Store(r.Context().Err() != nil)
}

func TestBudget_StreamSettlesToActualUsage(t *testing.T) {
	for _, tc := range []struct {
		name, request string
		clientSees    bool
	}{
		{"client asked for usage", `"stream_options":{"include_usage":true}`, true},
		{"usage forced and hidden", `"max_tokens":5000`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			rdb := newRedis(t, redisURL(t))
			up := newUsageUpstream()
			gw := budgetGateway(t, up, rdb)
			user := newUser(t)

			resp := post(t, t.Context(), gw, `{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}],"stream":true,`+tc.request+`}`, user)
			got, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d, err %v", resp.StatusCode, err)
			}
			if sees := strings.Contains(string(got), `"usage":{`); sees != tc.clientSees {
				t.Fatalf("client saw the usage chunk = %v, want %v:\n%s", sees, tc.clientSees, got)
			}
			if !strings.HasSuffix(string(got), "data: [DONE]\n\n") {
				t.Fatalf("stream did not end with [DONE]:\n%s", got)
			}
			sent := <-up.bodies
			if opts, _ := sent["stream_options"].(map[string]any); opts["include_usage"] != true {
				t.Fatalf("upstream stream_options = %v, want include_usage forced", sent["stream_options"])
			}
			if sent["max_completion_tokens"] != float64(freeMaxOut) || sent["max_tokens"] != nil {
				t.Fatalf("upstream limits max_completion_tokens=%v max_tokens=%v, want the free tier's %d only", sent["max_completion_tokens"], sent["max_tokens"], freeMaxOut)
			}
			waitCounter(t, rdb, user, usageCost)
			if attrs, _ := logs.completion(t); attrs["charge"] != "actual" || attrs["outcome"] != "ok" {
				t.Fatalf("logged charge=%q outcome=%q, want actual ok", attrs["charge"], attrs["outcome"])
			}
		})
	}
}

func TestBudget_NonStreamSettlesToActualUsage(t *testing.T) {
	rdb := newRedis(t, redisURL(t))
	gw := budgetGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"c","object":"chat.completion","choices":[],"usage":{"prompt_tokens":120,"completion_tokens":30,"prompt_tokens_details":{"cached_tokens":100}}}`)
	}), rdb)
	user := newUser(t)
	resp := post(t, t.Context(), gw, miniBody, user)
	io.ReadAll(resp.Body)
	waitCounter(t, rdb, user, usageCost)
}

func TestBudget_RefusalAtCapThenTierPush(t *testing.T) {
	rdb := newRedis(t, redisURL(t))
	up := newUsageUpstream()
	gw := budgetGateway(t, up, rdb)
	user := newUser(t)
	body := `{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}],"stream":true}`

	resp := post(t, t.Context(), gw, body, user)
	io.ReadAll(resp.Body)
	waitCounter(t, rdb, user, usageCost)

	resp = post(t, t.Context(), gw, body, user)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", resp.StatusCode)
	}
	if code := decodeError(t, resp).Error.Code; code != "daily_budget_exceeded" {
		t.Fatalf("code = %q", code)
	}
	now := time.Now().UTC()
	untilMidnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC).Sub(now)
	retry, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	if err != nil || retry < 1 || time.Duration(retry)*time.Second < untilMidnight || time.Duration(retry-2)*time.Second > untilMidnight {
		t.Fatalf("Retry-After = %q, want about %s until the UTC day resets", resp.Header.Get("Retry-After"), untilMidnight)
	}
	if n := up.calls.Load(); n != 1 {
		t.Fatalf("upstream called %d times, want only the admitted request", n)
	}

	tierState := pushTier(t, gw, appKey, user["X-End-User-ID"], `{"tier":"supporter","version":1763380000000}`, http.StatusOK)
	if tierState != `{"applied":true,"tier":"supporter","version":1763380000000}` {
		t.Fatalf("tier push replied %s", tierState)
	}
	resp = post(t, t.Context(), gw, body, user)
	io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || up.calls.Load() != 2 {
		t.Fatalf("after the upgrade: status %d, upstream calls %d", resp.StatusCode, up.calls.Load())
	}
	if replay := pushTier(t, gw, appKey, user["X-End-User-ID"], `{"tier":"free","version":1763380000000}`, http.StatusOK); replay != `{"applied":false,"tier":"supporter","version":1763380000000}` {
		t.Fatalf("replayed push replied %s", replay)
	}
}

func pushTier(t *testing.T, gw *httptest.Server, key, id, body string, status int) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, gw.URL+"/v1/end-users/"+id+"/tier", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != status {
		t.Fatalf("PUT tier %s: status %d, want %d: %s", body, resp.StatusCode, status, got)
	}
	return strings.TrimSpace(string(got))
}

func TestBudget_TierPushRejects(t *testing.T) {
	gw := budgetGateway(t, http.NotFoundHandler(), newRedis(t, redisURL(t)))
	for _, tc := range []struct {
		name, key, id, body string
		status              int
		code                string
	}{
		{"no app key", "", "u1", `{"tier":"free","version":1}`, http.StatusUnauthorized, "missing_api_key"},
		{"bad end user", appKey, "a:b", `{"tier":"free","version":1}`, http.StatusBadRequest, "invalid_end_user_id"},
		{"bad JSON", appKey, "u1", `{"tier":`, http.StatusBadRequest, "invalid_body"},
		{"missing version", appKey, "u1", `{"tier":"free"}`, http.StatusBadRequest, "invalid_body"},
		{"fractional version", appKey, "u1", `{"tier":"free","version":1.5}`, http.StatusBadRequest, "invalid_body"},
		{"unknown field", appKey, "u1", `{"tier":"free","version":1,"x":1}`, http.StatusBadRequest, "invalid_body"},
		{"unknown tier", appKey, "u1", `{"tier":"gold","version":1}`, http.StatusBadRequest, "unknown_tier"},
		{"zero version", appKey, "u1", `{"tier":"free","version":0}`, http.StatusBadRequest, "invalid_version"},
		{"app without a policy", ghostKey, "u1", `{"tier":"free","version":1}`, http.StatusInternalServerError, "budget_misconfigured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := pushTier(t, gw, tc.key, tc.id, tc.body, tc.status)
			var e openAIError
			if json.Unmarshal([]byte(got), &e) != nil || e.Error.Code != tc.code {
				t.Fatalf("body %s, want code %s", got, tc.code)
			}
		})
	}
}

func TestBudget_ClientDisconnectDrainsAndChargesActual(t *testing.T) {
	logs := captureLogs(t)
	rdb := newRedis(t, redisURL(t))
	up := newUsageUpstream()
	up.release = make(chan struct{})
	gw := budgetGateway(t, up, rdb)
	user := newUser(t)

	ctx, cancel := context.WithCancel(t.Context())
	resp := post(t, ctx, gw, `{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}],"stream":true}`, user)
	if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	cancel()
	// Give the gateway time to see the closed connection before upstream finishes.
	time.Sleep(200 * time.Millisecond)
	close(up.release)

	attrs, _ := logs.completion(t)
	if attrs["outcome"] != "client_gone" || attrs["charge"] != "actual" {
		t.Fatalf("logged outcome=%q charge=%q, want client_gone actual", attrs["outcome"], attrs["charge"])
	}
	if up.cancelled.Load() {
		t.Fatal("the client's departure cancelled the upstream request")
	}
	waitCounter(t, rdb, user, usageCost)
}

func TestBudget_ShutdownMidStreamWaitsForSettle(t *testing.T) {
	rdb := newRedis(t, redisURL(t))
	up := newUsageUpstream()
	up.release = make(chan struct{})
	cfg := budgetConfig(t, up, rdb)
	cfg.Budget = budget.New(budget.Config{Redis: slowRedis{rdb}, Policy: cfg.Policy})
	gw := gateway.New(cfg)
	srv := serve(t, gw)
	user := newUser(t)

	resp := post(t, t.Context(), srv, `{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}],"stream":true}`, user)
	body := bufio.NewReader(resp.Body)
	if _, err := body.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	shutdown := make(chan error)
	go func() { shutdown <- srv.Config.Shutdown(t.Context()) }()
	time.Sleep(100 * time.Millisecond)
	close(up.release)
	if _, err := io.ReadAll(body); err != nil {
		t.Fatalf("shutdown cut the stream: %v", err)
	}
	if err := <-shutdown; err != nil {
		t.Fatal(err)
	}
	if err := gw.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, _ := dayCounter(t, rdb, "riven", user); got != usageCost {
		t.Fatalf("day counter right after Wait = %d, want the settled cost %d", got, usageCost)
	}
}

func TestBudget_WaitCoversStreamsCutOffByAShutdownTimeout(t *testing.T) {
	rdb := newRedis(t, redisURL(t))
	up := newUsageUpstream()
	up.release = make(chan struct{})
	gw := gateway.New(budgetConfig(t, up, rdb))
	srv := serve(t, gw)
	user := newUser(t)

	resp := post(t, t.Context(), srv, `{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}],"stream":true}`, user)
	body := bufio.NewReader(resp.Body)
	if _, err := body.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := srv.Config.Shutdown(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown returned %v, want it to time out on the open stream", err)
	}
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancelWait()
	err := gw.Wait(waitCtx)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "1 budgeted requests") {
		t.Fatalf("wait returned %v while a stream was open, want a timeout naming the 1 unsettled request", err)
	}

	close(up.release)
	io.ReadAll(body)
	if err := gw.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, _ := dayCounter(t, rdb, "riven", user); got != usageCost {
		t.Fatalf("day counter right after Wait = %d, want the settled cost %d", got, usageCost)
	}
}

// slowRedis delays every script, so a settle is still running when the server finishes.
type slowRedis struct{ *redis.Client }

func (r slowRedis) EvalSha(ctx context.Context, sha string, keys []string, args ...any) *redis.Cmd {
	time.Sleep(300 * time.Millisecond)
	return r.Client.EvalSha(ctx, sha, keys, args...)
}

func TestBudget_UpstreamErrorChargesNothing(t *testing.T) {
	logs := captureLogs(t)
	rdb := newRedis(t, redisURL(t))
	gw := budgetGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error":{"message":"boom","type":"server_error","code":null}}`)
	}), rdb)
	user := newUser(t)

	resp := post(t, t.Context(), gw, miniBody, user)
	io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	waitCounter(t, rdb, user, 0)
	if attrs, _ := logs.completion(t); attrs["charge"] != "nothing" {
		t.Fatalf("logged charge = %q, want nothing", attrs["charge"])
	}
}

func TestBudget_TruncationKeepsReservation(t *testing.T) {
	logs := captureLogs(t)
	rdb := newRedis(t, redisURL(t))
	gw := budgetGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n")
		http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}), rdb)
	user := newUser(t)
	body := `{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}],"stream":true}`

	resp := post(t, t.Context(), gw, body, user)
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("client read a truncated stream without an error")
	}
	if attrs, _ := logs.completion(t); attrs["outcome"] != "upstream_truncated" || attrs["charge"] != "reserved" {
		t.Fatalf("logged outcome=%q charge=%q, want upstream_truncated reserved", attrs["outcome"], attrs["charge"])
	}
	waitCounter(t, rdb, user, reservation(body))
}

func TestBudget_RefusalsNeverReachUpstream(t *testing.T) {
	var calls atomic.Int32
	gw := budgetGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"choices":[]}`)
	}), newRedis(t, redisURL(t)))
	locy := func() map[string]string {
		h := newUser(t)
		h["Authorization"] = "Bearer locy-app-secret"
		return h
	}
	msg := `"messages":[{"role":"user","content":"hi"}]`
	for _, tc := range []struct {
		name, body string
		headers    map[string]string
		warmups    int
		status     int
		code       string
		retryAfter bool
	}{
		{"rate", `{"model":"gpt-5.4-mini",` + msg + `}`, locy(), 1, http.StatusTooManyRequests, "rate_limited", true},
		{"model not in tier", `{"model":"gpt-5.4",` + msg + `}`, newUser(t), 0, http.StatusForbidden, "model_not_in_tier", false},
		{"unknown model", `{"model":"gpt-9",` + msg + `}`, newUser(t), 0, http.StatusForbidden, "model_not_in_tier", false},
		{"one request above the daily cap", `{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"` + strings.Repeat("x", 300) + `"}]}`, newUser(t), 0, http.StatusBadRequest, "request_exceeds_tier_budget", false},
		{"unboundable field", `{"model":"gpt-5.4-mini",` + msg + `,"prediction":{"type":"content","content":"x"}}`, newUser(t), 0, http.StatusBadRequest, "unsupported_parameter", false},
		{"malformed request", `{"model":"gpt-5.4-mini",` + msg + `,"n":0}`, newUser(t), 0, http.StatusBadRequest, "invalid_request_body", false},
		{"app without a policy", `{"model":"gpt-5.4-mini",` + msg + `}`, map[string]string{"Authorization": "Bearer " + ghostKey, "X-End-User-ID": "u1"}, 0, http.StatusInternalServerError, "budget_misconfigured", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range tc.warmups {
				io.ReadAll(post(t, t.Context(), gw, tc.body, tc.headers).Body)
			}
			before := calls.Load()
			resp := post(t, t.Context(), gw, tc.body, tc.headers)
			if resp.StatusCode != tc.status {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.status)
			}
			if code := decodeError(t, resp).Error.Code; code != tc.code {
				t.Fatalf("code = %q, want %q", code, tc.code)
			}
			if retry, err := strconv.Atoi(resp.Header.Get("Retry-After")); tc.retryAfter != (err == nil && retry >= 1) {
				t.Fatalf("Retry-After = %q, want one: %v", resp.Header.Get("Retry-After"), tc.retryAfter)
			}
			if calls.Load() != before {
				t.Fatal("a refused request reached upstream")
			}
		})
	}
}

func TestBudget_RedisDownFailsClosed(t *testing.T) {
	var calls atomic.Int32
	gw := budgetGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}), newRedis(t, "redis://127.0.0.1:1"))
	user := newUser(t)

	resp := post(t, t.Context(), gw, miniBody, user)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "5" {
		t.Fatalf("status = %d, Retry-After = %q, want 503 and 5", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if code := decodeError(t, resp).Error.Code; code != "budget_unavailable" || calls.Load() != 0 {
		t.Fatalf("code = %q, upstream calls = %d", code, calls.Load())
	}
	got := pushTier(t, gw, appKey, user["X-End-User-ID"], `{"tier":"free","version":1}`, http.StatusServiceUnavailable)
	if !strings.Contains(got, "budget_unavailable") {
		t.Fatalf("tier push replied %s", got)
	}
}
