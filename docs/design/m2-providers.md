# M2: provider adapters, retries, circuit breaker and fallback

## Synthesis

Two runners (Opus and Sonnet) designed M2 independently. Fable could not run (out of credits). No cross-judge ran, because every available judge is the parent's vendor. This file is the Opus candidate. Both candidates agreed on the OpenAI wire format as the neutral format, eligibility checks before any upstream call, a per-process breaker per provider, a mock with fault modes, and one ledger row per hold.

The Opus candidate is the base because it allows at most one possibly-billed attempt per request: the loop moves on only from attempts proven unbilled, and a written-but-unanswered attempt ends the request charged its reservation. The Sonnet candidate instead billed an ambiguous attempt as an extra line and clamped the total, which adds a second charge path to the budget code. The Opus candidate also leaves `reserve.lua` and `settle.lua` unchanged and proves the done criterion at PR 4.

Grafts from the Sonnet candidate:

- **Anthropic cache writes.** Anthropic bills `cache_creation_input_tokens` above the base input price. An Anthropic model's policy entry gets a `cache_write_input` price, `budget.Usage` gains `CacheWriteInput`, and the reservation prices the input bound at the largest of `input`, `cached_input` and `cache_write_input`, so no split of input between fresh, cached and cache-write tokens can overrun the hold. `cache_write_input` defaults to `input`.
- **Proof assertions.** The kill-primary test asserts `charged_nanos <= reserved_nanos` on every ledger row and that the ledger's charged sum per user equals the Redis day counter, besides the success ratio.

Open product question, defaulted: an attempt that was written and got no headers is charged its reservation (`upstream_no_response`). That keeps the budget safe if the provider billed it. One run against real keys and an invoice can show whether `Nothing` is safe instead.

## Original candidate summary


The design in one paragraph. A client still sends `model: "gpt-5.4-mini"`. The policy maps that name to a **route**: an ordered list of priced models, each tagged with the provider endpoint that serves it. Before admission the gateway asks each target's adapter whether it can serve this exact request without dropping semantics and drops the ones that can't. A single hold reserves the **most expensive eligible target's** worst case. The attempt loop then tries targets in order, skipping open breakers. It retries or falls back **only past attempts proven unbilled**: no connection, or an error status. The first attempt to return 2xx headers **commits**: no retry or fallback after that point, for streams or non-streams. So every request has at most one attempt that may have been billed, and settle prices that one at its own model's price. Anthropic and Gemini are always called in **streaming** mode. One translator per provider turns their SSE into OpenAI chunk events, and one provider-neutral aggregator rebuilds `chat.completion` JSON for non-stream clients.

---

## 1. Usage

### Operator's README (new section)

```sh
# Provider endpoints. A provider the policy names must be configured, or startup fails.
OPENAI_BASE_URL=https://api.openai.com          OPENAI_API_KEY=sk-...
ANTHROPIC_BASE_URL=https://api.anthropic.com    ANTHROPIC_API_KEY=sk-ant-...
GEMINI_BASE_URL=https://generativelanguage.googleapis.com  GEMINI_API_KEY=...
```

```yaml
# policy.yaml. The only config for prices, routes and tiers.
models:                       # every priced upstream model, keyed by the provider's model id
  gpt-5.4-mini:
    provider: openai          # NEW. An endpoint name. Omitted means openai, so M3/M4 policies parse unchanged.
    input: "0.75"
    cached_input: "0.075"
    output: "4.50"
    image_token_cap: 10000
    segment_overhead_tokens: 4
    base_overhead_tokens: 3
  claude-haiku-4-5:
    provider: anthropic
    input: "1.00"
    cached_input: "0.10"
    output: "5.00"
    image_token_cap: 1600
    segment_overhead_tokens: 8
    base_overhead_tokens: 16
  gemini-2.5-flash:
    provider: gemini
    input: "0.30"
    cached_input: "0.03"
    output: "2.50"
    image_token_cap: 1290
    segment_overhead_tokens: 6
    base_overhead_tokens: 8

routes:                       # NEW. What clients send as `model`, mapped to targets in fallback order.
  gpt-5.4-mini: [gpt-5.4-mini, claude-haiku-4-5, gemini-2.5-flash]
  # A priced model with no route entry is an implicit one-target route of itself.

apps:
  riven:
    default_tier: free
    tiers:
      free:
        rate: {requests: 120, per: 1m, burst: 20}
        daily_cap: "0.002"
        monthly_cap: "1"
        completion_tokens: {default: 64, max: 64}
        models: [gpt-5.4-mini]   # names clients may send: routes or priced models
```

Rules the parser enforces (fail at startup, never at request time):

- A route has 1 to 4 targets. Each must be a priced model. No duplicates.
- A route name may equal a priced model's name, and the route then replaces that model's implicit route. That is how Riven keeps sending `gpt-5.4-mini` and gains fallback with no client change.
- Every model a tier allows is checked as before (`completion_tokens.max * output price <= caps`), for **every target** of the route.
- `main` checks `policy.Providers()` against the configured endpoints. A missing key is a startup error.

What a client sees:

- The same OpenAI chat completions API. `model` in the response body is the model that actually served the request, for example `claude-haiku-4-5`. Two response headers say who served it: `X-Allowance-Provider: anthropic` and `X-Allowance-Model: claude-haiku-4-5`.
- The gateway returns a 400 `unsupported_parameter` before any upstream call only when **no** target in the route can serve the request. If some targets can't, they are left out of that request's fallback list and never tried.
- New errors: 503 `providers_unavailable` with `Retry-After` when every eligible target's breaker is open. 504 `upstream_no_response` when a provider took the request and never answered. That request is charged its reservation, because the provider may have billed it.

### Call site 1: `gateway.chatCompletions` (budgeted path)

```go
chat, err := openai.ParseChat(body)                       // unchanged
if err != nil { writeParseError(w, err); return }
route := g.policy.Route(chat.Model)                        // nil for an unknown name; Admit refuses it below
plan, err := g.plan(chat, route)                           // Prepare on each target; drops the ineligible
if err != nil { writeParseError(w, err); return }          // every target refused: the first target's *openai.Error
hold, err := g.budget.Admit(ctx, acct, plan.demand(chat, g.policy))
if err != nil { /* refusal, unchanged */ }
g.pending.add()

res := g.serve(w, r, plan, hold.MaxOutputTokens(), &t)     // the attempt loop, section 4
charge, label := settlement(res)                           // Actual(res.target.Model, usage) | Nothing | Reserved
f := requestFacts{..., route: chat.Model, target: res.target, attempts: res.attempts, served: res.index, ...}
go func() { defer g.pending.done(); g.finish(hold, charge, f) }()
if res.out == outcomeUpstreamTruncated && res.committedToClient { panic(http.ErrAbortHandler) }
```

### Call site 2: the kill-primary test (`internal/gateway/fallback_test.go`)

```go
primary := httptest.NewServer(mockprovider.New(mockprovider.Config{Chunks: 8, ChunkDelay: 5 * time.Millisecond}))
backupA := httptest.NewServer(mockprovider.New(cfg))       // serves /v1/messages (Anthropic wire)
backupG := httptest.NewServer(mockprovider.New(cfg))       // serves /v1beta/models/{m}:streamGenerateContent
gw := newTestGateway(t, gateway.Config{
    Providers: map[string]provider.Endpoint{
        "openai":    {Kind: provider.OpenAI, BaseURL: primary.URL, Key: "k"},
        "anthropic": {Kind: provider.Anthropic, BaseURL: backupA.URL, Key: "k"},
        "gemini":    {Kind: provider.Gemini, BaseURL: backupG.URL, Key: "k"},
    },
    Policy: policyWithRoute(t, "gpt-5.4-mini", "gpt-5.4-mini", "claude-haiku-4-5", "gemini-2.5-flash"),
    ...
})
results := runLoad(t, gw, 32 /*workers*/, 3*time.Second, func(elapsed time.Duration) {
    if elapsed > time.Second { killOnce(primary) }         // CloseClientConnections, then Close
})
// Every request that started 50ms or more after the kill succeeded, through anthropic. The grace
// covers a pooled connection the kill has not yet reset.
// Requests in flight at the kill either succeeded, ended committed-and-truncated, or got 504
// upstream_no_response (both charged Reserved).
// OpenAI attempts after the kill <= breaker threshold + probes.
// sum(ledger.charged_nanos) == Redis day counter; no row settled "overran"; served rows priced at their model.
t.Logf("success ratio during outage: %.2f%%", results.okRatio()*100)  // the resume number
```

### Call site 3: an operator watching an outage

```promql
sum by (provider) (rate(allowance_requests_total{code="2xx"}[1m]))            # traffic moving to anthropic
sum(rate(allowance_requests_total{code="2xx"}[5m])) / sum(rate(allowance_requests_total[5m]))
allowance_breaker_state{provider="openai"}                                    # 0 closed, 1 half-open, 2 open
sum by (provider, result) (rate(allowance_attempts_total[1m]))
```

---

## 2. Types and signatures

### `internal/budget` (changed)

```go
// Target is one priced model and the provider endpoint that serves it.
type Target struct {
	Provider string // endpoint name, e.g. "openai"
	Model    string // the provider's model id, a key of policy models
}

// Route returns the targets for what a client sent as model, in fallback order, or nil
// when the policy knows no such name. A priced model with no route is a route of itself.
func (p *Policy) Route(name string) []Target { panic("not implemented") }

// Providers lists every endpoint name the policy's models use, for main's startup check.
func (p *Policy) Providers() []string { panic("not implemented") }

// Demand is the worst case of one request across the targets it may be served by.
type Demand struct {
	// Route is the name the tier allowlist checks: what the client sent.
	Route string
	// Targets are the eligible targets, each with its own input bound (bounds differ per model).
	// Admit reserves the largest of their worst cases. Empty refuses as ModelNotInTier.
	Targets         []TargetDemand
	MaxOutputTokens *int64
	N               int64
}

type TargetDemand struct {
	Model       string
	InputTokens int64
}

// Hold gains the prices of the targets it reserved for, replacing the single price.
type Hold struct {
	// ... existing fields, minus price
	prices map[string]price // model -> price, only the Demand's targets
}

// Actual charges usage at the price of the model that served it. Settle keeps the
// reservation, and logs an error, when model is not one the hold reserved for.
func Actual(model string, u Usage) Charge { panic("not implemented") }
```

`quote` changes in one place: `amount = max over d.Targets of reservation(price(t), t.InputTokens, maxOut, n)`, and the tier check becomes `slices.Contains(t.models, d.Route)`. `reserve.lua` and `settle.lua` do not change. The Lua scripts never knew about models, so the invariant `value <= cap` and replay idempotency carry over untouched.

Invariant (in a doc comment on `quote`, and covered by the differential test): for every target `t` in a hold, `cost_t(any usage the provider can bill under maxOut) <= reserved`. So `Overran` stays a bug signal, not a fallback cost.

### `internal/openai` (changed)

```go
// InputTokens is the byte bound on input tokens under one model's bounds. Demand calls it.
func (c *Chat) InputTokens(b budget.InputBounds) int64 { panic("not implemented") }

// Demand fills in Route (the client's model), MaxOutputTokens and N, which only the Chat
// knows. plan.demand passes one TargetDemand per eligible target.
func (c *Chat) Demand(targets []budget.TargetDemand) budget.Demand { panic("not implemented") }

// Fields lists the top-level keys present and not null, for adapters' allowlists.
func (c *Chat) Fields() []string { panic("not implemented") }

// Prompt is the request's meaning in typed form, for adapters that re-encode it.
// ParseChat already validated shapes. Prompt only decodes.
type Prompt struct {
	Messages    []Message
	Temperature *float64
	TopP        *float64
	Stop        []string // "stop" as a string or an array
	JSON        bool     // response_format {"type":"json_object"}
	Schema      json.RawMessage // response_format json_schema.schema, nil if absent
}

type Message struct {
	Role  string // system | developer | user | assistant
	Parts []Part // a string content becomes one text part
}

type Part struct {
	Text  string // set for text parts
	Image *Image // set for image_url parts
}

type Image struct {
	// MediaType and Data are set for data: URLs; URL for http(s) ones.
	MediaType string
	Data      []byte
	URL       string
}

func (c *Chat) Prompt() (Prompt, error) { panic("not implemented") }

// Meter keeps its M3 behavior and gains the error return Decoder needs. It never fails.
func (m *Meter) Filter(p []byte) ([]byte, error) { panic("not implemented") }
func (m *Meter) End() ([]byte, error)           { panic("not implemented") }

// ChunkWriter encodes OpenAI chat.completion.chunk SSE events. Every translating decoder
// writes through it, so the client-facing stream format lives in one place.
type ChunkWriter struct {
	id, model    string
	created      int64
	includeUsage bool
}

func NewChunkWriter(id, model string, includeUsage bool) *ChunkWriter { panic("not implemented") }
func (w *ChunkWriter) Role() []byte                                 { panic("not implemented") }
func (w *ChunkWriter) Text(s string) []byte                         { panic("not implemented") }
func (w *ChunkWriter) Finish(reason string) []byte                  { panic("not implemented") }
// Done writes the usage chunk (only when the client asked) and "data: [DONE]".
func (w *ChunkWriter) Done(u budget.Usage, ok bool) []byte { panic("not implemented") }

// Aggregate wraps a decoder that emits OpenAI chunk events and returns one that holds
// everything back and emits a single chat.completion JSON object at End. It is how a
// non-stream client is served by a provider the gateway always calls in streaming mode.
// It handles text content, finish_reason and usage only: the adapters that use it
// refuse tools, n > 1 and logprobs in Prepare.
func Aggregate(d Decoder) Decoder { panic("not implemented") }
```

`Decoder` is defined in `openai` (it describes OpenAI-format output) and re-exported nowhere:

```go
// Decoder turns a committed 2xx upstream body into the bytes the client gets, in OpenAI
// wire format, and finds the usage on the way. The caller passes every upstream byte
// through Filter, even after the client left, then calls End once at EOF.
// An error means the upstream body broke its protocol (e.g. an Anthropic "error" event):
// the response is truncated.
type Decoder interface {
	Filter(p []byte) ([]byte, error)
	End() ([]byte, error)
	Usage() (budget.Usage, bool)
}
```

### `internal/provider` (new, one file per provider)

```go
// Package provider calls one LLM provider endpoint for an OpenAI chat request: it decides
// whether the provider can serve the request as asked, builds the upstream HTTP request,
// and decodes the response back into OpenAI wire format. No SDKs: net/http and encoding/json.
package provider

type Kind string

const (
	OpenAI    Kind = "openai"
	Anthropic Kind = "anthropic"
	Gemini    Kind = "gemini"
)

// Endpoint is one configured provider account. Several endpoints may share a Kind,
// for example a second OpenAI-compatible account. Tests use that to run two OpenAI mocks.
type Endpoint struct {
	Kind    Kind
	BaseURL string // origin, validated by main
	Key     string
}

// Adapter serves requests on one endpoint.
type Adapter interface {
	// Prepare decides whether model on this endpoint can serve chat without dropping any
	// of its semantics, and fixes the translation. A *openai.Error says why not. Prepare
	// does no I/O, so the gateway calls it on every target before admission.
	Prepare(chat *openai.Chat, model string) (Call, error)
}

// Call is one request translated for one target. It builds any number of attempts.
type Call interface {
	// NewRequest builds a fresh upstream request carrying the hold's output limit. Each
	// attempt gets its own request, so a retry never reuses a consumed body.
	NewRequest(ctx context.Context, maxOut int64) (*http.Request, error)
	// NewDecoder decodes one committed 2xx response.
	NewDecoder() openai.Decoder
	// Header is what the gateway sends the client on commit. For OpenAI it is the
	// upstream's own headers; for the others it is the gateway's own. The gateway then drops hop-by-hop and account headers from either.
	Header(upstream http.Header) http.Header
	// ErrorBody turns a final non-2xx upstream body into an OpenAI-shaped error body.
	ErrorBody(status int, body []byte) []byte
}

func New(e Endpoint) Adapter { panic("not implemented") }

// Passthrough is the Call for budgets-off mode: the raw body to OpenAI, unparsed, unmetered.
func Passthrough(e Endpoint, body []byte) Call { panic("not implemented") }
```

Per-provider files, each with a field allowlist checked in `Prepare` (any other present field makes the target ineligible, with `openai.unsupported(param, "<provider> can't serve it")`):

| | OpenAI (`openai.go`) | Anthropic (`anthropic.go`) | Gemini (`gemini.go`) |
|---|---|---|---|
| Request | `chat.Rewrite(maxOut)`, as today | `POST /v1/messages`, `x-api-key`, `anthropic-version: 2023-06-01`, always `stream: true` | `POST /v1beta/models/{m}:streamGenerateContent?alt=sse`, `x-goog-api-key` |
| Allowed fields | everything ParseChat admits | model, messages, stream, stream_options, max_tokens, max_completion_tokens, temperature (<= 1), top_p, stop (<= 4), n (= 1), user (dropped: metadata only) | model, messages, stream, stream_options, max_tokens, max_completion_tokens, temperature, top_p, stop (<= 5), n (= 1), seed, presence_penalty, frequency_penalty, response_format json_object, user (dropped) |
| system / developer | n/a | joined into `system`; only before the first user/assistant message, else ineligible | `systemInstruction`; same rule |
| images | n/a | data: URL -> base64 source; http(s) -> url source | data: URL -> `inlineData`; http(s) URL -> ineligible |
| max tokens | `max_completion_tokens` | `max_tokens` (required by the API, always set) | `generationConfig.maxOutputTokens` |
| Ineligible always | – | tools, tool_choice, tool/function messages, logprobs, response_format, seed, penalties, n > 1 | tools, tool_choice, tool messages, logprobs, json_schema, n > 1 |
| Response decoder | `chat.Meter()` | SSE `message_start`/`content_block_delta`/`message_delta`/`message_stop`/`error` -> ChunkWriter | SSE `data: GenerateContentResponse` -> ChunkWriter |
| Usage | as M3 | `input_tokens` -> Input, `cache_read_input_tokens` -> CachedInput, `output_tokens` -> Output. Nonzero `cache_creation_input_tokens` counts as no report (Reserved), because the gateway never sends `cache_control`, so this should never happen | last `usageMetadata`: Input = prompt - cached, CachedInput = cachedContentTokenCount, Output = candidates + thoughts |
| finish_reason | as is | end_turn, stop_sequence -> stop; max_tokens -> length; refusal -> content_filter | STOP -> stop; MAX_TOKENS -> length; SAFETY, RECITATION, BLOCKLIST, PROHIBITED_CONTENT, SPII -> content_filter |
| Non-stream client | upstream non-stream | `openai.Aggregate(decoder)` | `openai.Aggregate(decoder)` |

### `internal/breaker` (new, about 120 lines)

```go
// Package breaker is a per-process circuit breaker for one provider endpoint.
// Several gateway copies each keep their own; see rationale.
package breaker

type State int

const (
	Closed State = iota
	HalfOpen
	Open
)

type Config struct {
	Failures    int           // consecutive failures that open it. Default 5.
	Cooldown    time.Duration // first open period. Default 10s.
	MaxCooldown time.Duration // cap for doubling after a failed probe. Default 60s.
	Now         func() time.Time
}

type Breaker struct {
	mu       sync.Mutex
	cfg      Config
	state    State
	gen      uint64    // bumped on every state change; stale tickets are ignored
	failures int       // consecutive, in Closed
	until    time.Time // Open until; also set by Block
	cooldown time.Duration
	probing  bool      // a half-open probe is out
}

func New(cfg Config) *Breaker { panic("not implemented") }

type Result int

const (
	Success Result = iota // served: 2xx headers for a probe, the relayed body otherwise
	Failure               // connect error, 5xx, auth error, no response, truncation after commit
	Neutral               // the provider answered sanely: a client 4xx, or a 429
)

// Ticket is permission for one attempt. Report it exactly once; later Reports do nothing.
type Ticket struct {
	b    *Breaker
	gen  uint64
	probe bool
	done *atomic.Bool
}

// Allow returns a ticket, or false while Open (until has not passed) or while a half-open
// probe is already out. The first Allow after until passes moves to HalfOpen and returns
// the probe ticket.
func (b *Breaker) Allow() (Ticket, bool) { panic("not implemented") }

// Report applies r if the ticket's generation is current. A probe's Success closes the
// breaker and resets cooldown; its Failure reopens it with cooldown doubled up to
// MaxCooldown; its Neutral closes it. In Closed, Failure counts and Success resets.
func (t Ticket) Report(r Result) { panic("not implemented") }

// Block keeps the breaker from allowing attempts until at least until, without counting
// a failure. A 429's Retry-After uses it. It does not change State's reported value
// unless the breaker was already Open.
func (b *Breaker) Block(until time.Time) { panic("not implemented") }

// Failure counts a failure outside any ticket: a committed stream that broke mid-body.
// It only counts in Closed; it never reopens a breaker from HalfOpen.
func (b *Breaker) Failure() { panic("not implemented") }

// Probe is true for the half-open probe. The gateway reports a probe at headers, so the
// single flight is not held for a whole stream, and every other ticket when its
// response ends: Success for a full or client-abandoned body, Failure for a truncation.
func (t Ticket) Probe() bool { panic("not implemented") }

// Ready is true when Allow would grant a ticket now, without taking one. The loop uses it
// to decide whether a fallback is really available.
func (b *Breaker) Ready() bool { panic("not implemented") }

// State and Until are for metrics and the 503's Retry-After.
func (b *Breaker) State() State        { panic("not implemented") }
func (b *Breaker) Until() time.Time    { panic("not implemented") }
```

### `internal/gateway` (changed)

```go
type Config struct {
	// Providers maps an endpoint name, as the policy's models name it, to its account.
	// Replaces UpstreamBaseURL and UpstreamKey. Budgets-off mode uses "openai".
	Providers map[string]provider.Endpoint
	// Resilience tunes the attempt loop. The zero value is the defaults in section 4.
	Resilience Resilience
	// ... AppKeys, BodyReadTimeout, Budget, Policy, Metrics, Ledger unchanged
}

type Resilience struct {
	StreamHeaderTimeout time.Duration // request written -> 2xx headers, streams and translated providers. Default 30s.
	HeaderTimeout       time.Duration // the same for OpenAI non-stream. Default 10m, as M3 and the OpenAI SDK.
	IdleTimeout         time.Duration // one upstream body read after commit. Default 2m: reasoning streams can be silent.
	RetryWindow         time.Duration // no new attempt starts after this since the first. Default 20s.
	MaxAttempts         int           // across all targets. Default 4.
	TriesPerTarget      int           // Default 2.
	Breaker             breaker.Config
}

// planned is one eligible target with its prepared call.
type planned struct {
	target budget.Target
	call   provider.Call
}

type plan []planned

// plan prepares chat on every target of route, keeping the eligible in order. It fails
// only when none is, returning the first target's reason.
func (g *Gateway) plan(chat *openai.Chat, route []budget.Target) (plan, error) { panic("not implemented") }

func (p plan) demand(chat *openai.Chat, pol *budget.Policy) budget.Demand { panic("not implemented") }

// served is how the attempt loop ended. Exactly one attempt can be billable: the
// committed one, or the no_response one that ended the loop.
type served struct {
	target   budget.Target // the committed target, else the last one attempted, else plan[0]
	index    int           // target's position in the route; > 0 is a fallback
	attempts int           // attempts started, 0 when every breaker was open
	status   int           // status sent to the client, 0 if none
	out      outcome
	decoder  openai.Decoder // non-nil only when committed with 2xx
	err      error
	// committedToClient is true once any response byte reached the client, which only
	// streams do before End. A truncated non-stream answer can still get a clean 502.
	// It lands with the first translated adapter (PR 7); OpenAI relays bytes as they come.
	committedToClient bool
}

// serve runs the attempt loop and, on commit, relays the response. Section 4.
func (g *Gateway) serve(w http.ResponseWriter, r *http.Request, p plan, maxOut int64, t *requestTimes) served {
	panic("not implemented")
}

// attemptResult classifies one attempt before commit.
type class int

const (
	committed   class = iota // 2xx headers: stop, relay
	final                    // client 4xx: relay the error, charge nothing
	retry                    // proven unbilled: connect error, 5xx, 529, 401/403
	shed                     // 429: proven unbilled, block the endpoint if throttled, go to the next target
	noResponse               // request written, no headers in time or connection lost: maybe billed, stop
)

// classify is pure. The table test pins that noResponse never leads to another attempt
// and that only retry and shed do.
func classify(wrote bool, resp *http.Response, err error) class { panic("not implemented") }

// retryAfter parses Retry-After as seconds or an HTTP date, capped at 60s. 0 if absent.
func retryAfter(h http.Header, now time.Time) time.Duration { panic("not implemented") }

// backoff is full jitter: rand in [0, min(1s, 100ms * 2^try)).
func backoff(try int) time.Duration { panic("not implemented") }

// settlement extends M3's table with the served model.
func settlement(s served) (budget.Charge, string) { panic("not implemented") }
```

New outcome: `outcomeUpstreamNoResponse = "upstream_no_response"`. The request reached a provider that never answered or dropped the connection before headers. It is charged Reserved.

Settlement table (one switch in `settlement`):

| How the loop ended | Charge |
|---|---|
| Usage seen on the committed decoder | `Actual(served.target.Model, u)` |
| No attempt reached a provider (`upstream_unavailable`, every breaker open), or the final status is non-2xx (client 4xx, or exhausted 5xx/429) | `Nothing` |
| `upstream_no_response`, `upstream_truncated`, 2xx without usage, `client_gone` without usage | `Reserved` |

Two known costs of this table, accepted for M2:

- A 5xx counts as proven unbilled, but an intermediary's 502, 504 or 524 in front of a provider does not prove the model never ran. The fallback attempt is then a second possibly-billed attempt. The hold still covers the dearer target's worst case, so the budget cap holds, but the charge can under-count the provider's real bill. One run against real keys and an invoice can settle whether 504 and 524 should be `noResponse` instead.
- `Reserved` keeps the whole hold, which is the dearest eligible target's worst case. A truncation or no-response on the cheap primary is therefore charged the route's dearest worst case, not the primary's. That over-charges the user and never the budget. A "served model's worst case" charge, capped by the hold, would fix it in a later PR.

---

## 3. Policy YAML shape

Shown in the README above. In `policyFile`:

```go
Models map[string]struct {
	Provider string `yaml:"provider"` // NEW, default "openai", must match ^[a-z][a-z0-9-]{0,31}$
	// ... existing fields
} `yaml:"models"`
Routes map[string][]string `yaml:"routes"` // NEW
```

`Policy` gains `routes map[string][]Target`, already expanded with the implicit one-target routes, so `Route` is a map lookup. Prices stay keyed by model. A route only names models and never repeats a price, so each fact has one source.

---

## 4. The attempt loop

Every attempt runs on `context.WithoutCancel(r.Context())` under the 15 minute `requestLifetime`, as in M3, so a client that leaves mid-attempt still lets the gateway read the usage. Each attempt also gets its own timer that cancels it. The timer is armed with the header timeout until headers arrive. At commit it stops, and from then on it runs with `IdleTimeout` only while a body read waits on the provider, so a client slow to take the stream never makes a healthy provider look stalled. If it fired as the 2xx headers came, the attempt is `noResponse`. `httptrace.ClientTrace.WroteRequest` sets `wrote`, and that flag is what separates "never reached the provider" from "maybe billed". It never goes back to false, and a timer that fires after `WroteHeaders` also counts as written, because an HTTP/2 cancel can return before `WroteRequest` reports. The one written error that is still `retry` is net/http's "server closed idle connection", its own signal that the server closed the pooled connection before the request. The transport's `IdleConnTimeout` is 30s, below common load balancer idle timeouts, so that race is rare. No request carries `Idempotency-Key`, which would let net/http replay a written POST below the loop.

```
serve(w, r, plan, maxOut):
  first := now; attempts := 0; allOpen := true; var last served
  for idx, p in plan:
    br := g.breakers[p.target.Provider]
    for try := 0; try < TriesPerTarget; try++:
      if attempts == MaxAttempts or (attempts > 0 and now-first > RetryWindow): goto exhausted
      if r.Context().Err() != nil:                                  // client left before commit
        return served{out: client_gone, status: 0, ...}             // Nothing: no attempt was billed
      ticket, ok := br.Allow()
      if !ok: metrics.attempt(p, "skipped_open"); break             // next target, costs no attempt
      allOpen = false; attempts++
      req := p.call.NewRequest(attemptCtx, maxOut)                  // header timer armed
      resp, err := client.Do(req)                                   // wrote set by httptrace
      switch classify(wrote, resp, err):
      case committed:
        if ticket.Probe(): ticket.Report(Success)                   // a probe is reported at headers; see note
        hdr := p.call.Header(resp.Header); hdr.Set("X-Allowance-Provider", ...); hdr.Set("X-Allowance-Model", ...)
        //  ---- COMMIT POINT: 2xx headers received from the provider. ----
        //  From here this attempt is the request's only billable attempt. No retry, no
        //  fallback, whatever the body does. For an OpenAI or translated stream the status
        //  line goes to the client now. For a non-stream translated response, nothing goes
        //  to the client until Aggregate's End, so a broken body still gets a clean 502.
        s := relay(w, r, resp, p.call.NewDecoder(), t)              // M3's forward loop, with idle timer
        report the ticket: Failure if truncated, else Success; a probe's truncation is br.Failure()
        return s with target, idx, attempts
      case final:                                                   // 400, 404, 413, 422: client's problem
        ticket.Report(Neutral)
        if p is a fallback (route index > 0): last = {hidden}; break  // may be the fallback's own error, and can name its model
        write status + p.call.ErrorBody(status, body<=64KiB)
        return served{status, out: ok}                              // Nothing, as M3
      case noResponse:
        ticket.Report(Failure)
        write 504 upstream_no_response
        return served{out: upstream_no_response}                    // Reserved; loop ends here
      case shed:                                                    // 429
        ticket.Report(Neutral)
        if throttled(resp.Header): br.Block(now + max(retryAfter(resp.Header), 1s))
        // throttled: Retry-After, or x-ratelimit-remaining-requests or -tokens at 0. Any
        // other 429 is about this request alone, such as one too large for the TPM limit.
        drain and close body; last = {status: 429}
        break                                                       // next target now, no wait
      case retry:                                                   // connect error, 5xx, 529, 401, 403
        drain and close body; last = {status or 0}
        hasFallback := some later target's breaker is Ready()       // not merely a later target
        quick := hasFallback and isConnectError(err) and try == 0   // pooled-connection blip: one quick retry
        ticket.Report(Neutral if quick and not a probe, else Failure)  // the retry's report counts the request once
        if quick: sleep(backoff(0)) or return client_gone; continue
        if hasFallback: break                                       // 5xx/529/auth: take the fallback now
        wait := max(backoff(try), retryAfter(resp))
        if wait > 5s or now+wait-first > RetryWindow: goto exhausted
        sleep(wait) or return client_gone if r.Context() ends
  exhausted:
    if allOpen: 503 providers_unavailable, Retry-After = min over plan of br.Until()-now; attempts = 0
    else if last.status > 0 and not hidden: relay last provider error status and body through call.ErrorBody (M3 passes 5xx through, and its tests pin that)
    // hidden: a 401 or 403, which describes the gateway's own key, or a fallback's client
    // error. Those become 502 upstream_unavailable, and the log keeps the upstream status.
    else: 502 upstream_unavailable (errUpstream, as M3)
    return served{out: upstream_unavailable or ok-with-non-2xx}     // Nothing: every attempt proven unbilled
```

The retry rule in words: a connect error on a target that has a fallback gets one quick retry after a jittered backoff of at most 100ms. A blip on a pooled connection is the common case, and the primary model is worth keeping. A 5xx or 529 with a fallback available moves to the fallback at once. Available means a later target's breaker would take the attempt now, so a primary 5xx with every fallback open retries the primary instead of giving up. Waiting with backoff happens only on the last eligible target. `Retry-After` is honored three ways: it blocks the endpoint's breaker (a 429 that says the endpoint is throttled), it sets the wait on the last target, and a value over 5s gives up rather than holding the client.

A single-target route, which includes every implicit route and budgets-off mode, is its own last target. So unlike M3 it retries a connect error, a 5xx, a 401 or a 403 once, after a jittered backoff or a `Retry-After` of at most 5s, inside the 20s retry window. This is intended: each of those attempts is proven unbilled, and a second try often clears a transient 5xx. A 401 or 403 rarely clears, and the second try costs at most one backoff.

Timeouts, all in one place (`Resilience` defaults):

| Timeout | Value | What it ends |
|---|---|---|
| Dial | 5s (transport) | attempt: `retry`, unbilled |
| TLS handshake | 10s (transport) | attempt: `retry`, unbilled |
| Request written -> headers, streams and Anthropic/Gemini (always streamed upstream) | 30s | attempt: `noResponse`, Reserved |
| Request written -> headers, OpenAI non-stream | 10m (M3's value, the OpenAI SDK's request timeout) | attempt: `noResponse`, Reserved |
| One upstream body read after commit (not the client's writes) | 2m (a reasoning model can stream nothing for over a minute) | request: `upstream_truncated`, Reserved |
| Error body after non-2xx headers | the rest of the header timeout | attempt: classified by its status, the body dropped |
| New attempts allowed | 20s since the first | loop: exhausted |
| Whole request | 15m (`requestLifetime`, unchanged; `DefaultHoldTTL` still covers it) | request |

The transport's global `ResponseHeaderTimeout` goes away. The per-attempt timer replaces it, because the right value depends on the call.

Note on the ticket after commit: 2xx headers alone do not prove a healthy provider, and a Success at headers would reset the failure count, so a provider that always dies mid-stream would never open its breaker. A committed ticket is therefore reported when the relay ends: Success for a body read to its end, even for a departed client, and Failure for a truncation. A probe is the exception. It holds every other attempt off the endpoint until it is reported, so it reports Success at headers, and a truncation after that calls `br.Failure()`, the ticketless method that only counts in Closed.

---

## 5. Metrics and ledger

Every label is bounded by the policy or a fixed enum. `provider` is an endpoint name and `model`, `route` are policy names.

| Metric | Change |
|---|---|
| `allowance_requests_total{app,tier,route,model,provider,fallback,outcome,code}` | `route` added; `model` is now the served (or last attempted) model; `provider`; `fallback` = "true" when the served target is not the route's first. This is the success-rate source. |
| `allowance_attempts_total{provider,model,result}` | NEW. result in ok, connect_error, 5xx, 429, auth_error, client_4xx, no_response, skipped_open. Replaces `allowance_provider_errors_total` (deleted; the dashboard panel is rewritten in the same PR). |
| `allowance_breaker_state{provider}` | NEW gauge, 0 closed, 1 half-open, 2 open. Set on every transition. |
| `allowance_breaker_transitions_total{provider,to}` | NEW. |
| `allowance_upstream_ttfb_seconds{provider,model,stream}` | `provider` added. Measured on the committed attempt only. |
| tokens, cost, charged | `model` is the served model, so cost is at the price actually billed. |

PR 4 ships `0002_no_response.sql`, which adds `upstream_no_response` to the outcome check so the loop's rows are accepted. It adds the check `not valid` and then validates it, so the scan does not hold inserts off. `ledger.Open` refuses a database whose check lacks that outcome, naming the file, because the writer would otherwise drop each such row as poison. Compose applies migrations only to an empty volume, so an existing database needs 0002 applied by hand before the gateway rolls. Ledger, migration `0003_routes.sql`:

```sql
alter table allowance.requests
  add column route        text,
  add column provider     text,
  add column attempts     smallint not null default 1 check (attempts between 0 and 8),
  add column target_index smallint not null default 0 check (target_index between 0 and 3);
update allowance.requests set route = model, provider = 'openai' where route is null;
alter table allowance.requests alter column route set not null, alter column provider set not null;
```

`Row` gains `Route`, `Provider`, `Attempts`, `TargetIndex`. `model` keeps its meaning of "the model whose price this row is charged at", which M4's queries already assume. One row per request still, keyed by the hold id, so `on conflict do nothing` stays the idempotency rule. The row records only the one billable attempt. Unbilled attempts show up in `attempts` and in `allowance_attempts_total`.

As built (PR 5), four changes from the sketch above:

- 0003 is safe while the pre-0003 gateway still inserts, because that gateway runs until it is replaced and its rows would otherwise fail `not null` and be dropped as poison. `route` stays nullable (old rows read it as `coalesce(route, model)`), `provider` defaults to `openai`, and every check is added `not valid` and then validated, as 0002 does. `attempts` is checked only `>= 0`, because its upper bound is `Resilience.MaxAttempts`, a setting the schema should not restate. The README says how to batch the backfill on a large table.

- 0003 also adds `cache_write_input_tokens bigint check (>= 0)`, so a row keeps every count settle priced once Anthropic reports cache writes (`budget.Usage.CacheWriteInput`, from PR 1). Old rows with usage get 0, and `allowance_tokens_total` gains the kind `cache_write_input`.
- Every `add column` is `if not exists`, because the ledger tests apply each migration twice to prove they are idempotent.
- `ledger.Open` also refuses a table without every one of 0003's five columns, naming the file, since every insert would otherwise fail. As with 0002, an existing database (the compose volume included) needs 0003 applied by hand before the gateway rolls.

`allowance_breaker_state` and `allowance_breaker_transitions_total` come from a `breaker.Config.OnChange` hook called on every transition. `allowance_attempts_total` counts each attempt once at classification, so an attempt in flight when a provider dies is counted after the death. The kill-primary test therefore bounds attempts after the kill by the PR 4 bound plus one in-flight attempt per worker, checks that the metric equals the attempts the transport saw, and checks that the breaker opened once and skipped the primary.

---

## 6. Mock provider

`internal/mockprovider` serves all three wire formats from one handler. Compose runs it three times, so killing one container kills one provider.

- `POST /v1/messages`: Anthropic Messages. Streams `message_start` (usage.input_tokens), one `content_block_start`, N `content_block_delta` text deltas, `content_block_stop`, `message_delta` (stop_reason, usage.output_tokens), `message_stop`. Non-stream JSON too, for adapter unit tests, even though the gateway never asks for it.
- `POST /v1beta/models/{call}`: `{call}` is `<model>:generateContent` or `<model>:streamGenerateContent` (with `alt=sse`). Each event carries `candidates[0].content.parts[0].text` and a cumulative `usageMetadata`.
- Same deterministic usage as today (`len(body)/4+1` prompt, N completion), plus `X-Mock-Usage`, so tests compute the expected cost per provider.
- Faults: `Config.Fault *Fault`, an atomic mode, also settable at runtime with `POST /mock/fault {"mode": "...", "status": 503}`:
  - `status`: every request gets that status (503, 429 with `Retry-After`, 529).
  - `hang`: read the request, never answer (drives `noResponse`).
  - `reset`: hijack and close the connection after reading the request.
  - `cut`: stream K chunks then close (drives truncation after commit).
- Killing in-process: `httptest.Server.CloseClientConnections()` then `Close()`, so in-flight streams break and new dials are refused. That is what a dead process looks like.

Compose and loadgen: add `mock-anthropic` and `mock-gemini` services and the route to `deploy/policy.yaml`. `deploy/outage.sh` runs loadgen, `docker compose kill mock-openai` at 20s, `docker compose start mock-openai` at 60s. The Grafana panels show traffic moving to anthropic, the breaker opening, a half-open probe, and the breaker closing. Loadgen prints the success ratio.

---

## 7. PR stack

Each PR passes CI alone (gofmt, vet, `go test -race`), changes behavior in one direction, and is under about 400 changed lines.

1. **budget: routes and multi-target reservations** (~350). `provider:` and `routes:` in the policy, `Route`, `Providers`, `Demand.Targets`, max-over-targets quote, `Actual(model, u)`, the hold's per-model prices. Differential test: settle at every target's worst case stays `<= reserved`. The gateway builds a one-target Demand, so behavior does not change.
2. **breaker package** (~220). Pure, injected clock. Tests cover the threshold, a probe's single-flight, cooldown doubling, Block, and stale tickets.
3. **provider package with the OpenAI adapter; gateway relays through Decoder** (~300). `Config.Providers` replaces `UpstreamBaseURL`/`UpstreamKey`, `main` reads the env, and `forward` becomes `relay`. Still one attempt, so behavior does not change. Existing gateway tests pass with an edited config literal.
4. **attempt loop** (~400, built as three PRs: plan and reservation, the loop with `upstream_no_response` and migration 0002, then breakers and the kill-primary test). `plan`, `classify`, backoff, Retry-After, per-attempt header and idle timers, breakers, fallback across targets, `upstream_no_response`, and the new settlement row. Tests use two OpenAI-kind endpoints (`openai`, `openai-b`) on two mocks with faults. **This PR delivers the done criterion for OpenAI-to-OpenAI fallback**, including the kill-primary test.
5. **ledger and metrics for routes** (~250). Migration 0003, the Row fields, the new metrics, the dashboard panel. The kill-primary test lands in PR 4 with its ledger and Redis agreement assertions, and gains the bound on OpenAI attempts after the kill here, from `allowance_attempts_total`.
6. **openai.Prompt, ChunkWriter, Aggregate** (~300). Typed prompt decoding and the shared OpenAI chunk encoder and aggregator, tested against the existing mock's OpenAI stream. As built: `Prompt` also carries `Seed`, `PresencePenalty` and `FrequencyPenalty`, which Gemini's allowlist admits. It refuses, with `unsupported_parameter` on the exact param, anything it has no field for: a `tool` or `function` role, any message key besides `role` and `content` (`name`, `tool_calls`), a `refusal` part, an image `detail` other than `auto`, and a `response_format` other than text, json_object or json_schema with a schema. The usage that `ChunkWriter.Done` and `Aggregate` report to the client follows OpenAI: `prompt_tokens` counts fresh, cached and cache-write input, and `cached_tokens` the cache reads. `Aggregate` fails a body that ends without a `finish_reason`, so a translated stream cut short is truncated rather than served as a short answer.
7. **Anthropic adapter and mock** (~400). Prepare (allowlist and translation), the SSE decoder, usage mapping, and the mock's `/v1/messages`. Table tests for every ineligible feature. Built as four PRs, since together they ran near 900 lines: the mock's `/v1/messages` (7a), the SSE decoder with its usage table (7b), `Prepare` and the request translation with the refusal table (7c), then the gateway's lazy commit, `main`'s Anthropic endpoint and an end-to-end fallback test (7d). Usage, as built, follows the Sonnet graft rather than the table above: `cache_creation_input_tokens` maps to `CacheWriteInput`, priced at the model's `cache_write_input`, and `cache_read_input_tokens` to `CachedInput`. A nonzero `cache_creation.ephemeral_1h_input_tokens` counts as no report (Reserved), because one-hour writes bill at a price the policy has no field for. Usage is known only once `message_delta` gives the final output count, so a stream cut before it, or a `message_delta` without `usage.output_tokens`, keeps the reservation. Any event after `message_stop` other than `ping` breaks the body, since its text would follow `[DONE]`. An unknown `stop_reason` (such as `tool_use` or `pause_turn`) breaks the body. An unknown event type is skipped, as Anthropic's versioning policy asks. In 7c, system and developer messages become `system` text blocks, one per part, rather than one joined string, so their boundaries survive. An image in a system message makes the target ineligible. Text parts with no text are dropped. A target is also ineligible for a message left with no parts, a conversation with no message besides the system prompt, a final assistant message (Anthropic continues it as a prefill where OpenAI answers it), `temperature` with `top_p` (Claude 4.5 models refuse the pair), and a `stream_options` key other than `include_usage`. `ParseChat` now refuses an output limit of 0, which no provider serves. Every OpenAI part becomes a block of its own. In 7d, `relay` sends the status line with the first byte the decoder lets through, so `committedToClient` covers every adapter. An OpenAI body that breaks before its first byte now also gets a clean 502, where M3 sent a 200 and broke the connection. The cost is that an OpenAI stream also sends its status line and headers only with its first byte. A reasoning model that streams nothing for a minute shows the client nothing until then, where M3 sent the headers as soon as OpenAI did. The settlement table gains one fix: `upstream_truncated` is charged Reserved before the status is checked, because a truncation that the client sees as a clean 502 was still committed with 2xx headers and may be billed. An Anthropic `error` event before `message_start`, such as `overloaded_error` after 2xx headers, is the exception: nothing was generated, so the attempt is proven unbilled, the breaker counts a failure, and the loop moves to the next target. With no target left the client gets a clean 502 charged nothing. The mock reports `Config.CacheRead` and `CacheWrite` prompt tokens as cache reads and writes, so a gateway test can price cache writes through settle.
8. **Gemini adapter and mock** (~380). The same shape. Built as three PRs, like PR 7: the mock's `/v1beta/models/{call}` (8a), the SSE decoder with its usage table (8b), then `Prepare`, `main`'s Gemini endpoint and an end-to-end fallback test (8c). The mock ends its events with CRLF, as Gemini does, and reports `Config.CacheRead` cached tokens and `Config.Thoughts` thinking tokens, so a test can check that thinking is charged as output. Thinking counts inside `maxOutputTokens`, as in Gemini 2.5, and `thinkingConfig.thinkingBudget` caps it, so a test can also see thinking leave no room for the answer. In 8b, the decoder takes the last `usageMetadata` from the `finishReason` chunk on, including one sent after it. A report from an earlier chunk undercounts the output, so a finish chunk without one, and no later report, settles as Reserved. Usage is known only once a `finishReason` arrived, and the usage chunk goes out at EOF, the only end a Gemini stream has. A nonzero `toolUsePromptTokenCount` counts as no report. A blocked prompt (`promptFeedback.blockReason`, no candidate) finishes as `content_filter`. Thought parts are skipped, though the gateway never asks for them. These break the body: a function call, a second candidate, text after the `finishReason`, an error object, an EOF before any `finishReason`, and a `finishReason` outside the mapped set (for example `MALFORMED_FUNCTION_CALL` or `OTHER`). `IMAGE_SAFETY` also maps to `content_filter`. In 8c, system and developer parts go to `systemInstruction` as separate parts, and only before the conversation. An image in a system message is ineligible. Gemini applies the same conversation checks as Anthropic: empty text parts are dropped, and a message left empty, a conversation of only a system prompt, a final assistant message and an unknown `stream_options` key make it ineligible. Gemini 2.5 thinks by default inside `maxOutputTokens`, so a tier's small limit (64 in the deploy policy) left fallback answers empty and charged in full. The adapter sends `thinkingConfig.thinkingBudget: 0` for `gemini-2.5-flash*`, which can turn thinking off. Pro cannot, so a Pro target under a small limit still risks an empty answer, and a per-model thinking budget in the policy is left for later. Gemini answers a bad gateway key with 400 `API_KEY_INVALID` rather than 401, so `Call.KeyRejected` lets the loop treat it as a 401: hidden from the client (a generic 502 when no target serves), a breaker failure, and a fallback. `allowance_attempts_total` still counts that attempt as `client_4xx`, since it is counted before the body is read. The budget relies on one fact taken from Google's docs and never checked against an invoice: Gemini 2.5's thinking tokens count toward `maxOutputTokens`, so the hold's limit bounds every output token Gemini can bill. Settle charges thinking as output either way, so if that fact were wrong, a long thought would show as `overran`, not as a hidden loss.
9. **three-provider proof** (~200). The kill-primary test with route openai -> anthropic -> gemini, a second phase that also kills anthropic, compose services, `outage.sh`, README. Built as two PRs: the kill test (9a), then compose, loadgen and `outage.sh` (9b). In 9a, `TestFallback_KillTwoProviders` runs 16 workers for 2.6s, kills OpenAI at 0.7s and Anthropic at 1.6s, and checks what `TestFallback_KillPrimary` checks, which now shares its load, dial-count, breaker and ledger helpers. Each request carries its id in the prompt as `req:<id>`, because translated providers drop `user`, and no id may reach the mocks twice in all. Each dead provider gets the PR 5 bound on attempts after its kill rather than "threshold + probes", and Gemini's breaker must stay closed. Half the requests are buffered, so `Aggregate` also serves translated streams through the kills. A request that spans a kill may also end as a clean 502, the lazy commit's answer to a body that broke before its first byte. The Anthropic mock reports cache reads and writes and the Gemini mock (Pro, which always thinks) cache reads and thinking. Each served row's four token counts must equal what its mock reported in `X-Mock-Usage` for that request, matched by each user's request order, so a wrong usage mapping fails the proof and not only the provider tests. A row that ended `upstream_truncated` or `upstream_no_response` without usage must be charged its reservation. The fallback mocks answer up to the tier's 100-token limit, so a hold priced below a dearer fallback's worst case is overrun. `TestFallback_ClientGoneStillDrainsEveryAdapter` checks that each adapter's usage, arriving in a later read than the one the client left on, is still charged. In 9b, the compose service `mockprovider` becomes `mock-openai`, beside `mock-anthropic` and `mock-gemini`. Loadgen changes in three ways, because translated providers do not pass `X-Mock-Usage` on and an outage fails some admitted requests. It prices each request at the model in `X-Allowance-Model`, from `-prices`. It reads a translated reply's usage from its body, and it hangs up early only on streams the OpenAI mock served. It counts any status other than 200, and any broken body, as failed: admitted, so the request still has its ledger row. A 429 is a refusal only when it carries a budget refusal code; one relayed from upstream after admission is failed. A failed request is tallied only when its body broke after the usage chunk, which the gateway charged. Agreement is unchanged: rows equal admitted requests, and the ledger's `cost_nanos` equals loadgen's tally and Prometheus. `outage.sh` passes `-hangup 0`, because a stream that hangs up just as its provider dies settles at its reservation, which loadgen cannot tally. It also passes `-min-success 0.95`, so a broken failover fails the run even when every count agrees, and its exit trap starts `mock-openai` again after an interrupt. A translated aggregate cut after its final usage gets a clean 502 charged that usage, which loadgen cannot see; it needs a kill within microseconds of the last event, so it is left as a possible false FAIL.
