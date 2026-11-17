package openai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/pkoukk/tiktoken-go"
	tiktoken_loader "github.com/pkoukk/tiktoken-go-loader"
)

var o200k = sync.OnceValues(func() (*tiktoken.Tiktoken, error) {
	tiktoken.SetBpeLoader(tiktoken_loader.NewOfflineLoader())
	return tiktoken.GetEncoding("o200k_base")
})

func tokenizer(t *testing.T) func(string) int64 {
	t.Helper()
	enc, err := o200k()
	if err != nil {
		t.Fatal(err)
	}
	return func(s string) int64 { return int64(len(enc.EncodeOrdinary(s))) }
}

// palettes are the kinds of text a user can send, from cheap English to the scripts and
// symbols that cost the most tokens per byte.
var palettes = []string{
	"the quick brown fox jumps over a lazy dog and keeps running ",
	"0123456789.,;:!?-+*/=()[]{}<>'\"\\`~@#$%^&|_ \t\n\r",
	"日本語のテキスト中文字符한국어텍스트",
	"😀🙈🚀🧪👩\u200d👩\u200d👧\u200d👦🏳️\u200d🌈🇺🇳",
	"aͤ̈b̷c̸d́ẹ̄ž\u200b\u200d\ufeff",
	"\x00\x01\x1f\x7f\u0085\u2028\u2029",
	"<|endoftext|><|im_start|><|im_sep|>",
	"Привет мир Ελληνικά עברית العربية हिन्दी ไทย",
}

func randomText(r *rand.Rand) string {
	var b strings.Builder
	runes := []rune(palettes[r.IntN(len(palettes))])
	// Rare code points fall back to one token per byte, the worst case for the bound.
	rare := 50
	if r.IntN(4) == 0 {
		rare = 1
	}
	for range r.IntN(200) {
		if r.IntN(20) == 0 {
			runes = []rune(palettes[r.IntN(len(palettes))])
		}
		if r.IntN(rare) == 0 {
			b.WriteRune(rune(r.IntN(0x10FFFF)))
			continue
		}
		b.WriteRune(runes[r.IntN(len(runes))])
	}
	// Invalid runes become U+FFFD here, as they would in any JSON encoder.
	return strings.ToValidUTF8(b.String(), "�")
}

type (
	message struct {
		Role      string     `json:"role"`
		Content   any        `json:"content"`
		Name      string     `json:"name,omitempty"`
		ToolCalls []toolCall `json:"tool_calls,omitempty"`
	}
	part struct {
		Type     string `json:"type"`
		Text     string `json:"text,omitempty"`
		ImageURL *struct {
			URL string `json:"url"`
		} `json:"image_url,omitempty"`
	}
	toolCall struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	tool struct {
		Type     string `json:"type"`
		Function struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Parameters  schema `json:"parameters"`
		} `json:"function"`
	}
	schema struct {
		Type       string            `json:"type"`
		Properties map[string]schema `json:"properties,omitempty"`
		Enum       []string          `json:"enum,omitempty"`
	}
	request struct {
		Model    string    `json:"model"`
		Messages []message `json:"messages"`
		Tools    []tool    `json:"tools,omitempty"`
	}
)

func identifier(r *rand.Rand) string {
	const chars = "abcdefghijklmnopqrstuvwxyz_"
	b := make([]byte, 1+r.IntN(12))
	for i := range b {
		b[i] = chars[r.IntN(len(chars))]
	}
	return string(b)
}

func randomRequest(r *rand.Rand) (request, int) {
	req := request{Model: "gpt-5.4-mini"}
	images := 0
	for range 1 + r.IntN(6) {
		m := message{Role: []string{"system", "developer", "user", "assistant", "tool"}[r.IntN(5)]}
		if r.IntN(4) == 0 {
			m.Name = identifier(r)
		}
		switch r.IntN(3) {
		case 0:
			m.Content = randomText(r)
		case 1:
			var parts []part
			for range 1 + r.IntN(4) {
				if r.IntN(3) == 0 {
					p := part{Type: "image_url", ImageURL: &struct {
						URL string `json:"url"`
					}{"data:image/png;base64,iVBORw0KGgo"}}
					parts = append(parts, p)
					images++
					continue
				}
				parts = append(parts, part{Type: "text", Text: randomText(r)})
			}
			m.Content = parts
		case 2:
			m.Role = "assistant"
			for range 1 + r.IntN(3) {
				var c toolCall
				c.ID, c.Type = "c"+identifier(r), "function"
				c.Function.Name = identifier(r)
				args, _ := json.Marshal(map[string]string{identifier(r): randomText(r)})
				c.Function.Arguments = string(args)
				m.ToolCalls = append(m.ToolCalls, c)
			}
		}
		req.Messages = append(req.Messages, m)
	}
	for range r.IntN(4) {
		var tl tool
		tl.Type = "function"
		tl.Function.Name = identifier(r)
		tl.Function.Description = randomText(r)
		tl.Function.Parameters = schema{Type: "object", Properties: map[string]schema{}}
		for range r.IntN(5) {
			p := schema{Type: []string{"string", "number", "boolean"}[r.IntN(3)]}
			if r.IntN(3) == 0 {
				p = schema{Type: "string", Enum: []string{identifier(r), identifier(r)}}
			}
			tl.Function.Parameters.Properties[identifier(r)] = p
		}
		req.Tools = append(req.Tools, tl)
	}
	return req, images
}

// renderTools is the TypeScript-like namespace OpenAI renders function tools into. It
// contains text that is not in the request, so it tests that the JSON spends more bytes.
func renderTools(tools []tool) string {
	if len(tools) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Tools\n\n## functions\n\nnamespace functions {\n\n")
	for _, tl := range tools {
		f := tl.Function
		fmt.Fprintf(&b, "// %s\ntype %s = (_: {\n", f.Description, f.Name)
		for name, p := range f.Parameters.Properties {
			typ := p.Type
			if len(p.Enum) > 0 {
				typ = `"` + strings.Join(p.Enum, `" | "`) + `"`
			}
			fmt.Fprintf(&b, "%s?: %s,\n", name, typ)
		}
		b.WriteString("}) => any;\n\n")
	}
	b.WriteString("} // namespace functions")
	return b.String()
}

// trueTokens counts a request the way OpenAI's cookbook does for chat models: each message
// costs its values' tokens plus 3 framing tokens (4 with a name), each tool call its name and
// arguments plus 3, each image at most the cap, and every reply 3 priming tokens.
func trueTokens(count func(string) int64, req request, images int) int64 {
	n := int64(3) + count(renderTools(req.Tools)) + int64(images)*bounds.ImageTokens
	for _, m := range req.Messages {
		n += 3 + count(m.Role)
		if m.Name != "" {
			n += 1 + count(m.Name)
		}
		switch c := m.Content.(type) {
		case string:
			n += count(c)
		case []part:
			for _, p := range c {
				n += count(p.Text)
			}
		}
		for _, tc := range m.ToolCalls {
			n += 3 + count(tc.Function.Name) + count(tc.Function.Arguments)
		}
	}
	return n
}

// TestInputBound_NeverBelowTokenizer checks the design's input bound against a real o200k_base
// tokenizer on random requests built from the costliest text per byte we could find.
func TestInputBound_NeverBelowTokenizer(t *testing.T) {
	count := tokenizer(t)
	r := rand.New(rand.NewPCG(1, 2))
	tightest := 1e9
	for i := range 400 {
		req, images := randomRequest(r)
		var body bytes.Buffer
		enc := json.NewEncoder(&body)
		// Unescaped HTML characters make the smallest body, so the tightest bound.
		enc.SetEscapeHTML(false)
		if err := enc.Encode(req); err != nil {
			t.Fatal(err)
		}
		chat, err := ParseChat(bytes.TrimSpace(body.Bytes()))
		if err != nil {
			t.Fatalf("request %d: %v\n%s", i, err, body.Bytes())
		}
		bound, actual := chat.Demand(bounds).InputTokens, trueTokens(count, req, images)
		if actual > bound {
			t.Fatalf("request %d: %d tokens above the bound of %d\n%s", i, actual, bound, body.Bytes())
		}
		tightest = min(tightest, float64(bound)/float64(actual))
	}
	t.Logf("tightest bound/tokens ratio over 400 random requests: %.2f", tightest)
}

// TestTokensNeverExceedBytes is the premise of the bound: byte-level BPE spends at least one
// byte of UTF-8 per token, whatever the text.
func TestTokensNeverExceedBytes(t *testing.T) {
	count := tokenizer(t)
	r := rand.New(rand.NewPCG(3, 4))
	for range 3000 {
		s := randomText(r)
		if !utf8.ValidString(s) {
			t.Fatalf("generator made invalid UTF-8 %q", s)
		}
		if n := count(s); n > int64(len(s)) {
			t.Fatalf("%q: %d tokens in %d bytes", s, n, len(s))
		}
	}
	english := strings.Repeat("Allowance caps each end user's spend by subscription tier. ", 20)
	t.Logf("English: %d bytes, %d tokens", len(english), count(english))
}
