package openai

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// Prompt is a request's meaning in typed form, for adapters that re-encode it for another
// provider. ParseChat already checked the shapes, so Prompt only decodes, and it refuses
// what it has no field for rather than drop it.
type Prompt struct {
	Messages         []Message
	Temperature      *float64
	TopP             *float64
	PresencePenalty  *float64
	FrequencyPenalty *float64
	Seed             *int64
	// Stop is "stop" as a string or an array.
	Stop []string
	// JSON is response_format {"type": "json_object"}.
	JSON bool
	// Schema is response_format json_schema's schema, nil if absent.
	Schema json.RawMessage
}

type Message struct {
	// Role is system, developer, user or assistant.
	Role string
	// Parts holds the content. A string content is one text part.
	Parts []Part
}

// Part is a text part when Image is nil.
type Part struct {
	Text  string
	Image *Image
}

// Image is a data: URL's media type and bytes, or an http(s) URL.
type Image struct {
	MediaType string
	Data      []byte
	URL       string
}

// Fields lists the top-level keys present and not null, in request order, for adapters'
// allowlists.
func (c *Chat) Fields() []string {
	var keys []string
	for _, k := range c.keys {
		if !isNull(c.fields[k]) {
			keys = append(keys, k)
		}
	}
	return keys
}

// StreamOptions lists the keys of stream_options that are present and not null.
func (c *Chat) StreamOptions() []string {
	keys, fields, err := object(c.fields["stream_options"])
	if err != nil {
		return nil
	}
	var present []string
	for _, k := range keys {
		if !isNull(fields[k]) {
			present = append(present, k)
		}
	}
	return present
}

// cannot is a request part Prompt has no field for.
func cannot(param string) *Error {
	return unsupported(param, "it can't be translated for this provider")
}

// Prompt decodes the request for translation. An *Error names the first part it would have
// to drop: a tool message or call, a message name, a refusal part, an image detail other
// than auto, or a response_format it does not know.
func (c *Chat) Prompt() (Prompt, error) {
	var p Prompt
	o := obj{fields: c.fields}
	o.get("temperature", &p.Temperature)
	o.get("top_p", &p.TopP)
	o.get("presence_penalty", &p.PresencePenalty)
	o.get("frequency_penalty", &p.FrequencyPenalty)
	o.get("seed", &p.Seed)
	if raw := c.fields["stop"]; !isNull(raw) {
		var one string
		if json.Unmarshal(raw, &one) == nil {
			p.Stop = []string{one}
		} else {
			o.get("stop", &p.Stop)
		}
	}
	var format struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	}
	if o.get("response_format", &format) {
		switch {
		case format.Type == "text":
		case format.Type == "json_object":
			p.JSON = true
		case format.Type == "json_schema" && format.JSONSchema != nil && !isNull(format.JSONSchema.Schema):
			p.Schema = format.JSONSchema.Schema
		default:
			return Prompt{}, cannot("response_format")
		}
	}
	if o.err != nil {
		return Prompt{}, o.err
	}
	var messages []json.RawMessage
	json.Unmarshal(c.fields["messages"], &messages)
	for i, raw := range messages {
		m, err := decodeMessage(raw, fmt.Sprintf("messages[%d]", i))
		if err != nil {
			return Prompt{}, err
		}
		p.Messages = append(p.Messages, m)
	}
	return p, nil
}

func decodeMessage(raw json.RawMessage, param string) (Message, error) {
	keys, fields, _ := object(raw)
	var m Message
	o := obj{fields: fields, prefix: param + "."}
	o.get("role", &m.Role)
	switch m.Role {
	case "system", "developer", "user", "assistant":
	default:
		return m, cannot(param + ".role")
	}
	for _, k := range keys {
		if k != "role" && k != "content" && !isNull(fields[k]) {
			return m, cannot(param + "." + k)
		}
	}
	content := fields["content"]
	switch {
	case isNull(content):
	case content[0] == '"':
		var text string
		json.Unmarshal(content, &text)
		m.Parts = []Part{{Text: text}}
	default:
		var parts []json.RawMessage
		json.Unmarshal(content, &parts)
		for j, raw := range parts {
			part, err := decodePart(raw, fmt.Sprintf("%s.content[%d]", param, j))
			if err != nil {
				return m, err
			}
			m.Parts = append(m.Parts, part)
		}
	}
	return m, o.err
}

func decodePart(raw json.RawMessage, param string) (Part, error) {
	var p struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL struct {
			URL    string `json:"url"`
			Detail string `json:"detail"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return Part{}, invalid(param, "wrong type")
	}
	switch p.Type {
	case "text":
		return Part{Text: p.Text}, nil
	case "image_url":
		if p.ImageURL.Detail != "" && p.ImageURL.Detail != "auto" {
			return Part{}, cannot(param + ".image_url.detail")
		}
		img, err := decodeImage(p.ImageURL.URL)
		if err != nil {
			return Part{}, invalid(param+".image_url.url", err.Error())
		}
		return Part{Image: img}, nil
	}
	return Part{}, cannot(param + ".type")
}

func decodeImage(url string) (*Image, error) {
	if strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://") {
		return &Image{URL: url}, nil
	}
	rest, ok := strings.CutPrefix(url, "data:")
	meta, data, comma := strings.Cut(rest, ",")
	mediaType, b64 := strings.CutSuffix(meta, ";base64")
	if !ok || !comma || !b64 || mediaType == "" {
		return nil, fmt.Errorf("must be an http(s) URL or a base64 data: URL")
	}
	b, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return nil, fmt.Errorf("data: URL is not valid base64")
	}
	return &Image{MediaType: mediaType, Data: b}, nil
}
