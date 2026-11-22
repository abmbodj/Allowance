package mockprovider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

type generateRequest struct {
	Contents         json.RawMessage `json:"contents"`
	GenerationConfig struct {
		MaxOutputTokens *int `json:"maxOutputTokens"`
		ThinkingConfig  *struct {
			ThinkingBudget *int `json:"thinkingBudget"`
		} `json:"thinkingConfig"`
	} `json:"generationConfig"`
}

type geminiUsage struct {
	PromptTokenCount        int `json:"promptTokenCount"`
	CachedContentTokenCount int `json:"cachedContentTokenCount,omitempty"`
	CandidatesTokenCount    int `json:"candidatesTokenCount"`
	ThoughtsTokenCount      int `json:"thoughtsTokenCount,omitempty"`
	TotalTokenCount         int `json:"totalTokenCount"`
}

// generate serves Gemini's generateContent and streamGenerateContent with the same
// deterministic usage as the other routes: the prompt is len(contents)/4+1 tokens, of
// which Config.CacheRead are cached, plus Config.Thoughts thinking tokens and one output
// token per chunk. As in Gemini 2.5, a thinkingBudget caps the thinking, and thinking
// counts inside maxOutputTokens, so it can leave no room for an answer.
func generate(cfg Config, w http.ResponseWriter, r *http.Request) {
	model, method, _ := strings.Cut(r.PathValue("call"), ":")
	stream := method == "streamGenerateContent"
	if r.Header.Get("x-goog-api-key") == "" {
		geminiError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "x-goog-api-key is required")
		return
	}
	if model == "" || (!stream && method != "generateContent") || (stream && r.URL.Query().Get("alt") != "sse") {
		geminiError(w, http.StatusNotFound, "NOT_FOUND", "unknown method "+r.PathValue("call"))
		return
	}
	var req generateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Contents) == 0 {
		geminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "contents is required")
		return
	}
	n, thoughts, finish := cfg.Chunks, cfg.Thoughts, "STOP"
	if tc := req.GenerationConfig.ThinkingConfig; tc != nil && tc.ThinkingBudget != nil && *tc.ThinkingBudget >= 0 {
		thoughts = min(thoughts, *tc.ThinkingBudget)
	}
	if limit := req.GenerationConfig.MaxOutputTokens; limit != nil {
		thoughts = min(thoughts, *limit)
		if room := *limit - thoughts; room < n {
			n, finish = room, "MAX_TOKENS"
		}
	}
	prompt := len(req.Contents)/4 + 1
	u := geminiUsage{PromptTokenCount: prompt, CachedContentTokenCount: min(cfg.CacheRead, prompt), ThoughtsTokenCount: thoughts}
	id := fmt.Sprintf("gemini-mock-%d", nextID.Add(1))
	w.Header().Set("X-Mock-Usage", fmt.Sprintf("%d,%d", prompt, n+thoughts))
	if !sleep(r, cfg.TTFB) {
		return
	}
	response := func(text string, done bool, out int) map[string]any {
		cand := map[string]any{"content": map[string]any{"role": "model", "parts": []map[string]string{{"text": text}}}, "index": 0}
		if done {
			cand["finishReason"] = finish
		}
		usage := u
		usage.CandidatesTokenCount = out
		usage.TotalTokenCount = prompt + out + thoughts
		return map[string]any{"candidates": []any{cand}, "usageMetadata": usage, "modelVersion": model, "responseId": id}
	}

	if !stream {
		for range n {
			if !sleep(r, cfg.ChunkDelay) {
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response(content(n), true, n))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	for i := range n {
		if !sleep(r, cfg.ChunkDelay) {
			return
		}
		b, _ := json.Marshal(response(token(i), i == n-1, i+1))
		// Gemini ends its events with CRLF.
		if _, err := fmt.Fprintf(w, "data: %s\r\n\r\n", b); err != nil || rc.Flush() != nil {
			return
		}
	}
	if n == 0 {
		b, _ := json.Marshal(response("", true, 0))
		fmt.Fprintf(w, "data: %s\r\n\r\n", b)
	}
}

func geminiError(w http.ResponseWriter, code int, status, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": msg, "status": status}})
}
