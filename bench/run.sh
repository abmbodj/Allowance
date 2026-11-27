#!/bin/sh
# Runs the load-test scenarios against the stack in deploy/bench and writes
# bench/results/<label>/results.md plus every raw k6 summary next to it.
#
#   bench/run.sh <label> [scenario...]     scenarios: overhead sustained edge fallback
#                                          (default: all four)
#
# k6 runs in Docker on this machine. Every docker command for the gateway host goes
# through $HOST_EXEC, so the same script drives a local stack (HOST_EXEC empty) or a
# remote one (HOST_EXEC="ssh ec2-user@host"). Needs sh, curl, jq and docker; go is used
# only to print the CPU profile's top functions.
set -eu

label=${1:?usage: bench/run.sh <label> [scenario...]}
shift
scenarios=${*:-overhead sustained edge fallback}

GATEWAY_URL=${GATEWAY_URL:-http://127.0.0.1:18080}
MOCK_URL=${MOCK_URL:-http://127.0.0.1:19090}
PROM_URL=${PROM_URL:-http://127.0.0.1:19091}
HOST_EXEC=${HOST_EXEC:-}
PROJECT=${PROJECT:-allowance-bench}
K6_IMAGE=${K6_IMAGE:-grafana/k6:1.3.0}
MOCK_DELAY_MS=${MOCK_DELAY_MS:-50}
OVERHEAD_RATE=${OVERHEAD_RATE:-100}
OVERHEAD_DURATION=${OVERHEAD_DURATION:-20}
REPEATS=${REPEATS:-5}
RATES=${RATES:-100 200 400 600 800 1000 1200 1500 2000}
STEP_DURATION=${STEP_DURATION:-30}
P99_KNEE=${P99_KNEE:-1.5}
EDGE_VUS=${EDGE_VUS:-100}
EDGE_DURATION=${EDGE_DURATION:-10}
# The edge tier's daily_cap in deploy/bench/policy.yaml, in nano-dollars.
EDGE_CAP_NANOS=${EDGE_CAP_NANOS:-1000000}
FALLBACK_RATE=${FALLBACK_RATE:-100}

here=$(cd "$(dirname "$0")" && pwd)
out=$here/results/$label
mkdir -p "$out"
run=$(date +%s)
md=$out/results.md
gw=$PROJECT-gateway-1

host() { $HOST_EXEC docker "$@"; }
log() { echo "bench: $*" >&2; }

# k6 <name> <script> [VAR=value...] runs one k6 test and leaves <name>.json in $out.
k6() {
	name=$1 script=$2
	shift 2
	envs=""
	for kv in "$@"; do envs="$envs -e $kv"; done
	# shellcheck disable=SC2086
	docker run --rm --name "bench-k6-$name" --network host -u "$(id -u)" \
		-v "$out:/out" -v "$here/k6:/scripts:ro" $envs -e "OUT=/out/$name.json" \
		"$K6_IMAGE" run --quiet --no-usage-report "/scripts/$script" >&2
}

# stat <name> <jq path into .metrics> reads one value from a k6 summary.
stat() { jq -r ".metrics.$2 // 0" "$out/$1.json"; }

prom() {
	curl -fsS --get "$PROM_URL/api/v1/query" --data-urlencode "query=$1" |
		jq -r '.data.result[0].value[1] // "nan"'
}

sql() { host exec -i "$PROJECT-postgres-1" psql -U allowance -d allowance -tAF ' ' -c "$1"; }

# calc evaluates an awk expression over its arguments, $1 being the first.
calc() {
	expr=$1
	shift
	awk -v s="$*" "BEGIN { split(s, a, \" \"); print ($expr) }"
}
# spread prints "median (min to max)" of its arguments.
spread() {
	printf '%s\n' "$@" | sort -g | awk '{ a[NR] = $1 } END { printf "%.2f (%.2f to %.2f)", a[int((NR + 1) / 2)], a[1], a[NR] }'
}
f2() { awk -v x="$1" 'BEGIN { printf "%.2f", x }'; }

# overhead_quantile <q> <phase> <seconds> is the gateway's own histogram over the window.
overhead_quantile() {
	prom "histogram_quantile($1, sum by (le) (increase(allowance_gateway_overhead_seconds_bucket{app=\"bench\",phase=\"$2\"}[$3s]))) * 1000"
}

# ledger_overhead <user prefix> prints p50 p99 (ms) and rows of pre+stream per request.
# The ledger flushes in batches, so wait until the row count stops growing.
ledger_overhead() {
	q="from allowance.requests where end_user like '$1-%'"
	prev=-1
	for _ in 1 2 3 4 5 6 7 8 9 10; do
		n=$(sql "select count(*) $q")
		[ "$n" = "$prev" ] && break
		prev=$n
		sleep 1
	done
	sql "select round(percentile_cont(0.5) within group (order by overhead_us)::numeric / 1000, 3),
		round(percentile_cont(0.99) within group (order by overhead_us)::numeric / 1000, 3), count(*) $q"
}

header() {
	cpus=$(host info --format '{{.NCPU}}')
	mem=$(host info --format '{{.MemTotal}}' | awk '{ printf "%.1f", $1 / 2^30 }')
	{
		echo "# Load test: $label"
		echo
		echo "Run $(date -u +%Y-%m-%dT%H:%M:%SZ) at commit $(git -C "$here" rev-parse --short HEAD), $K6_IMAGE."
		echo "Gateway host: $cpus CPUs, $mem GiB as Docker reports it. Mock: ${MOCK_DELAY_MS}ms to first byte, 8 chunks, no chunk delay."
		echo "Budgets (Redis) and the ledger (Postgres) are on. Every k6 VU is its own end user."
		echo
	} >"$md"
}

overhead() {
	log "overhead: $REPEATS alternating pairs at $OVERHEAD_RATE req/s for ${OVERHEAD_DURATION}s each"
	rows="" a50="" a99="" b50="" b99="" s50="" s99="" c50="" c99=""
	i=1
	while [ "$i" -le "$REPEATS" ]; do
		k6 "direct-$i" chat.js "TARGET_URL=$MOCK_URL" "RATE=$OVERHEAD_RATE" "DURATION=${OVERHEAD_DURATION}s"
		user=oh-$run-$i
		k6 "gateway-$i" chat.js "TARGET_URL=$GATEWAY_URL" "RATE=$OVERHEAD_RATE" "DURATION=${OVERHEAD_DURATION}s" "USER_PREFIX=$user"
		sleep 2
		win=$((OVERHEAD_DURATION + 2))
		pre50=$(overhead_quantile 0.5 pre $win) pre99=$(overhead_quantile 0.99 pre $win)
		st50=$(overhead_quantile 0.5 stream $win) st99=$(overhead_quantile 0.99 stream $win)
		set -- $(ledger_overhead "$user")
		l50=$1 l99=$2 lrows=$3
		d50=$(stat "direct-$i" 'http_req_duration.values.med') d99=$(stat "direct-$i" 'http_req_duration.values["p(99)"]')
		g50=$(stat "gateway-$i" 'http_req_duration.values.med') g99=$(stat "gateway-$i" 'http_req_duration.values["p(99)"]')
		gerr=$(stat "gateway-$i" 'http_req_failed.values.rate') derr=$(stat "direct-$i" 'http_req_failed.values.rate')
		gok=$(stat "gateway-$i" 'checks.values.rate')
		a50="$a50 $(calc 'a[1]-a[2]' "$g50 $d50")" a99="$a99 $(calc 'a[1]-a[2]' "$g99 $d99")"
		b50="$b50 $pre50" b99="$b99 $pre99" s50="$s50 $st50" s99="$s99 $st99" c50="$c50 $l50" c99="$c99 $l99"
		rows="$rows| $i | $(f2 "$d50") / $(f2 "$d99") | $(f2 "$g50") / $(f2 "$g99") | **$(f2 "$(calc 'a[1]-a[2]' "$g50 $d50")") / $(f2 "$(calc 'a[1]-a[2]' "$g99 $d99")")** | $(f2 "$pre50") / $(f2 "$pre99") | $(f2 "$st50") / $(f2 "$st99") | $l50 / $l99 ($lrows rows) | $derr / $gerr | $gok |
"
		i=$((i + 1))
	done
	{
		echo "## 1. Gateway overhead"
		echo
		echo "$REPEATS pairs at $OVERHEAD_RATE req/s for ${OVERHEAD_DURATION}s each, alternating direct-to-mock and through-the-gateway runs. All times are milliseconds, p50 / p99."
		echo
		echo "- **(a) k6 difference:** gateway end-to-end minus direct end-to-end at the same rate. A difference of percentiles, not a percentile of differences."
		echo "- **(b) Prometheus:** \`allowance_gateway_overhead_seconds\`, phase \`pre\` (parse, admit, rewrite) and \`stream\` (metering), interpolated within buckets."
		echo "- **Ledger:** \`overhead_us\` per request (pre + stream summed exactly), from Postgres."
		echo
		echo "| Pair | Direct to mock | Through gateway | (a) Difference | (b) pre | (b) stream | Ledger pre+stream | Error rate direct / gateway | Checks passed (gateway) |"
		echo "| --- | --- | --- | --- | --- | --- | --- | --- | --- |"
		printf '%s' "$rows"
		echo
		echo "Median of $REPEATS pairs (min to max), ms:"
		echo
		echo "| Method | p50 | p99 |"
		echo "| --- | --- | --- |"
		# shellcheck disable=SC2086
		{
			echo "| (a) k6 difference | $(spread $a50) | $(spread $a99) |"
			echo "| (b) Prometheus pre | $(spread $b50) | $(spread $b99) |"
			echo "| (b) Prometheus stream | $(spread $s50) | $(spread $s99) |"
			echo "| Ledger pre+stream | $(spread $c50) | $(spread $c99) |"
		}
		echo
	} >>"$md"
}

# sample_stats <file> <delay> samples docker stats on the gateway host and here, mid-step.
sample_stats() {
	sleep "$2"
	{
		host stats --no-stream --format '{{.Name}} cpu={{.CPUPerc}} mem={{.MemUsage}}' \
			"$gw" "$PROJECT-mock-openai-1" "$PROJECT-redis-1" "$PROJECT-postgres-1"
		docker stats --no-stream --format '{{.Name}} cpu={{.CPUPerc}} mem={{.MemUsage}}' "bench-k6-$3"
	} >"$1" 2>&1 || true
}

# step <name> <rate> runs one sustained step and sets row, verdict and p99.
step() {
	name=$1 rate=$2
	sample_stats "$out/$name.stats.txt" $((STEP_DURATION / 2)) "$name" &
	k6 "$name" chat.js "TARGET_URL=$GATEWAY_URL" "RATE=$rate" "DURATION=${STEP_DURATION}s" "USER_PREFIX=st-$run-$name"
	wait
	sleep 2
	# The window ends 1s before the step did and skips its first 5s, so idle time stays out.
	win=$((STEP_DURATION - 6))
	cpu=$(prom "rate(process_cpu_seconds_total{job=\"allowance\"}[${win}s] offset 3s)")
	rss=$(prom "max_over_time(process_resident_memory_bytes{job=\"allowance\"}[${win}s] offset 3s) / 2^20")
	got=$(stat "$name" 'http_reqs.values.rate')
	p50=$(stat "$name" 'http_req_duration.values.med') p99=$(stat "$name" 'http_req_duration.values["p(99)"]')
	err=$(stat "$name" 'http_req_failed.values.rate') bad=$(calc '1-a[1]' "$(stat "$name" 'checks.values.rate')")
	dropped=$(stat "$name" 'dropped_iterations.values.count')
	gwstats=$(grep "^$gw " "$out/$name.stats.txt" | cut -d' ' -f2- || true)
	k6stats=$(grep "^bench-k6" "$out/$name.stats.txt" | cut -d' ' -f2 || true)
	verdict=stable
	if [ "$(calc "a[1] > 0.001 || a[2] > 0.001 || a[3] > 0 || a[4] > $P99_KNEE * a[5]" "$err $bad $dropped $p99 ${best99:-$p99}")" = 1 ]; then
		verdict=unstable
	fi
	row="| $rate | $(f2 "$got") | $(f2 "$p50") / $(f2 "$p99") | $(f2 "$(calc "a[1]-$MOCK_DELAY_MS" "$p99")") | $err | $dropped | $(f2 "$cpu") | $(f2 "$rss") | $gwstats | $k6stats | $verdict |"
	log "$row"
}

sustained() {
	log "sustained: steps of ${STEP_DURATION}s at $RATES req/s"
	rows="" best99="" stable="" stable_row=""
	for rate in $RATES; do
		# A step that fails is run once more, so one noisy step on a shared host does not end the search.
		for try in 1 2; do
			name=step-$rate
			[ "$try" = 2 ] && name=step-$rate-again
			step "$name" "$rate"
			rows="$rows$row
"
			[ "$verdict" = stable ] && break
		done
		[ "$verdict" = stable ] || break
		stable=$rate stable_row=$row
		best99=$(calc 'a[2] == "" || a[1] < a[2] ? a[1] : a[2]' "$p99 ${best99:-}")
	done
	{
		echo "## 2. Sustained throughput and 3. CPU and memory"
		echo
		echo "Constant arrival rate, ${STEP_DURATION}s per step, stopping at the first step with errors or failed checks above 0.1%, any dropped iteration (k6 could not start a request on time), or p99 above $P99_KNEE times the lowest p99 of the stable steps before it. A step that fails is run once more, and the search stops only if the repeat fails too. CPU is \`rate(process_cpu_seconds_total)\` in cores, RSS is \`process_resident_memory_bytes\`, both over the step without its first 5s and last 1s. The docker stats columns are one sample at mid-step."
		echo
		echo "| Target req/s | Achieved req/s | p50 / p99 ms | p99 minus mock delay | Error rate | Dropped | Gateway CPU (cores) | Gateway RSS MiB | Gateway docker stats | k6 docker stats | Verdict |"
		echo "| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |"
		printf '%s' "$rows"
		echo
		if [ -n "$stable" ]; then
			echo "**Last stable step: $stable req/s.**"
			echo
			echo "$stable_row" | sed 's/^/> /'
		else
			echo "**No step was stable.**"
		fi
		echo
	} >>"$md"
	[ -n "$stable" ] && profile "$stable"
	return 0
}

# profile <rate> reruns a step, not reported, and takes a 20s CPU profile in the middle.
profile() {
	log "profile: 30s at $1 req/s with a CPU profile"
	(sleep 5 && host exec "$gw" wget -qO- 'http://127.0.0.1:6060/debug/pprof/profile?seconds=20' >"$out/cpu.pprof") &
	k6 profile chat.js "TARGET_URL=$GATEWAY_URL" "RATE=$1" "DURATION=30s" "USER_PREFIX=pf-$run"
	wait
	command -v go >/dev/null || return 0
	go tool pprof -top -nodecount=25 "$out/cpu.pprof" >"$out/pprof-top.txt" 2>/dev/null || return 0
	{
		echo "### CPU profile at $1 req/s"
		echo
		echo "A separate, unreported 30s run; 20s profile. Top functions by cumulative time are in \`pprof-top.txt\`, the profile in \`cpu.pprof\`."
		echo
		echo '```'
		go tool pprof -top -cum -nodecount=30 "$out/cpu.pprof" 2>/dev/null | sed -n '1,36p'
		echo '```'
		echo
	} >>"$md"
}

# ts converts an RFC 3339 time with nanoseconds, as Docker prints it, to fractional seconds.
ts() {
	echo "$1" | jq -Rr 'capture("^(?<s>[^.Z]+)(\\.(?<f>[0-9]+))?Z") | (.s + "Z" | fromdate) + ("0." + (.f // "0") | tonumber)'
}
ms_since() { calc '(a[2] - a[1]) * 1000' "$(ts "$1") $(ts "$2")" | awk '{ printf "%.0f", $1 }'; }

edge() {
	user=edge-$run
	log "edge: $EDGE_VUS VUs for ${EDGE_DURATION}s as one user at a cap of $EDGE_CAP_NANOS nano-dollars"
	k6 edge edge.js "TARGET_URL=$GATEWAY_URL" "EDGE_USER=$user" "VUS=$EDGE_VUS" "DURATION=${EDGE_DURATION}s"
	admitted=$(stat edge 'edge_admitted.values.count') refused=$(stat edge 'edge_refused_day_cap.values.count')
	other=$(stat edge 'edge_other.values.count')
	q="from allowance.requests where app = 'edge' and end_user = '$user'"
	for _ in $(seq 20); do
		[ "$(sql "select count(*) $q")" -ge "$admitted" ] && break
		sleep 1
	done
	set -- $(sql "select count(*), coalesce(sum(charged_nanos), 0), coalesce(max(reserved_nanos), 0),
		count(*) filter (where settle <> 'settled') $q")
	rows=$1 ledger=$2 maxres=$3 unsettled=$4
	redis=$PROJECT-redis-1
	counter=$(host exec "$redis" redis-cli GET "alw:{edge:$user}:d:$(host exec "$redis" date -u +%F)")
	overspend=$(calc 'a[1] > a[2] ? a[1] - a[2] : 0' "$(calc 'a[1] > a[2] ? a[1] : a[2]' "$counter $ledger") $EDGE_CAP_NANOS")
	headroom=$((EDGE_CAP_NANOS - ledger))
	verdict=PASS
	for c in "$overspend -eq 0" "$counter -eq $ledger" "$rows -eq $admitted" "$other -eq 0" "$unsettled -eq 0" \
		"$admitted -gt 0" "$refused -gt 0" "$headroom -lt $maxres"; do
		# shellcheck disable=SC2086
		[ $c ] || { verdict="FAIL ($c)"; failed=1; }
	done
	{
		echo "## 4. Budget overspend at the edge"
		echo
		echo "$EDGE_VUS concurrent VUs for ${EDGE_DURATION}s, each sending a request every 100ms, all as end user \`$user\` of app \`edge\`, whose daily cap is $EDGE_CAP_NANOS nano-dollars (\$0.001). Admission reserves each request's worst case and settle refunds the unused part, so every settle reopens room that all $EDGE_VUS VUs race for. Amounts in nano-dollars."
		echo
		echo "| Requests | Served | Refused at day cap | Other responses | Ledger rows (unsettled) | Redis day counter | Ledger charged | Cap | **Overspend** | Headroom left | Largest reservation | Verdict |"
		echo "| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |"
		echo "| $((admitted + refused + other)) | $admitted | $refused | $other | $rows ($unsettled) | $counter | $ledger | $EDGE_CAP_NANOS | **$overspend** | $headroom | $maxres | $verdict |"
		echo
		echo "PASS needs 0 overspend, the Redis counter equal to the ledger's sum, one settled ledger row per served request, only 200s and day-cap 429s, and headroom smaller than one reservation, which shows the run reached the edge."
		echo
	} >>"$md"
	log "edge: $verdict, overspend $overspend"
}

# fallback kills the primary mock 10s into a 60s run and starts it again at 30s. All times
# come from the gateway host's Docker daemon: the mock's exit and start, and the
# timestamps it gave the gateway's log lines.
fallback() {
	mock=$PROJECT-mock-openai-1
	log "fallback: $FALLBACK_RATE req/s for 60s, $mock killed at 10s and started at 30s"
	trap 'host start "$mock" >/dev/null 2>&1 || true' EXIT
	k6 fallback chat.js "TARGET_URL=$GATEWAY_URL" "RATE=$FALLBACK_RATE" "DURATION=60s" "USER_PREFIX=fb-$run" &
	sleep 10
	host kill "$mock" >/dev/null
	sleep 20
	host start "$mock" >/dev/null
	wait
	exited=$(host inspect -f '{{.State.FinishedAt}}' "$mock") started=$(host inspect -f '{{.State.StartedAt}}' "$mock")
	host logs -t --since "$(jq -nr "$(ts "$exited") - 5 | todate")" "$gw" >"$out/fallback-gateway.log" 2>&1
	# The daemon stamps the exit a few ms after the network is gone, so the kill is the
	# earlier of that and the first failed attempt on the primary.
	failure=$(awk -v t="$(jq -nr "$(ts "$exited") - 5 | todate")" '$1 > t && /WARN chat completion.*provider=openai/ { print $1; exit }' "$out/fallback-gateway.log")
	killed=$exited
	[ -n "$failure" ] && [ "$(calc 'a[1] < a[2]' "$(ts "$failure") $(ts "$exited")")" = 1 ] && killed=$failure
	first_line() { awk -v t="$1" -v re="$2" '$1 >= t && $0 ~ re { print $1; exit }' "$out/fallback-gateway.log"; }
	served=$(first_line "$killed" 'chat completion.*provider=anthropic')
	opened=$(first_line "$killed" 'breaker changed provider=openai state=open')
	closed=$(first_line "$started" 'breaker changed provider=openai state=closed')
	back=$(first_line "${closed:-~}" 'chat completion.*provider=openai')
	since() { [ -n "$2" ] && echo "$(ms_since "$1" "$2") ms" || echo "not seen"; }
	reqs=$(stat fallback 'http_reqs.values.count')
	failedreqs=$(calc 'int(a[1] * a[2] + 0.5)' "$(stat fallback 'http_req_failed.values.rate') $reqs")
	failedlog=$(grep -c 'WARN chat completion' "$out/fallback-gateway.log" || true)
	{
		echo "## 5. Fallback recovery"
		echo
		echo "$FALLBACK_RATE req/s for 60s. \`mock-openai\` is killed (SIGKILL) at 10s and started at 30s; the route falls back to \`mock-anthropic\`. The breaker opens after 5 consecutive failures and probes after a 10s cooldown that doubles per failed probe."
		echo
		echo "| Kill to first response served by the fallback | Kill to breaker open | Restart to breaker closed | Breaker closed to first response from the primary | Requests | Failed (k6) | Failed (gateway log) |"
		echo "| --- | --- | --- | --- | --- | --- | --- |"
		echo "| $(since "$killed" "$served") | $(since "$killed" "$opened") | $(since "$started" "$closed") | $(since "${closed:-$started}" "$back") | $reqs | $failedreqs | $failedlog |"
		echo
		echo "Times are from the Docker daemon on the gateway host: the container's exit and start times and the timestamps of the gateway's log lines, written when a response completes. The kill is the earlier of the container's exit and the first failed attempt on it, so the first column includes the fallback's own ${MOCK_DELAY_MS}ms answer. Restart to closed follows the cooldown schedule, not the restart. Requests in flight on the primary when it dies fail with a 504: the gateway does not resend a request the provider may have received. The gateway log from the kill on is in \`fallback-gateway.log\`."
		echo
	} >>"$md"
}

failed=0
header
for s in $scenarios; do
	"$s"
done
log "wrote $md"
exit "$failed"
