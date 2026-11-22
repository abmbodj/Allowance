package mockprovider_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/abmbodj/allowance/internal/mockprovider"
)

// The contents field below is 41 bytes, so the prompt is 11 tokens.
const generateBody = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":3}}`

func postGenerate(t *testing.T, srv *httptest.Server, call string) *http.Response {
	t.Helper()
	return postGenerateBody(t, srv, call, generateBody)
}

func postGenerateBody(t *testing.T, srv *httptest.Server, call, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1beta/models/"+call, strings.NewReader(body))
	req.Header.Set("x-goog-api-key", "k")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

type generateResponse struct {
	Candidates []struct {
		Content      struct{ Parts []struct{ Text string } }
		FinishReason string
	}
	UsageMetadata map[string]int
}

func TestGenerate_StreamsGeminiEventsWithCumulativeUsage(t *testing.T) {
	srv := httptest.NewServer(mockprovider.New(mockprovider.Config{Chunks: 5, CacheRead: 4, Thoughts: 1}))
	defer srv.Close()
	resp := postGenerate(t, srv, "gemini-2.5-flash:streamGenerateContent?alt=sse")
	raw, _ := io.ReadAll(resp.Body)
	events := strings.Split(strings.TrimSuffix(string(raw), "\r\n\r\n"), "\r\n\r\n")
	var text, finish []string
	var last generateResponse
	for _, ev := range events {
		var r generateResponse
		if err := json.Unmarshal([]byte(strings.TrimPrefix(ev, "data: ")), &r); err != nil {
			t.Fatalf("%v: %q", err, ev)
		}
		text = append(text, r.Candidates[0].Content.Parts[0].Text)
		finish = append(finish, r.Candidates[0].FinishReason)
		last = r
	}
	if strings.Join(text, "") != "tok0 tok1 " || strings.Join(finish, ",") != ",MAX_TOKENS" {
		t.Fatalf("text %q finish %q", text, finish)
	}
	want := map[string]int{"promptTokenCount": 11, "cachedContentTokenCount": 4, "candidatesTokenCount": 2, "thoughtsTokenCount": 1, "totalTokenCount": 14}
	for k, v := range want {
		if last.UsageMetadata[k] != v {
			t.Fatalf("usage %v, want %v", last.UsageMetadata, want)
		}
	}
	if h := resp.Header.Get("X-Mock-Usage"); h != "11,3" {
		t.Fatalf("X-Mock-Usage %q, want 11,3", h)
	}
}

// Gemini 2.5 thinks inside maxOutputTokens, so thinking can spend the whole limit and
// leave an empty answer. A thinkingBudget of 0 turns thinking off.
func TestGenerate_ThinkingCountsInsideMaxOutputTokens(t *testing.T) {
	srv := httptest.NewServer(mockprovider.New(mockprovider.Config{Chunks: 5, Thoughts: 7}))
	defer srv.Close()
	for _, tc := range []struct {
		name, config, text   string
		candidates, thoughts int
	}{
		{"thinking spends the limit", `{"maxOutputTokens":3}`, "", 0, 3},
		{"thinking within its budget", `{"maxOutputTokens":3,"thinkingConfig":{"thinkingBudget":1}}`, "tok0 tok1 ", 2, 1},
		{"thinking off", `{"maxOutputTokens":3,"thinkingConfig":{"thinkingBudget":0}}`, "tok0 tok1 tok2 ", 3, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":` + tc.config + `}`
			var r generateResponse
			if err := json.NewDecoder(postGenerateBody(t, srv, "gemini-2.5-flash:generateContent", body).Body).Decode(&r); err != nil {
				t.Fatal(err)
			}
			u := r.UsageMetadata
			if r.Candidates[0].Content.Parts[0].Text != tc.text || r.Candidates[0].FinishReason != "MAX_TOKENS" ||
				u["candidatesTokenCount"] != tc.candidates || u["thoughtsTokenCount"] != tc.thoughts {
				t.Fatalf("got %+v, want text %q with %d candidate and %d thinking tokens", r, tc.text, tc.candidates, tc.thoughts)
			}
		})
	}
}

func TestGenerate_NonStreamAndRefusals(t *testing.T) {
	srv := httptest.NewServer(mockprovider.New(mockprovider.Config{Chunks: 2}))
	defer srv.Close()
	var r generateResponse
	if err := json.NewDecoder(postGenerate(t, srv, "gemini-2.5-flash:generateContent").Body).Decode(&r); err != nil {
		t.Fatal(err)
	}
	if r.Candidates[0].Content.Parts[0].Text != "tok0 tok1 " || r.Candidates[0].FinishReason != "STOP" || r.UsageMetadata["candidatesTokenCount"] != 2 {
		t.Fatalf("got %+v", r)
	}
	if resp := postGenerate(t, srv, "gemini-2.5-flash:streamGenerateContent"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a stream without alt=sse: status %d", resp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1beta/models/m:generateContent", strings.NewReader(generateBody))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no api key: status %d", resp.StatusCode)
	}
}
