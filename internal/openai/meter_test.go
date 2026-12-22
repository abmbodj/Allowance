package openai

import (
	"strings"
	"testing"

	"github.com/abmbodj/allowance/internal/budget"
)

// feed passes upstream through the meter in pieces of the given size, as the gateway's copy
// loop does, and returns what the client receives.
func feed(m *Meter, upstream string, size int) string {
	var out strings.Builder
	for len(upstream) > 0 {
		n := min(size, len(upstream))
		out.Write(m.filter([]byte(upstream[:n])))
		upstream = upstream[n:]
	}
	out.Write(m.end())
	return out.String()
}

const (
	roleEvent    = "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}],\"usage\":null}\n\n"
	contentEvent = "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}],\"usage\":null}\n\n"
	finishEvent  = "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":null}\n\n"
	usageEvent   = "data: {\"id\":\"c\",\"choices\":[],\"usage\":{\"prompt_tokens\":120,\"completion_tokens\":30,\"total_tokens\":150," +
		"\"prompt_tokens_details\":{\"cached_tokens\":100},\"completion_tokens_details\":{\"reasoning_tokens\":20}}}\n\n"
	doneEvent = "data: [DONE]\n\n"
)

var wantUsage = budget.Usage{Input: 20, CachedInput: 100, Output: 30}

func TestMeter_Stream(t *testing.T) {
	full := roleEvent + contentEvent + finishEvent + usageEvent + doneEvent
	withoutUsage := roleEvent + contentEvent + finishEvent + doneEvent
	crlf := strings.ReplaceAll(full, "\n\n", "\r\n\r\n")
	for _, tc := range []struct {
		name, request, upstream, client string
		usage                           bool
	}{
		{"usage hidden when not asked", `"stream":true`, full, withoutUsage, true},
		{"usage kept when asked", `"stream":true,"stream_options":{"include_usage":true}`, full, full, true},
		{"CRLF events", `"stream":true`, crlf, strings.ReplaceAll(withoutUsage, "\n\n", "\r\n\r\n"), true},
		{"last event without its blank line", `"stream":true`, full[:len(full)-2], withoutUsage[:len(withoutUsage)-2], true},
		{"truncated before usage", `"stream":true`, roleEvent + contentEvent[:20], roleEvent + contentEvent[:20], false},
		{"comments and partial usage pass through", `"stream":true`, ": ping\n\n" + strings.Replace(usageEvent, `"choices":[]`, `"choices":[{"index":0,"delta":{}}]`, 1),
			": ping\n\n" + strings.Replace(usageEvent, `"choices":[]`, `"choices":[{"index":0,"delta":{}}]`, 1), true},
	} {
		for _, size := range []int{1, 7, 1 << 20} {
			chat := mustParse(t, `{"model":"m","messages":[{"role":"user","content":"x"}],`+tc.request+`}`)
			m := chat.Meter()
			if got := feed(m, tc.upstream, size); got != tc.client {
				t.Fatalf("%s, %d-byte reads: client got\n%q\nwant\n%q", tc.name, size, got, tc.client)
			}
			u, ok := m.Usage()
			if ok != tc.usage || (ok && u != wantUsage) {
				t.Fatalf("%s, %d-byte reads: usage %+v %v, want %+v %v", tc.name, size, u, ok, wantUsage, tc.usage)
			}
		}
	}
}

func TestMeter_NonStream(t *testing.T) {
	chat := mustParse(t, `{"model":"m","messages":[{"role":"user","content":"x"}]}`)
	body := `{"id":"c","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hi"}}],` +
		`"usage":{"prompt_tokens":120,"completion_tokens":30,"prompt_tokens_details":{"cached_tokens":100}}}`
	for _, tc := range []struct {
		name, body string
		usage      bool
	}{
		{"usage parsed", body, true},
		{"no usage", `{"id":"c","choices":[]}`, false},
		{"usage that doesn't add up", strings.Replace(body, `"cached_tokens":100`, `"cached_tokens":121`, 1), false},
		{"usage missing a count", strings.Replace(body, `"completion_tokens":30,`, ``, 1), false},
		{"body past the tee limit", body[:len(body)-1] + `,"pad":"` + strings.Repeat("x", maxMeterBytes) + `"}`, false},
	} {
		m := chat.Meter()
		if got := feed(m, tc.body, 32<<10); got != tc.body {
			t.Fatalf("%s: client body changed", tc.name)
		}
		u, ok := m.Usage()
		if ok != tc.usage || (ok && u != wantUsage) {
			t.Fatalf("%s: usage %+v %v, want %+v %v", tc.name, u, ok, wantUsage, tc.usage)
		}
	}
}

// Models from gpt-5.6 on bill cache writes above the input rate and report them inside
// prompt_tokens.
func TestMeter_CacheWrites(t *testing.T) {
	chat := mustParse(t, `{"model":"m","messages":[{"role":"user","content":"x"}]}`)
	body := func(cached, write string) string {
		return `{"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":30,"prompt_tokens_details":{"cached_tokens":` + cached + `,"cache_write_tokens":` + write + `}}}`
	}
	m := chat.Meter()
	feed(m, body("40", "70"), 32<<10)
	want := budget.Usage{Input: 10, CachedInput: 40, CacheWriteInput: 70, Output: 30}
	if u, ok := m.Usage(); !ok || u != want {
		t.Fatalf("usage %+v %v, want %+v", u, ok, want)
	}
	for _, bad := range []string{body("40", "81"), body("40", "-1")} {
		m := chat.Meter()
		feed(m, bad, 32<<10)
		if u, ok := m.Usage(); ok {
			t.Errorf("%s: usage %+v, want none", bad, u)
		}
	}
}
