package provider_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/mockprovider"
	"github.com/abmbodj/allowance/internal/openai"
	"github.com/abmbodj/allowance/internal/provider"
)

var anthropicEndpoint = provider.Endpoint{Kind: provider.Anthropic, BaseURL: "http://anthropic.test", Key: "sk-ant"}

func prepare(t *testing.T, e provider.Endpoint, body, model string) (provider.Call, error) {
	t.Helper()
	chat, err := openai.ParseChat([]byte(body))
	if err != nil {
		t.Fatalf("ParseChat(%s): %v", body, err)
	}
	return provider.New(e).Prepare(chat, model)
}

func TestAnthropic_TranslatesTheRequest(t *testing.T) {
	body := `{"model":"gpt-5.4-mini","messages":[` +
		`{"role":"system","content":"be brief"},{"role":"developer","content":[{"type":"text","text":"no lists"},{"type":"text","text":" "}]},{"role":"system","content":""},` +
		`{"role":"user","content":[{"type":"text","text":"what is it?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}},` +
		`{"type":"image_url","image_url":{"url":"https://example.test/a.jpg"}}]},` +
		`{"role":"assistant","content":"a cat"},{"role":"user","content":[{"type":"text","text":""},{"type":"text","text":"sure?"}]}],` +
		`"max_tokens":500,"temperature":0.7,"stop":"END","n":1,"user":"u-1","stream":true,"stream_options":{"include_usage":true}}`
	call, err := prepare(t, anthropicEndpoint, body, "claude-haiku-4-5")
	if err != nil {
		t.Fatal(err)
	}
	req, err := call.NewRequest(t.Context(), 64)
	if err != nil {
		t.Fatal(err)
	}
	if req.URL.String() != "http://anthropic.test/v1/messages" || req.Header.Get("X-Api-Key") != "sk-ant" || req.Header.Get("Anthropic-Version") != "2023-06-01" || req.Header.Get("Authorization") != "" {
		t.Fatalf("%s with headers %v", req.URL, req.Header)
	}
	var want map[string]any
	json.Unmarshal([]byte(`{"model":"claude-haiku-4-5","max_tokens":64,"stream":true,
"system":[{"type":"text","text":"be brief"},{"type":"text","text":"no lists"}],
"messages":[{"role":"user","content":[{"type":"text","text":"what is it?"},
  {"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}},
  {"type":"image","source":{"type":"url","url":"https://example.test/a.jpg"}}]},
 {"role":"assistant","content":[{"type":"text","text":"a cat"}]},{"role":"user","content":[{"type":"text","text":"sure?"}]}],
"temperature":0.7,"stop_sequences":["END"]}`), &want)
	if got := readBody(t, req); !reflect.DeepEqual(got, want) {
		t.Fatalf("body\n%v\nwant\n%v", got, want)
	}
}

// Every request Anthropic can't serve as asked is refused before any upstream call.
func TestAnthropic_RefusesWhatItCannotServe(t *testing.T) {
	user := `{"role":"user","content":"x"}`
	with := func(extra string) string { return `{"model":"m","messages":[` + user + `],` + extra + `}` }
	for _, tc := range []struct{ name, body, param string }{
		{"tools", with(`"tools":[{"type":"function","function":{"name":"f"}}]`), "tools"},
		{"tool_choice", with(`"tool_choice":"none"`), "tool_choice"},
		{"logprobs", with(`"logprobs":true`), "logprobs"},
		{"top_logprobs", with(`"top_logprobs":2`), "top_logprobs"},
		{"response_format", with(`"response_format":{"type":"json_object"}`), "response_format"},
		{"seed", with(`"seed":1`), "seed"},
		{"presence_penalty", with(`"presence_penalty":0.5`), "presence_penalty"},
		{"frequency_penalty", with(`"frequency_penalty":0.5`), "frequency_penalty"},
		{"logit_bias", with(`"logit_bias":{"1":2}`), "logit_bias"},
		{"reasoning_effort", with(`"reasoning_effort":"low"`), "reasoning_effort"},
		{"an unknown field", with(`"store":true`), "store"},
		{"n above 1", with(`"n":2`), "n"},
		{"temperature above 1", with(`"temperature":1.5`), "temperature"},
		{"five stop sequences", with(`"stop":["a","b","c","d","e"]`), "stop"},
		{"tool message", `{"model":"m","messages":[` + user + `,{"role":"tool","tool_call_id":"c","content":"1"}]}`, "messages[1].role"},
		{"system after the conversation began", `{"model":"m","messages":[` + user + `,{"role":"system","content":"x"}]}`, "messages[1].role"},
		{"image in a system message", `{"model":"m","messages":[{"role":"system","content":[{"type":"image_url","image_url":{"url":"https://x.test/a.png"}}]},` + user + `]}`, "messages[0].content[0]"},
		// Claude 4.5 models refuse both together.
		{"temperature with top_p", with(`"temperature":0.5,"top_p":0.9`), "top_p"},
		// Anthropic continues a final assistant message as a prefill, where OpenAI answers it.
		{"a final assistant message", `{"model":"m","messages":[` + user + `,{"role":"assistant","content":"a"}]}`, "messages[1].role"},
		{"no message besides the system prompt", `{"model":"m","messages":[{"role":"system","content":"x"}]}`, "messages"},
		{"a message with no text", `{"model":"m","messages":[{"role":"user","content":" "},` + user + `]}`, "messages[0].content"},
		{"a stream option it does not know", with(`"stream":true,"stream_options":{"include_usage":true,"include_obfuscation":false}`), "stream_options"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call, err := prepare(t, anthropicEndpoint, tc.body, "claude-haiku-4-5")
			var e *openai.Error
			if !errors.As(err, &e) || e.Code != openai.CodeUnsupported || e.Param != tc.param {
				t.Fatalf("Prepare = %v, %v; want unsupported_parameter on %q", call, err, tc.param)
			}
		})
	}
}

// A non-stream client is served by aggregating the stream the gateway always asks for.
func TestAnthropic_AgainstTheMock(t *testing.T) {
	srv := httptest.NewServer(mockprovider.New(mockprovider.Config{Chunks: 4, CacheRead: 3, CacheWrite: 2}))
	defer srv.Close()
	e := provider.Endpoint{Kind: provider.Anthropic, BaseURL: srv.URL, Key: "k"}
	for _, stream := range []bool{false, true} {
		body := `{"model":"m","messages":[{"role":"user","content":"hello there"}],"stream":` + map[bool]string{false: "false", true: "true"}[stream] + `}`
		call, err := prepare(t, e, body, "claude-haiku-4-5")
		if err != nil {
			t.Fatal(err)
		}
		req, _ := call.NewRequest(t.Context(), 3)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("mock answered %d: %s", resp.StatusCode, raw)
		}
		out, u, ok, err := decode(t, call.NewDecoder(), string(raw), 11)
		// The mock's prompt is len(messages)/4+1 tokens: 3 cache reads, 2 writes, the rest fresh.
		prompt := int64(len(`[{"role":"user","content":[{"type":"text","text":"hello there"}]}]`))/4 + 1
		if want := (budget.Usage{Input: prompt - 5, CachedInput: 3, CacheWriteInput: 2, Output: 3}); err != nil || !ok || u != want {
			t.Fatalf("stream %v: usage %+v %v, err %v; want %+v", stream, u, ok, err, want)
		}
		if h := call.Header(resp.Header).Get("Content-Type"); (h == "text/event-stream") != stream {
			t.Fatalf("stream %v: client Content-Type %q", stream, h)
		}
		if stream {
			continue
		}
		var c struct {
			Object  string
			Model   string
			Choices []struct {
				Message      struct{ Content string }
				FinishReason string `json:"finish_reason"`
			}
		}
		if err := json.Unmarshal([]byte(out), &c); err != nil || c.Object != "chat.completion" || c.Model != "claude-haiku-4-5" ||
			c.Choices[0].Message.Content != "tok0 tok1 tok2 " || c.Choices[0].FinishReason != "length" {
			t.Fatalf("aggregated %s, err %v", out, err)
		}
	}
}

func TestAnthropic_ErrorBodyIsOpenAIShaped(t *testing.T) {
	call, _ := prepare(t, anthropicEndpoint, `{"model":"m","messages":[{"role":"user","content":"x"}]}`, "claude-haiku-4-5")
	for in, want := range map[string]string{
		`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`: `{"error":{"code":null,"message":"prompt is too long","type":"invalid_request_error"}}`,
		`<html>bad gateway</html>`: `{"error":{"code":null,"message":"anthropic answered 400.","type":""}}`,
	} {
		if got := string(call.ErrorBody(400, []byte(in))); got != want {
			t.Errorf("ErrorBody(%s) = %s, want %s", in, got, want)
		}
	}
}
