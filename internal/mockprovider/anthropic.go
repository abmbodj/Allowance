package mockprovider

import (
	"encoding/json"
	"fmt"
	"net/http"
)

type messagesRequest struct {
	Model     string          `json:"model"`
	Messages  json.RawMessage `json:"messages"`
	System    json.RawMessage `json:"system"`
	MaxTokens *int            `json:"max_tokens"`
	Stream    bool            `json:"stream"`
}

type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	OutputTokens             int `json:"output_tokens"`
}

// messages serves Anthropic's Messages API with the same deterministic usage as the OpenAI
// route: the prompt is len(messages)/4+1 tokens, of which Config's cache reads and writes
// are reported apart, and one output token per chunk.
func messages(cfg Config, w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("anthropic-version") == "" || r.Header.Get("x-api-key") == "" {
		anthropicError(w, http.StatusBadRequest, "invalid_request_error", "x-api-key and anthropic-version are required")
		return
	}
	var req messagesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		anthropicError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON body: "+err.Error())
		return
	}
	if req.Model == "" || req.MaxTokens == nil || *req.MaxTokens < 1 {
		anthropicError(w, http.StatusBadRequest, "invalid_request_error", "model and max_tokens >= 1 are required")
		return
	}
	n, stop := cfg.Chunks, "end_turn"
	if *req.MaxTokens < n {
		n, stop = *req.MaxTokens, "max_tokens"
	}
	prompt := len(req.Messages)/4 + 1
	read, write := min(cfg.CacheRead, prompt), min(cfg.CacheWrite, prompt-min(cfg.CacheRead, prompt))
	u := anthropicUsage{InputTokens: prompt - read - write, CacheReadInputTokens: read, CacheCreationInputTokens: write, OutputTokens: n}
	id := fmt.Sprintf("msg_mock_%d", nextID.Add(1))
	w.Header().Set("X-Mock-Usage", fmt.Sprintf("%d,%d", prompt, n))
	if !sleep(r, cfg.TTFB) {
		return
	}

	if !req.Stream {
		for range n {
			if !sleep(r, cfg.ChunkDelay) {
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"id": id, "type": "message", "role": "assistant", "model": req.Model,
			"content":     []map[string]any{{"type": "text", "text": content(n)}},
			"stop_reason": stop, "stop_sequence": nil, "usage": u,
		})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	rc := http.NewResponseController(w)
	send := func(event string, data any) bool {
		b, _ := json.Marshal(data)
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	start := u
	start.OutputTokens = 1
	if !send("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": id, "type": "message", "role": "assistant", "model": req.Model, "content": []any{},
		"stop_reason": nil, "stop_sequence": nil, "usage": start,
	}}) {
		return
	}
	if !send("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}) {
		return
	}
	send("ping", map[string]any{"type": "ping"})
	for i := range n {
		if !sleep(r, cfg.ChunkDelay) {
			return
		}
		if !send("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": token(i)}}) {
			return
		}
	}
	if !send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}) {
		return
	}
	if !send("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil},
		"usage": map[string]int{"output_tokens": n}}) {
		return
	}
	send("message_stop", map[string]any{"type": "message_stop"})
}

func anthropicError(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": msg}})
}
