package mockprovider_test

import (
	"bufio"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/abmbodj/allowance/internal/mockprovider"
)

func postMessages(t *testing.T, srv *httptest.Server, body string, headers bool) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/messages", strings.NewReader(body))
	if headers {
		req.Header.Set("x-api-key", "k")
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// The messages field below is 37 bytes, so the prompt is 10 tokens.
const messagesBody = `{"model":"claude-haiku-4-5","max_tokens":3,"messages":[{"role":"user","content":"hi you"}]`

func TestMessages_StreamsAnthropicEventsWithItsUsage(t *testing.T) {
	srv := httptest.NewServer(mockprovider.New(mockprovider.Config{Chunks: 5, CacheRead: 4, CacheWrite: 2}))
	defer srv.Close()
	resp := postMessages(t, srv, messagesBody+`,"stream":true}`, true)
	var events, text []string
	var usage map[string]int
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var ev struct {
			Type    string
			Message struct{ Usage map[string]int }
			Delta   struct {
				Text       string
				StopReason string `json:"stop_reason"`
			}
			Usage map[string]int
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatal(err)
		}
		events = append(events, ev.Type)
		switch ev.Type {
		case "message_start":
			usage = ev.Message.Usage
		case "content_block_delta":
			text = append(text, ev.Delta.Text)
		case "message_delta":
			usage["output_tokens"] = ev.Usage["output_tokens"]
			if ev.Delta.StopReason != "max_tokens" {
				t.Fatalf("stop_reason %q at the max_tokens limit", ev.Delta.StopReason)
			}
		}
	}
	want := []string{"message_start", "content_block_start", "ping", "content_block_delta", "content_block_delta", "content_block_delta", "content_block_stop", "message_delta", "message_stop"}
	if !slices.Equal(events, want) || strings.Join(text, "") != "tok0 tok1 tok2 " {
		t.Fatalf("events %v text %q", events, text)
	}
	wantUsage := map[string]int{"input_tokens": 4, "cache_read_input_tokens": 4, "cache_creation_input_tokens": 2, "output_tokens": 3}
	if !maps.Equal(usage, wantUsage) || resp.Header.Get("X-Mock-Usage") != "10,3" {
		t.Fatalf("usage %v, X-Mock-Usage %q; want %v and 10,3", usage, resp.Header.Get("X-Mock-Usage"), wantUsage)
	}
}

func TestMessages_NonStreamAndRefusals(t *testing.T) {
	srv := httptest.NewServer(mockprovider.New(mockprovider.Config{Chunks: 2}))
	defer srv.Close()
	var msg struct {
		Content    []struct{ Text string }
		StopReason string `json:"stop_reason"`
		Usage      map[string]int
	}
	resp := postMessages(t, srv, messagesBody+`}`, true)
	if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil {
		t.Fatal(err)
	}
	if msg.Content[0].Text != "tok0 tok1 " || msg.StopReason != "end_turn" || msg.Usage["input_tokens"] != 10 || msg.Usage["output_tokens"] != 2 {
		t.Fatalf("got %+v", msg)
	}
	for name, tc := range map[string]struct {
		body    string
		headers bool
	}{
		"no api version": {messagesBody + `}`, false},
		"no max_tokens":  {`{"model":"m","messages":[]}`, true},
	} {
		resp := postMessages(t, srv, tc.body, tc.headers)
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), `"type":"invalid_request_error"`) {
			t.Errorf("%s: status %d body %s", name, resp.StatusCode, b)
		}
	}
}
