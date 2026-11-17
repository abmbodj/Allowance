package gateway_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"llm-gateway/internal/gateway"
	"llm-gateway/internal/mockprovider"
)

const (
	appKey      = "riven-app-secret"
	upstreamKey = "sk-upstream"
)

func newGateway(t *testing.T, upstream http.Handler) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	return newGatewayTo(t, up.URL)
}

func newGatewayTo(t *testing.T, upstreamURL string) *httptest.Server {
	t.Helper()
	gw := httptest.NewServer(gateway.New(gateway.Config{
		UpstreamBaseURL: upstreamURL,
		UpstreamKey:     upstreamKey,
		AppKeys:         map[string]string{appKey: "riven", "locy-app-secret": "locy"},
	}))
	t.Cleanup(gw.Close)
	return gw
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

	resp := post(t, t.Context(), gw, chatBody, authed)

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

func TestAuthErrorsNeverReachUpstream(t *testing.T) {
	var calls atomic.Int32
	gw := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))

	cases := []struct {
		name    string
		headers map[string]string
		status  int
	}{
		{"missing key", map[string]string{"X-End-User-ID": "u"}, http.StatusUnauthorized},
		{"wrong key", map[string]string{"Authorization": "Bearer nope", "X-End-User-ID": "u"}, http.StatusUnauthorized},
		{"not bearer", map[string]string{"Authorization": appKey, "X-End-User-ID": "u"}, http.StatusUnauthorized},
		{"missing end user", map[string]string{"Authorization": "Bearer " + appKey}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := post(t, t.Context(), gw, chatBody, tc.headers)
			if resp.StatusCode != tc.status {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.status)
			}
			decodeError(t, resp)
		})
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("upstream called %d times", n)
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

func TestClientCancelCancelsUpstream(t *testing.T) {
	upstreamCanceled := make(chan struct{})
	// A long gap after the first event means no gateway write can fail and notice the
	// disconnect, so only the propagated request context can stop the upstream call.
	mock := mockprovider.New(mockprovider.Config{Chunks: 2, ChunkDelay: 10 * time.Second})
	gw := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mock.ServeHTTP(w, r)
		if r.Context().Err() != nil {
			close(upstreamCanceled)
		}
	}))

	ctx, cancel := context.WithCancel(t.Context())
	resp := post(t, ctx, gw, streamBody, authed)
	if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	cancel()

	select {
	case <-upstreamCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request still running 2s after the client cancelled")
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

func TestUpstreamDownIs502(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	gw := newGatewayTo(t, down.URL)

	resp := post(t, t.Context(), gw, chatBody, authed)

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	decodeError(t, resp)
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
