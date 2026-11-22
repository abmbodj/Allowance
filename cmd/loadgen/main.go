// Command loadgen drives the local compose stack and checks that, per tier, the ledger,
// the Prometheus cost counter and its own tally of the usage it read all agree.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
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

// tally is one tier's spend as loadgen saw it, in nano-dollars. Failed requests were
// admitted but not served. One whose body broke after its usage is priced by that usage,
// as the gateway charged it; any other has no usage to price it by.
type tally struct {
	admitted, refused, failed int
	nanos                     int64
}

// reply is what loadgen saw of one request. A request it hung up on early is served.
// priced is set when loadgen knows the usage the gateway charged.
type reply struct {
	admitted, served, priced bool
	model                    string
	in, out                  int64
}

func main() {
	gateway := flag.String("gateway", "http://localhost:8080", "gateway origin")
	metricsURL := flag.String("metrics", "http://localhost:9464/metrics", "gateway metrics endpoint")
	db := flag.String("db", "postgres://allowance:allowance@localhost:55432/allowance?sslmode=disable", "ledger database")
	keys := flag.String("keys", "riven:riven-local-key,locy:locy-local-key", "app:key pairs")
	users := flag.Int("users", 30, "end users, alternating free and supporter")
	requests := flag.Int("requests", 1200, "requests to send")
	rps := flag.Int("rps", 40, "requests per second")
	priceList := flag.String("prices", "gpt-5.4-mini=750:4500,claude-haiku-4-5=1000:5000,gemini-2.5-flash=300:2500",
		"model=input:output policy prices per token, nano-dollars")
	hangup := flag.Float64("hangup", 0.1, "fraction of streams served by the OpenAI mock that hang up after the first event")
	minSuccess := flag.Float64("min-success", 0, "fail when fewer than this fraction of admitted requests are served")
	flag.Parse()

	prices := map[string][2]int64{}
	for entry := range strings.SplitSeq(*priceList, ",") {
		m, p, _ := strings.Cut(entry, "=")
		in, out, _ := strings.Cut(p, ":")
		prices[m] = [2]int64{atoi(in), atoi(out)}
	}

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
	servedBy := map[string]int{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	tick := time.NewTicker(time.Second / time.Duration(*rps))
	for i := range *requests {
		<-tick.C
		u := all[rand.IntN(len(all))]
		wg.Go(func() {
			r := send(*gateway, u, i, *hangup)
			mu.Lock()
			defer mu.Unlock()
			t := tallies[u.tier]
			switch {
			case !r.admitted:
				t.refused++
				return
			case !r.served:
				t.failed++
			default:
				servedBy[r.model]++
			}
			if r.priced {
				p, ok := prices[r.model]
				if !ok {
					log.Fatalf("served by %q, which -prices does not price", r.model)
				}
				t.nanos += r.in*p[0] + r.out*p[1]
			}
			t.admitted++
		})
	}
	wg.Wait()
	tick.Stop()

	admitted := tallies["free"].admitted + tallies["supporter"].admitted
	failed := tallies["free"].failed + tallies["supporter"].failed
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
	fmt.Printf("run %s: %d requests, %d admitted, %d failed; success ratio %.2f%% of admitted\n",
		run, *requests, admitted, failed, 100*float64(admitted-failed)/float64(max(admitted, 1)))
	fmt.Printf("served by model: %v\n", servedBy)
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
	if !succeeded(admitted, failed, *minSuccess) {
		fmt.Printf("FAIL: success ratio below -min-success %.2f%%\n", 100**minSuccess)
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

// send makes one request with a varied prompt and output limit. A 429 with a budget
// refusal code is a refusal. Any other status, a 429 relayed from upstream after
// admission included, or a broken body is a failed admitted request. The OpenAI mock's
// X-Mock-Usage header arrives first, so that many of the streams it serves hang up after
// the first event. Translated providers do not pass the header on, so a request they
// serve is read in full and priced by the usage the gateway reported in the body.
func send(gateway string, u user, i int, hangup float64) reply {
	stream, options := i%2 == 0, ""
	if stream {
		options = `,"stream_options":{"include_usage":true}`
	}
	body := fmt.Sprintf(`{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"%s"}],"max_completion_tokens":%d,"stream":%t%s}`,
		strings.Repeat("x", rand.IntN(400)), 1+rand.IntN(64), stream, options)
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
	r := reply{admitted: true, model: resp.Header.Get("X-Allowance-Model")}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode == http.StatusTooManyRequests && refusal(raw) {
			return reply{}
		}
		return r
	}
	if in, out, ok := strings.Cut(resp.Header.Get("X-Mock-Usage"), ","); ok {
		if stream && rand.Float64() < hangup {
			bufio.NewReader(resp.Body).ReadString('\n')
			cancel()
		} else if raw, err := io.ReadAll(resp.Body); err != nil {
			// The gateway charged the usage chunk if it came before the break.
			_, _, r.priced = bodyUsage(raw, r.model)
			r.in, r.out = atoi(in), atoi(out)
			return r
		}
		r.served, r.priced, r.in, r.out = true, true, atoi(in), atoi(out)
		return r
	}
	raw, err := io.ReadAll(resp.Body)
	r.in, r.out, r.priced = bodyUsage(raw, r.model)
	if err != nil {
		return r
	}
	if !r.priced {
		log.Fatalf("%s served a response with no X-Mock-Usage and no usage in its body", r.model)
	}
	r.served = true
	return r
}

// refusal is a 429 body with one of the budget's refusal codes, as opposed to an
// upstream's 429 relayed after admission.
func refusal(raw []byte) bool {
	var e struct {
		Error struct{ Code string }
	}
	json.Unmarshal(raw, &e)
	return e.Error.Code == "rate_limited" || e.Error.Code == "daily_budget_exceeded" || e.Error.Code == "monthly_budget_exceeded"
}

// bodyUsage reads the usage the gateway reported to the client, if any: a stream's usage
// chunk, or a chat.completion's usage. -prices has no cached-input price, and the compose mocks
// report no cache reads, so cached tokens are fatal.
func bodyUsage(raw []byte, model string) (in, out int64, ok bool) {
	objects := [][]byte{raw}
	if bytes.HasPrefix(raw, []byte("data: ")) {
		objects = nil
		for line := range bytes.SplitSeq(raw, []byte("\n")) {
			if data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data: ")); ok {
				objects = append(objects, data)
			}
		}
	}
	for _, o := range objects {
		var c struct {
			Usage *struct {
				Prompt     int64 `json:"prompt_tokens"`
				Completion int64 `json:"completion_tokens"`
				Details    struct {
					Cached int64 `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			}
		}
		if json.Unmarshal(o, &c) != nil || c.Usage == nil {
			continue
		}
		if c.Usage.Details.Cached != 0 {
			log.Fatalf("%s reported %d cached tokens, which loadgen does not price", model, c.Usage.Details.Cached)
		}
		return c.Usage.Prompt, c.Usage.Completion, true
	}
	return 0, 0, false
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

// succeeded is whether the admitted requests that were served reach min, as a fraction.
func succeeded(admitted, failed int, min float64) bool {
	return admitted == 0 || float64(admitted-failed) >= min*float64(admitted)
}
