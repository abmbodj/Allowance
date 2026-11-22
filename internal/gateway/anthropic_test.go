package gateway_test

import (
	"encoding/json"
	"fmt"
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

// The route falls back from OpenAI to Anthropic, whose model prices cache writes above
// its input.
const anthropicPolicy = `
models:
  gpt-5.4-mini: {input: "1", cached_input: "0.5", output: "2", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
  claude-haiku-4-5: {provider: anthropic, input: "1", cached_input: "0.1", cache_write_input: "1.25", output: "5", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
routes:
  gpt-5.4-mini: [gpt-5.4-mini, claude-haiku-4-5]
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

func anthropicConfig(t *testing.T, primary, backup string, rdb *redis.Client) gateway.Config {
	t.Helper()
	policy, err := budget.ParsePolicy([]byte(anthropicPolicy))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config(primary)
	cfg.Providers["anthropic"] = provider.Endpoint{Kind: provider.Anthropic, BaseURL: backup, Key: "sk-ant"}
	cfg.Policy, cfg.Budget = policy, budget.New(budget.Config{Redis: rdb, Policy: policy})
	return cfg
}

func TestAnthropicFallback_ServesTheClientInOpenAIFormatAtTheServedPrice(t *testing.T) {
	const chunks, read, write = 4, 3, 2
	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprintf("stream %v", stream), func(t *testing.T) {
			rdb := newRedis(t, redisURL(t))
			backup := mockprovider.New(mockprovider.Config{Chunks: chunks, CacheRead: read, CacheWrite: write})
			gw := serve(t, gateway.New(anthropicConfig(t, serve(t, status(503)).URL, serve(t, backup).URL, rdb)))
			user := newUser(t)

			body := fmt.Sprintf(`{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}],"stream":%v}`, stream)
			resp := post(t, t.Context(), gw, body, user)
			raw, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("X-Allowance-Provider") != "anthropic" || resp.Header.Get("X-Allowance-Model") != "claude-haiku-4-5" {
				t.Fatalf("status %d from %q, err %v: %s", resp.StatusCode, resp.Header.Get("X-Allowance-Provider"), err, raw)
			}
			var content, model string
			if stream {
				for _, ev := range strings.Split(strings.TrimSpace(string(raw)), "\n\n") {
					var c struct {
						Model   string
						Choices []struct{ Delta struct{ Content string } }
					}
					if json.Unmarshal([]byte(strings.TrimPrefix(ev, "data: ")), &c) == nil {
						model = c.Model
						for _, ch := range c.Choices {
							content += ch.Delta.Content
						}
					}
				}
			} else {
				var c struct {
					Object, Model string
					Choices       []struct{ Message struct{ Content string } }
				}
				if err := json.Unmarshal(raw, &c); err != nil || c.Object != "chat.completion" {
					t.Fatalf("non-stream body %s: %v", raw, err)
				}
				model, content = c.Model, c.Choices[0].Message.Content
			}
			if model != "claude-haiku-4-5" || content != "tok0 tok1 tok2 tok3 " {
				t.Fatalf("model %q content %q", model, content)
			}
			// The mock's prompt is len(messages)/4+1 tokens of what the adapter sent it.
			prompt := int64(len(`[{"role":"user","content":[{"type":"text","text":"hi"}]}]`))/4 + 1
			want := (prompt-read-write)*1000 + read*100 + write*1250 + chunks*5000
			waitCounter(t, rdb, user, want)
		})
	}
}

// An aggregated answer holds every byte back until the stream ends, so one cut short
// still gets a clean 502. It is charged its reservation, since Anthropic may have billed it.
func TestAnthropicFallback_ACutAggregateIsAClean502(t *testing.T) {
	rdb := newRedis(t, redisURL(t))
	cut := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n")
		http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	})
	gw := serve(t, gateway.New(anthropicConfig(t, serve(t, status(503)).URL, serve(t, cut).URL, rdb)))
	user := newUser(t)

	const body = `{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}]}`
	resp := post(t, t.Context(), gw, body, user)
	if resp.StatusCode != http.StatusBadGateway || decodeError(t, resp).Error.Code != "upstream_unavailable" {
		t.Fatalf("status %d, want a clean 502 upstream_unavailable", resp.StatusCode)
	}
	// Claude's worst case: the input bound at its dearest input price, the cache write.
	waitCounter(t, rdb, user, (int64(len(body))+4+3)*1250+100*5000)
}

// Anthropic can answer 2xx and then refuse with an error event before it begins a message.
// Nothing was generated, so the attempt is unbilled: the next target serves, and the
// request is charged that target's price alone.
func TestAnthropicFallback_AnErrorBeforeTheMessageFallsBack(t *testing.T) {
	overloaded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: ping\ndata: {\"type\":\"ping\"}\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n")
	})
	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprintf("stream %v", stream), func(t *testing.T) {
			rdb := newRedis(t, redisURL(t))
			cfg := anthropicFirstConfig(t, serve(t, overloaded).URL, serve(t, mockprovider.New(mockprovider.Config{Chunks: 4})).URL, rdb)
			gw := serve(t, gateway.New(cfg))
			user := newUser(t)

			body := fmt.Sprintf(`{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}],"stream":%v}`, stream)
			resp := post(t, t.Context(), gw, body, user)
			raw, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("X-Allowance-Provider") != "openai" || !strings.Contains(string(raw), "tok3") {
				t.Fatalf("status %d from %q, err %v: %s", resp.StatusCode, resp.Header.Get("X-Allowance-Provider"), err, raw)
			}
			// The mock's prompt is len(messages)/4+1 tokens, at gpt-5.4-mini's prices.
			prompt := int64(len(`[{"role":"user","content":"hi"}]`))/4 + 1
			waitCounter(t, rdb, user, prompt*1000+4*2000)
		})
	}
}

// anthropicFirstPolicy routes to Anthropic first, then OpenAI.
const anthropicFirstPolicy = `
models:
  gpt-5.4-mini: {input: "1", cached_input: "0.5", output: "2", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
  claude-haiku-4-5: {provider: anthropic, input: "1", cached_input: "0.1", cache_write_input: "1.25", output: "5", image_token_cap: 1000, segment_overhead_tokens: 4, base_overhead_tokens: 3}
routes:
  gpt-5.4-mini: [claude-haiku-4-5, gpt-5.4-mini]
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

func anthropicFirstConfig(t *testing.T, anthropicURL, openaiURL string, rdb *redis.Client) gateway.Config {
	t.Helper()
	p, err := budget.ParsePolicy([]byte(anthropicFirstPolicy))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config(openaiURL)
	cfg.Providers["anthropic"] = provider.Endpoint{Kind: provider.Anthropic, BaseURL: anthropicURL, Key: "sk-ant"}
	cfg.Policy, cfg.Budget = p, budget.New(budget.Config{Redis: rdb, Policy: p})
	return cfg
}

// Anthropic always streams upstream, so its headers come before generation and the stream
// header timeout bounds them, even for a client that did not ask for a stream.
func TestAnthropicFallback_StreamHeaderTimeoutBoundsANonStreamClient(t *testing.T) {
	hung := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	})
	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprintf("stream %v", stream), func(t *testing.T) {
			rdb := newRedis(t, redisURL(t))
			cfg := anthropicFirstConfig(t, serve(t, hung).URL, serve(t, status(503)).URL, rdb)
			cfg.Resilience = gateway.Resilience{StreamHeaderTimeout: 200 * time.Millisecond, HeaderTimeout: 10 * time.Second}
			gw := serve(t, gateway.New(cfg))
			start := time.Now()
			resp := post(t, t.Context(), gw, fmt.Sprintf(`{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}],"stream":%v}`, stream), newUser(t))
			resp.Body.Close()
			if took := time.Since(start); resp.StatusCode != http.StatusGatewayTimeout || took > 2*time.Second {
				t.Fatalf("status %d after %v, want 504 within the 200ms stream header timeout", resp.StatusCode, took)
			}
		})
	}
}
