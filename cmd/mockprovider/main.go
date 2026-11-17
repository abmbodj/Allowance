package main

import (
	"cmp"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/abmbodj/allowance/internal/mockprovider"
)

func main() {
	addr := cmp.Or(os.Getenv("MOCK_ADDR"), ":9090")
	cfg := mockprovider.Config{
		TTFB:       duration("MOCK_DELAY"),
		Chunks:     10,
		ChunkDelay: duration("MOCK_CHUNK_DELAY"),
	}
	if v := os.Getenv("MOCK_CHUNKS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			log.Fatalf("MOCK_CHUNKS: want a non-negative integer, got %q", v)
		}
		cfg.Chunks = n
	}

	srv := &http.Server{Addr: addr, Handler: mockprovider.New(cfg), ReadHeaderTimeout: 10 * time.Second}
	log.Printf("mock provider listening on %s (ttfb=%s chunks=%d chunk_delay=%s)", addr, cfg.TTFB, cfg.Chunks, cfg.ChunkDelay)
	log.Fatal(srv.ListenAndServe())
}

func duration(key string) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		log.Fatalf("%s: want a non-negative duration like 200ms, got %q", key, v)
	}
	return d
}
