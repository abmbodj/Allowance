package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/abmbodj/allowance/internal/gateway"
)

func main() {
	addr, cfg, err := loadConfig(os.Getenv)
	if err != nil {
		slog.Error("invalid config", "err", err)
		os.Exit(1)
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           gateway.New(cfg),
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
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			slog.Warn("shutdown cut off in-flight requests", "err", err)
		}
	}()

	slog.Info("gateway listening", "addr", addr, "upstream", cfg.UpstreamBaseURL, "apps", len(cfg.AppKeys))
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		slog.Error("server failed", "err", err)
		os.Exit(1)
	}
	// ListenAndServe returns as soon as Shutdown starts; wait for in-flight streams to drain.
	<-drained
}

func loadConfig(getenv func(string) string) (string, gateway.Config, error) {
	cfg := gateway.Config{
		UpstreamBaseURL: cmp.Or(getenv("OPENAI_BASE_URL"), "https://api.openai.com"),
		UpstreamKey:     getenv("OPENAI_API_KEY"),
	}
	u, err := url.Parse(cfg.UpstreamBaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", cfg, fmt.Errorf("OPENAI_BASE_URL must be an http(s) URL, got %q", cfg.UpstreamBaseURL)
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", cfg, fmt.Errorf("OPENAI_BASE_URL must be an origin such as https://api.openai.com, got %q: drop the path, query and fragment because the gateway appends /v1/chat/completions", cfg.UpstreamBaseURL)
	}
	if cfg.UpstreamKey == "" {
		return "", cfg, errors.New("OPENAI_API_KEY is required")
	}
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
