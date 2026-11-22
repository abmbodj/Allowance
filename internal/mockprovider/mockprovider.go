package mockprovider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

type Config struct {
	// TTFB is the fixed delay before any response bytes are written.
	TTFB       time.Duration
	Chunks     int
	ChunkDelay time.Duration
	// CacheRead and CacheWrite are prompt tokens the Anthropic route reports as cache reads
	// and writes, capped by the prompt.
	CacheRead, CacheWrite int
	// Thoughts are thinking tokens the Gemini route reports apart from its output. They
	// count inside maxOutputTokens, as in Gemini 2.5.
	Thoughts int
}

type chatRequest struct {
	Model               string          `json:"model"`
	Messages            json.RawMessage `json:"messages"`
	Stream              bool            `json:"stream"`
	MaxCompletionTokens *int            `json:"max_completion_tokens"`
	MaxTokens           *int            `json:"max_tokens"`
	StreamOptions       *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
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

type completion struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []choice `json:"choices"`
	Usage   usage    `json:"usage"`
}

type delta struct {
	Role    string  `json:"role,omitempty"`
	Content *string `json:"content,omitempty"`
}

type chunkChoice struct {
	Index        int       `json:"index"`
	Delta        delta     `json:"delta"`
	Logprobs     *struct{} `json:"logprobs"`
	FinishReason *string   `json:"finish_reason"`
}

type chunk struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []chunkChoice `json:"choices"`
	Usage   *usage        `json:"usage,omitempty"`
}

var nextID atomic.Uint64

func New(cfg Config) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		chatCompletions(cfg, w, r)
	})
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) {
		messages(cfg, w, r)
	})
	mux.HandleFunc("POST /v1beta/models/{call}", func(w http.ResponseWriter, r *http.Request) {
		generate(cfg, w, r)
	})
	return mux
}

func chatCompletions(cfg Config, w http.ResponseWriter, r *http.Request) {
	var req chatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if req.Model == "" {
		writeError(w, http.StatusBadRequest, "model is required")
		return
	}
	for name, v := range map[string]*int{"max_completion_tokens": req.MaxCompletionTokens, "max_tokens": req.MaxTokens} {
		if v != nil && *v < 0 {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid '%s': integer below minimum value. Expected a value >= 0, but got %d instead.", name, *v))
			return
		}
	}

	n, finish := cfg.Chunks, "stop"
	limit := req.MaxCompletionTokens
	if limit == nil {
		limit = req.MaxTokens
	}
	if limit != nil && *limit < n {
		n, finish = *limit, "length"
	}
	// A crude but deterministic stand-in for tokenization.
	promptTokens := len(req.Messages)/4 + 1
	u := usage{PromptTokens: promptTokens, CompletionTokens: n, TotalTokens: promptTokens + n}
	id := fmt.Sprintf("chatcmpl-mock-%d", nextID.Add(1))
	created := time.Now().Unix()
	// Sent before any body, so a client that disconnects mid-stream still learns the usage.
	w.Header().Set("X-Mock-Usage", fmt.Sprintf("%d,%d", u.PromptTokens, u.CompletionTokens))

	if !sleep(r, cfg.TTFB) {
		return
	}

	if !req.Stream {
		// Non-stream responses arrive only after the whole generation, as upstream does.
		for range n {
			if !sleep(r, cfg.ChunkDelay) {
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(completion{
			ID: id, Object: "chat.completion", Created: created, Model: req.Model,
			Choices: []choice{{Message: message{Role: "assistant", Content: content(n)}, FinishReason: finish}},
			Usage:   u,
		})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	rc := http.NewResponseController(w)
	send := func(c chunk) bool {
		c.ID, c.Object, c.Created, c.Model = id, "chat.completion.chunk", created, req.Model
		b, _ := json.Marshal(c)
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	one := func(d delta, finish *string) []chunkChoice {
		return []chunkChoice{{Delta: d, FinishReason: finish}}
	}

	empty := ""
	if !send(chunk{Choices: one(delta{Role: "assistant", Content: &empty}, nil)}) {
		return
	}
	for i := range n {
		if !sleep(r, cfg.ChunkDelay) {
			return
		}
		word := token(i)
		if !send(chunk{Choices: one(delta{Content: &word}, nil)}) {
			return
		}
	}
	if !send(chunk{Choices: one(delta{}, &finish)}) {
		return
	}
	if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
		if !send(chunk{Choices: []chunkChoice{}, Usage: &u}) {
			return
		}
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	rc.Flush()
}

func token(i int) string { return fmt.Sprintf("tok%d ", i) }

func content(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(token(i))
	}
	return b.String()
}

// sleep reports false when the client went away first.
func sleep(r *http.Request, d time.Duration) bool {
	if d <= 0 {
		return r.Context().Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-r.Context().Done():
		return false
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": "invalid_request_error", "code": nil},
	})
}
