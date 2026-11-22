package provider

import (
	"bytes"
	"context"
	"net/http"
	"strings"

	"github.com/abmbodj/allowance/internal/openai"
)

// openAI serves everything ParseChat admits, since the request already is OpenAI's format.
type openAI struct{ e Endpoint }

func (a openAI) Prepare(chat *openai.Chat, model string) (Call, error) {
	return openAICall{e: a.e, chat: chat, model: model}, nil
}

type openAICall struct {
	e     Endpoint
	chat  *openai.Chat
	model string
	// raw is the body for Passthrough, which has no chat.
	raw []byte
}

func (c openAICall) NewRequest(ctx context.Context, maxOut int64) (*http.Request, error) {
	body := c.raw
	if c.chat != nil {
		body = c.chat.Rewrite(c.model, maxOut)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.e.BaseURL, "/")+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.e.Key)
	return req, nil
}

func (c openAICall) NewDecoder() openai.Decoder {
	if c.chat == nil {
		return passthrough{}
	}
	return c.chat.Meter()
}

func (c openAICall) Header(upstream http.Header) http.Header { return upstream }

func (c openAICall) ErrorBody(_ int, body []byte) []byte { return body }

func (c openAICall) KeyRejected(int, []byte) bool { return false }

// StreamsUpstream is false: OpenAI answers in the format the client asked for.
func (c openAICall) StreamsUpstream() bool { return false }
