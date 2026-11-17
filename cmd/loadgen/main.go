// Command loadgen drives the local compose stack and checks that, per tier, the ledger,
// the Prometheus cost counter and its own tally of the usage it read all agree.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

type user struct{ id, app, key, tier string }

// tally is one tier's spend as loadgen saw it, in nano-dollars.
type tally struct {
	admitted, refused int
	nanos             int64
}

func main() {
	gateway := flag.String("gateway", "http://localhost:8080", "gateway origin")
	metricsURL := flag.String("metrics", "http://localhost:9464/metrics", "gateway metrics endpoint")
	db := flag.String("db", "postgres://allowance:allowance@localhost:55432/allowance?sslmode=disable", "ledger database")
	keys := flag.String("keys", "riven:riven-local-key,locy:locy-local-key", "app:key pairs")
	users := flag.Int("users", 30, "end users, alternating free and supporter")
	requests := flag.Int("requests", 1200, "requests to send")
	rps := flag.Int("rps", 40, "requests per second")
	inNanos := flag.Int64("input-nanos", 750, "policy price per input token, nano-dollars")
	outNanos := flag.Int64("output-nanos", 4500, "policy price per output token, nano-dollars")
	flag.Parse()

	var apps [][2]string
	for pair := range strings.SplitSeq(*keys, ",") {
		app, key, _ := strings.Cut(pair, ":")
		apps = append(apps, [2]string{app, key})
	}
	run := fmt.Sprintf("lg%d", time.Now().Unix())
	var all []user
	for i := range *users {
		u := user{id: fmt.Sprintf("%s-%02d", run, i), tier: "free"}
		if i%2 == 1 {
			u.tier = "supporter"
		}
		u.app, u.key = apps[i%len(apps)][0], apps[i%len(apps)][1]
		pushTier(*gateway, u)
		all = append(all, u)
	}

	before := scrape(*metricsURL)
	tallies := map[string]*tally{"free": {}, "supporter": {}}
	var mu sync.Mutex
	var wg sync.WaitGroup
	tick := time.NewTicker(time.Second / time.Duration(*rps))
	for i := range *requests {
		<-tick.C
		u := all[rand.IntN(len(all))]
		wg.Go(func() {
			admitted, in, out := send(*gateway, u, i)
			mu.Lock()
			defer mu.Unlock()
			t := tallies[u.tier]
			if !admitted {
				t.refused++
				return
			}
			t.admitted++
			t.nanos += in**inNanos + out**outNanos
		})
	}
	wg.Wait()
	tick.Stop()

	admitted := tallies["free"].admitted + tallies["supporter"].admitted
	var after map[string]float64
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(500 * time.Millisecond) {
		after = scrape(*metricsURL)
		settled := after["settles"] - before["settles"]
		if int(settled) == admitted && after["buffered"] == 0 && after["oldest"] == 0 {
			break
		}
		if time.Now().After(deadline) {
			log.Fatalf("ledger did not drain: %v of %d settles, %v rows buffered, oldest %vs", settled, admitted, after["buffered"], after["oldest"])
		}
	}

	ledger := queryLedger(*db, run)
	fmt.Printf("run %s: %d requests, %d admitted\n", run, *requests, admitted)
	fmt.Printf("%-10s %9s %8s %12s %16s %16s %16s  %s\n", "tier", "admitted", "refused", "ledger_rows", "loadgen_usd", "ledger_usd", "prometheus_usd", "agree")
	ok := true
	for _, tier := range []string{"free", "supporter"} {
		t, l := tallies[tier], ledger[tier]
		prom := after["cost:"+tier] - before["cost:"+tier]
		agree := l.rows == t.admitted && l.nanos == t.nanos && math.Abs(prom-float64(l.nanos)/1e9) <= 1e-6
		ok = ok && agree
		fmt.Printf("%-10s %9d %8d %12d %16.9f %16.9f %16.9f  %v\n", tier, t.admitted, t.refused, l.rows,
			float64(t.nanos)/1e9, float64(l.nanos)/1e9, prom, agree)
	}
	if !ok {
		fmt.Println("FAIL: ledger, Prometheus and loadgen disagree")
		os.Exit(1)
	}
	fmt.Println("PASS: ledger, Prometheus and loadgen agree per tier")
}

func pushTier(gateway string, u user) {
	req, _ := http.NewRequest(http.MethodPut, gateway+"/v1/end-users/"+u.id+"/tier", strings.NewReader(`{"tier":"`+u.tier+`","version":1}`))
	req.Header.Set("Authorization", "Bearer "+u.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		log.Fatalf("tier push for %s: status %d", u.id, resp.StatusCode)
	}
}

// send makes one request with a varied prompt and output limit. A tenth of streams hang up
// after the first event. It returns whether the gateway admitted the request and the usage
// the provider reported, read from the mock's X-Mock-Usage header, which arrives first.
func send(gateway string, u user, i int) (bool, int64, int64) {
	stream := i%2 == 0
	body := fmt.Sprintf(`{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"%s"}],"max_completion_tokens":%d,"stream":%t}`,
		strings.Repeat("x", rand.IntN(400)), 1+rand.IntN(64), stream)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gateway+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+u.key)
	req.Header.Set("X-End-User-ID", u.id)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, resp.Body)
		return false, 0, 0
	}
	in, out, ok := strings.Cut(resp.Header.Get("X-Mock-Usage"), ",")
	if !ok {
		log.Fatalf("admitted response without X-Mock-Usage")
	}
	if stream && rand.IntN(10) == 0 {
		bufio.NewReader(resp.Body).ReadString('\n')
		cancel()
	} else if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		log.Fatalf("reading response: %v", err)
	}
	return true, atoi(in), atoi(out)
}

func atoi(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		log.Fatal(err)
	}
	return n
}

// scrape reads the gateway's counters: cost per tier summed over apps and models, settles,
// and the ledger's buffer gauges.
func scrape(url string) map[string]float64 {
	resp, err := http.Get(url)
	if err != nil {
		log.Fatal(err)
	}
	defer resp.Body.Close()
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(resp.Body)
	if err != nil {
		log.Fatal(err)
	}
	got := map[string]float64{}
	for _, m := range families["allowance_cost_dollars_total"].GetMetric() {
		for _, l := range m.GetLabel() {
			if l.GetName() == "tier" {
				got["cost:"+l.GetValue()] += m.GetCounter().GetValue()
			}
		}
	}
	for _, m := range families["allowance_settles_total"].GetMetric() {
		got["settles"] += m.GetCounter().GetValue()
	}
	for _, m := range families["allowance_ledger_buffered_rows"].GetMetric() {
		got["buffered"] = m.GetGauge().GetValue()
	}
	for _, m := range families["allowance_ledger_oldest_unwritten_seconds"].GetMetric() {
		got["oldest"] = m.GetGauge().GetValue()
	}
	return got
}

type ledgerTier struct {
	rows  int
	nanos int64
}

func queryLedger(url, run string) map[string]ledgerTier {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, `select tier, count(*), coalesce(sum(cost_nanos), 0)::bigint
from allowance.requests where end_user like $1 group by tier`, run+"-%")
	if err != nil {
		log.Fatal(err)
	}
	out := map[string]ledgerTier{}
	for rows.Next() {
		var tier string
		var t ledgerTier
		if err := rows.Scan(&tier, &t.rows, &t.nanos); err != nil {
			log.Fatal(err)
		}
		out[tier] = t
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
	return out
}
