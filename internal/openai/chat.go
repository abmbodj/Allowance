// Package openai reads and rewrites OpenAI chat completion requests and meters their responses.
package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"unicode/utf8"

	"github.com/abmbodj/allowance/internal/budget"
)

// Error is a request refused before admission. Code is its OpenAI error code.
type Error struct {
	Code, Param, Message string
}

const (
	// CodeUnsupported means a field's cost can't be bounded, so the gateway can't admit it.
	CodeUnsupported = "unsupported_parameter"
	CodeInvalid     = "invalid_request_body"
)

func (e *Error) Error() string { return "openai: " + e.Message }

func unsupported(param, why string) *Error {
	return &Error{CodeUnsupported, param, fmt.Sprintf("'%s' is not supported by this gateway: %s.", param, why)}
}

func invalid(param, why string) *Error {
	if param == "" {
		return &Error{CodeInvalid, param, "Invalid request body: " + why + "."}
	}
	return &Error{CodeInvalid, param, fmt.Sprintf("Invalid '%s': %s.", param, why)}
}

// Chat is a parsed chat completion request. It keeps every top-level field's raw bytes so
// Rewrite changes only the fields it owns.
type Chat struct {
	Model  string
	Stream bool
	// IncludeUsage is whether the client asked for the usage chunk on a stream.
	IncludeUsage bool

	keys   []string
	fields map[string]json.RawMessage
	maxOut *int64
	n      int64

	bodyBytes, imageBytes, images, segments int64
}

// N is how many choices the client asked for.
func (c *Chat) N() int64 { return c.n }

// HideUsage reports whether the client must not see the usage chunk the gateway forces.
func (c *Chat) HideUsage() bool { return c.Stream && !c.IncludeUsage }

// InputTokens bounds the request's input tokens under one model's bounds. The bound holds
// because byte-level BPE spends at least one byte per token, so only images and the
// provider's per-segment and per-request framing can cost more tokens than the bytes that
// spell them.
func (c *Chat) InputTokens(b budget.InputBounds) int64 {
	return c.bodyBytes - c.imageBytes + c.images*b.ImageTokens + c.segments*b.SegmentTokens + b.BaseTokens
}

// Demand is the request's worst case on the targets that may serve it.
func (c *Chat) Demand(targets []budget.TargetDemand) budget.Demand {
	return budget.Demand{Route: c.Model, Targets: targets, MaxOutputTokens: c.maxOut, N: c.n}
}

// Rewrite returns the upstream body: model set to the target's model id, max_completion_tokens
// set to maxOut in place of either limit field, and include_usage forced on streams. Other
// fields keep their order and bytes.
func (c *Chat) Rewrite(model string, maxOut int64) []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	field := func(k string, v []byte) {
		if b.Len() > 1 {
			b.WriteByte(',')
		}
		key, _ := json.Marshal(k)
		b.Write(key)
		b.WriteByte(':')
		b.Write(v)
	}
	for _, k := range c.keys {
		if k == "max_tokens" || k == "max_completion_tokens" || (c.Stream && k == "stream_options") {
			continue
		}
		if k == "model" {
			v, _ := json.Marshal(model)
			field(k, v)
			continue
		}
		field(k, c.fields[k])
	}
	field("max_completion_tokens", strconv.AppendInt(nil, maxOut, 10))
	if c.Stream {
		opts := map[string]json.RawMessage{}
		if raw := c.fields["stream_options"]; !isNull(raw) {
			json.Unmarshal(raw, &opts)
		}
		opts["include_usage"] = json.RawMessage("true")
		v, _ := json.Marshal(opts)
		field("stream_options", v)
	}
	b.WriteByte('}')
	return b.Bytes()
}

var unboundable = []struct{ param, why string }{
	{"audio", "audio output has no token bound"},
	{"prediction", "rejected prediction tokens are billed beyond max_completion_tokens"},
	{"web_search_options", "web search is billed per call"},
}

// ParseChat reads just enough of a chat completion request to bound its cost. Unknown fields
// are kept, and they count toward the input bound as bytes.
func ParseChat(body []byte) (*Chat, error) {
	if !utf8.Valid(body) {
		// A decoder that replaces invalid bytes with U+FFFD would grow the text past its bytes.
		return nil, invalid("", "not valid UTF-8")
	}
	keys, fields, err := object(body)
	if err != nil {
		return nil, invalid("", err.Error())
	}
	c := &Chat{keys: keys, fields: fields, n: 1, bodyBytes: int64(len(body))}
	o := obj{fields: fields}

	for _, u := range unboundable {
		if !isNull(fields[u.param]) {
			return nil, unsupported(u.param, u.why)
		}
	}
	var modalities []string
	if o.get("modalities", &modalities); slices.Contains(modalities, "audio") {
		return nil, unsupported("modalities", "audio output has no token bound")
	}
	var tier string
	if o.get("service_tier", &tier) && tier != "auto" && tier != "default" {
		return nil, unsupported("service_tier", "only \"auto\" and \"default\" have known prices")
	}
	if !o.get("model", &c.Model) || c.Model == "" {
		return nil, o.fail("model", "a model name is required")
	}
	o.get("stream", &c.Stream)
	var opts struct {
		IncludeUsage bool `json:"include_usage"`
	}
	o.get("stream_options", &opts)
	c.IncludeUsage = opts.IncludeUsage
	for _, k := range []string{"max_tokens", "max_completion_tokens"} {
		var v int64
		if o.get(k, &v) {
			if v < 0 {
				return nil, invalid(k, "must be at least 0")
			}
			c.maxOut = &v
		}
	}
	if o.get("n", &c.n) && c.n < 1 {
		return nil, invalid("n", "must be at least 1")
	}
	var tools, functions []json.RawMessage
	o.get("tools", &tools)
	o.get("functions", &functions)
	c.segments += int64(len(tools) + len(functions))
	var messages []json.RawMessage
	if !o.get("messages", &messages) || len(messages) == 0 {
		return nil, o.fail("messages", "at least one message is required")
	}
	if o.err != nil {
		return nil, o.err
	}
	for i, raw := range messages {
		if err := c.message(raw, fmt.Sprintf("messages[%d]", i)); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func (c *Chat) message(raw json.RawMessage, param string) error {
	_, fields, err := object(raw)
	if err != nil {
		return invalid(param, err.Error())
	}
	c.segments++
	m := obj{fields: fields, prefix: param + "."}
	var calls []json.RawMessage
	m.get("tool_calls", &calls)
	c.segments += int64(len(calls))
	content := fields["content"]
	if m.err != nil || isNull(content) || content[0] == '"' {
		return m.err
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(content, &parts); err != nil {
		return invalid(param+".content", "must be a string or an array of content parts")
	}
	for j, raw := range parts {
		if err := c.part(raw, fmt.Sprintf("%s.content[%d]", param, j)); err != nil {
			return err
		}
	}
	return nil
}

func (c *Chat) part(raw json.RawMessage, param string) error {
	_, fields, err := object(raw)
	if err != nil {
		return invalid(param, err.Error())
	}
	c.segments++
	p := obj{fields: fields, prefix: param + "."}
	var typ string
	p.get("type", &typ)
	switch typ {
	case "text", "refusal":
		return p.err
	case "image_url":
		_, image, err := object(fields["image_url"])
		if err != nil {
			return invalid(param+".image_url", err.Error())
		}
		url := image["url"]
		if len(url) == 0 || url[0] != '"' {
			return invalid(param+".image_url.url", "must be a string")
		}
		c.images++
		c.imageBytes += int64(len(url))
		return nil
	}
	if p.err != nil {
		return p.err
	}
	return unsupported(param+".type", fmt.Sprintf("content parts of type %q have no token bound", typ))
}

// obj reads typed fields from a JSON object and keeps the first type error.
type obj struct {
	fields map[string]json.RawMessage
	prefix string
	err    error
}

// get decodes the field into v and reports whether it was present and not null.
func (o *obj) get(key string, v any) bool {
	raw := o.fields[key]
	if isNull(raw) {
		return false
	}
	if err := json.Unmarshal(raw, v); err != nil {
		o.fail(key, "wrong type")
		return false
	}
	return true
}

func (o *obj) fail(key, why string) error {
	if o.err == nil {
		o.err = invalid(o.prefix+key, why)
	}
	return o.err
}

func isNull(raw json.RawMessage) bool { return len(raw) == 0 || string(raw) == "null" }

// object splits a JSON object into its fields in order. It rejects duplicate keys, which
// decoders resolve differently, so the gateway and the provider always read the same value.
func object(raw []byte) ([]string, map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, nil, errors.New("not a JSON object")
	}
	var keys []string
	fields := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		key := tok.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, nil, err
		}
		if _, dup := fields[key]; dup {
			return nil, nil, fmt.Errorf("duplicate key %q", key)
		}
		keys = append(keys, key)
		fields[key] = v
	}
	if _, err := dec.Token(); err != nil {
		return nil, nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, nil, errors.New("data after the JSON object")
	}
	return keys, fields, nil
}
