package gateway_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/gateway"
)

// Locy's companion chat sends these request shapes (supabase/functions/companion-chat and
// _shared.ts in the Locy repo). Each one must reach OpenAI intact under the production
// policy, stream back unchanged, and settle against the user's budget.

const locyTools = `[{"type":"function","function":{"name":"search_products","description":"Search the catalog","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}}]`

// A 1x1 PNG, like the base64 data URL Locy builds from a chat photo.
const locyPhoto = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

var locyShapes = []struct {
	name, body string
	stream     bool
	toolCalls  bool
	check      func(t *testing.T, sent map[string]any)
}{
	{
		name:      "chat turn with tools",
		stream:    true,
		toolCalls: true,
		body: `{"model":"gpt-4.1-mini","stream":true,"stream_options":{"include_usage":true},"temperature":0.7,"max_tokens":2048,
			"tool_choice":"auto","tools":` + locyTools + `,
			"messages":[{"role":"system","content":"You are Locy."},{"role":"user","content":"Is this serum safe for sensitive skin?"}]}`,
		check: func(t *testing.T, sent map[string]any) {
			if sent["tool_choice"] != "auto" || len(sent["tools"].([]any)) != 1 || sent["temperature"] != 0.7 {
				t.Errorf("tools, tool_choice or temperature changed: %v", sent)
			}
		},
	},
	{
		name:   "tool follow-up with tool_choice none",
		stream: true,
		body: `{"model":"gpt-4.1-mini","stream":true,"stream_options":{"include_usage":true},"temperature":0.7,"max_tokens":2048,
			"tool_choice":"none","tools":` + locyTools + `,
			"messages":[{"role":"system","content":"You are Locy."},{"role":"user","content":"Is this serum safe?"},
				{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"search_products","arguments":"{\"query\":\"serum\"}"}}]},
				{"role":"tool","tool_call_id":"call_1","content":"[{\"name\":\"Calm Serum\",\"safety_flags\":[]}]"}]}`,
		check: func(t *testing.T, sent map[string]any) {
			msgs := sent["messages"].([]any)
			if sent["tool_choice"] != "none" || len(msgs) != 4 || msgs[3].(map[string]any)["tool_call_id"] != "call_1" {
				t.Errorf("tool follow-up changed: %v", sent)
			}
		},
	},
	{
		name:   "photo turn on the fallback model",
		stream: true,
		body: `{"model":"gpt-4o-mini","stream":true,"stream_options":{"include_usage":true},"temperature":0.7,"max_tokens":2048,
			"messages":[{"role":"user","content":[{"type":"text","text":"What is this product?"},
				{"type":"image_url","image_url":{"url":"` + locyPhoto + `","detail":"auto"}}]}]}`,
		check: func(t *testing.T, sent map[string]any) {
			parts := sent["messages"].([]any)[0].(map[string]any)["content"].([]any)
			img := parts[1].(map[string]any)["image_url"].(map[string]any)
			if img["url"] != locyPhoto || img["detail"] != "auto" {
				t.Errorf("image part changed: %v", img)
			}
		},
	},
	{
		name: "utility call in JSON mode",
		body: `{"model":"gpt-4o-mini","temperature":0.1,"max_tokens":300,"response_format":{"type":"json_object"},
			"messages":[{"role":"system","content":"Return JSON."},{"role":"user","content":"Summarize the chat."}]}`,
		check: func(t *testing.T, sent map[string]any) {
			if f, _ := sent["response_format"].(map[string]any); f["type"] != "json_object" {
				t.Errorf("response_format changed: %v", sent["response_format"])
			}
		},
	},
}

// locyUpstream answers like OpenAI: tool-call deltas or text when streaming, a JSON body
// otherwise, with usage when the request asks for it.
type locyUpstream struct{ bodies chan map[string]any }

const locyUsage = `"usage":{"prompt_tokens":900,"completion_tokens":40,"total_tokens":940,"prompt_tokens_details":{"cached_tokens":0}}`

func (u locyUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req map[string]any
	json.NewDecoder(r.Body).Decode(&req)
	u.bodies <- req
	if req["stream"] != true {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"c","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"{\"summary\":\"ok\"}"},"finish_reason":"stop"}],%s}`, req["model"], locyUsage)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	event := func(s string) { fmt.Fprintf(w, "data: %s\n\n", s) }
	if req["tool_choice"] == "auto" {
		event(`{"id":"c","choices":[{"index":0,"delta":{"role":"assistant","content":null,"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"search_products","arguments":""}}]}}],"usage":null}`)
		event(`{"id":"c","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"query\":\"serum\"}"}}]}}],"usage":null}`)
		event(`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":null}`)
	} else {
		event(`{"id":"c","choices":[{"index":0,"delta":{"role":"assistant","content":"Looks safe."}}],"usage":null}`)
		event(`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":null}`)
	}
	if opts, _ := req["stream_options"].(map[string]any); opts["include_usage"] == true {
		event(`{"id":"c","choices":[],` + locyUsage + `}`)
	}
	event("[DONE]")
}

// locyLuna is the same request as Locy sends it to the gpt-6 generation, which rejects
// max_tokens and rejects tools unless reasoning is off.
var locyLuna = strings.NewReplacer("gpt-4.1-mini", "gpt-6-luna", "gpt-4o-mini", "gpt-5.6-luna",
	`"max_tokens":`, `"reasoning_effort":"none","max_completion_tokens":`)

func TestLocyRequestShapes(t *testing.T) {
	shapes := locyShapes
	for _, shape := range locyShapes {
		old := shape.check
		shape.name += ", gpt-6 generation"
		shape.body = locyLuna.Replace(shape.body)
		shape.check = func(t *testing.T, sent map[string]any) {
			if model, _ := sent["model"].(string); sent["reasoning_effort"] != "none" || sent["max_tokens"] != nil || !strings.HasSuffix(model, "-luna") {
				t.Errorf("model, reasoning_effort or max_tokens wrong: %v", sent)
			}
			old(t, sent)
		}
		shapes = append(shapes, shape)
	}
	data, err := os.ReadFile("../../deploy/prod/policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := budget.ParsePolicy(data)
	if err != nil {
		t.Fatal(err)
	}
	rdb := newRedis(t, redisURL(t))
	up := locyUpstream{bodies: make(chan map[string]any, 1)}
	cfg := config(serve(t, up).URL)
	cfg.Policy = policy
	cfg.Budget = budget.New(budget.Config{Redis: rdb, Policy: policy})
	gw := serve(t, gateway.New(cfg))

	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			user := map[string]string{"Authorization": "Bearer locy-app-secret", "X-End-User-ID": fmt.Sprintf("locy%d", time.Now().UnixNano())}
			resp := post(t, context.Background(), gw, shape.body, user)
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				b, _ := io.ReadAll(resp.Body)
				t.Fatalf("status %d: %s", resp.StatusCode, b)
			}
			sent := <-up.bodies
			if max, _ := sent["max_completion_tokens"].(float64); max < 1 || max > 2048 {
				t.Errorf("max_completion_tokens = %v, want 1..2048", sent["max_completion_tokens"])
			}
			shape.check(t, sent)

			if shape.stream {
				var args strings.Builder
				var finish string
				sc := bufio.NewScanner(resp.Body)
				for sc.Scan() {
					line, ok := strings.CutPrefix(sc.Text(), "data: ")
					if !ok || line == "[DONE]" {
						continue
					}
					var ev struct {
						Choices []struct {
							Delta struct {
								ToolCalls []struct {
									Function struct{ Arguments string } `json:"function"`
								} `json:"tool_calls"`
							} `json:"delta"`
							FinishReason string `json:"finish_reason"`
						} `json:"choices"`
					}
					if err := json.Unmarshal([]byte(line), &ev); err != nil {
						t.Fatalf("bad event %q: %v", line, err)
					}
					for _, c := range ev.Choices {
						for _, tc := range c.Delta.ToolCalls {
							args.WriteString(tc.Function.Arguments)
						}
						if c.FinishReason != "" {
							finish = c.FinishReason
						}
					}
				}
				if shape.toolCalls && (args.String() != `{"query":"serum"}` || finish != "tool_calls") {
					t.Errorf("tool call reached the client as %q, finish %q", args.String(), finish)
				}
			} else {
				var body struct {
					Choices []struct{ Message struct{ Content string } } `json:"choices"`
				}
				if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || len(body.Choices) != 1 || body.Choices[0].Message.Content != `{"summary":"ok"}` {
					t.Errorf("JSON body changed: %+v, %v", body, err)
				}
			}

			deadline := time.Now().Add(5 * time.Second)
			for {
				if n, ok := dayCounter(t, rdb, "locy", user); ok && n > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the request never settled against the locy budget")
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}
