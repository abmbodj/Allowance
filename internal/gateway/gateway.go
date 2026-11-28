package gateway

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/abmbodj/allowance/internal/breaker"
	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/ledger"
	"github.com/abmbodj/allowance/internal/openai"
	"github.com/abmbodj/allowance/internal/provider"
)

const maxBodyBytes = 20 << 20

// requestLifetime bounds an upstream request, which outlives a departed client.
// budget.DefaultHoldTTL is sized from it.
const requestLifetime = 15 * time.Minute

type Caller struct {
	App       string
	EndUserID string
}

type Config struct {
	// Providers maps an endpoint name, as the policy's models name it, to its account.
	// Budgets-off mode forwards to "openai". main checks that every name the policy uses
	// is here.
	Providers map[string]provider.Endpoint
	// Resilience tunes retries, fallback and timeouts. The zero value is the defaults.
	Resilience Resilience
	// AppKeys maps an app's bearer key to the app's name.
	AppKeys map[string]string
	// BodyReadTimeout bounds reading the request body. Zero means 30 seconds.
	BodyReadTimeout time.Duration
	// Budget caps each end user's spend under Policy. Nil forwards requests unmetered.
	Budget *budget.Budget
	Policy *budget.Policy
	// Metrics receives the gateway's collectors. Required; tests pass prometheus.NewRegistry().
	Metrics prometheus.Registerer
	// Ledger records every admitted request. Nil disables the ledger.
	Ledger *ledger.Writer
}

type appKey struct {
	hash [sha256.Size]byte
	app  string
}

// Gateway is the HTTP handler. Settles run detached from the request, so shutdown calls
// Wait after the server drains to let every admitted request finish its settle.
type Gateway struct {
	mux             *http.ServeMux
	pending         pending
	metrics         *metrics
	ledger          *ledger.Writer
	providers       map[string]provider.Endpoint
	adapters        map[string]provider.Adapter
	breakers        map[string]*breaker.Breaker
	resilience      Resilience
	appKeys         []appKey
	bodyReadTimeout time.Duration
	client          *http.Client
	budget          *budget.Budget
	policy          *budget.Policy
}

func New(cfg Config) *Gateway {
	g := &Gateway{
		providers:       cfg.Providers,
		adapters:        map[string]provider.Adapter{},
		breakers:        map[string]*breaker.Breaker{},
		resilience:      cfg.Resilience.withDefaults(),
		bodyReadTimeout: cmp.Or(cfg.BodyReadTimeout, 30*time.Second),
		budget:          cfg.Budget,
		policy:          cfg.Policy,
		metrics:         newMetrics(cfg.Metrics),
		ledger:          cfg.Ledger,
		client: &http.Client{
			Transport: newTransport(),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	for key, app := range cfg.AppKeys {
		g.appKeys = append(g.appKeys, appKey{sha256.Sum256([]byte(key)), app})
	}
	for name, e := range cfg.Providers {
		g.adapters[name] = provider.New(e)
		bc := cfg.Resilience.Breaker
		bc.OnChange = func(s breaker.State) {
			slog.Warn("breaker changed", "provider", name, "state", s.String())
			g.metrics.breaker(name, s)
		}
		g.breakers[name] = breaker.New(bc)
		g.metrics.breakerState.WithLabelValues(name).Set(float64(breaker.Closed))
	}

	g.mux = http.NewServeMux()
	g.mux.HandleFunc("POST /v1/chat/completions", g.chatCompletions)
	if g.budget != nil {
		g.mux.HandleFunc("PUT /v1/end-users/{id}/tier", g.putTier)
	}
	g.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok\n"))
	})
	g.mux.HandleFunc("GET /readyz", g.readyz)
	return g
}

// readyz answers 200 only while Redis and the ledger database both answer. /healthz stays
// a liveness check, so a database outage does not get the gateway restarted.
func (g *Gateway) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := g.budget.Ping(ctx); err != nil {
		http.Error(w, "redis unreachable", http.StatusServiceUnavailable)
		return
	}
	if err := g.ledger.Ping(ctx); err != nil {
		http.Error(w, "ledger database unreachable", http.StatusServiceUnavailable)
		return
	}
	w.Write([]byte("ok\n"))
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) { g.mux.ServeHTTP(w, r) }

// Wait blocks until every request that was admitted has settled, including those still
// streaming after http.Server.Shutdown gave up, or until ctx ends. The error then says how
// many have not: each of their holds expires charged in full.
func (g *Gateway) Wait(ctx context.Context) error { return g.pending.wait(ctx) }

// newTransport has no overall deadline because streamed completions can run for minutes.
// Each attempt's own timer bounds the wait for headers, since the right value depends on
// the call.
func newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	t.TLSHandshakeTimeout = 10 * time.Second
	t.MaxIdleConnsPerHost = 256
	// Below the 60s idle timeout common to load balancers, so the gateway drops a pooled
	// connection before the server does. A write that races the server's close and fails
	// as a reset, not as a closed idle connection, is still charged as possibly billed.
	// Never set Idempotency-Key: net/http would then replay a written POST below the
	// attempt loop, which could bill it twice.
	t.IdleConnTimeout = 30 * time.Second
	return t
}

// endUserIDPattern excludes ':' because end user IDs become colon-separated Redis keys.
var endUserIDPattern = regexp.MustCompile(`^[A-Za-z0-9._@-]{1,128}$`)

func (g *Gateway) authenticate(r *http.Request) (Caller, *apiError) {
	app, apiErr := g.authenticateApp(r)
	if apiErr != nil {
		return Caller{}, apiErr
	}
	user := r.Header.Get("X-End-User-ID")
	if user == "" {
		return Caller{}, errMissingUser
	}
	if !endUserIDPattern.MatchString(user) {
		return Caller{}, errInvalidUser
	}
	return Caller{App: app, EndUserID: user}, nil
}

func (g *Gateway) authenticateApp(r *http.Request) (string, *apiError) {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	token = strings.TrimLeft(token, " ")
	if !strings.EqualFold(scheme, "Bearer") || token == "" {
		return "", errMissingKey
	}
	// Hashing equalizes lengths so the comparison leaks nothing about key length.
	sum := sha256.Sum256([]byte(token))
	app := ""
	for _, k := range g.appKeys {
		if subtle.ConstantTimeCompare(sum[:], k.hash[:]) == 1 {
			app = k.app
		}
	}
	if app == "" {
		return "", errInvalidKey
	}
	return app, nil
}

func (g *Gateway) chatCompletions(w http.ResponseWriter, r *http.Request) {
	t := requestTimes{start: time.Now()}
	caller, apiErr := g.authenticate(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	inflight := g.metrics.inflight.WithLabelValues(caller.App)
	inflight.Inc()
	defer inflight.Dec()
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Now().Add(g.bodyReadTimeout))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		switch {
		case errors.As(err, new(*http.MaxBytesError)):
			errBodyTooLarge.write(w)
		case errors.Is(err, os.ErrDeadlineExceeded):
			errRequestTimeout.write(w)
		default:
			errBadBody.write(w)
		}
		return
	}
	// Cleared only on success: after a failed read, net/http drains the rest of the body
	// before replying, and the expired deadline keeps that drain from blocking the reply.
	rc.SetReadDeadline(time.Time{})
	t.bodyRead = time.Now()

	who := []any{"app", caller.App, "end_user", caller.EndUserID}
	var (
		chat   *openai.Chat
		hold   *budget.Hold
		p      = plan{{target: budget.Target{Provider: "openai"}, call: provider.Passthrough(g.providers["openai"], body)}}
		maxOut int64
	)
	if g.budget != nil {
		if chat, err = openai.ParseChat(body); err != nil {
			writeParseError(w, err)
			return
		}
		if p, err = g.plan(chat); err != nil {
			writeParseError(w, err)
			return
		}
		acct := budget.Account{App: caller.App, User: caller.EndUserID}
		if hold, err = g.budget.Admit(r.Context(), acct, p.demand(chat, g.policy)); err != nil {
			g.metrics.observeRefusal(caller.App, err)
			writeBudgetError(w, r, err, who)
			return
		}
		g.pending.add()
		maxOut = hold.MaxOutputTokens()
	}

	stream := chat != nil && chat.Stream
	if chat == nil {
		stream = streams(body)
	}
	s := g.serve(w, r, p, maxOut, stream, &t)
	status, out, err := s.status, s.out, s.err
	level := slog.LevelInfo
	attrs := append(who, "status", status, "outcome", out, "duration", t.end.Sub(t.start), "attempts", s.attempts)
	if hold == nil {
		g.metrics.observeRequest(caller.App, "none", "none", s, false, t)
	} else {
		g.metrics.observeRequest(caller.App, hold.Tier(), chat.Model, s, chat.Stream, t)
		charge, label := settlement(s)
		attrs = append(attrs, "model", s.target.Model, "provider", s.target.Provider, "charge", label)
		f := requestFacts{caller: caller, route: chat.Model, served: s, stream: chat.Stream, charge: label, times: t}
		go func() {
			defer g.pending.done()
			g.finish(hold, charge, f)
		}()
	}
	if err != nil {
		level, attrs = slog.LevelWarn, append(attrs, "err", err)
	}
	slog.Log(r.Context(), level, "chat completion", attrs...)
	if out == outcomeUpstreamTruncated && s.committedToClient {
		// The status line is already sent, so breaking the connection is the only way to
		// tell the client its response is incomplete.
		panic(http.ErrAbortHandler)
	}
}

// streams reads only the stream flag of a body that budgets-off mode does not parse, so
// an unmetered stream still gets the stream header timeout. A body it cannot read is not
// a stream.
func streams(body []byte) bool {
	var b struct {
		Stream bool `json:"stream"`
	}
	json.Unmarshal(body, &b)
	return b.Stream
}

// outcome is how a forwarded request ended. Budget settling switches on it, so it alone
// decides whether the client got the whole upstream response.
type outcome string

const (
	// outcomeOK means the upstream response, whatever its status, reached the client in full.
	outcomeOK outcome = "ok"
	// outcomeClientGone means the client left; the upstream response was still read to its end.
	outcomeClientGone outcome = "client_gone"
	// outcomeUpstreamUnavailable means no upstream response arrived, so nothing was billed.
	outcomeUpstreamUnavailable outcome = "upstream_unavailable"
	// outcomeUpstreamTruncated means the upstream failed mid-body, after it may have billed tokens.
	outcomeUpstreamTruncated outcome = "upstream_truncated"
	// outcomeUpstreamNoResponse means a provider took the request and never answered, so it
	// may have billed it.
	outcomeUpstreamNoResponse outcome = "upstream_no_response"
)

// relay copies a response body to the client through dec, sending status with the first
// byte dec lets through. A departed client doesn't stop it: relay reads the body to the
// end so dec sees the usage report. committed reports whether the status was sent, which
// a truncated body leaves false only when dec held everything back.
func relay(w http.ResponseWriter, r *http.Request, status int, body io.Reader, dec openai.Decoder, t *requestTimes) (out outcome, committed bool, err error) {
	rc := http.NewResponseController(w)
	commit := func() {
		if !committed {
			w.WriteHeader(status)
			committed = true
		}
	}
	defer func() {
		if out != outcomeUpstreamTruncated {
			commit()
		}
	}()
	clientGone := false
	send := func(p []byte) {
		clientGone = clientGone || r.Context().Err() != nil
		if clientGone || len(p) == 0 {
			return
		}
		commit()
		if _, err := w.Write(p); err != nil {
			clientGone = true
			return
		}
		// Without a Flusher the response still completes, only buffered.
		if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			clientGone = true
		}
	}
	buf := make([]byte, 32<<10)
	for {
		n, readErr := body.Read(buf)
		if n > 0 && t.firstByte.IsZero() {
			t.firstByte = time.Now()
		}
		mark := time.Now()
		p, decErr := dec.Filter(buf[:n])
		t.filter += time.Since(mark)
		send(p)
		if decErr == nil && readErr == io.EOF {
			mark = time.Now()
			p, decErr = dec.End()
			t.filter += time.Since(mark)
			send(p)
		}
		switch {
		case decErr != nil:
			return outcomeUpstreamTruncated, committed, decErr
		case readErr == nil:
		case clientGone:
			if readErr == io.EOF {
				readErr = nil
			}
			return outcomeClientGone, committed, readErr
		case readErr == io.EOF:
			return outcomeOK, committed, nil
		default:
			return outcomeUpstreamTruncated, committed, readErr
		}
	}
}

var hopByHop = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// dropped describe the gateway's own upstream account or are recomputed by net/http.
var dropped = []string{"Content-Length", "Set-Cookie", "Openai-Organization", "Openai-Project"}

func copyResponseHeaders(dst, src http.Header) {
	for k, vs := range src {
		dst[k] = append([]string(nil), vs...)
	}
	for _, f := range src.Values("Connection") {
		for name := range strings.SplitSeq(f, ",") {
			dst.Del(strings.TrimSpace(name))
		}
	}
	for _, k := range hopByHop {
		dst.Del(k)
	}
	for _, k := range dropped {
		dst.Del(k)
	}
}

type apiError struct {
	status         int
	typ, code, msg string
}

var (
	errMissingKey     = &apiError{http.StatusUnauthorized, "invalid_request_error", "missing_api_key", "Missing bearer API key in the Authorization header."}
	errInvalidKey     = &apiError{http.StatusUnauthorized, "invalid_request_error", "invalid_api_key", "Invalid API key."}
	errMissingUser    = &apiError{http.StatusBadRequest, "invalid_request_error", "missing_end_user_id", "Missing X-End-User-ID header."}
	errInvalidUser    = &apiError{http.StatusBadRequest, "invalid_request_error", "invalid_end_user_id", "End user IDs must be 1 to 128 characters from A-Z, a-z, 0-9, '.', '_', '@' and '-'."}
	errBodyTooLarge   = &apiError{http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body exceeds 20 MiB."}
	errBadBody        = &apiError{http.StatusBadRequest, "invalid_request_error", "invalid_body", "Could not read request body."}
	errRequestTimeout = &apiError{http.StatusRequestTimeout, "invalid_request_error", "request_timeout", "Timed out reading the request body."}
	errUpstream       = &apiError{http.StatusBadGateway, "api_error", "upstream_unavailable", "The upstream provider could not be reached."}
	errNoResponse     = &apiError{http.StatusGatewayTimeout, "api_error", "upstream_no_response", "The upstream provider took the request and did not answer."}
	// errProvidersUnavailable means every eligible provider's breaker is open.
	errProvidersUnavailable = &apiError{http.StatusServiceUnavailable, "api_error", "providers_unavailable", "Every provider that can serve this request is unavailable."}
)

func (e *apiError) write(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.status)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"message": e.msg, "type": e.typ, "code": e.code},
	})
}
