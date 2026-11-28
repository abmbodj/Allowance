package main

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/gateway"
	"github.com/abmbodj/allowance/internal/provider"
)

func TestLoadBudgetEnv(t *testing.T) {
	for _, tc := range []struct {
		redis, policy string
		ok            bool
	}{
		{"", "", true},
		{"redis://localhost:6379", "policy.yaml", true},
		{"redis://localhost:6379", "", false},
		{"", "policy.yaml", false},
	} {
		env := map[string]string{"REDIS_URL": tc.redis, "ALLOWANCE_POLICY": tc.policy}
		if _, _, err := loadBudgetEnv(func(k string) string { return env[k] }); (err == nil) != tc.ok {
			t.Errorf("REDIS_URL=%q ALLOWANCE_POLICY=%q: err = %v, want accepted = %v", tc.redis, tc.policy, err, tc.ok)
		}
	}
}

func TestLoadLedgerEnv(t *testing.T) {
	for _, tc := range []struct {
		db      string
		budgets bool
		ok      bool
	}{
		{"", false, true},
		{"", true, true},
		{"postgres://localhost/allowance", true, true},
		{"postgres://localhost/allowance", false, false},
	} {
		env := map[string]string{"DATABASE_URL": tc.db}
		if _, err := loadLedgerEnv(func(k string) string { return env[k] }, tc.budgets); (err == nil) != tc.ok {
			t.Errorf("DATABASE_URL=%q budgets=%v: err = %v, want accepted = %v", tc.db, tc.budgets, err, tc.ok)
		}
	}
}

// The production policy ships with every deploy, so a mistake in it must fail here and not
// on the instance.
func TestProdPolicyParses(t *testing.T) {
	data, err := os.ReadFile("../../deploy/prod/policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := budget.ParsePolicy(data); err != nil {
		t.Fatal(err)
	}
}

func TestOpenBudgetFailsFast(t *testing.T) {
	const example = "../../config/policy.example.yaml"
	bad := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(bad, []byte("models: {}\napps: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	anthropic := filepath.Join(t.TempDir(), "anthropic.yaml")
	if err := os.WriteFile(anthropic, []byte(`
models:
  m: {provider: anthropic, input: "1", output: "1", image_token_cap: 1, segment_overhead_tokens: 0, base_overhead_tokens: 0}
apps:
  riven:
    default_tier: free
    tiers:
      free:
        rate: {requests: 1, per: 1s, burst: 1}
        daily_cap: "1"
        monthly_cap: "1"
        completion_tokens: {default: 1, max: 1}
        models: [m]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, policy string
		apps         map[string]string
		want         string
	}{
		{"missing policy file", "nope.yaml", map[string]string{"k": "riven"}, "ALLOWANCE_POLICY"},
		{"invalid policy", bad, map[string]string{"k": "riven"}, "at least one app"},
		{"app without a policy", example, map[string]string{"k": "riven", "k2": "locy"}, `"locy"`},
		{"provider without an endpoint", anthropic, map[string]string{"k": "riven"}, `provider "anthropic"`},
		{"Redis unreachable", example, map[string]string{"k": "riven"}, "unreachable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := openBudget(t.Context(), "redis://127.0.0.1:1", tc.policy, gateway.Config{AppKeys: tc.apps, Providers: map[string]provider.Endpoint{"openai": {}}})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one mentioning %s", err, tc.want)
			}
		})
	}
}

func TestParseAppKeys(t *testing.T) {
	got, err := parseAppKeys("riven:k1, locy:k:2")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"k1": "riven", "k:2": "locy"}; !maps.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	for _, bad := range []string{"", "riven", "riven:", ":k1", "riven:k1,", "riven:k1,locy:k1"} {
		if _, err := parseAppKeys(bad); err == nil {
			t.Errorf("parseAppKeys(%q) accepted bad input", bad)
		}
	}
}

func TestLoadConfigBaseURL(t *testing.T) {
	cases := []struct {
		url string
		ok  bool
	}{
		{"https://api.openai.com", true},
		{"https://api.openai.com/", true},
		{"http://127.0.0.1:9090", true},
		{"https://api.openai.com/v1", false},
		{"http://127.0.0.1:9090/v1/", false},
		{"https://api.openai.com/?beta=1", false},
		{"https://api.openai.com/#frag", false},
		{"ftp://api.openai.com", false},
	}
	for _, tc := range cases {
		env := map[string]string{"OPENAI_BASE_URL": tc.url, "OPENAI_API_KEY": "sk", "GATEWAY_APP_KEYS": "riven:k1"}
		_, _, err := loadConfig(func(k string) string { return env[k] })
		if (err == nil) != tc.ok {
			t.Errorf("OPENAI_BASE_URL=%q: err = %v, want accepted = %v", tc.url, err, tc.ok)
		}
	}
}

func TestLoadConfigConfiguresTranslatedProvidersOnlyWithAKey(t *testing.T) {
	env := map[string]string{"OPENAI_API_KEY": "sk", "GATEWAY_APP_KEYS": "riven:k1"}
	getenv := func(k string) string { return env[k] }
	if _, cfg, err := loadConfig(getenv); err != nil || len(cfg.Providers) != 1 {
		t.Fatalf("providers %v, err %v; want openai alone", cfg.Providers, err)
	}
	env["ANTHROPIC_API_KEY"] = "sk-ant"
	_, cfg, err := loadConfig(getenv)
	if want := (provider.Endpoint{Kind: provider.Anthropic, BaseURL: "https://api.anthropic.com", Key: "sk-ant"}); err != nil || cfg.Providers["anthropic"] != want {
		t.Fatalf("anthropic %+v, err %v; want %+v", cfg.Providers["anthropic"], err, want)
	}
	env["GEMINI_API_KEY"] = "g-key"
	_, cfg, err = loadConfig(getenv)
	if want := (provider.Endpoint{Kind: provider.Gemini, BaseURL: "https://generativelanguage.googleapis.com", Key: "g-key"}); err != nil || cfg.Providers["gemini"] != want {
		t.Fatalf("gemini %+v, err %v; want %+v", cfg.Providers["gemini"], err, want)
	}
	env["ANTHROPIC_BASE_URL"] = "https://api.anthropic.com/v1"
	if _, _, err := loadConfig(getenv); err == nil || !strings.Contains(err.Error(), "ANTHROPIC_BASE_URL") {
		t.Fatalf("a base URL with a path: err %v", err)
	}
}

// drainRun serves a handler that blocks until released, starts a request to it, then runs
// drain with the given server timeout. It reports whether the handler had finished when
// wait ran.
func drainRun(t *testing.T, serverTimeout time.Duration, release func(chan struct{}), wait func(context.Context) error) bool {
	t.Helper()
	var finished atomic.Bool
	entered, hold := make(chan struct{}), make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-hold
		finished.Store(true)
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	go http.Get("http://" + ln.Addr().String())
	<-entered

	var sawDone atomic.Bool
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		drain(srv, func(ctx context.Context) error {
			sawDone.Store(finished.Load())
			return wait(ctx)
		}, serverTimeout, time.Second)
	}()
	release(hold)
	<-drained
	return sawDone.Load()
}

func TestDrainWaitsForSettlesOnlyAfterTheServerDrained(t *testing.T) {
	var waited atomic.Bool
	sawDone := drainRun(t, 5*time.Second, func(hold chan struct{}) {
		time.Sleep(100 * time.Millisecond)
		close(hold)
	}, func(context.Context) error { waited.Store(true); return nil })
	if !waited.Load() || !sawDone {
		t.Fatalf("wait ran = %t, handler finished before it = %t, want Shutdown to drain the handler first", waited.Load(), sawDone)
	}
}

func TestDrainStillWaitsWhenShutdownTimesOut(t *testing.T) {
	var waited atomic.Bool
	sawDone := drainRun(t, 50*time.Millisecond, func(hold chan struct{}) {
		time.AfterFunc(300*time.Millisecond, func() { close(hold) })
	}, func(ctx context.Context) error {
		waited.Store(true)
		return errors.New("1 budgeted requests have not settled")
	})
	if !waited.Load() || sawDone {
		t.Fatalf("wait ran = %t, handler finished before it = %t, want wait to run with the handler still open", waited.Load(), sawDone)
	}
}

func TestLoadPprofAddr(t *testing.T) {
	for _, tc := range []struct {
		addr, want string
		ok         bool
	}{
		{"", "", true},
		{"127.0.0.1:6060", "127.0.0.1:6060", true},
		{"localhost:6060", "localhost:6060", true},
		{"[::1]:6060", "[::1]:6060", true},
		{":6060", "", false},
		{"0.0.0.0:6060", "", false},
		{"10.0.0.5:6060", "", false},
		{"127.0.0.1", "", false},
	} {
		got, err := loadPprofAddr(func(string) string { return tc.addr })
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("PPROF_ADDR=%q: got %q, err %v; want %q, accepted = %v", tc.addr, got, err, tc.want, tc.ok)
		}
	}
}

func TestServePprof(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	if err := servePprof(taken.Addr().String()); err == nil {
		t.Fatalf("servePprof on taken %s: got nil, want the bind error", taken.Addr())
	}

	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	free.Close()
	if err := servePprof(addr); err != nil {
		t.Fatalf("servePprof on free %s: %v", addr, err)
	}
	res, err := http.Get("http://" + addr + "/debug/pprof/cmdline")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /debug/pprof/cmdline: status %d, want 200", res.StatusCode)
	}
}
