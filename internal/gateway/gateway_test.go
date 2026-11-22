package gateway_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/abmbodj/allowance/internal/gateway"
	"github.com/abmbodj/allowance/internal/mockprovider"
	"github.com/abmbodj/allowance/internal/provider"
)

const (
	appKey      = "riven-app-secret"
	upstreamKey = "sk-upstream"
)

func serve(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func config(upstreamURL string) gateway.Config {
	return gateway.Config{
		Providers: map[string]provider.Endpoint{"openai": {Kind: provider.OpenAI, BaseURL: upstreamURL, Key: upstreamKey}},
		AppKeys:   map[string]string{appKey: "riven", "locy-app-secret": "locy"},
		Metrics:   prometheus.NewRegistry(),
	}
}

func newGateway(t *testing.T, upstream http.Handler) *httptest.Server {
	t.Helper()
	return newGatewayTo(t, serve(t, upstream).URL)
}

func newGatewayTo(t *testing.T, upstreamURL string) *httptest.Server {
	t.Helper()
	return serve(t, gateway.New(config(upstreamURL)))
}

// logRecords is a slog.Handler that captures records, so tests can read what the gateway
// reports about a request without hooks in production code.
type logRecords chan slog.Record

func (c logRecords) Enabled(context.Context, slog.Level) bool { return true }
func (c logRecords) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c logRecords) WithGroup(string) slog.Handler            { return c }
func (c logRecords) Handle(_ context.Context, r slog.Record) error {
	select {
	case c <- r.Clone():
	default:
	}
	return nil
}

// captureLogs routes the default logger into the returned channel until the test ends.
// Tests that call it must not run in parallel.
func captureLogs(t *testing.T) logRecords {
	c := make(logRecords, 64)
	prev := slog.Default()
	slog.SetDefault(slog.New(c))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return c
}

// completion waits for the gateway's "chat completion" line and returns its attributes
// along with the records logged before it.
func (c logRecords) completion(t *testing.T) (map[string]string, []slog.Record) {
	t.Helper()
	var earlier []slog.Record
	timeout := time.After(5 * time.Second)
	for {
		select {
		case r := <-c:
			if r.Message != "chat completion" {
				earlier = append(earlier, r)
				continue
			}
			attrs := map[string]string{}
			attrs["level"] = r.Level.String()
			r.Attrs(func(a slog.Attr) bool {
				attrs[a.Key] = a.Value.String()
				return true
			})
			return attrs, earlier
		case <-timeout:
			t.Fatal("gateway never logged its chat completion line")
		}
	}
}

func post(t *testing.T, ctx context.Context, gw *httptest.Server, body string, headers map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gw.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

var authed = map[string]string{"Authorization": "Bearer " + appKey, "X-End-User-ID": "user-1"}

const chatBody = `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`
const streamBody = `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}],"stream":true,"stream_options":{"include_usage":true}}`

type openAIError struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	} `json:"error"`
}

func decodeError(t *testing.T, resp *http.Response) openAIError {
	t.Helper()
	var e openAIError
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
		t.Fatalf("error body is not OpenAI-shaped JSON: %v", err)
	}
	if e.Error.Message == "" || e.Error.Type == "" || e.Error.Code == "" {
		t.Fatalf("error body missing message/type/code: %+v", e)
	}
	return e
}

func TestNonStreamRoundTrip(t *testing.T) {
	var seen http.Header
	mock := mockprovider.New(mockprovider.Config{Chunks: 3})
	gw := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		mock.ServeHTTP(w, r)
	}))

	resp := post(t, t.Context(), gw, chatBody, map[string]string{"Authorization": "Bearer " + appKey, "X-End-User-ID": "user-1", "Accept": "application/json"})

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var got struct {
		Object  string
		Choices []struct{ Message struct{ Content string } }
		Usage   struct {
			CompletionTokens int `json:"completion_tokens"`
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Object != "chat.completion" || got.Choices[0].Message.Content != "tok0 tok1 tok2 " || got.Usage.CompletionTokens != 3 {
		t.Fatalf("unexpected completion: %+v", got)
	}
	if auth := seen.Get("Authorization"); auth != "Bearer "+upstreamKey {
		t.Fatalf("upstream Authorization = %q, want gateway key", auth)
	}
	if accept := seen.Get("Accept"); accept != "application/json" {
		t.Fatalf("upstream Accept = %q, want the client's", accept)
	}
	for k, vs := range seen {
		for _, v := range vs {
			if strings.Contains(v, appKey) {
				t.Fatalf("app key leaked upstream in %s", k)
			}
		}
	}
}

func TestStreamIsIncremental(t *testing.T) {
	const chunks, delay = 5, 100 * time.Millisecond
	gw := newGateway(t, mockprovider.New(mockprovider.Config{Chunks: chunks, ChunkDelay: delay}))

	resp := post(t, t.Context(), gw, streamBody, authed)
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q", ct)
	}

	var (
		content            strings.Builder
		contentChunks      int
		firstContent, done time.Time
		usage              *struct {
			CompletionTokens int `json:"completion_tokens"`
		}
		last string
	)
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		last = data
		if data == "[DONE]" {
			done = time.Now()
			continue
		}
		var c struct {
			Choices []struct{ Delta struct{ Content string } }
			Usage   *struct {
				CompletionTokens int `json:"completion_tokens"`
			}
		}
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			t.Fatalf("bad chunk %q: %v", data, err)
		}
		if c.Usage != nil {
			usage = c.Usage
		}
		if len(c.Choices) > 0 && c.Choices[0].Delta.Content != "" {
			if contentChunks == 0 {
				firstContent = time.Now()
			}
			contentChunks++
			content.WriteString(c.Choices[0].Delta.Content)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}

	if last != "[DONE]" {
		t.Fatalf("stream did not end with [DONE], last = %q", last)
	}
	if contentChunks != chunks || content.String() != "tok0 tok1 tok2 tok3 tok4 " {
		t.Fatalf("got %d chunks, content %q", contentChunks, content.String())
	}
	if usage == nil || usage.CompletionTokens != chunks {
		t.Fatalf("usage chunk = %+v", usage)
	}
	// Upstream spaces the 5 content chunks 100ms apart, so an unbuffered proxy delivers the
	// first one about 400ms before [DONE]; a buffering proxy delivers them together.
	if gap := done.Sub(firstContent); gap < 3*delay {
		t.Fatalf("first content chunk arrived only %s before [DONE]; response was buffered", gap)
	}
}

// TestAuthentication checks that rejected callers get an OpenAI-shaped error and never reach
// upstream, while accepted callers do. An empty code means the caller is accepted.
func TestAuthentication(t *testing.T) {
	var calls atomic.Int32
	gw := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))

	cases := []struct {
		name, auth, user string
		status           int
		code             string
	}{
		{"canonical scheme", "Bearer " + appKey, "u", http.StatusOK, ""},
		{"lowercase scheme", "bearer " + appKey, "u", http.StatusOK, ""},
		{"uppercase scheme", "BEARER " + appKey, "u", http.StatusOK, ""},
		{"missing key", "", "u", http.StatusUnauthorized, "missing_api_key"},
		{"wrong key", "Bearer nope", "u", http.StatusUnauthorized, "invalid_api_key"},
		{"not bearer", appKey, "u", http.StatusUnauthorized, "missing_api_key"},
		{"basic scheme", "Basic " + appKey, "u", http.StatusUnauthorized, "missing_api_key"},
		{"missing end user", "Bearer " + appKey, "", http.StatusBadRequest, "missing_end_user_id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string{}
			if tc.auth != "" {
				headers["Authorization"] = tc.auth
			}
			if tc.user != "" {
				headers["X-End-User-ID"] = tc.user
			}
			before := calls.Load()
			resp := post(t, t.Context(), gw, chatBody, headers)
			if resp.StatusCode != tc.status {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.status)
			}
			reached := calls.Load() > before
			if tc.code == "" {
				if !reached {
					t.Fatal("accepted caller never reached upstream")
				}
				return
			}
			if reached {
				t.Fatal("rejected caller reached upstream")
			}
			if got := decodeError(t, resp).Error.Code; got != tc.code {
				t.Fatalf("code = %q, want %q", got, tc.code)
			}
		})
	}
}

func TestEndUserIDValidation(t *testing.T) {
	var calls atomic.Int32
	gw := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))

	cases := []struct {
		id    string
		valid bool
	}{
		{"user-1", true},
		{"a.b_c@example.com", true},
		{"0", true},
		{strings.Repeat("x", 128), true},
		{strings.Repeat("x", 129), false},
		{"tenant:42", false},
		{"two words", false},
		{"a/b", false},
		{"caf\u00e9", false},
		{"user*", false},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			before := calls.Load()
			resp := post(t, t.Context(), gw, chatBody, map[string]string{"Authorization": "Bearer " + appKey, "X-End-User-ID": tc.id})
			reached := calls.Load() > before
			if tc.valid {
				if resp.StatusCode != http.StatusOK || !reached {
					t.Fatalf("status = %d, reached upstream = %v; want accepted", resp.StatusCode, reached)
				}
				return
			}
			if resp.StatusCode != http.StatusBadRequest || reached {
				t.Fatalf("status = %d, reached upstream = %v; want 400 before upstream", resp.StatusCode, reached)
			}
			if got := decodeError(t, resp).Error.Code; got != "invalid_end_user_id" {
				t.Fatalf("code = %q, want invalid_end_user_id", got)
			}
		})
	}
}

func TestOversizedBodyRejected(t *testing.T) {
	var calls atomic.Int32
	gw := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))

	resp := post(t, t.Context(), gw, strings.Repeat("x", 20<<20+1), authed)

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	decodeError(t, resp)
	if calls.Load() != 0 {
		t.Fatal("upstream was called")
	}
}

func TestStalledBodyTimesOut(t *testing.T) {
	var calls atomic.Int32
	up := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	cfg := config(up.URL)
	cfg.BodyReadTimeout = 100 * time.Millisecond
	gw := serve(t, gateway.New(cfg))

	conn, err := net.Dial("tcp", gw.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	// Promise 100 bytes, send one, then stall.
	fmt.Fprintf(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: gw\r\nAuthorization: Bearer %s\r\n"+
		"X-End-User-ID: u\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{", appKey)

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no response to a stalled body: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if code := decodeError(t, resp).Error.Code; code != "request_timeout" {
		t.Fatalf("code = %q", code)
	}
	if calls.Load() != 0 {
		t.Fatal("upstream was called")
	}
}

func TestStreamOutcome(t *testing.T) {
	cases := []struct {
		name      string
		upstream  http.Handler
		lastChunk string
		outcome   string
	}{
		{"complete", mockprovider.New(mockprovider.Config{Chunks: 2}), "tok1 ", "ok"},
		{"upstream dies mid-stream", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"n\":0}\n\ndata: {\"n\":1}\n\n")
			http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}), `data: {"n":1}`, "upstream_truncated"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			gw := newGateway(t, tc.upstream)

			resp := post(t, t.Context(), gw, streamBody, authed)
			got, readErr := io.ReadAll(resp.Body)

			if truncated := tc.outcome == "upstream_truncated"; (readErr != nil) != truncated {
				t.Fatalf("client read error = %v, want an error only for a truncated stream", readErr)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d", resp.StatusCode)
			}
			if done := bytes.Contains(got, []byte("data: [DONE]")); done != (tc.outcome == "ok") {
				t.Fatalf("stream ended with [DONE] = %v:\n%s", done, got)
			}
			if !bytes.Contains(got, []byte(tc.lastChunk)) {
				t.Fatalf("client missed streamed chunks:\n%s", got)
			}

			attrs, _ := logs.completion(t)
			if attrs["outcome"] != tc.outcome || attrs["status"] != "200" {
				t.Fatalf("logged outcome=%q status=%q, want %q 200", attrs["outcome"], attrs["status"], tc.outcome)
			}
			wantLevel := map[string]string{"ok": "INFO", "upstream_truncated": "WARN"}[tc.outcome]
			if attrs["level"] != wantLevel || attrs["app"] == "" || attrs["end_user"] == "" {
				t.Fatalf("completion line level=%q app=%q end_user=%q, want %s with request context", attrs["level"], attrs["app"], attrs["end_user"], wantLevel)
			}
		})
	}
}

func TestSlowClientIsNotAnIdleUpstream(t *testing.T) {
	logs := captureLogs(t)
	const size = 32 << 20
	up := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write(bytes.Repeat([]byte("x"), size))
	}))
	cfg := config(up.URL)
	cfg.Resilience.IdleTimeout = 300 * time.Millisecond
	gw := serve(t, gateway.New(cfg))

	resp := post(t, t.Context(), gw, streamBody, authed)
	// The gateway's writes block on the full socket while the client does not read.
	time.Sleep(2 * time.Second)
	got, err := io.ReadAll(resp.Body)
	if err != nil || len(got) != size {
		t.Fatalf("read %d bytes, err %v, want all %d", len(got), err, size)
	}
	if attrs, _ := logs.completion(t); attrs["outcome"] != "ok" {
		t.Fatalf("logged outcome %q, want ok: a stalled client is not a stalled upstream", attrs["outcome"])
	}
}

func TestStreamCompletesWithoutFlusher(t *testing.T) {
	logs := captureLogs(t)
	up := serve(t, mockprovider.New(mockprovider.Config{Chunks: 2}))
	h := gateway.New(config(up.URL))
	gw := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A middleware writer with no Flush or Unwrap method.
		h.ServeHTTP(struct{ http.ResponseWriter }{w}, r)
	}))

	resp := post(t, t.Context(), gw, streamBody, authed)
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(got, []byte("data: [DONE]\n\n")) {
		t.Fatalf("stream truncated:\n%s", got)
	}
	if attrs, _ := logs.completion(t); attrs["outcome"] != "ok" {
		t.Fatalf("logged outcome = %q, want ok", attrs["outcome"])
	}
}

func TestUpstreamErrorsPassThrough(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			body := []byte(`{"error":{"message":"slow down","type":"requests","code":"rate_limit_exceeded"}}`)
			gw := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(status)
				w.Write(body)
			}))

			resp := post(t, t.Context(), gw, chatBody, authed)

			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != status || !bytes.Equal(got, body) || resp.Header.Get("Retry-After") != "7" {
				t.Fatalf("got %d %q retry-after=%q", resp.StatusCode, got, resp.Header.Get("Retry-After"))
			}
		})
	}
}

func TestUnmeteredStreamGetsTheStreamHeaderTimeout(t *testing.T) {
	release := make(chan struct{})
	up := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-release
	}))
	cfg := config(up.URL)
	cfg.Resilience.StreamHeaderTimeout = 200 * time.Millisecond
	cfg.Resilience.HeaderTimeout = 10 * time.Second
	gw := serve(t, gateway.New(cfg))
	t.Cleanup(func() { close(release) })

	start := time.Now()
	resp := post(t, t.Context(), gw, streamBody, authed)
	if took := time.Since(start); resp.StatusCode != http.StatusGatewayTimeout || took > 2*time.Second {
		t.Fatalf("status %d after %v, want 504 at the 200ms stream header timeout", resp.StatusCode, took)
	}
}

func TestUpstreamDownIs502(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	logs := captureLogs(t)
	gw := newGatewayTo(t, down.URL)

	resp := post(t, t.Context(), gw, chatBody, authed)

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	decodeError(t, resp)
	if attrs, _ := logs.completion(t); attrs["outcome"] != "upstream_unavailable" || attrs["level"] != "WARN" {
		t.Fatalf("logged outcome=%q level=%q, want upstream_unavailable WARN", attrs["outcome"], attrs["level"])
	}
}

func TestHealthz(t *testing.T) {
	gw := newGatewayTo(t, "http://127.0.0.1:0")
	resp, err := http.Get(gw.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}
