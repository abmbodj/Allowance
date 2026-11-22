package gateway_test

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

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

// Gemini's thinking tokens bill as output, so the served request is charged for them.
func TestGeminiFallback_ChargesThinkingAsOutput(t *testing.T) {
	const chunks, cached, thoughts = 4, 3, 6
	rdb := newRedis(t, redisURL(t))
	policy, err := budget.ParsePolicy([]byte(geminiPolicy))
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
		c.Model != "gemini-2.5-flash" || c.Choices[0].Message.Content != "tok0 tok1 tok2 tok3 " {
		t.Fatalf("status %d from %q: %s", resp.StatusCode, resp.Header.Get("X-Allowance-Provider"), raw)
	}
	prompt := int64(len(`[{"role":"user","parts":[{"text":"hi"}]}]`))/4 + 1
	waitCounter(t, rdb, user, (prompt-cached)*300+cached*30+(chunks+thoughts)*2500)
}
