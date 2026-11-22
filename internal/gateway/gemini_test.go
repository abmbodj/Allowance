package gateway_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/gateway"
	"github.com/abmbodj/allowance/internal/mockprovider"
	"github.com/abmbodj/allowance/internal/provider"
)

const geminiPolicy = `
models:
  gpt-5.4-mini: {input: "1", cached_input: "0.5", output: "2", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
  gemini-2.5-flash: {provider: gemini, input: "0.3", cached_input: "0.03", output: "2.5", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
routes:
  gpt-5.4-mini: [gpt-5.4-mini, gemini-2.5-flash]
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

// Gemini's thinking tokens bill as output, so the served request is charged for them. Pro
// always thinks; the adapter turns thinking off only for Flash.
func TestGeminiFallback_ChargesThinkingAsOutput(t *testing.T) {
	const chunks, cached, thoughts = 4, 3, 6
	rdb := newRedis(t, redisURL(t))
	policy, err := budget.ParsePolicy([]byte(strings.ReplaceAll(geminiPolicy, "gemini-2.5-flash", "gemini-2.5-pro")))
	if err != nil {
		t.Fatal(err)
	}
	backup := mockprovider.New(mockprovider.Config{Chunks: chunks, CacheRead: cached, Thoughts: thoughts})
	cfg := config(serve(t, status(503)).URL)
	cfg.Providers["gemini"] = provider.Endpoint{Kind: provider.Gemini, BaseURL: serve(t, backup).URL, Key: "g-key"}
	cfg.Policy, cfg.Budget = policy, budget.New(budget.Config{Redis: rdb, Policy: policy})
	gw := serve(t, gateway.New(cfg))
	user := newUser(t)

	resp := post(t, t.Context(), gw, `{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}]}`, user)
	raw, _ := io.ReadAll(resp.Body)
	var c struct {
		Model   string
		Choices []struct{ Message struct{ Content string } }
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Allowance-Provider") != "gemini" || json.Unmarshal(raw, &c) != nil ||
		c.Model != "gemini-2.5-pro" || c.Choices[0].Message.Content != "tok0 tok1 tok2 tok3 " {
		t.Fatalf("status %d from %q: %s", resp.StatusCode, resp.Header.Get("X-Allowance-Provider"), raw)
	}
	prompt := int64(len(`[{"role":"user","parts":[{"text":"hi"}]}]`))/4 + 1
	waitCounter(t, rdb, user, (prompt-cached)*300+cached*30+(chunks+thoughts)*2500)
}

// geminiFirstPolicy routes to Gemini first, then OpenAI.
var geminiFirstPolicy = strings.Replace(geminiPolicy, "[gpt-5.4-mini, gemini-2.5-flash]", "[gemini-2.5-flash, gpt-5.4-mini]", 1)

func geminiFirstConfig(t *testing.T, geminiURL, openaiURL string, rdb *redis.Client) gateway.Config {
	t.Helper()
	p, err := budget.ParsePolicy([]byte(geminiFirstPolicy))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config(openaiURL)
	cfg.Providers["gemini"] = provider.Endpoint{Kind: provider.Gemini, BaseURL: geminiURL, Key: "g-key"}
	cfg.Policy, cfg.Budget = p, budget.New(budget.Config{Redis: rdb, Policy: p})
	return cfg
}

// Gemini always streams upstream, so the stream header timeout bounds its headers, even
// for a client that did not ask for a stream.
func TestGeminiFallback_StreamHeaderTimeoutBoundsANonStreamClient(t *testing.T) {
	hung := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	})
	rdb := newRedis(t, redisURL(t))
	cfg := geminiFirstConfig(t, serve(t, hung).URL, serve(t, status(503)).URL, rdb)
	cfg.Resilience = gateway.Resilience{StreamHeaderTimeout: 200 * time.Millisecond, HeaderTimeout: 10 * time.Second}
	gw := serve(t, gateway.New(cfg))
	start := time.Now()
	resp := post(t, t.Context(), gw, `{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}]}`, newUser(t))
	resp.Body.Close()
	if took := time.Since(start); resp.StatusCode != http.StatusGatewayTimeout || took > 2*time.Second {
		t.Fatalf("status %d after %v, want 504 within the 200ms stream header timeout", resp.StatusCode, took)
	}
}

// Gemini answers a bad gateway key with 400 API_KEY_INVALID. That is the gateway's account,
// not the client's request: it is hidden, fails over, and opens the breaker like a 401.
func TestGeminiFallback_ARejectedKeyIsAProviderFailure(t *testing.T) {
	badKey := &counting{h: func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT",`+
			`"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID","domain":"googleapis.com"}]}}`)
	}}
	rdb := newRedis(t, redisURL(t))
	gw := serve(t, gateway.New(geminiFirstConfig(t, serve(t, badKey).URL, serve(t, mockprovider.New(mockprovider.Config{Chunks: 2})).URL, rdb)))
	user := newUser(t)
	const requests = 8
	for range requests {
		resp := post(t, t.Context(), gw, `{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}]}`, user)
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Allowance-Provider") != "openai" {
			t.Fatalf("status %d from %q: %s", resp.StatusCode, resp.Header.Get("X-Allowance-Provider"), raw)
		}
	}
	// The breaker opens after its default five failures.
	if got := badKey.calls.Load(); got != 5 {
		t.Fatalf("Gemini got %d of %d requests, want 5 before its breaker opened", got, requests)
	}
}
