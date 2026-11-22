package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/abmbodj/allowance/internal/openai"
)

// anthropicFields are the request fields Anthropic serves as asked. Any other field makes
// it ineligible. user is only metadata, so it is dropped.
var anthropicFields = []string{"model", "messages", "stream", "stream_options", "max_tokens", "max_completion_tokens", "temperature", "top_p", "stop", "n", "user"}

// refuse says a provider can't serve param as asked.
func refuse(param, provider string) error {
	return &openai.Error{Code: openai.CodeUnsupported, Param: param, Message: fmt.Sprintf("'%s' is not supported by this gateway: %s can't serve it.", param, provider)}
}

// checkConversation refuses what a translating provider would serve differently from
// OpenAI, and drops text parts with no text, which carry no meaning and which Anthropic
// and Gemini reject. A message left with no parts, a conversation with no message besides
// the system prompt, and a final assistant message, which Anthropic and Gemini continue
// as a prefill where OpenAI answers it, are refused, as is a stream option the adapter
// has no translation for.
func checkConversation(chat *openai.Chat, p *openai.Prompt, provider string) error {
	for _, k := range chat.StreamOptions() {
		if k != "include_usage" {
			return refuse("stream_options", provider)
		}
	}
	turns := 0
	for i := range p.Messages {
		m := &p.Messages[i]
		m.Parts = slices.DeleteFunc(m.Parts, func(part openai.Part) bool { return part.Image == nil && strings.TrimSpace(part.Text) == "" })
		if m.Role == "system" || m.Role == "developer" {
			continue
		}
		param := fmt.Sprintf("messages[%d]", i)
		if len(m.Parts) == 0 {
			return refuse(param+".content", provider)
		}
		if turns++; i == len(p.Messages)-1 && m.Role == "assistant" {
			return refuse(param+".role", provider)
		}
	}
	if turns == 0 {
		return refuse("messages", provider)
	}
	return nil
}

type anthropic struct{ e Endpoint }

type anthropicRequest struct {
	Model         string             `json:"model"`
	MaxTokens     int64              `json:"max_tokens"`
	Stream        bool               `json:"stream"`
	System        []anthropicBlock   `json:"system,omitempty"`
	Messages      []anthropicMessage `json:"messages"`
	Temperature   *float64           `json:"temperature,omitempty"`
	TopP          *float64           `json:"top_p,omitempty"`
	StopSequences []string           `json:"stop_sequences,omitempty"`
}

type anthropicMessage struct {
	Role    string           `json:"role"`
	Content []anthropicBlock `json:"content"`
}

type anthropicBlock struct {
	Type   string           `json:"type"`
	Text   string           `json:"text,omitempty"`
	Source *anthropicSource `json:"source,omitempty"`
}

type anthropicSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

func (a anthropic) Prepare(chat *openai.Chat, model string) (Call, error) {
	for _, f := range chat.Fields() {
		if !slices.Contains(anthropicFields, f) {
			return nil, refuse(f, "anthropic")
		}
	}
	if chat.N() > 1 {
		return nil, refuse("n", "anthropic")
	}
	p, err := chat.Prompt()
	if err != nil {
		return nil, err
	}
	if err := checkConversation(chat, &p, "anthropic"); err != nil {
		return nil, err
	}
	if p.Temperature != nil && *p.Temperature > 1 {
		return nil, refuse("temperature", "anthropic")
	}
	// Claude 4.5 models refuse temperature and top_p together.
	if p.Temperature != nil && p.TopP != nil {
		return nil, refuse("top_p", "anthropic")
	}
	if len(p.Stop) > 4 {
		return nil, refuse("stop", "anthropic")
	}
	req := anthropicRequest{Model: model, Stream: true, Temperature: p.Temperature, TopP: p.TopP, StopSequences: p.Stop}
	for i, m := range p.Messages {
		param := fmt.Sprintf("messages[%d]", i)
		var blocks []anthropicBlock
		for j, part := range m.Parts {
			switch {
			case part.Image == nil:
				blocks = append(blocks, anthropicBlock{Type: "text", Text: part.Text})
			case m.Role == "system" || m.Role == "developer":
				return nil, refuse(fmt.Sprintf("%s.content[%d]", param, j), "anthropic")
			case part.Image.URL != "":
				blocks = append(blocks, anthropicBlock{Type: "image", Source: &anthropicSource{Type: "url", URL: part.Image.URL}})
			default:
				blocks = append(blocks, anthropicBlock{Type: "image", Source: &anthropicSource{Type: "base64", MediaType: part.Image.MediaType, Data: base64.StdEncoding.EncodeToString(part.Image.Data)}})
			}
		}
		if m.Role == "system" || m.Role == "developer" {
			// Anthropic's system prompt comes before the conversation and nowhere else.
			if len(req.Messages) > 0 {
				return nil, refuse(param+".role", "anthropic")
			}
			req.System = append(req.System, blocks...)
			continue
		}
		req.Messages = append(req.Messages, anthropicMessage{Role: m.Role, Content: blocks})
	}
	return anthropicCall{e: a.e, req: req, stream: chat.Stream, includeUsage: chat.IncludeUsage}, nil
}

type anthropicCall struct {
	e                    Endpoint
	req                  anthropicRequest
	stream, includeUsage bool
}

func (c anthropicCall) NewRequest(ctx context.Context, maxOut int64) (*http.Request, error) {
	body := c.req
	body.MaxTokens = maxOut
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.e.BaseURL, "/")+"/v1/messages", bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("X-Api-Key", c.e.Key)
	req.Header.Set("Anthropic-Version", "2023-06-01")
	return req, nil
}

func (c anthropicCall) NewDecoder() openai.Decoder {
	return newAnthropicDecoder(c.req.Model, c.stream, c.includeUsage)
}

// Header is the gateway's own: what the client gets is the gateway's translation.
func (c anthropicCall) Header(upstream http.Header) http.Header {
	return translatedHeader(upstream, c.stream)
}

func translatedHeader(upstream http.Header, stream bool) http.Header {
	h := http.Header{}
	if stream && strings.HasPrefix(upstream.Get("Content-Type"), "text/event-stream") {
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
	} else {
		h.Set("Content-Type", "application/json")
	}
	if v := upstream.Get("Retry-After"); v != "" {
		h.Set("Retry-After", v)
	}
	return h
}

// ErrorBody rewrites Anthropic's {"type":"error","error":{...}} as OpenAI's error shape.
func (c anthropicCall) StreamsUpstream() bool { return true }

func (c anthropicCall) KeyRejected(int, []byte) bool { return false }

func (c anthropicCall) ErrorBody(status int, body []byte) []byte {
	var e struct {
		Error struct{ Type, Message string }
	}
	json.Unmarshal(body, &e)
	return errorBody(status, "anthropic", e.Error.Type, e.Error.Message)
}

func errorBody(status int, provider, typ, msg string) []byte {
	if msg == "" {
		msg = fmt.Sprintf("%s answered %d.", provider, status)
	}
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": typ, "code": nil}})
	return b
}
