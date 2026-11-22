package provider_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/provider"
)

func gemini(text, finish, usage string) string {
	r := `{"candidates":[{"content":{"role":"model","parts":[{"text":` + text + `}]},"index":0`
	if finish != "" {
		r += `,"finishReason":"` + finish + `"`
	}
	r += `}],"responseId":"resp_1","modelVersion":"gemini-2.5-flash-001"`
	if usage != "" {
		r += `,"usageMetadata":` + usage
	}
	return "data: " + r + "}\r\n\r\n"
}

func geminiStream(final string) string {
	return gemini(`"Hel"`, "", `{"promptTokenCount":9,"candidatesTokenCount":1}`) + gemini(`"lo"`, "STOP", final)
}

// The usage is what settle charges, so the mapping must be exact: promptTokenCount
// includes the cached tokens, and thinking bills as output.
func TestGemini_UsageMapping(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		want        budget.Usage
		ok          bool
	}{
		{"plain", `{"promptTokenCount":20,"candidatesTokenCount":5,"totalTokenCount":25}`, budget.Usage{Input: 20, Output: 5}, true},
		{"cached", `{"promptTokenCount":20,"cachedContentTokenCount":15,"candidatesTokenCount":5}`, budget.Usage{Input: 5, CachedInput: 15, Output: 5}, true},
		{"thinking", `{"promptTokenCount":20,"candidatesTokenCount":5,"thoughtsTokenCount":40}`, budget.Usage{Input: 20, Output: 45}, true},
		// Gemini leaves out a zero count.
		{"no output", `{"promptTokenCount":20}`, budget.Usage{Input: 20}, true},
		{"no prompt count", `{"candidatesTokenCount":5}`, budget.Usage{}, false},
		{"more cached than prompt", `{"promptTokenCount":2,"cachedContentTokenCount":3,"candidatesTokenCount":5}`, budget.Usage{}, false},
		{"tool-use prompt tokens", `{"promptTokenCount":20,"toolUsePromptTokenCount":4,"candidatesTokenCount":5}`, budget.Usage{}, false},
		// An earlier chunk's report undercounts the output, so only the finish chunk's is final.
		{"none on the finish chunk", "", budget.Usage{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, u, ok, err := decode(t, provider.GeminiDecoder("gemini-2.5-flash", true, false), geminiStream(tc.usage), 6)
			if err != nil || ok != tc.ok || u != tc.want {
				t.Fatalf("usage %+v %v, err %v; want %+v %v", u, ok, err, tc.want, tc.ok)
			}
		})
	}
	// Before the finishReason no report is final, so a cut stream keeps the reservation.
	if _, u, ok, err := decode(t, provider.GeminiDecoder("m", true, false), gemini(`"Hel"`, "", `{"promptTokenCount":9,"candidatesTokenCount":1}`), 6); err == nil || ok {
		t.Fatalf("cut before the finishReason: usage %+v %v, err %v; want no usage and an error", u, ok, err)
	}
	// A usage report after the finishReason is the final one.
	late := geminiStream(`{"promptTokenCount":9,"candidatesTokenCount":2}`) + "data: {\"usageMetadata\":{\"promptTokenCount\":9,\"candidatesTokenCount\":3}}\r\n\r\n"
	if _, u, ok, err := decode(t, provider.GeminiDecoder("m", true, false), late, 6); err != nil || !ok || u != (budget.Usage{Input: 9, Output: 3}) {
		t.Fatalf("late usage %+v %v, err %v", u, ok, err)
	}
}

func TestGemini_StreamsAndAggregatesOpenAIChunks(t *testing.T) {
	stream := geminiStream(`{"promptTokenCount":9,"cachedContentTokenCount":4,"candidatesTokenCount":2,"thoughtsTokenCount":3}`)
	out, _, _, err := decode(t, provider.GeminiDecoder("gemini-2.5-flash", true, true), stream, 5)
	if err != nil {
		t.Fatal(err)
	}
	var text, finish string
	var usage map[string]any
	for _, e := range strings.Split(strings.TrimSuffix(out, "\n\n"), "\n\n") {
		var c struct {
			ID, Model string
			Choices   []struct {
				Delta        struct{ Content string }
				FinishReason string `json:"finish_reason"`
			}
			Usage map[string]any
		}
		if data := strings.TrimPrefix(e, "data: "); data != "[DONE]" {
			if err := json.Unmarshal([]byte(data), &c); err != nil || c.ID != "resp_1" || c.Model != "gemini-2.5-flash" {
				t.Fatalf("chunk %s: %v", data, err)
			}
		}
		for _, ch := range c.Choices {
			text += ch.Delta.Content
			finish += ch.FinishReason
		}
		if c.Usage != nil {
			usage = c.Usage
		}
	}
	if text != "Hello" || finish != "stop" || usage["prompt_tokens"] != 9.0 || usage["completion_tokens"] != 5.0 || !strings.HasSuffix(out, "data: [DONE]\n\n") {
		t.Fatalf("text %q finish %q usage %v in\n%s", text, finish, usage, out)
	}

	out, _, _, err = decode(t, provider.GeminiDecoder("gemini-2.5-flash", false, false), stream, 5)
	var c struct {
		Object  string
		Choices []struct {
			Message      struct{ Content string }
			FinishReason string `json:"finish_reason"`
		}
	}
	if err != nil || json.Unmarshal([]byte(out), &c) != nil || c.Object != "chat.completion" || c.Choices[0].Message.Content != "Hello" || c.Choices[0].FinishReason != "stop" {
		t.Fatalf("aggregated %s, err %v", out, err)
	}
}

func TestGemini_FinishReasons(t *testing.T) {
	for reason, want := range map[string]string{"MAX_TOKENS": "length", "SAFETY": "content_filter", "RECITATION": "content_filter", "PROHIBITED_CONTENT": "content_filter"} {
		out, _, _, err := decode(t, provider.GeminiDecoder("m", true, false), gemini(`"x"`, reason, `{"promptTokenCount":1}`), 64)
		if err != nil || !strings.Contains(out, `"finish_reason":"`+want+`"`) {
			t.Errorf("%s: %s, err %v; want finish_reason %s", reason, out, err, want)
		}
	}
	blocked := "data: {\"promptFeedback\":{\"blockReason\":\"SAFETY\"},\"usageMetadata\":{\"promptTokenCount\":7},\"responseId\":\"r\"}\r\n\r\n"
	out, u, ok, err := decode(t, provider.GeminiDecoder("m", true, false), blocked, 64)
	if err != nil || !ok || u != (budget.Usage{Input: 7}) || !strings.Contains(out, `"finish_reason":"content_filter"`) {
		t.Fatalf("blocked prompt: %s, usage %+v %v, err %v", out, u, ok, err)
	}
}

func TestGemini_ABrokenStreamIsAnError(t *testing.T) {
	full := geminiStream(`{"promptTokenCount":9,"candidatesTokenCount":2}`)
	for name, upstream := range map[string]string{
		"cut before the finishReason":      gemini(`"Hel"`, "", `{"promptTokenCount":9}`),
		"an error object":                  gemini(`"Hel"`, "", "") + "data: {\"error\":{\"code\":503,\"status\":\"UNAVAILABLE\",\"message\":\"overloaded\"}}\r\n\r\n",
		"a function call":                  strings.Replace(full, `{"text":"lo"}`, `{"functionCall":{"name":"f","args":{}}}`, 1),
		"a finishReason it never asks for": strings.Replace(full, `"STOP"`, `"MALFORMED_FUNCTION_CALL"`, 1),
		"text after the finishReason":      full + gemini(`"more"`, "", ""),
		"two candidates":                   strings.Replace(full, `"index":0}`, `"index":0},{"index":1}`, 1),
	} {
		if _, _, _, err := decode(t, provider.GeminiDecoder("m", true, false), upstream, 7); err == nil {
			t.Errorf("%s: decoded without an error", name)
		}
	}
}
