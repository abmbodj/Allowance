package gateway_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"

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
