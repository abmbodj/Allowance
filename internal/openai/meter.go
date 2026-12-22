package openai

import (
	"bytes"
	"encoding/json"

	"github.com/abmbodj/allowance/internal/budget"
)

// Decoder turns a committed upstream body into the bytes the client gets, in OpenAI wire
// format, and finds the usage on the way. The caller passes every upstream byte through
// Filter, even after the client left, then calls End once at EOF. An error means the
// upstream body broke its protocol, so the response is truncated.
type Decoder interface {
	Filter(p []byte) ([]byte, error)
	End() ([]byte, error)
	Usage() (budget.Usage, bool)
}

// maxMeterBytes bounds what the meter holds: the whole body of a non-stream response, or one
// event of a stream. Past it the meter stops looking and the request keeps its reservation.
const maxMeterBytes = 4 << 20

// Meter finds the provider's usage report in a response on its way to the client. The caller
// passes every upstream byte through Filter, even after the client has gone.
type Meter struct {
	stream, hide bool
	buf          []byte
	blind        bool
	usage        budget.Usage
	seen         bool
}

func (c *Chat) Meter() *Meter {
	return &Meter{stream: c.Stream, hide: c.HideUsage()}
}

// Filter takes the next upstream bytes and returns the bytes the client should get. When the
// usage chunk is hidden, it holds back an incomplete event until its end arrives. It never
// fails.
func (m *Meter) Filter(p []byte) ([]byte, error) { return m.filter(p), nil }

func (m *Meter) filter(p []byte) []byte {
	if m.blind {
		return p
	}
	m.buf = append(m.buf, p...)
	if !m.stream {
		if len(m.buf) > maxMeterBytes {
			m.blind, m.buf = true, nil
		}
		return p
	}
	var out []byte
	rest := m.buf
	for {
		end, sep := eventEnd(rest)
		if end < 0 {
			break
		}
		if !m.event(rest[:end]) || !m.hide {
			out = append(out, rest[:end+sep]...)
		}
		rest = rest[end+sep:]
	}
	m.buf = m.buf[:copy(m.buf, rest)]
	if len(m.buf) > maxMeterBytes {
		m.blind = true
		if m.hide {
			out = append(out, m.buf...)
		}
		m.buf = nil
	}
	if !m.hide {
		return p
	}
	return out
}

// End is called at the end of the upstream body and returns any bytes still owed to the
// client. It never fails.
func (m *Meter) End() ([]byte, error) { return m.end(), nil }

func (m *Meter) end() []byte {
	if m.blind {
		return nil
	}
	if !m.stream {
		var r struct{ Usage *wireUsage }
		if json.Unmarshal(m.buf, &r) == nil && r.Usage != nil {
			m.usage, m.seen = r.Usage.counts()
		}
		return nil
	}
	rest := m.buf
	m.buf = nil
	if usageOnly := m.event(rest); usageOnly || !m.hide {
		return nil
	}
	return rest
}

// Usage is the last usage report seen, if any.
func (m *Meter) Usage() (budget.Usage, bool) { return m.usage, m.seen }

// event records any usage in one SSE event and reports whether the event is only a usage report.
func (m *Meter) event(ev []byte) bool {
	var data [][]byte
	for line := range bytes.Lines(ev) {
		line = bytes.TrimRight(line, "\r\n")
		if d, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			data = append(data, bytes.TrimPrefix(d, []byte(" ")))
		}
	}
	var chunk struct {
		Choices []json.RawMessage
		Usage   *wireUsage
	}
	if len(data) == 0 || json.Unmarshal(bytes.Join(data, []byte("\n")), &chunk) != nil || chunk.Usage == nil {
		return false
	}
	if u, ok := chunk.Usage.counts(); ok {
		m.usage, m.seen = u, true
	}
	return len(chunk.Choices) == 0
}

// eventEnd finds the blank line that ends the first SSE event, returning the event's length
// and the separator's, or -1.
func eventEnd(b []byte) (int, int) {
	lf := bytes.Index(b, []byte("\n\n"))
	crlf := bytes.Index(b, []byte("\r\n\r\n"))
	if crlf >= 0 && (lf < 0 || crlf < lf) {
		return crlf, 4
	}
	if lf >= 0 {
		return lf, 2
	}
	return -1, 0
}

type wireUsage struct {
	PromptTokens        *int64 `json:"prompt_tokens"`
	CompletionTokens    *int64 `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens     int64 `json:"cached_tokens"`
		CacheWriteTokens int64 `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
}

// counts converts a report into disjoint counts. Reasoning tokens are already inside
// completion_tokens. A report that doesn't add up counts as no report.
func (u wireUsage) counts() (budget.Usage, bool) {
	if u.PromptTokens == nil || u.CompletionTokens == nil {
		return budget.Usage{}, false
	}
	var cached, write int64
	if u.PromptTokensDetails != nil {
		cached, write = u.PromptTokensDetails.CachedTokens, u.PromptTokensDetails.CacheWriteTokens
	}
	prompt, out := *u.PromptTokens, *u.CompletionTokens
	if prompt < 0 || out < 0 || cached < 0 || write < 0 || cached > prompt || write > prompt-cached {
		return budget.Usage{}, false
	}
	return budget.Usage{Input: prompt - cached - write, CachedInput: cached, CacheWriteInput: write, Output: out}, true
}
