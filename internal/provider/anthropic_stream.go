package provider

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/openai"
)

// newAnthropicDecoder translates a Messages stream for a client that asked for a stream,
// or aggregates it into one completion for a client that did not.
func newAnthropicDecoder(model string, stream, includeUsage bool) openai.Decoder {
	d := &anthropicDecoder{model: model, includeUsage: includeUsage}
	if !stream {
		return openai.Aggregate(d)
	}
	return d
}

// anthropicFinish maps stop_reason to finish_reason. Any other stop_reason, such as
// tool_use or pause_turn, is a feature the gateway never asks for, so the body is broken.
var anthropicFinish = map[string]string{
	"end_turn": "stop", "stop_sequence": "stop",
	"max_tokens": "length", "model_context_window_exceeded": "length",
	"refusal": "content_filter",
}

type anthropicUsage struct {
	InputTokens   *int64 `json:"input_tokens"`
	CacheCreation *int64 `json:"cache_creation_input_tokens"`
	CacheRead     *int64 `json:"cache_read_input_tokens"`
	OutputTokens  *int64 `json:"output_tokens"`
	CacheDetail   *struct {
		OneHour int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

// merge takes the fields a later report has. message_delta's counts are cumulative.
func (u *anthropicUsage) merge(v anthropicUsage) {
	for _, f := range []struct{ dst, src **int64 }{{&u.InputTokens, &v.InputTokens}, {&u.CacheCreation, &v.CacheCreation}, {&u.CacheRead, &v.CacheRead}, {&u.OutputTokens, &v.OutputTokens}} {
		if *f.src != nil {
			*f.dst = *f.src
		}
	}
	if v.CacheDetail != nil {
		u.CacheDetail = v.CacheDetail
	}
}

// counts maps Anthropic's report to disjoint counts: input_tokens excludes cache reads and
// writes. A report that doesn't add up counts as no report. So does any one-hour cache
// write, which bills at a price the policy has no field for.
func (u anthropicUsage) counts() (budget.Usage, bool) {
	if u.InputTokens == nil || u.OutputTokens == nil {
		return budget.Usage{}, false
	}
	val := func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	}
	out := budget.Usage{Input: *u.InputTokens, CachedInput: val(u.CacheRead), CacheWriteInput: val(u.CacheCreation), Output: *u.OutputTokens}
	if out.Input < 0 || out.CachedInput < 0 || out.CacheWriteInput < 0 || out.Output < 0 || (u.CacheDetail != nil && u.CacheDetail.OneHour != 0) {
		return budget.Usage{}, false
	}
	return out, true
}

// anthropicDecoder translates a Messages stream into OpenAI chunks.
type anthropicDecoder struct {
	events
	model        string
	includeUsage bool
	cw           *openai.ChunkWriter
	usage        anthropicUsage
	finish       string
	// final is set once message_delta carries the final output count. message_start's
	// output_tokens is a placeholder.
	final, done bool
}

func (d *anthropicDecoder) Filter(p []byte) ([]byte, error) {
	var out []byte
	err := d.feed(p, func(data []byte) error {
		b, err := d.event(data)
		out = append(out, b...)
		return err
	})
	return out, err
}

func (d *anthropicDecoder) End() ([]byte, error) {
	out, err := d.Filter([]byte("\n\n"))
	if err == nil && !d.done {
		err = errors.New("anthropic stream ended before message_stop")
	}
	return out, err
}

// Usage is known once message_delta reported the final output count.
func (d *anthropicDecoder) Usage() (budget.Usage, bool) {
	if !d.final {
		return budget.Usage{}, false
	}
	return d.usage.counts()
}

func (d *anthropicDecoder) event(data []byte) ([]byte, error) {
	var ev struct {
		Type    string
		Message struct {
			ID    string
			Usage anthropicUsage
		}
		ContentBlock struct{ Type string } `json:"content_block"`
		Delta        struct {
			Type, Text string
			StopReason string `json:"stop_reason"`
		}
		Usage *anthropicUsage
		Error struct{ Type, Message string }
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		return nil, fmt.Errorf("anthropic event: %w", err)
	}
	if d.cw == nil && ev.Type != "message_start" && ev.Type != "ping" && ev.Type != "error" {
		return nil, fmt.Errorf("anthropic sent %s before message_start", ev.Type)
	}
	if d.done && ev.Type != "ping" {
		return nil, fmt.Errorf("anthropic sent %s after message_stop", ev.Type)
	}
	switch ev.Type {
	case "message_start":
		if d.cw != nil {
			return nil, errors.New("anthropic sent a second message_start")
		}
		d.cw = openai.NewChunkWriter(ev.Message.ID, d.model, d.includeUsage)
		d.usage = ev.Message.Usage
		return d.cw.Role(), nil
	case "content_block_start":
		if ev.ContentBlock.Type != "text" {
			return nil, fmt.Errorf("anthropic sent a %s block", ev.ContentBlock.Type)
		}
	case "content_block_delta":
		if ev.Delta.Type != "text_delta" {
			return nil, fmt.Errorf("anthropic sent a %s delta", ev.Delta.Type)
		}
		return d.cw.Text(ev.Delta.Text), nil
	case "message_delta":
		finish, ok := anthropicFinish[ev.Delta.StopReason]
		if !ok {
			return nil, fmt.Errorf("anthropic stop_reason %q", ev.Delta.StopReason)
		}
		if ev.Usage != nil {
			d.usage.merge(*ev.Usage)
			d.final = ev.Usage.OutputTokens != nil
		}
		d.finish = finish
	case "message_stop":
		if d.finish == "" {
			return nil, errors.New("anthropic sent message_stop out of order")
		}
		d.done = true
		u, ok := d.Usage()
		return append(d.cw.Finish(d.finish), d.cw.Done(u, ok)...), nil
	case "error":
		if d.cw == nil {
			return nil, fmt.Errorf("%w: anthropic stream error %s: %s", ErrNotStarted, ev.Error.Type, ev.Error.Message)
		}
		return nil, fmt.Errorf("anthropic stream error %s: %s", ev.Error.Type, ev.Error.Message)
	}
	// content_block_stop, ping, and event types added later carry nothing to translate.
	return nil, nil
}
