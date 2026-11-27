package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/gateway"
	"github.com/abmbodj/allowance/internal/ledger"
	"github.com/abmbodj/allowance/internal/provider"
)

func main() {
	addr, cfg, err := loadConfig(os.Getenv)
	if err != nil {
		slog.Error("invalid config", "err", err)
		os.Exit(1)
	}
	redisURL, policyPath, err := loadBudgetEnv(os.Getenv)
	if err != nil {
		slog.Error("invalid config", "err", err)
		os.Exit(1)
	}
	dbURL, err := loadLedgerEnv(os.Getenv, redisURL != "")
	if err != nil {
		slog.Error("invalid config", "err", err)
		os.Exit(1)
	}
	if redisURL == "" {
		slog.Warn("BUDGETS DISABLED: REDIS_URL and ALLOWANCE_POLICY are unset, so requests pass through with no spend limit")
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cfg.Budget, cfg.Policy, err = openBudget(ctx, redisURL, policyPath, cfg)
		cancel()
		if err != nil {
			slog.Error("budget setup failed", "err", err)
			os.Exit(1)
		}
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	cfg.Metrics = reg
	switch {
	case dbURL != "":
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cfg.Ledger, err = ledger.Open(ctx, dbURL, reg)
		cancel()
		if err != nil {
			slog.Error("ledger setup failed", "err", err)
			os.Exit(1)
		}
	case redisURL != "":
		slog.Warn("LEDGER DISABLED: DATABASE_URL is unset, so request costs are not recorded in Postgres")
	}
	metricsAddr := cmp.Or(os.Getenv("METRICS_ADDR"), ":9464")
	if metricsAddr != "off" {
		// A separate listener keeps metrics off the public port.
		ms := &http.Server{Addr: metricsAddr, Handler: promhttp.HandlerFor(reg, promhttp.HandlerOpts{}), ReadHeaderTimeout: 10 * time.Second}
		go func() {
			if err := ms.ListenAndServe(); err != nil {
				slog.Error("metrics listener failed", "addr", metricsAddr, "err", err)
				os.Exit(1)
			}
		}()
	}

	pprofAddr, err := loadPprofAddr(os.Getenv)
	if err != nil {
		slog.Error("invalid config", "err", err)
		os.Exit(1)
	}
	if pprofAddr != "" {
		if err := servePprof(pprofAddr); err != nil {
			slog.Error("pprof listener failed", "addr", pprofAddr, "err", err)
			os.Exit(1)
		}
	}

	gw := gateway.New(cfg)
	srv := &http.Server{
		Addr:              addr,
		Handler:           gw,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		slog.Info("shutting down")
		drain(srv, gw.Wait, serverDrainTimeout, settleDrainTimeout)
		ledgerCtx, cancel := context.WithTimeout(context.Background(), ledgerCloseTimeout)
		defer cancel()
		if err := cfg.Ledger.Close(ledgerCtx); err != nil {
			slog.Error("ledger rows lost at shutdown", "err", err)
		}
	}()

	slog.Info("gateway listening", "addr", addr, "metrics", metricsAddr, "ledger", cfg.Ledger != nil, "upstream", cfg.Providers["openai"].BaseURL, "apps", len(cfg.AppKeys), "budgets", cfg.Budget != nil)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		slog.Error("server failed", "err", err)
		os.Exit(1)
	}
	// ListenAndServe returns as soon as Shutdown starts; wait for in-flight streams to drain.
	<-drained
}

// The three shutdown budgets sum to 55 seconds. The deployment's stop grace period must
// cover them, or the process is killed mid-drain.
const (
	serverDrainTimeout = 30 * time.Second
	settleDrainTimeout = 15 * time.Second
	ledgerCloseTimeout = 10 * time.Second
)

// drain stops srv, then waits for every admitted request to settle. The order is the
// point: Wait covers only requests the server has let finish or that are already admitted,
// so it must run after Shutdown has stopped new ones. A Shutdown that times out leaves
// streams running, and Wait then reports how many holds will expire charged in full.
func drain(srv *http.Server, wait func(context.Context) error, serverTimeout, settleTimeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), serverTimeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		slog.Warn("shutdown cut off in-flight requests", "err", err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), settleTimeout)
	defer cancel()
	if err := wait(ctx); err != nil {
		slog.Error("shutdown left budget holds unsettled; they expire charged in full", "err", err)
	}
}

// endpoints are the providers main can configure, each from <PREFIX>_BASE_URL and
// <PREFIX>_API_KEY. OpenAI's key is required. Any other provider is configured only when
// its key is set, and a policy that prices a model on one that is not fails startup.
var endpoints = []struct {
	name, prefix string
	kind         provider.Kind
	base         string
}{
	{"openai", "OPENAI", provider.OpenAI, "https://api.openai.com"},
	{"anthropic", "ANTHROPIC", provider.Anthropic, "https://api.anthropic.com"},
	{"gemini", "GEMINI", provider.Gemini, "https://generativelanguage.googleapis.com"},
}

func loadConfig(getenv func(string) string) (string, gateway.Config, error) {
	cfg := gateway.Config{Providers: map[string]provider.Endpoint{}}
	for _, ep := range endpoints {
		e := provider.Endpoint{Kind: ep.kind, BaseURL: cmp.Or(getenv(ep.prefix+"_BASE_URL"), ep.base), Key: getenv(ep.prefix + "_API_KEY")}
		if e.Key == "" {
			if ep.kind == provider.OpenAI {
				return "", cfg, errors.New("OPENAI_API_KEY is required")
			}
			continue
		}
		u, err := url.Parse(e.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", cfg, fmt.Errorf("%s_BASE_URL must be an http(s) URL, got %q", ep.prefix, e.BaseURL)
		}
		if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return "", cfg, fmt.Errorf("%s_BASE_URL must be an origin such as %s, got %q: drop the path, query and fragment because the gateway appends the API path", ep.prefix, ep.base, e.BaseURL)
		}
		cfg.Providers[ep.name] = e
	}
	var err error
	cfg.AppKeys, err = parseAppKeys(getenv("GATEWAY_APP_KEYS"))
	if err != nil {
		return "", cfg, err
	}
	return cmp.Or(getenv("GATEWAY_ADDR"), ":8080"), cfg, nil
}

// parseAppKeys reads "app:key,app:key" into a key-to-app map. Errors never echo key material.
func parseAppKeys(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("GATEWAY_APP_KEYS is required, as app:key,app:key")
	}
	keys := map[string]string{}
	for i, entry := range strings.Split(raw, ",") {
		app, key, ok := strings.Cut(strings.TrimSpace(entry), ":")
		if !ok || app == "" || key == "" {
			return nil, fmt.Errorf("GATEWAY_APP_KEYS entry %d is not app:key", i+1)
		}
		if other, dup := keys[key]; dup {
			return nil, fmt.Errorf("GATEWAY_APP_KEYS gives apps %q and %q the same key", other, app)
		}
		keys[key] = app
	}
	return keys, nil
}

// loadPprofAddr returns PPROF_ADDR, which is off when empty. Profiles expose internals, so
// the listener must bind a loopback address.
func loadPprofAddr(getenv func(string) string) (string, error) {
	addr := getenv("PPROF_ADDR")
	if addr == "" {
		return "", nil
	}
	host, _, err := net.SplitHostPort(addr)
	if ip := net.ParseIP(host); err != nil || (host != "localhost" && (ip == nil || !ip.IsLoopback())) {
		return "", fmt.Errorf("PPROF_ADDR must be a loopback host:port such as 127.0.0.1:6060, got %q", addr)
	}
	return addr, nil
}

// servePprof binds addr before it returns, so a taken port fails startup instead of
// leaving a gateway that cannot be profiled. WriteTimeout must outlast the longest
// profile requested.
func servePprof(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, WriteTimeout: 2 * time.Minute, IdleTimeout: 2 * time.Minute}
	go func() { slog.Error("pprof listener stopped", "addr", addr, "err", srv.Serve(ln)) }()
	return nil
}

// loadBudgetEnv returns REDIS_URL and ALLOWANCE_POLICY, which turn budgets on together.
func loadBudgetEnv(getenv func(string) string) (string, string, error) {
	redisURL, policyPath := getenv("REDIS_URL"), getenv("ALLOWANCE_POLICY")
	if (redisURL == "") != (policyPath == "") {
		return "", "", errors.New("REDIS_URL and ALLOWANCE_POLICY must be set together, or both left unset to run without budgets")
	}
	return redisURL, policyPath, nil
}

// loadLedgerEnv returns DATABASE_URL, which needs budgets: the ledger records budget charges.
func loadLedgerEnv(getenv func(string) string, budgets bool) (string, error) {
	dbURL := getenv("DATABASE_URL")
	if dbURL != "" && !budgets {
		return "", errors.New("DATABASE_URL requires budgets: the ledger records budget charges. Set REDIS_URL and ALLOWANCE_POLICY, or unset DATABASE_URL")
	}
	return dbURL, nil
}

// openBudget loads the policy and connects to Redis, failing on anything that would let a
// request through unbudgeted or let Redis drop a charge.
func openBudget(ctx context.Context, redisURL, policyPath string, cfg gateway.Config) (*budget.Budget, *budget.Policy, error) {
	data, err := os.ReadFile(policyPath)
	if err != nil {
		return nil, nil, fmt.Errorf("ALLOWANCE_POLICY: %w", err)
	}
	policy, err := budget.ParsePolicy(data)
	if err != nil {
		return nil, nil, fmt.Errorf("ALLOWANCE_POLICY %s: %w", policyPath, err)
	}
	for _, app := range cfg.AppKeys {
		if !policy.HasApp(app) {
			return nil, nil, fmt.Errorf("GATEWAY_APP_KEYS names app %q, which has no entry under apps in %s", app, policyPath)
		}
	}
	for _, name := range policy.Providers() {
		if _, ok := cfg.Providers[name]; !ok {
			return nil, nil, fmt.Errorf("%s prices models on provider %q, which has no configured endpoint", policyPath, name)
		}
	}
	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, nil, fmt.Errorf("REDIS_URL: %w", err)
	}
	rdb := redis.NewClient(opt)
	if err := checkRedis(ctx, rdb); err != nil {
		rdb.Close()
		return nil, nil, err
	}
	return budget.New(budget.Config{Redis: rdb, Policy: policy}), policy, nil
}

func checkRedis(ctx context.Context, rdb *redis.Client) error {
	if err := rdb.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("REDIS_URL: Redis is unreachable: %w", err)
	}
	got, err := rdb.ConfigGet(ctx, "maxmemory-policy").Result()
	var reply redis.Error
	switch {
	case errors.As(err, &reply):
		slog.Warn("could not read Redis maxmemory-policy; it must be noeviction or budgets can be lost", "err", err)
	case err != nil:
		return fmt.Errorf("REDIS_URL: %w", err)
	case got["maxmemory-policy"] != "noeviction":
		// An evicted counter or hold erases charges, so only noeviction keeps the cap.
		return fmt.Errorf("redis maxmemory-policy is %q; set it to noeviction", got["maxmemory-policy"])
	}
	return nil
}
