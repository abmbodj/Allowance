package provider_test

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/abmbodj/allowance/internal/openai"
	"github.com/abmbodj/allowance/internal/provider"
)

var endpoint = provider.Endpoint{Kind: provider.OpenAI, BaseURL: "http://upstream.test/", Key: "sk-b"}

func readBody(t *testing.T, req *http.Request) map[string]any {
	t.Helper()
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("body %s: %v", raw, err)
	}
	return body
}

func TestOpenAI_RequestTargetsTheModelWithTheHoldsLimit(t *testing.T) {
	chat, err := openai.ParseChat([]byte(`{"model":"fast","messages":[{"role":"user","content":"hi"}],"max_tokens":900}`))
	if err != nil {
		t.Fatal(err)
	}
	call, err := provider.New(endpoint).Prepare(chat, "gpt-5.4-mini")
	if err != nil {
		t.Fatal(err)
	}
	for attempt := range 2 {
		req, err := call.NewRequest(t.Context(), 64)
		if err != nil {
			t.Fatal(err)
		}
		if req.Method != http.MethodPost || req.URL.String() != "http://upstream.test/v1/chat/completions" {
			t.Fatalf("attempt %d: %s %s", attempt, req.Method, req.URL)
		}
		if got := req.Header.Get("Authorization"); got != "Bearer sk-b" {
			t.Fatalf("attempt %d: Authorization %q", attempt, got)
		}
		// With either header net/http replays a written POST on its own, a second bill.
		if req.Header.Get("Idempotency-Key") != "" || req.Header.Get("X-Idempotency-Key") != "" {
			t.Fatalf("attempt %d carries an idempotency key", attempt)
		}
		body := readBody(t, req)
		if body["model"] != "gpt-5.4-mini" || body["max_completion_tokens"] != 64.0 || body["max_tokens"] != nil {
			t.Fatalf("attempt %d: body %v, want the target model and the hold's limit only", attempt, body)
		}
	}
}

func TestPassthrough_SendsTheBodyAsIsAndMetersNothing(t *testing.T) {
	raw := []byte(`{"model":"m","anything":true}`)
	call := provider.Passthrough(endpoint, raw)
	req, err := call.NewRequest(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(req.Body); string(got) != string(raw) {
		t.Fatalf("body %s, want it unchanged", got)
	}
	dec := call.NewDecoder()
	usage := []byte(`data: {"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}` + "\n\n")
	if out, err := dec.Filter(usage); err != nil || string(out) != string(usage) {
		t.Fatalf("Filter = %q, %v", out, err)
	}
	if _, ok := dec.Usage(); ok {
		t.Fatal("passthrough reported usage")
	}
}
