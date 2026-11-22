package openai

import (
	"errors"
	"reflect"
	"slices"
	"testing"
)

func fptr(f float64) *float64 { return &f }

func TestPrompt_Decodes(t *testing.T) {
	const png = "iVBORw0KGgo="
	body := `{"model":"m","messages":[` +
		`{"role":"system","content":"be brief"},` +
		`{"role":"developer","content":[{"type":"text","text":"no markdown"}]},` +
		`{"role":"user","content":[{"type":"text","text":"what is this?"},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,` + png + `","detail":"auto"}},` +
		`{"type":"image_url","image_url":{"url":"https://example.test/cat.jpg"}}]},` +
		`{"role":"assistant","content":"a cat"},{"role":"assistant","content":null,"name":null}],` +
		`"temperature":0.5,"top_p":0.9,"presence_penalty":0.1,"frequency_penalty":-0.2,"seed":7,"stop":"END","response_format":{"type":"json_object"}}`
	got, err := mustParse(t, body).Prompt()
	if err != nil {
		t.Fatal(err)
	}
	seed := int64(7)
	want := Prompt{
		Messages: []Message{
			{Role: "system", Parts: []Part{{Text: "be brief"}}},
			{Role: "developer", Parts: []Part{{Text: "no markdown"}}},
			{Role: "user", Parts: []Part{{Text: "what is this?"}, {Image: &Image{MediaType: "image/png", Data: []byte("\x89PNG\r\n\x1a\n")}}, {Image: &Image{URL: "https://example.test/cat.jpg"}}}},
			{Role: "assistant", Parts: []Part{{Text: "a cat"}}},
			{Role: "assistant"},
		},
		Temperature: fptr(0.5), TopP: fptr(0.9), PresencePenalty: fptr(0.1), FrequencyPenalty: fptr(-0.2), Seed: &seed,
		Stop: []string{"END"}, JSON: true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}

	got, err = mustParse(t, `{"model":"m","messages":[{"role":"user","content":"x"}],"stop":["a","b"],"response_format":{"type":"json_schema","json_schema":{"name":"n","schema":{"type":"object"}}}}`).Prompt()
	if err != nil || !slices.Equal(got.Stop, []string{"a", "b"}) || got.JSON || string(got.Schema) != `{"type":"object"}` {
		t.Fatalf("got %+v, %v; want two stops and the schema", got, err)
	}
	got, err = mustParse(t, `{"model":"m","messages":[{"role":"user","content":"x"}],"response_format":{"type":"text"}}`).Prompt()
	if err != nil || got.JSON || got.Schema != nil {
		t.Fatalf("text response_format: %+v, %v", got, err)
	}
}

// Prompt has no field for these, so translating them would drop them.
func TestPrompt_RefusesWhatItCannotCarry(t *testing.T) {
	user := `{"role":"user","content":"x"}`
	for _, tc := range []struct {
		name, body, code, param string
	}{
		{"tool message", `{"model":"m","messages":[` + user + `,{"role":"tool","tool_call_id":"c","content":"42"}]}`, CodeUnsupported, "messages[1].role"},
		{"function message", `{"model":"m","messages":[{"role":"function","name":"f","content":"42"}]}`, CodeUnsupported, "messages[0].role"},
		{"assistant tool call", `{"model":"m","messages":[` + user + `,{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]}]}`, CodeUnsupported, "messages[1].tool_calls"},
		{"message name", `{"model":"m","messages":[{"role":"user","name":"ann","content":"x"}]}`, CodeUnsupported, "messages[0].name"},
		{"refusal part", `{"model":"m","messages":[` + user + `,{"role":"assistant","content":[{"type":"refusal","refusal":"no"}]}]}`, CodeUnsupported, "messages[1].content[0].type"},
		{"low image detail", `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x.test/a.png","detail":"low"}}]}]}`, CodeUnsupported, "messages[0].content[0].image_url.detail"},
		{"unknown response_format", `{"model":"m","messages":[` + user + `],"response_format":{"type":"grammar"}}`, CodeUnsupported, "response_format"},
		{"json_schema without a schema", `{"model":"m","messages":[` + user + `],"response_format":{"type":"json_schema","json_schema":{"name":"n"}}}`, CodeUnsupported, "response_format"},
		{"data URL that is not base64", `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png,abc"}}]}]}`, CodeInvalid, "messages[0].content[0].image_url.url"},
		{"bad base64", `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,!!"}}]}]}`, CodeInvalid, "messages[0].content[0].image_url.url"},
		{"temperature not a number", `{"model":"m","messages":[` + user + `],"temperature":"hot"}`, CodeInvalid, "temperature"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := mustParse(t, tc.body).Prompt()
			var e *Error
			if !errors.As(err, &e) || e.Code != tc.code || e.Param != tc.param {
				t.Fatalf("got %+v, %v; want %s on %q", p, err, tc.code, tc.param)
			}
		})
	}
}

func TestFields_ListsPresentKeysInOrder(t *testing.T) {
	c := mustParse(t, `{"messages":[{"role":"user","content":"x"}],"model":"m","tools":null,"stream":false,"user":"u"}`)
	if got := c.Fields(); !slices.Equal(got, []string{"messages", "model", "stream", "user"}) {
		t.Fatalf("fields %v", got)
	}
}
