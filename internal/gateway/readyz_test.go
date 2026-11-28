package gateway_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/abmbodj/allowance/internal/gateway"
	"github.com/abmbodj/allowance/internal/ledger"
	"github.com/abmbodj/allowance/internal/mockprovider"
)

// closedAddr returns a loopback address that refuses connections.
func closedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

func readyz(t *testing.T, cfg gateway.Config) (int, string) {
	t.Helper()
	resp, err := http.Get(serve(t, gateway.New(cfg)).URL + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(body))
}

func TestReadyz_NamesTheDependencyThatDoesNotAnswer(t *testing.T) {
	upstream := mockprovider.New(mockprovider.Config{})
	live := budgetConfig(t, upstream, newRedis(t, redisURL(t)))
	if code, body := readyz(t, live); code != http.StatusOK || body != "ok" {
		t.Fatalf("Redis up, no ledger: %d %q, want 200 ok", code, body)
	}

	dead := redis.NewClient(&redis.Options{Addr: closedAddr(t), MaxRetries: -1})
	t.Cleanup(func() { dead.Close() })
	down := budgetConfig(t, upstream, dead)
	if code, body := readyz(t, down); code != http.StatusServiceUnavailable || body != "redis unreachable" {
		t.Fatalf("Redis down: %d %q, want 503 redis unreachable", code, body)
	}

	w, err := ledger.Open(context.Background(), "postgres://allowance@"+closedAddr(t)+"/allowance?sslmode=disable", prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close(context.Background()) })
	live.Ledger = w
	live.Metrics = prometheus.NewRegistry()
	if code, body := readyz(t, live); code != http.StatusServiceUnavailable || body != "ledger database unreachable" {
		t.Fatalf("ledger database down: %d %q, want 503 ledger database unreachable", code, body)
	}
}
