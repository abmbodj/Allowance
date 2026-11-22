package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/abmbodj/allowance/internal/openai"
)

// geminiFields are the request fields Gemini serves as asked. Any other field makes it
// ineligible. user is only metadata, so it is dropped.
var geminiFields = []string{"model", "messages", "stream", "stream_options", "max_tokens", "max_completion_tokens", "temperature", "top_p", "stop", "n",
	"seed", "presence_penalty", "frequency_penalty", "response_format", "user"}

type gemini struct{ e Endpoint }

type geminiRequest struct {
	Contents          []geminiContent `json:"contents"`
	SystemInstruction *geminiContent  `json:"systemInstruction,omitempty"`
	GenerationConfig  geminiConfig    `json:"generationConfig"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	Text       *string `json:"text,omitempty"`
	InlineData *struct {
		MimeType string `json:"mimeType"`
		Data     string `json:"data"`
	} `json:"inlineData,omitempty"`
}

type geminiConfig struct {
	MaxOutputTokens  int64           `json:"maxOutputTokens"`
	ThinkingConfig   *geminiThinking `json:"thinkingConfig,omitempty"`
	Temperature      *float64        `json:"temperature,omitempty"`
	TopP             *float64        `json:"topP,omitempty"`
	StopSequences    []string        `json:"stopSequences,omitempty"`
	Seed             *int64          `json:"seed,omitempty"`
	PresencePenalty  *float64        `json:"presencePenalty,omitempty"`
	FrequencyPenalty *float64        `json:"frequencyPenalty,omitempty"`
	ResponseMimeType string          `json:"responseMimeType,omitempty"`
}

type geminiThinking struct {
	ThinkingBudget int64 `json:"thinkingBudget"`
}

func (a gemini) Prepare(chat *openai.Chat, model string) (Call, error) {
	for _, f := range chat.Fields() {
		if !slices.Contains(geminiFields, f) {
			return nil, refuse(f, "gemini")
		}
	}
	if chat.N() > 1 {
		return nil, refuse("n", "gemini")
	}
	p, err := chat.Prompt()
	if err != nil {
		return nil, err
	}
	if err := checkConversation(chat, &p, "gemini"); err != nil {
		return nil, err
	}
	if p.Schema != nil {
		return nil, refuse("response_format", "gemini")
	}
	if len(p.Stop) > 5 {
		return nil, refuse("stop", "gemini")
	}
	req := geminiRequest{GenerationConfig: geminiConfig{
		Temperature: p.Temperature, TopP: p.TopP, StopSequences: p.Stop, Seed: p.Seed,
		PresencePenalty: p.PresencePenalty, FrequencyPenalty: p.FrequencyPenalty,
	}}
	if p.JSON {
		req.GenerationConfig.ResponseMimeType = "application/json"
	}
	// Gemini 2.5 thinks by default, inside maxOutputTokens, so a tier's small limit is
	// spent on thoughts and the answer comes back empty, billed in full. Flash can turn
	// thinking off, as OpenAI's chat models answer without it; Pro cannot.
	if strings.HasPrefix(model, "gemini-2.5-flash") {
		req.GenerationConfig.ThinkingConfig = &geminiThinking{ThinkingBudget: 0}
	}
	for i, m := range p.Messages {
		param := fmt.Sprintf("messages[%d]", i)
		system := m.Role == "system" || m.Role == "developer"
		var parts []geminiPart
		for j, part := range m.Parts {
			switch {
			case part.Image == nil:
				parts = append(parts, geminiPart{Text: &part.Text})
			case system || part.Image.URL != "":
				// Gemini reads only uploaded or inline images, and none in a system prompt.
				return nil, refuse(fmt.Sprintf("%s.content[%d]", param, j), "gemini")
			default:
				inline := &struct {
					MimeType string `json:"mimeType"`
					Data     string `json:"data"`
				}{part.Image.MediaType, base64.StdEncoding.EncodeToString(part.Image.Data)}
				parts = append(parts, geminiPart{InlineData: inline})
			}
		}
		if system {
			// Gemini's system instruction comes before the conversation and nowhere else.
			if len(req.Contents) > 0 {
				return nil, refuse(param+".role", "gemini")
			}
			if req.SystemInstruction == nil {
				req.SystemInstruction = &geminiContent{}
			}
			req.SystemInstruction.Parts = append(req.SystemInstruction.Parts, parts...)
			continue
		}
		role := "user"
		if m.Role == "assistant" {
			role = "model"
		}
		req.Contents = append(req.Contents, geminiContent{Role: role, Parts: parts})
	}
	return geminiCall{e: a.e, model: model, req: req, stream: chat.Stream, includeUsage: chat.IncludeUsage}, nil
}

type geminiCall struct {
	e                    Endpoint
	model                string
	req                  geminiRequest
	stream, includeUsage bool
}

// NewRequest always streams: thinking tokens count toward maxOutputTokens, so the hold's
// limit bounds every output token Gemini can bill.
func (c geminiCall) NewRequest(ctx context.Context, maxOut int64) (*http.Request, error) {
	body := c.req
	body.GenerationConfig.MaxOutputTokens = maxOut
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	u := strings.TrimRight(c.e.BaseURL, "/") + "/v1beta/models/" + url.PathEscape(c.model) + ":streamGenerateContent?alt=sse"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("X-Goog-Api-Key", c.e.Key)
	return req, nil
}

func (c geminiCall) NewDecoder() openai.Decoder {
	return newGeminiDecoder(c.model, c.stream, c.includeUsage)
}

func (c geminiCall) Header(upstream http.Header) http.Header {
	return translatedHeader(upstream, c.stream)
}

func (c geminiCall) StreamsUpstream() bool { return true }

// KeyRejected is Gemini's 400 with reason API_KEY_INVALID, its answer to a bad key.
func (c geminiCall) KeyRejected(status int, body []byte) bool {
	var e struct {
		Error struct {
			Details []struct{ Reason string }
		}
	}
	if status != http.StatusBadRequest || json.Unmarshal(body, &e) != nil {
		return false
	}
	return slices.ContainsFunc(e.Error.Details, func(d struct{ Reason string }) bool { return d.Reason == "API_KEY_INVALID" })
}

// ErrorBody rewrites Gemini's {"error":{"code","message","status"}} as OpenAI's shape.
func (c geminiCall) ErrorBody(status int, body []byte) []byte {
	var e struct {
		Error struct{ Message, Status string }
	}
	json.Unmarshal(body, &e)
	return errorBody(status, "gemini", strings.ToLower(e.Error.Status), e.Error.Message)
}
