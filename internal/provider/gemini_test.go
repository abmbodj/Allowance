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

var geminiEndpoint = provider.Endpoint{Kind: provider.Gemini, BaseURL: "http://gemini.test/", Key: "g-key"}

func TestGemini_TranslatesTheRequest(t *testing.T) {
	body := `{"model":"gpt-5.4-mini","messages":[` +
		`{"role":"system","content":"be brief"},{"role":"developer","content":"no lists"},` +
		`{"role":"user","content":[{"type":"text","text":"what is it?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]},` +
		`{"role":"assistant","content":"a cat"},{"role":"user","content":[{"type":"text","text":""},{"type":"text","text":"ok"}]}],` +
		`"max_completion_tokens":500,"temperature":1.4,"top_p":0.9,"stop":["a","b","c","d","e"],"seed":3,` +
		`"presence_penalty":0.5,"frequency_penalty":-0.5,"response_format":{"type":"json_object"},"n":1,"user":"u-1","stream":true}`
	call, err := prepare(t, geminiEndpoint, body, "gemini-2.5-flash")
	if err != nil {
		t.Fatal(err)
	}
	req, err := call.NewRequest(t.Context(), 64)
	if err != nil {
		t.Fatal(err)
	}
	if req.URL.String() != "http://gemini.test/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse" || req.Header.Get("X-Goog-Api-Key") != "g-key" || req.Header.Get("Authorization") != "" {
		t.Fatalf("%s with headers %v", req.URL, req.Header)
	}
	var want map[string]any
	json.Unmarshal([]byte(`{
"contents":[{"role":"user","parts":[{"text":"what is it?"},{"inlineData":{"mimeType":"image/png","data":"iVBORw0KGgo="}}]},
  {"role":"model","parts":[{"text":"a cat"}]},{"role":"user","parts":[{"text":"ok"}]}],
"systemInstruction":{"parts":[{"text":"be brief"},{"text":"no lists"}]},
"generationConfig":{"maxOutputTokens":64,"thinkingConfig":{"thinkingBudget":0},"temperature":1.4,"topP":0.9,"stopSequences":["a","b","c","d","e"],"seed":3,
  "presencePenalty":0.5,"frequencyPenalty":-0.5,"responseMimeType":"application/json"}}`), &want)
	if got := readBody(t, req); !reflect.DeepEqual(got, want) {
		t.Fatalf("body\n%v\nwant\n%v", got, want)
	}
}

// Every request Gemini can't serve as asked is refused before any upstream call.
func TestGemini_RefusesWhatItCannotServe(t *testing.T) {
	user := `{"role":"user","content":"x"}`
	with := func(extra string) string { return `{"model":"m","messages":[` + user + `],` + extra + `}` }
	for _, tc := range []struct{ name, body, param string }{
		{"tools", with(`"tools":[{"type":"function","function":{"name":"f"}}]`), "tools"},
		{"tool_choice", with(`"tool_choice":"none"`), "tool_choice"},
		{"logprobs", with(`"logprobs":true`), "logprobs"},
		{"logit_bias", with(`"logit_bias":{"1":2}`), "logit_bias"},
		{"reasoning_effort", with(`"reasoning_effort":"low"`), "reasoning_effort"},
		{"an unknown field", with(`"store":true`), "store"},
		{"json_schema", with(`"response_format":{"type":"json_schema","json_schema":{"name":"n","schema":{"type":"object"}}}`), "response_format"},
		{"n above 1", with(`"n":2`), "n"},
		{"six stop sequences", with(`"stop":["a","b","c","d","e","f"]`), "stop"},
		{"tool message", `{"model":"m","messages":[` + user + `,{"role":"tool","tool_call_id":"c","content":"1"}]}`, "messages[1].role"},
		{"an image by URL", `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x.test/a.png"}}]}]}`, "messages[0].content[0]"},
		{"system after the conversation began", `{"model":"m","messages":[` + user + `,{"role":"developer","content":"x"}]}`, "messages[1].role"},
		// Gemini continues a final model turn, where OpenAI answers it.
		{"a final assistant message", `{"model":"m","messages":[` + user + `,{"role":"assistant","content":"a"}]}`, "messages[1].role"},
		{"no message besides the system prompt", `{"model":"m","messages":[{"role":"system","content":"x"}]}`, "messages"},
		{"a message with no text", `{"model":"m","messages":[{"role":"user","content":""},` + user + `]}`, "messages[0].content"},
		{"a stream option it does not know", with(`"stream":true,"stream_options":{"include_obfuscation":false}`), "stream_options"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call, err := prepare(t, geminiEndpoint, tc.body, "gemini-2.5-flash")
			var e *openai.Error
			if !errors.As(err, &e) || e.Code != openai.CodeUnsupported || e.Param != tc.param {
				t.Fatalf("Prepare = %v, %v; want unsupported_parameter on %q", call, err, tc.param)
			}
		})
	}
}

func TestGemini_AgainstTheMock(t *testing.T) {
	srv := httptest.NewServer(mockprovider.New(mockprovider.Config{Chunks: 4, CacheRead: 3, Thoughts: 5}))
	defer srv.Close()
	e := provider.Endpoint{Kind: provider.Gemini, BaseURL: srv.URL, Key: "k"}
	for _, stream := range []string{"false", "true"} {
		// Pro always thinks, so the mock reports thinking tokens.
		call, err := prepare(t, e, `{"model":"m","messages":[{"role":"user","content":"hello there"}],"stream":`+stream+`}`, "gemini-2.5-pro")
		if err != nil {
			t.Fatal(err)
		}
		req, _ := call.NewRequest(t.Context(), 9)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("mock answered %d: %s", resp.StatusCode, raw)
		}
		_, u, ok, err := decode(t, call.NewDecoder(), string(raw), 13)
		// The mock's prompt is len(contents)/4+1 tokens, 3 of them cached; output is 5
		// thinking tokens and the 4 candidate tokens left within the limit of 9.
		prompt := int64(len(`[{"role":"user","parts":[{"text":"hello there"}]}]`))/4 + 1
		if want := (budget.Usage{Input: prompt - 3, CachedInput: 3, Output: 9}); err != nil || !ok || u != want {
			t.Fatalf("stream %s: usage %+v %v, err %v; want %+v", stream, u, ok, err, want)
		}
	}
}

// Gemini 2.5 thinks inside maxOutputTokens, so with thinking on, a small limit is spent on
// thoughts and the answer comes back empty, billed in full. Flash can turn thinking off.
func TestGemini_FlashAnswersWithinASmallLimit(t *testing.T) {
	srv := httptest.NewServer(mockprovider.New(mockprovider.Config{Chunks: 5, Thoughts: 64}))
	defer srv.Close()
	call, err := prepare(t, provider.Endpoint{Kind: provider.Gemini, BaseURL: srv.URL, Key: "k"}, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, "gemini-2.5-flash")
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
	out, u, ok, err := decode(t, call.NewDecoder(), string(raw), 13)
	var c struct {
		Choices []struct{ Message struct{ Content string } }
	}
	if err != nil || json.Unmarshal([]byte(out), &c) != nil || c.Choices[0].Message.Content != "tok0 tok1 tok2 " || !ok || u.Output != 3 {
		t.Fatalf("answer %s, usage %+v %v, err %v; want three answer tokens and no thinking", out, u, ok, err)
	}
}

func TestGemini_ErrorBodyIsOpenAIShaped(t *testing.T) {
	call, _ := prepare(t, geminiEndpoint, `{"model":"m","messages":[{"role":"user","content":"x"}]}`, "gemini-2.5-flash")
	got := string(call.ErrorBody(400, []byte(`{"error":{"code":400,"message":"bad stop","status":"INVALID_ARGUMENT"}}`)))
	if want := `{"error":{"code":null,"message":"bad stop","type":"invalid_argument"}}`; got != want {
		t.Fatalf("ErrorBody = %s, want %s", got, want)
	}
}
