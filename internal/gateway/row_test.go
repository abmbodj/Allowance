package gateway

import (
	"testing"
	"time"

	"github.com/abmbodj/allowance/internal/budget"
)

func TestNewRow_NoAttemptHasNoPreOverhead(t *testing.T) {
	start := time.Now()
	times := requestTimes{start: start, bodyRead: start.Add(time.Millisecond), end: start.Add(2 * time.Millisecond), filter: time.Microsecond}
	if got := newRow(requestFacts{times: times}, budget.Receipt{}).Overhead; got != time.Microsecond {
		t.Fatalf("overhead %v for a request no attempt left, want only the metering time", got)
	}
}

func TestNewRow_UsageThatSettleKeptAsReservedIsLabelledReserved(t *testing.T) {
	rec := budget.Receipt{HoldID: "0123456789abcdef0123456789abcdef", Tier: "free", Reserved: 300, Charged: 300, Result: budget.Settled}
	row := newRow(requestFacts{charge: "actual"}, rec)
	if row.Charge != "reserved" || row.Usage != nil || row.CostNanos != nil {
		t.Fatalf("row charge %q usage %v cost %v, want reserved with no usage or cost", row.Charge, row.Usage, row.CostNanos)
	}
	u := budget.Usage{Output: 1}
	rec.Usage, rec.Cost, rec.Charged = &u, 5, 5
	if row := newRow(requestFacts{charge: "actual"}, rec); row.Charge != "actual" || row.CostNanos == nil || *row.CostNanos != 5 {
		t.Fatalf("row %+v, want actual with cost 5", row)
	}
}
