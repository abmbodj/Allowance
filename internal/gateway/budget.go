package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/openai"
)

// settlement is the design's table: usage seen is charged as reported; no upstream response
// or a non-2xx status is charged nothing; anything else keeps the reservation.
func settlement(status int, out outcome, m *openai.Meter) (budget.Charge, string) {
	if u, ok := m.Usage(); ok {
		return budget.Actual(u), "actual"
	}
	if out == outcomeUpstreamUnavailable || status < 200 || status > 299 {
		return budget.Nothing(), "nothing"
	}
	return budget.Reserved(), "reserved"
}

// settleTimeout covers Settle's three attempts over about two seconds.
const settleTimeout = 10 * time.Second

func settle(h *budget.Hold, c budget.Charge, who []any) {
	ctx, cancel := context.WithTimeout(context.Background(), settleTimeout)
	defer cancel()
	err := h.Settle(ctx, c)
	switch {
	case errors.Is(err, budget.ErrBoundViolated):
		slog.Error("budget settle", append(who, "err", err)...)
	case err != nil:
		slog.Warn("budget settle failed, the hold expires charged in full", append(who, "err", err)...)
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
