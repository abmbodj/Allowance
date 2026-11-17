package gateway

import (
	"bytes"
	"cmp"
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
)

const maxBodyBytes = 20 << 20

type Caller struct {
	App       string
	EndUserID string
}

type Config struct {
	// UpstreamBaseURL is an OpenAI-compatible origin such as https://api.openai.com.
	UpstreamBaseURL string
	UpstreamKey     string
	// AppKeys maps an app's bearer key to the app's name.
	AppKeys map[string]string
	// BodyReadTimeout bounds reading the request body. Zero means 30 seconds.
	BodyReadTimeout time.Duration
}

type appKey struct {
	hash [sha256.Size]byte
	app  string
}

type gateway struct {
	completionsURL  string
	upstreamKey     string
	appKeys         []appKey
	bodyReadTimeout time.Duration
	client          *http.Client
}

func New(cfg Config) http.Handler {
	g := &gateway{
		completionsURL:  strings.TrimRight(cfg.UpstreamBaseURL, "/") + "/v1/chat/completions",
		upstreamKey:     cfg.UpstreamKey,
		bodyReadTimeout: cmp.Or(cfg.BodyReadTimeout, 30*time.Second),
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

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", g.chatCompletions)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok\n"))
	})
	return mux
}

// newTransport has no overall deadline because streamed completions can run for minutes.
func newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	t.TLSHandshakeTimeout = 10 * time.Second
	// Non-stream completions send headers only after generation finishes, so this matches
	// the OpenAI SDK's 10 minute request timeout rather than a typical API timeout.
	t.ResponseHeaderTimeout = 10 * time.Minute
	t.MaxIdleConnsPerHost = 256
	return t
}

// endUserIDPattern excludes ':' because end user IDs become colon-separated Redis keys.
var endUserIDPattern = regexp.MustCompile(`^[A-Za-z0-9._@-]{1,128}$`)

func (g *gateway) authenticate(r *http.Request) (Caller, *apiError) {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	token = strings.TrimLeft(token, " ")
	if !strings.EqualFold(scheme, "Bearer") || token == "" {
		return Caller{}, errMissingKey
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
		return Caller{}, errInvalidKey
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

func (g *gateway) chatCompletions(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	caller, apiErr := g.authenticate(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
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

	status, out, err := g.forward(w, r, body)
	level, attrs := slog.LevelInfo, []any{"app", caller.App, "end_user", caller.EndUserID,
		"status", status, "outcome", out, "duration", time.Since(start)}
	if err != nil {
		level, attrs = slog.LevelWarn, append(attrs, "err", err)
	}
	slog.Log(r.Context(), level, "chat completion", attrs...)
	if out == outcomeUpstreamTruncated {
		// The status line is already sent, so breaking the connection is the only way to
		// tell the client its response is incomplete.
		panic(http.ErrAbortHandler)
	}
}

// outcome is how a forwarded request ended. Budget settling switches on it, so it alone
// decides whether the client got the whole upstream response.
type outcome string

const (
	// outcomeOK means the upstream response, whatever its status, reached the client in full.
	outcomeOK         outcome = "ok"
	outcomeClientGone outcome = "client_gone"
	// outcomeUpstreamUnavailable means no upstream response arrived, so nothing was billed.
	outcomeUpstreamUnavailable outcome = "upstream_unavailable"
	// outcomeUpstreamTruncated means the upstream failed mid-body, after it may have billed tokens.
	outcomeUpstreamTruncated outcome = "upstream_truncated"
)

// forward returns the status sent to the client (0 if none), how the request ended, and
// the upstream error behind an upstream outcome.
func (g *gateway) forward(w http.ResponseWriter, r *http.Request, body []byte) (int, outcome, error) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, g.completionsURL, bytes.NewReader(body))
	if err != nil {
		errUpstream.write(w)
		return errUpstream.status, outcomeUpstreamUnavailable, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+g.upstreamKey)
	if accept := r.Header.Get("Accept"); accept != "" {
		req.Header.Set("Accept", accept)
	}

	resp, err := g.client.Do(req)
	if err != nil {
		if r.Context().Err() != nil {
			return 0, outcomeClientGone, nil
		}
		errUpstream.write(w)
		return errUpstream.status, outcomeUpstreamUnavailable, err
	}
	defer resp.Body.Close()

	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)

	rc := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return resp.StatusCode, outcomeClientGone, nil
			}
			// Without a Flusher the response still completes, only buffered.
			if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
				return resp.StatusCode, outcomeClientGone, nil
			}
		}
		if readErr == io.EOF {
			return resp.StatusCode, outcomeOK, nil
		}
		if readErr != nil {
			if r.Context().Err() != nil {
				return resp.StatusCode, outcomeClientGone, nil
			}
			return resp.StatusCode, outcomeUpstreamTruncated, readErr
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
	errInvalidUser    = &apiError{http.StatusBadRequest, "invalid_request_error", "invalid_end_user_id", "X-End-User-ID must be 1 to 128 characters from A-Z, a-z, 0-9, '.', '_', '@' and '-'."}
	errBodyTooLarge   = &apiError{http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body exceeds 20 MiB."}
	errBadBody        = &apiError{http.StatusBadRequest, "invalid_request_error", "invalid_body", "Could not read request body."}
	errRequestTimeout = &apiError{http.StatusRequestTimeout, "invalid_request_error", "request_timeout", "Timed out reading the request body."}
	errUpstream       = &apiError{http.StatusBadGateway, "api_error", "upstream_unavailable", "The upstream provider could not be reached."}
)

func (e *apiError) write(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.status)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"message": e.msg, "type": e.typ, "code": e.code},
	})
}
