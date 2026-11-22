package provider

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/openai"
)

// newGeminiDecoder translates a streamGenerateContent body for a client that asked for a
// stream, or aggregates it into one completion for a client that did not.
func newGeminiDecoder(model string, stream, includeUsage bool) openai.Decoder {
	d := &geminiDecoder{model: model, includeUsage: includeUsage}
	if !stream {
		return openai.Aggregate(d)
	}
	return d
}

// geminiFinish maps finishReason to finish_reason. Any other reason, such as
// MALFORMED_FUNCTION_CALL or OTHER, is not an answer the client asked for, so the body is
// broken.
var geminiFinish = map[string]string{
	"STOP": "stop", "MAX_TOKENS": "length",
	"SAFETY": "content_filter", "RECITATION": "content_filter", "BLOCKLIST": "content_filter",
	"PROHIBITED_CONTENT": "content_filter", "SPII": "content_filter", "IMAGE_SAFETY": "content_filter",
}

type geminiUsage struct {
	PromptTokenCount        *int64 `json:"promptTokenCount"`
	CachedContentTokenCount int64  `json:"cachedContentTokenCount"`
	CandidatesTokenCount    int64  `json:"candidatesTokenCount"`
	ThoughtsTokenCount      int64  `json:"thoughtsTokenCount"`
	ToolUsePromptTokenCount int64  `json:"toolUsePromptTokenCount"`
}

// counts maps Gemini's report to disjoint counts. promptTokenCount includes the cached
// tokens, and thinking bills as output. A report that doesn't add up counts as no report,
// and so do tool-use prompt tokens, which the gateway never asks for.
func (u geminiUsage) counts() (budget.Usage, bool) {
	if u.PromptTokenCount == nil {
		return budget.Usage{}, false
	}
	prompt, cached := *u.PromptTokenCount, u.CachedContentTokenCount
	out := u.CandidatesTokenCount + u.ThoughtsTokenCount
	if prompt < 0 || cached < 0 || cached > prompt || u.CandidatesTokenCount < 0 || u.ThoughtsTokenCount < 0 || u.ToolUsePromptTokenCount != 0 {
		return budget.Usage{}, false
	}
	return budget.Usage{Input: prompt - cached, CachedInput: cached, Output: out}, true
}

type geminiDecoder struct {
	events
	model        string
	includeUsage bool
	cw           *openai.ChunkWriter
	usage        *geminiUsage
	done         bool
}

func (d *geminiDecoder) Filter(p []byte) ([]byte, error) {
	var out []byte
	err := d.feed(p, func(data []byte) error {
		b, err := d.event(data)
		out = append(out, b...)
		return err
	})
	return out, err
}

// End is the only end Gemini's stream has: EOF after the response with a finishReason.
func (d *geminiDecoder) End() ([]byte, error) {
	out, err := d.Filter([]byte("\r\n\r\n"))
	if err != nil {
		return out, err
	}
	if !d.done {
		return out, errors.New("gemini stream ended without a finishReason")
	}
	u, ok := d.Usage()
	return append(out, d.cw.Done(u, ok)...), nil
}

// Usage is the last report from the finishReason chunk on.
func (d *geminiDecoder) Usage() (budget.Usage, bool) {
	if d.usage == nil {
		return budget.Usage{}, false
	}
	return d.usage.counts()
}

func (d *geminiDecoder) event(data []byte) ([]byte, error) {
	var r struct {
		ResponseID string `json:"responseId"`
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text         *string         `json:"text"`
					Thought      bool            `json:"thought"`
					FunctionCall json.RawMessage `json:"functionCall"`
				} `json:"parts"`
			} `json:"content"`
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
		PromptFeedback struct {
			BlockReason string `json:"blockReason"`
		} `json:"promptFeedback"`
		UsageMetadata *geminiUsage `json:"usageMetadata"`
		Error         *struct{ Status, Message string }
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("gemini event: %w", err)
	}
	if r.Error != nil {
		return nil, fmt.Errorf("gemini stream error %s: %s", r.Error.Status, r.Error.Message)
	}
	if d.done {
		// Only a later usage report may follow the finishReason.
		for _, c := range r.Candidates {
			for _, part := range c.Content.Parts {
				if part.Text != nil && *part.Text != "" {
					return nil, errors.New("gemini sent text after its finishReason")
				}
			}
		}
		if r.UsageMetadata != nil {
			d.usage = r.UsageMetadata
		}
		return nil, nil
	}
	if len(r.Candidates) > 1 {
		return nil, errors.New("gemini sent more than one candidate")
	}
	var out []byte
	if d.cw == nil {
		d.cw = openai.NewChunkWriter(r.ResponseID, d.model, d.includeUsage)
		out = d.cw.Role()
	}
	finish := ""
	if len(r.Candidates) == 0 {
		if r.PromptFeedback.BlockReason == "" {
			return out, nil
		}
		// A blocked prompt gets no candidate at all.
		finish = "content_filter"
	} else {
		c := r.Candidates[0]
		for _, part := range c.Content.Parts {
			switch {
			case part.FunctionCall != nil:
				return nil, errors.New("gemini sent a function call")
			case part.Thought || part.Text == nil:
			default:
				out = append(out, d.cw.Text(*part.Text)...)
			}
		}
		if c.FinishReason == "" {
			return out, nil
		}
		var ok bool
		if finish, ok = geminiFinish[c.FinishReason]; !ok {
			return nil, fmt.Errorf("gemini finishReason %q", c.FinishReason)
		}
	}
	// An earlier chunk's report undercounts the output, so only the finish chunk's report,
	// or a later one, is final.
	d.usage, d.done = r.UsageMetadata, true
	return append(out, d.cw.Finish(finish)...), nil
}
