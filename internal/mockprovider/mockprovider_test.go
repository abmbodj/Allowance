package mockprovider_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/abmbodj/allowance/internal/mockprovider"
)

func TestMaxCompletionTokensTruncates(t *testing.T) {
	srv := httptest.NewServer(mockprovider.New(mockprovider.Config{Chunks: 5}))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_completion_tokens":2}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var got struct {
		Choices []struct {
			Message      struct{ Content string }
			FinishReason string `json:"finish_reason"`
		}
		Usage struct {
			CompletionTokens int `json:"completion_tokens"`
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Usage.CompletionTokens != 2 || got.Choices[0].FinishReason != "length" || got.Choices[0].Message.Content != "tok0 tok1 " {
		t.Fatalf("got %+v", got)
	}
	if h := resp.Header.Get("X-Mock-Usage"); h != "9,2" {
		t.Fatalf("X-Mock-Usage %q, want the body's usage 9,2", h)
	}
}

func TestNegativeTokenLimitRejected(t *testing.T) {
	srv := httptest.NewServer(mockprovider.New(mockprovider.Config{Chunks: 5}))
	defer srv.Close()

	for _, field := range []string{"max_completion_tokens", "max_tokens"} {
		t.Run(field, func(t *testing.T) {
			resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
				strings.NewReader(`{"model":"m","messages":[],"`+field+`":-1}`))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			var got struct{ Error struct{ Type string } }
			if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusBadRequest || got.Error.Type != "invalid_request_error" {
				t.Fatalf("status = %d, error type = %q", resp.StatusCode, got.Error.Type)
			}
		})
	}
}
