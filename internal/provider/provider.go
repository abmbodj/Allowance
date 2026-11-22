// Package provider calls one LLM provider endpoint for an OpenAI chat request: it decides
// whether the provider can serve the request as asked, builds the upstream HTTP request,
// and decodes the response back into OpenAI wire format.
package provider

import (
	"context"
	"errors"
	"net/http"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/openai"
)

type Kind string

const (
	OpenAI    Kind = "openai"
	Anthropic Kind = "anthropic"
	Gemini    Kind = "gemini"
)

// Endpoint is one configured provider account. Several endpoints may share a Kind, such
// as a second OpenAI-compatible account.
type Endpoint struct {
	Kind Kind
	// BaseURL is an origin such as https://api.openai.com.
	BaseURL string
	Key     string
}

// Adapter serves requests on one endpoint.
type Adapter interface {
	// Prepare decides whether model on this endpoint can serve chat without dropping any of
	// its semantics, and fixes the translation. A *openai.Error says why not. Prepare does
	// no I/O, so the gateway can call it on every target before admission.
	Prepare(chat *openai.Chat, model string) (Call, error)
}

// Call is one request translated for one target. It builds any number of attempts.
type Call interface {
	// NewRequest builds a fresh upstream request carrying the hold's output limit, so a
	// retry never reuses a consumed body.
	NewRequest(ctx context.Context, maxOut int64) (*http.Request, error)
	// NewDecoder decodes one upstream response.
	NewDecoder() openai.Decoder
	// Header is what the gateway sends the client with the upstream's response, before the
	// gateway drops hop-by-hop and account headers.
	Header(upstream http.Header) http.Header
	// ErrorBody turns a final non-2xx upstream body into an OpenAI-shaped error body.
	ErrorBody(status int, body []byte) []byte
	// KeyRejected is true when a non-2xx answer refuses the gateway's own credentials in a
	// status that does not say so, as Gemini's 400 API_KEY_INVALID does. Like a 401, it is
	// about the endpoint, not the client's request.
	KeyRejected(status int, body []byte) bool
	// StreamsUpstream is true when the upstream answers as a stream whatever the client
	// asked, so its headers come before generation.
	StreamsUpstream() bool
}

// New returns e's adapter. main validates the endpoint, so an unknown Kind panics.
func New(e Endpoint) Adapter {
	switch e.Kind {
	case OpenAI:
		return openAI{e}
	case Anthropic:
		return anthropic{e}
	case Gemini:
		return gemini{e}
	}
	panic("provider: unknown kind " + string(e.Kind))
}

// ErrNotStarted is a decoder error for a provider that refused the request in its body
// before it began a message, such as Anthropic's overloaded_error sent after 2xx headers.
// Nothing was generated, so the attempt is proven unbilled.
var ErrNotStarted = errors.New("provider refused the request before starting a message")

// Passthrough is the Call for budgets-off mode: the raw body to an OpenAI-compatible
// endpoint, unparsed and unmetered.
func Passthrough(e Endpoint, body []byte) Call { return openAICall{e: e, raw: body} }

type passthrough struct{}

func (passthrough) Filter(p []byte) ([]byte, error) { return p, nil }
func (passthrough) End() ([]byte, error)            { return nil, nil }
func (passthrough) Usage() (budget.Usage, bool)     { return budget.Usage{}, false }
