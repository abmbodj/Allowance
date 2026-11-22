package provider_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/openai"
	"github.com/abmbodj/allowance/internal/provider"
)

// decode runs upstream through d in pieces of size.
func decode(t *testing.T, d openai.Decoder, upstream string, size int) (string, budget.Usage, bool, error) {
	t.Helper()
	var out strings.Builder
	for len(upstream) > 0 {
		n := min(size, len(upstream))
		p, err := d.Filter([]byte(upstream[:n]))
		out.Write(p)
		if err != nil {
			return out.String(), budget.Usage{}, false, err
		}
		upstream = upstream[n:]
	}
	p, err := d.End()
	out.Write(p)
	u, ok := d.Usage()
	return out.String(), u, ok, err
}

func ev(name, data string) string { return "event: " + name + "\ndata: " + data + "\n\n" }

func anthropicStream(startUsage, deltaUsage, stop string) string {
	return ev("message_start", `{"type":"message_start","message":{"id":"msg_1","model":"claude-haiku-4-5-20251001","usage":`+startUsage+`}}`) +
		ev("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
		ev("ping", `{"type":"ping"}`) +
		ev("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}`) +
		ev("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}`) +
		ev("content_block_stop", `{"type":"content_block_stop","index":0}`) +
		ev("message_delta", `{"type":"message_delta","delta":{"stop_reason":"`+stop+`","stop_sequence":null},"usage":`+deltaUsage+`}`) +
		ev("message_stop", `{"type":"message_stop"}`)
}

// The usage is what settle charges, so the mapping must be exact: Anthropic's
// input_tokens leaves out cache reads and writes, and message_delta's counts are final.
func TestAnthropic_UsageMapping(t *testing.T) {
	for _, tc := range []struct {
		name, start, delta string
		want               budget.Usage
		ok                 bool
	}{
		{"plain", `{"input_tokens":25,"output_tokens":1}`, `{"output_tokens":15}`, budget.Usage{Input: 25, Output: 15}, true},
		{"cache reads and writes", `{"input_tokens":5,"cache_read_input_tokens":100,"cache_creation_input_tokens":40,"output_tokens":1}`, `{"output_tokens":15}`,
			budget.Usage{Input: 5, CachedInput: 100, CacheWriteInput: 40, Output: 15}, true},
		{"message_delta restates every count", `{"input_tokens":5,"output_tokens":1}`, `{"input_tokens":6,"cache_read_input_tokens":7,"cache_creation_input_tokens":8,"output_tokens":9}`,
			budget.Usage{Input: 6, CachedInput: 7, CacheWriteInput: 8, Output: 9}, true},
		{"five-minute cache writes", `{"input_tokens":5,"cache_creation_input_tokens":40,"cache_creation":{"ephemeral_5m_input_tokens":40,"ephemeral_1h_input_tokens":0},"output_tokens":1}`, `{"output_tokens":2}`,
			budget.Usage{Input: 5, CacheWriteInput: 40, Output: 2}, true},
		{"one-hour cache writes have no price", `{"input_tokens":5,"cache_creation_input_tokens":40,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":40},"output_tokens":1}`, `{"output_tokens":2}`,
			budget.Usage{}, false},
		{"no input count", `{"output_tokens":1}`, `{"output_tokens":2}`, budget.Usage{}, false},
		{"negative", `{"input_tokens":-1,"output_tokens":1}`, `{"output_tokens":2}`, budget.Usage{}, false},
		// message_start's output_tokens is a placeholder, so only message_delta's count is final.
		{"message_delta without usage", `{"input_tokens":5,"output_tokens":1}`, `null`, budget.Usage{}, false},
		{"message_delta without an output count", `{"input_tokens":5,"output_tokens":1}`, `{"input_tokens":5}`, budget.Usage{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, u, ok, err := decode(t, provider.AnthropicDecoder("claude-haiku-4-5", true, false), anthropicStream(tc.start, tc.delta, "end_turn"), 5)
			if err != nil || ok != tc.ok || u != tc.want {
				t.Fatalf("usage %+v %v, err %v; want %+v %v", u, ok, err, tc.want, tc.ok)
			}
		})
	}
}

func TestAnthropic_StreamsOpenAIChunks(t *testing.T) {
	stream := anthropicStream(`{"input_tokens":25,"cache_read_input_tokens":10,"output_tokens":1}`, `{"output_tokens":2}`, "max_tokens")
	for _, tc := range []struct {
		name  string
		usage bool
	}{{"with include_usage", true}, {"without", false}} {
		t.Run(tc.name, func(t *testing.T) {
			out, _, _, err := decode(t, provider.AnthropicDecoder("claude-haiku-4-5", true, tc.usage), stream, 7)
			if err != nil {
				t.Fatal(err)
			}
			var text, finish, model []string
			var usage map[string]any
			for _, e := range strings.Split(strings.TrimSuffix(out, "\n\n"), "\n\n") {
				data := strings.TrimPrefix(e, "data: ")
				if data == "[DONE]" {
					continue
				}
				var c struct {
					ID, Model string
					Choices   []struct {
						Delta        struct{ Content *string }
						FinishReason *string `json:"finish_reason"`
					}
					Usage map[string]any
				}
				if err := json.Unmarshal([]byte(data), &c); err != nil {
					t.Fatalf("%v: %s", err, data)
				}
				model = append(model, c.ID+" "+c.Model)
				for _, ch := range c.Choices {
					if ch.Delta.Content != nil {
						text = append(text, *ch.Delta.Content)
					}
					if ch.FinishReason != nil {
						finish = append(finish, *ch.FinishReason)
					}
				}
				if c.Usage != nil {
					usage = c.Usage
				}
			}
			if strings.Join(text, "") != "Hello" || len(finish) != 1 || finish[0] != "length" || model[0] != "msg_1 claude-haiku-4-5" || !strings.HasSuffix(out, "data: [DONE]\n\n") {
				t.Fatalf("text %q finish %v ids %v in\n%s", text, finish, model, out)
			}
			if tc.usage != (usage != nil) || (usage != nil && (usage["prompt_tokens"] != 35.0 || usage["completion_tokens"] != 2.0)) {
				t.Fatalf("usage chunk %v, want one only with include_usage, of 35 prompt and 2 completion tokens", usage)
			}
		})
	}
}

func TestAnthropic_ABrokenStreamIsAnError(t *testing.T) {
	full := anthropicStream(`{"input_tokens":1,"output_tokens":1}`, `{"output_tokens":2}`, "end_turn")
	stopAt := strings.Index(full, "event: message_stop")
	for name, upstream := range map[string]string{
		"an error event":                  full[:stopAt] + ev("error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`),
		"cut before message_stop":         full[:stopAt],
		"a tool_use block":                strings.Replace(full, `"content_block":{"type":"text","text":""}`, `"content_block":{"type":"tool_use","id":"t","name":"f","input":{}}`, 1),
		"a stop_reason it never asks for": strings.Replace(full, `"stop_reason":"end_turn"`, `"stop_reason":"tool_use"`, 1),
		"not JSON":                        full[:stopAt] + "data: {\n\n",
		"text after message_stop":         full + ev("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"late"}}`),
	} {
		if _, _, _, err := decode(t, provider.AnthropicDecoder("claude-haiku-4-5", true, false), upstream, 9); err == nil {
			t.Errorf("%s: decoded without an error", name)
		}
	}
	// An error before message_start, such as overloaded_error, comes before anything was
	// generated, so the gateway may treat the attempt as unbilled. One after it may not.
	errorEvent := ev("error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
	for _, tc := range []struct {
		name, upstream string
		unbilled       bool
	}{
		{"before message_start", ev("ping", `{"type":"ping"}`) + errorEvent, true},
		{"after message_start", full[:strings.Index(full, "event: content_block_start")] + errorEvent, false},
	} {
		for _, stream := range []bool{true, false} {
			_, _, _, err := decode(t, provider.AnthropicDecoder("claude-haiku-4-5", stream, false), tc.upstream, 9)
			if err == nil || errors.Is(err, provider.ErrNotStarted) != tc.unbilled {
				t.Errorf("error event %s, stream %v: err %v, want ErrNotStarted %v", tc.name, stream, err, tc.unbilled)
			}
		}
	}
	// Anthropic may add event types; they carry nothing to translate.
	withNew := strings.Replace(full, "event: ping", "event: future\ndata: {\"type\":\"future\"}\n\nevent: ping", 1) + ev("ping", `{"type":"ping"}`)
	if _, _, ok, err := decode(t, provider.AnthropicDecoder("claude-haiku-4-5", true, false), withNew, 9); err != nil || !ok {
		t.Fatalf("an unknown event type broke the stream: %v", err)
	}
}
