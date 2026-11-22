package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/openai"
)

// settlement is the design's table: usage seen is charged at the served model's price; an
// unanswered attempt keeps the reservation; no attempt reaching a provider, or a non-2xx
// status, is charged nothing; anything else keeps the reservation.
func settlement(s served) (budget.Charge, string) {
	if s.decoder != nil {
		if u, ok := s.decoder.Usage(); ok {
			return budget.Actual(s.target.Model, u), "actual"
		}
	}
	// A truncated body was committed with 2xx headers, so it may be billed even when the
	// client got a clean 502.
	if s.out == outcomeUpstreamNoResponse || s.out == outcomeUpstreamTruncated {
		return budget.Reserved(), "reserved"
	}
	if s.out == outcomeUpstreamUnavailable || s.status < 200 || s.status > 299 {
		return budget.Nothing(), "nothing"
	}
	return budget.Reserved(), "reserved"
}

// settleTimeout covers Settle's three attempts over about two seconds.
const settleTimeout = 10 * time.Second

// finish settles the hold and records the outcome. It runs detached from the request.
func (g *Gateway) finish(h *budget.Hold, c budget.Charge, f requestFacts) {
	ctx, cancel := context.WithTimeout(context.Background(), settleTimeout)
	defer cancel()
	rec := h.Settle(ctx, c)
	logReceipt(f, rec)
	row := newRow(f, rec)
	g.metrics.observeRow(row)
	g.ledger.Add(row)
}

func logReceipt(f requestFacts, rec budget.Receipt) {
	attrs := []any{"app", f.caller.App, "end_user", f.caller.EndUserID, "hold", rec.HoldID, "tier", rec.Tier, "reserved", rec.Reserved, "charged", rec.Charged}
	switch rec.Result {
	case budget.Overran:
		slog.Error("budget settle overran the reservation; the excess is charged", attrs...)
	case budget.Unconfirmed:
		slog.Warn("budget settle failed, the hold expires charged in full", append(attrs, "err", rec.Err)...)
	}
}

func writeParseError(w http.ResponseWriter, err error) {
	var e *openai.Error
	if !errors.As(err, &e) {
		errBadBody.write(w)
		return
	}
	(&apiError{http.StatusBadRequest, "invalid_request_error", e.Code, e.Message}).write(w)
}

var refusals = map[budget.RefusalKind]apiError{
	budget.RateLimited:    {http.StatusTooManyRequests, "requests", "rate_limited", "This user is sending requests faster than tier %q allows."},
	budget.DayCap:         {http.StatusTooManyRequests, "insufficient_quota", "daily_budget_exceeded", "This request could pass the daily budget of tier %q."},
	budget.MonthCap:       {http.StatusTooManyRequests, "insufficient_quota", "monthly_budget_exceeded", "This request could pass the monthly budget of tier %q."},
	budget.ModelNotInTier: {http.StatusForbidden, "invalid_request_error", "model_not_in_tier", "Tier %q does not include this model."},
	budget.ExceedsPeriod:  {http.StatusBadRequest, "invalid_request_error", "request_exceeds_tier_budget", "This request's worst case is larger than a whole budget period of tier %q."},
}

var (
	errBudgetUnavailable = &apiError{http.StatusServiceUnavailable, "api_error", "budget_unavailable", "The budget store is unavailable."}
	errBudgetConfig      = &apiError{http.StatusInternalServerError, "api_error", "budget_misconfigured", "The gateway has no budget policy for this app."}
)

func writeBudgetError(w http.ResponseWriter, r *http.Request, err error, who []any) {
	var ref *budget.Refusal
	switch {
	case errors.As(err, &ref):
		e := refusals[ref.Kind]
		e.msg = fmt.Sprintf(e.msg, ref.Tier)
		if ref.RetryAfter > 0 {
			setRetryAfter(w, ref.RetryAfter)
		}
		e.write(w)
	case errors.Is(err, budget.ErrUnknownApp):
		slog.ErrorContext(r.Context(), "budget config", append(who, "err", err)...)
		errBudgetConfig.write(w)
	default:
		slog.WarnContext(r.Context(), "budget unavailable", append(who, "err", err)...)
		setRetryAfter(w, 5*time.Second)
		errBudgetUnavailable.write(w)
	}
}

func setRetryAfter(w http.ResponseWriter, d time.Duration) {
	w.Header().Set("Retry-After", strconv.FormatInt(int64(math.Ceil(d.Seconds())), 10))
}

func (g *Gateway) putTier(w http.ResponseWriter, r *http.Request) {
	app, apiErr := g.authenticateApp(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	user := r.PathValue("id")
	if !endUserIDPattern.MatchString(user) {
		errInvalidUser.write(w)
		return
	}
	var push struct {
		Tier    *string `json:"tier"`
		Version *int64  `json:"version"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&push); err != nil || push.Tier == nil || push.Version == nil || dec.Decode(new(any)) != io.EOF {
		(&apiError{http.StatusBadRequest, "invalid_request_error", "invalid_body", `The body must be {"tier": string, "version": integer}.`}).write(w)
		return
	}
	acct := budget.Account{App: app, User: user}
	who := []any{"app", app, "end_user", user}
	state, err := g.budget.SetTier(r.Context(), acct, budget.TierPush{Tier: *push.Tier, Version: *push.Version})
	switch {
	case errors.Is(err, budget.ErrUnknownTier):
		(&apiError{http.StatusBadRequest, "invalid_request_error", "unknown_tier", fmt.Sprintf("App %q has no tier %q.", app, *push.Tier)}).write(w)
		return
	case errors.Is(err, budget.ErrInvalidVersion):
		(&apiError{http.StatusBadRequest, "invalid_request_error", "invalid_version", "The version must be an integer from 1 to 2^53."}).write(w)
		return
	case err != nil:
		writeBudgetError(w, r, err, who)
		return
	}
	slog.InfoContext(r.Context(), "tier push", append(who, "tier", state.Tier, "version", state.Version, "applied", state.Applied)...)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"tier": state.Tier, "version": state.Version, "applied": state.Applied})
}
