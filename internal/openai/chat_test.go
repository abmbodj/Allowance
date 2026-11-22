package openai

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/abmbodj/allowance/internal/budget"
)

var bounds = budget.InputBounds{ImageTokens: 1000, SegmentTokens: 4, BaseTokens: 3}

func mustParse(t *testing.T, body string) *Chat {
	t.Helper()
	c, err := ParseChat([]byte(body))
	if err != nil {
		t.Fatalf("ParseChat(%s): %v", body, err)
	}
	return c
}

func ptr(n int64) *int64 { return &n }

func TestParseChat_Demand(t *testing.T) {
	const url = `"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk"`
	image := `{"type":"image_url","image_url":{"url":` + url + `,"detail":"high"}}`
	for _, tc := range []struct {
		name, body string
		segments   int64
		images     int
		want       budget.Demand
	}{
		{
			"string content, defaults",
			`{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}]}`,
			1, 0, budget.Demand{Route: "gpt-5.4-mini", N: 1},
		},
		{
			"parts, images, tools and tool calls are segments",
			`{"model":"m","messages":[{"role":"system","content":"be brief"},{"role":"user","content":[{"type":"text","text":"what is this"},` + image + `,` + image + `]},` +
				`{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]}],` +
				`"tools":[{"type":"function","function":{"name":"f","parameters":{}}},{"type":"function","function":{"name":"g"}}],"n":3,"max_tokens":50}`,
			3 + 3 + 1 + 2, 2, budget.Demand{Route: "m", MaxOutputTokens: ptr(50), N: 3},
		},
		{
			"max_completion_tokens and nulls",
			`{"model":"m","messages":[{"role":"user","content":"x"}],"max_completion_tokens":7,"audio":null,"service_tier":"default","modalities":["text"],"n":null}`,
			1, 0, budget.Demand{Route: "m", MaxOutputTokens: ptr(7), N: 1},
		},
		{
			"unknown model still yields a demand",
			`{"model":"gpt-9","messages":[{"role":"user","content":"x"}],"metadata":{"k":"v"}}`,
			1, 0, budget.Demand{Route: "gpt-9", N: 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chat := mustParse(t, tc.body)
			target := budget.TargetDemand{Model: "t", InputTokens: chat.InputTokens(bounds)}
			got := chat.Demand([]budget.TargetDemand{target})
			images := int64(tc.images)
			wantIn := int64(len(tc.body)) - images*int64(len(url)) + images*bounds.ImageTokens + tc.segments*bounds.SegmentTokens + bounds.BaseTokens
			if got.Route != tc.want.Route || target.InputTokens != wantIn || len(got.Targets) != 1 || got.Targets[0] != target || got.N != tc.want.N ||
				(got.MaxOutputTokens == nil) != (tc.want.MaxOutputTokens == nil) ||
				(got.MaxOutputTokens != nil && *got.MaxOutputTokens != *tc.want.MaxOutputTokens) {
				t.Fatalf("got %+v (max %v), want %+v (max %v)", got, got.MaxOutputTokens, tc.want, tc.want.MaxOutputTokens)
			}
		})
	}
}

func TestParseChat_StreamFlags(t *testing.T) {
	for _, tc := range []struct {
		body                  string
		stream, include, hide bool
	}{
		{`{"model":"m","messages":[{"role":"user","content":"x"}]}`, false, false, false},
		{`{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true}`, true, false, true},
		{`{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{"include_usage":false}}`, true, false, true},
		{`{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{"include_usage":true}}`, true, true, false},
	} {
		c := mustParse(t, tc.body)
		if c.Stream != tc.stream || c.IncludeUsage != tc.include || c.HideUsage() != tc.hide {
			t.Errorf("%s: stream=%v include=%v hide=%v", tc.body, c.Stream, c.IncludeUsage, c.HideUsage())
		}
	}
}

func TestParseChat_Rejects(t *testing.T) {
	msg := `"messages":[{"role":"user","content":"x"}]`
	part := func(p string) string {
		return `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"x"},` + p + `]}]}`
	}
	for _, tc := range []struct {
		name, body, code, param string
	}{
		{"audio output", `{"model":"m",` + msg + `,"audio":{"voice":"alloy","format":"wav"}}`, CodeUnsupported, "audio"},
		{"audio modality", `{"model":"m",` + msg + `,"modalities":["text","audio"]}`, CodeUnsupported, "modalities"},
		{"prediction", `{"model":"m",` + msg + `,"prediction":{"type":"content","content":"x"}}`, CodeUnsupported, "prediction"},
		{"web search", `{"model":"m",` + msg + `,"web_search_options":{}}`, CodeUnsupported, "web_search_options"},
		{"priority tier", `{"model":"m",` + msg + `,"service_tier":"priority"}`, CodeUnsupported, "service_tier"},
		{"flex tier", `{"model":"m",` + msg + `,"service_tier":"flex"}`, CodeUnsupported, "service_tier"},
		{"input audio part", part(`{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}`), CodeUnsupported, "messages[0].content[1].type"},
		{"file part", part(`{"type":"file","file":{"file_id":"file-1"}}`), CodeUnsupported, "messages[0].content[1].type"},
		{"unknown part", part(`{"type":"hologram"}`), CodeUnsupported, "messages[0].content[1].type"},
		{"image without url", part(`{"type":"image_url","image_url":{}}`), CodeInvalid, "messages[0].content[1].image_url.url"},
		{"duplicate part type", part(`{"type":"text","type":"file"}`), CodeInvalid, "messages[0].content[1]"},
		{"duplicate top-level key", `{"model":"m",` + msg + `,"max_tokens":1,"max_tokens":99999}`, CodeInvalid, ""},
		{"not an object", `[` + msg[11:] + `]`, CodeInvalid, ""},
		{"not JSON", `{"model":`, CodeInvalid, ""},
		{"trailing data", `{"model":"m",` + msg + `}{}`, CodeInvalid, ""},
		{"invalid UTF-8", "{\"model\":\"m\"," + msg[:len(msg)-4] + "\xff\"}]}", CodeInvalid, ""},
		{"missing model", `{` + msg + `}`, CodeInvalid, "model"},
		{"model not a string", `{"model":5,` + msg + `}`, CodeInvalid, "model"},
		{"no messages", `{"model":"m","messages":[]}`, CodeInvalid, "messages"},
		{"negative max_tokens", `{"model":"m",` + msg + `,"max_tokens":-1}`, CodeInvalid, "max_tokens"},
		// No provider answers with no output: Anthropic refuses it and Gemini may read 0 as no limit.
		{"zero max_completion_tokens", `{"model":"m",` + msg + `,"max_completion_tokens":0}`, CodeInvalid, "max_completion_tokens"},
		{"fractional max_completion_tokens", `{"model":"m",` + msg + `,"max_completion_tokens":1.5}`, CodeInvalid, "max_completion_tokens"},
		{"zero n", `{"model":"m",` + msg + `,"n":0}`, CodeInvalid, "n"},
		{"stream not a bool", `{"model":"m",` + msg + `,"stream":"yes"}`, CodeInvalid, "stream"},
		{"content not text or parts", `{"model":"m","messages":[{"role":"user","content":5}]}`, CodeInvalid, "messages[0].content"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := ParseChat([]byte(tc.body))
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("got %+v, %v; want *Error", c, err)
			}
			if e.Code != tc.code || e.Param != tc.param {
				t.Fatalf("got code %q param %q (%s), want %q %q", e.Code, e.Param, e.Message, tc.code, tc.param)
			}
		})
	}
}

func TestRewrite(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		maxOut     int64
		want       string
	}{
		{
			"stream: limits replaced, include_usage forced, other bytes kept in order",
			`{"model":"m", "messages":[ {"role":"user","content":"a<b é"} ],"max_tokens":99999,"stream":true,"x":{"k" : 1}}`,
			7,
			`{"model":"m","messages":[ {"role":"user","content":"a<b é"} ],"stream":true,"x":{"k" : 1},"max_completion_tokens":7,"stream_options":{"include_usage":true}}`,
		},
		{
			"stream: other stream options survive",
			`{"model":"m","stream_options":{"include_obfuscation":false,"include_usage":false},"stream":true,"max_completion_tokens":3,"messages":[{"role":"user","content":"x"}]}`,
			3,
			`{"model":"m","stream":true,"messages":[{"role":"user","content":"x"}],"max_completion_tokens":3,"stream_options":{"include_obfuscation":false,"include_usage":true}}`,
		},
		{
			"non-stream: no stream_options added, model set to the target",
			`{"model":"fast","messages":[{"role":"user","content":"x"}]}`,
			1024,
			`{"model":"m","messages":[{"role":"user","content":"x"}],"max_completion_tokens":1024}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := string(mustParse(t, tc.body).Rewrite("m", tc.maxOut))
			if got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
			if !json.Valid([]byte(got)) {
				t.Fatal("rewrite is not valid JSON")
			}
		})
	}
}
