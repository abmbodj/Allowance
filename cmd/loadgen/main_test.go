package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSend_TalliesWhatTheGatewayCharged(t *testing.T) {
	const usage = `data: {"id":"c","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":5}}` + "\n\n"
	for _, tc := range []struct {
		name string
		h    http.HandlerFunc
		want reply
	}{
		{"a budget refusal", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"code":"daily_budget_exceeded","type":"insufficient_quota","message":"m"}}`)
		}, reply{}},
		// Every target shed the request after admission, so it has a ledger row.
		{"an upstream 429 relayed after admission", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"code":"rate_limit_exceeded","type":"requests","message":"m"}}`)
		}, reply{admitted: true}},
		// The gateway charged the usage it saw before the body broke.
		{"a stream that broke after its usage chunk", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Allowance-Model", "claude-haiku-4-5")
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"id":"c","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`+"\n\n"+usage)
			http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}, reply{admitted: true, priced: true, model: "claude-haiku-4-5", in: 12, out: 5}},
		{"a stream that broke before its usage chunk", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Allowance-Model", "claude-haiku-4-5")
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"id":"c","choices":[{"index":0,"delta":{"content":"hi"}}]}`+"\n\n")
			http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}, reply{admitted: true, model: "claude-haiku-4-5"}},
		{"a served stream", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Allowance-Model", "claude-haiku-4-5")
			fmt.Fprint(w, usage+"data: [DONE]\n\n")
		}, reply{admitted: true, served: true, priced: true, model: "claude-haiku-4-5", in: 12, out: 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.h)
			defer srv.Close()
			if got := send(srv.URL, user{id: "u", key: "k"}, 0, 0); got != tc.want {
				t.Fatalf("send = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestSucceeded_FailsARunBelowTheMinimum(t *testing.T) {
	for _, tc := range []struct {
		admitted, failed int
		min              float64
		want             bool
	}{
		{100, 4, 0.95, true},
		{100, 6, 0.95, false},
		{100, 100, 0.95, false},
		{0, 0, 0.95, true},
		{100, 100, 0, true},
	} {
		if got := succeeded(tc.admitted, tc.failed, tc.min); got != tc.want {
			t.Errorf("succeeded(%d admitted, %d failed, min %v) = %v, want %v", tc.admitted, tc.failed, tc.min, got, tc.want)
		}
	}
}
