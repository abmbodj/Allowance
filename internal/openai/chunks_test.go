package openai

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/mockprovider"
)

// pipe passes upstream through d in pieces of size and returns what the client gets.
func pipe(t *testing.T, d Decoder, upstream string, size int) (string, error) {
	t.Helper()
	var out strings.Builder
	for len(upstream) > 0 {
		n := min(size, len(upstream))
		p, err := d.Filter([]byte(upstream[:n]))
		if err != nil {
			return out.String(), err
		}
		out.Write(p)
		upstream = upstream[n:]
	}
	p, err := d.End()
	out.Write(p)
	return out.String(), err
}

func mockBody(t *testing.T, srv *httptest.Server, body string) string {
	t.Helper()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// completion is a chat.completion without the fields that differ per response.
func completion(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	delete(m, "id")
	delete(m, "created")
	return m
}

func TestAggregate_RebuildsTheCompletionAStreamCarries(t *testing.T) {
	srv := httptest.NewServer(mockprovider.New(mockprovider.Config{Chunks: 5}))
	defer srv.Close()
	const req = `{"model":"m","messages":[{"role":"user","content":"hello there"}],"max_completion_tokens":%d%s}`
	for _, limit := range []string{"9", "3"} {
		want := completion(t, mockBody(t, srv, strings.Replace(req, "%d%s", limit, 1)))
		stream := strings.Replace(req, "%d%s", limit+`,"stream":true,"stream_options":{"include_usage":true}`, 1)
		upstream := mockBody(t, srv, stream)
		for _, size := range []int{1, 7, len(upstream)} {
			got, err := pipe(t, Aggregate(mustParse(t, stream).Meter()), upstream, size)
			if err != nil {
				t.Fatal(err)
			}
			g := completion(t, got)
			// The mock's non-stream usage leaves out the zero cached_tokens.
			if d := g["usage"].(map[string]any)["prompt_tokens_details"]; !reflect.DeepEqual(d, map[string]any{"cached_tokens": 0.0}) {
				t.Fatalf("prompt_tokens_details %v", d)
			}
			delete(g["usage"].(map[string]any), "prompt_tokens_details")
			if !reflect.DeepEqual(g, want) {
				t.Fatalf("limit %s, pieces of %d:\ngot  %v\nwant %v", limit, size, g, want)
			}
		}
	}
}

type failing struct{ Decoder }

func (failing) Filter([]byte) ([]byte, error) { return nil, errors.New("broken") }

func TestAggregate_ABrokenStreamIsAnError(t *testing.T) {
	cw := NewChunkWriter("c", "m", false)
	unfinished := string(cw.Role()) + string(cw.Text("half"))
	if out, err := pipe(t, Aggregate(stub{out: unfinished}), "x", 1); err == nil {
		t.Fatalf("a stream without a finish_reason aggregated to %s", out)
	}
	if out, err := pipe(t, Aggregate(failing{stub{}}), "x", 1); err == nil || out != "" {
		t.Fatalf("an inner decoder's error gave %q, %v", out, err)
	}
}

// stub emits out at End and reports usage.
type stub struct {
	out   string
	usage *budget.Usage
}

func (stub) Filter([]byte) ([]byte, error) { return nil, nil }
func (s stub) End() ([]byte, error)        { return []byte(s.out), nil }
func (s stub) Usage() (budget.Usage, bool) {
	if s.usage == nil {
		return budget.Usage{}, false
	}
	return *s.usage, true
}

func TestChunkWriter_StreamsWhatAnOpenAIClientReads(t *testing.T) {
	u := budget.Usage{Input: 7, CachedInput: 5, Output: 2}
	for _, include := range []bool{true, false} {
		cw := NewChunkWriter("msg_1", "claude-haiku-4-5", include)
		stream := string(cw.Role()) + string(cw.Text("a<b")) + string(cw.Text(" é")) + string(cw.Finish("length")) + string(cw.Done(u, true))
		if !strings.HasSuffix(stream, "data: [DONE]\n\n") {
			t.Fatalf("stream does not end with [DONE]: %s", stream)
		}
		// The gateway's own meter, as a client's SDK, finds the usage only when asked for.
		chat := mustParse(t, `{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{"include_usage":true}}`)
		m := chat.Meter()
		pipe(t, m, stream, 3)
		if got, ok := m.Usage(); ok != include || (include && got != u) {
			t.Fatalf("include_usage %v: meter saw usage %+v %v", include, got, ok)
		}
		got, err := pipe(t, Aggregate(stub{out: stream, usage: &u}), "x", 1)
		if err != nil {
			t.Fatal(err)
		}
		want := `{"object":"chat.completion","model":"claude-haiku-4-5","choices":[{"index":0,"message":{"role":"assistant","content":"a<b é","refusal":null},"logprobs":null,"finish_reason":"length"}],` +
			`"usage":{"prompt_tokens":12,"completion_tokens":2,"total_tokens":14,"prompt_tokens_details":{"cached_tokens":5}}}`
		if g, w := completion(t, got), completion(t, want); !reflect.DeepEqual(g, w) {
			t.Fatalf("aggregated\n%v\nwant\n%v", g, w)
		}
	}
}

// OpenAI's prompt_tokens counts every input token, so cache writes are in it too.
func TestChunkWriter_PromptTokensIncludeCacheWrites(t *testing.T) {
	out := string(NewChunkWriter("c", "m", true).Done(budget.Usage{Input: 3, CachedInput: 4, CacheWriteInput: 5, Output: 6}, true))
	if !strings.Contains(out, `"usage":{"prompt_tokens":12,"completion_tokens":6,"total_tokens":18,"prompt_tokens_details":{"cached_tokens":4}}`) {
		t.Fatalf("usage chunk %s", out)
	}
	if out := string(NewChunkWriter("c", "m", true).Done(budget.Usage{}, false)); out != "data: [DONE]\n\n" {
		t.Fatalf("unknown usage wrote %q, want only [DONE]", out)
	}
}
