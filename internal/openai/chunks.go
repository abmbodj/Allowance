package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/abmbodj/allowance/internal/budget"
)

// ChunkWriter encodes OpenAI chat.completion.chunk SSE events. Every translating decoder
// writes through it, so the client-facing stream format lives in one place.
type ChunkWriter struct {
	id, model    string
	created      int64
	includeUsage bool
}

func NewChunkWriter(id, model string, includeUsage bool) *ChunkWriter {
	return &ChunkWriter{id: id, model: model, created: time.Now().Unix(), includeUsage: includeUsage}
}

type wireChunk struct {
	ID      string            `json:"id"`
	Object  string            `json:"object"`
	Created int64             `json:"created"`
	Model   string            `json:"model"`
	Choices []wireChunkChoice `json:"choices"`
	Usage   *wireUsageOut     `json:"usage,omitempty"`
}

type wireChunkChoice struct {
	Index int `json:"index"`
	Delta struct {
		Role    string  `json:"role,omitempty"`
		Content *string `json:"content,omitempty"`
	} `json:"delta"`
	Logprobs     *struct{} `json:"logprobs"`
	FinishReason *string   `json:"finish_reason"`
}

type wireUsageOut struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	TotalTokens         int64 `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// usageOut reports u the way OpenAI does: prompt_tokens counts every input token, and
// cached_tokens the cache reads among them.
func usageOut(u budget.Usage) *wireUsageOut {
	w := &wireUsageOut{PromptTokens: u.Input + u.CachedInput + u.CacheWriteInput, CompletionTokens: u.Output}
	w.TotalTokens = w.PromptTokens + w.CompletionTokens
	w.PromptTokensDetails.CachedTokens = u.CachedInput
	return w
}

func (w *ChunkWriter) event(c wireChunk) []byte {
	c.ID, c.Object, c.Created, c.Model = w.id, "chat.completion.chunk", w.created, w.model
	b, _ := json.Marshal(c)
	return append(append([]byte("data: "), b...), "\n\n"...)
}

func (w *ChunkWriter) choice(role string, content *string, finish *string) []byte {
	var ch wireChunkChoice
	ch.Delta.Role, ch.Delta.Content, ch.FinishReason = role, content, finish
	return w.event(wireChunk{Choices: []wireChunkChoice{ch}})
}

// Role opens the assistant message, as OpenAI's first chunk does.
func (w *ChunkWriter) Role() []byte {
	empty := ""
	return w.choice("assistant", &empty, nil)
}

func (w *ChunkWriter) Text(s string) []byte { return w.choice("", &s, nil) }

func (w *ChunkWriter) Finish(reason string) []byte { return w.choice("", nil, &reason) }

// Done writes the usage chunk, only when the client asked and the usage is known, and
// "data: [DONE]".
func (w *ChunkWriter) Done(u budget.Usage, ok bool) []byte {
	var out []byte
	if w.includeUsage && ok {
		out = w.event(wireChunk{Choices: []wireChunkChoice{}, Usage: usageOut(u)})
	}
	return append(out, "data: [DONE]\n\n"...)
}

// Aggregate wraps a decoder that emits OpenAI chunk events and returns one that holds
// everything back and emits a single chat.completion JSON object at End, with the inner
// decoder's usage. It is how a non-stream client is served by a provider the gateway
// always calls in streaming mode. It handles text content and finish_reason only: the
// adapters that use it refuse tools, n > 1 and logprobs in Prepare.
func Aggregate(d Decoder) Decoder { return &aggregate{inner: d} }

type aggregate struct {
	inner   Decoder
	buf     []byte
	id      string
	model   string
	created int64
	content strings.Builder
	finish  *string
}

func (a *aggregate) Filter(p []byte) ([]byte, error) {
	out, err := a.inner.Filter(p)
	if err != nil {
		return nil, err
	}
	return nil, a.take(out)
}

func (a *aggregate) End() ([]byte, error) {
	out, err := a.inner.End()
	if err != nil {
		return nil, err
	}
	if err := a.take(out); err != nil {
		return nil, err
	}
	if a.finish == nil {
		return nil, errors.New("openai: stream ended without a finish_reason")
	}
	type message struct {
		Role    string  `json:"role"`
		Content string  `json:"content"`
		Refusal *string `json:"refusal"`
	}
	type choice struct {
		Index        int       `json:"index"`
		Message      message   `json:"message"`
		Logprobs     *struct{} `json:"logprobs"`
		FinishReason string    `json:"finish_reason"`
	}
	completion := struct {
		ID      string        `json:"id"`
		Object  string        `json:"object"`
		Created int64         `json:"created"`
		Model   string        `json:"model"`
		Choices []choice      `json:"choices"`
		Usage   *wireUsageOut `json:"usage,omitempty"`
	}{
		ID: a.id, Object: "chat.completion", Created: a.created, Model: a.model,
		Choices: []choice{{Message: message{Role: "assistant", Content: a.content.String()}, FinishReason: *a.finish}},
	}
	if u, ok := a.inner.Usage(); ok {
		completion.Usage = usageOut(u)
	}
	return json.Marshal(completion)
}

func (a *aggregate) Usage() (budget.Usage, bool) { return a.inner.Usage() }

// take reads the complete events in p. The inner decoder wrote them, so a malformed one
// is a bug there, reported as a broken body.
func (a *aggregate) take(p []byte) error {
	a.buf = append(a.buf, p...)
	for {
		end, sep := eventEnd(a.buf)
		if end < 0 {
			return nil
		}
		ev := a.buf[:end]
		a.buf = a.buf[end+sep:]
		data, ok := bytes.CutPrefix(ev, []byte("data: "))
		if !ok || string(data) == "[DONE]" {
			continue
		}
		var c wireChunk
		if err := json.Unmarshal(data, &c); err != nil {
			return err
		}
		a.id, a.model, a.created = c.ID, c.Model, c.Created
		for _, ch := range c.Choices {
			if ch.Delta.Content != nil {
				a.content.WriteString(*ch.Delta.Content)
			}
			if ch.FinishReason != nil {
				a.finish = ch.FinishReason
			}
		}
	}
}
