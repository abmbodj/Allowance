#!/bin/sh
# Runs the load-test scenarios against the stack in deploy/bench and writes
# bench/results/<label>/results.md plus every raw k6 summary next to it.
#
#   bench/run.sh <label> [scenario...]     scenarios: overhead sustained edge fallback
#                                          (default: all four)
#
# k6 runs in Docker on this machine. Every docker command for the gateway host runs
# against $GATEWAY_DOCKER_HOST, so the same script drives a local stack (unset) or a
# remote one (GATEWAY_DOCKER_HOST=ssh://ec2-user@host). Needs sh, curl, jq and docker;
# go is used only to print the CPU profile's top functions.
set -eu

label=${1:?usage: bench/run.sh <label> [scenario...]}
shift
scenarios=${*:-overhead sustained edge fallback}

GATEWAY_URL=${GATEWAY_URL:-http://127.0.0.1:18080}
MOCK_URL=${MOCK_URL:-http://127.0.0.1:19090}
PROM_URL=${PROM_URL:-http://127.0.0.1:19091}
GATEWAY_DOCKER_HOST=${GATEWAY_DOCKER_HOST:-}
PROJECT=${PROJECT:-allowance-bench}
K6_IMAGE=${K6_IMAGE:-grafana/k6:1.3.0@sha256:3ddc8b1a33a2c3d8edc6e99b6a762ae36cba08788463458f5e6a7703e14eb77d}
OVERHEAD_RATE=${OVERHEAD_RATE:-100}
OVERHEAD_DURATION=${OVERHEAD_DURATION:-20}
REPEATS=${REPEATS:-5}
RATES=${RATES:-100 200 400 600 800 1000 1200 1500 2000}
STEP_DURATION=${STEP_DURATION:-30}
IDLE_DURATION=${IDLE_DURATION:-20}
ADDED_P99_MAX_MS=${ADDED_P99_MAX_MS:-20}
P99_KNEE=${P99_KNEE:-1.5}
P99_KNEE_FLOOR_MS=${P99_KNEE_FLOOR_MS:-10}
EDGE_VUS=${EDGE_VUS:-100}
EDGE_DURATION=${EDGE_DURATION:-10}
FALLBACK_RATE=${FALLBACK_RATE:-100}

here=$(cd "$(dirname "$0")" && pwd)
out=$here/results/$label
mkdir -p "$out"
run=$(date +%s)
md=$out/results.md
gw=$PROJECT-gateway-1

host() {
	if [ -n "$GATEWAY_DOCKER_HOST" ]; then DOCKER_HOST=$GATEWAY_DOCKER_HOST docker "$@"; else docker "$@"; fi
}
log() { echo "bench: $*" >&2; }
# die stops the whole run, also from inside $(...) or a background job.
die() {
	log "$*"
	kill "$$"
	exit 1
}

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

# stat <name> <jq path into .metrics> [default] reads one value from a k6 summary. Only a
# metric k6 leaves out when it is zero gets a default; any other missing path stops the run.
stat() { jq -er ".metrics.$2 // ${3:-null}" "$out/$1.json" || die "$1.json has no .metrics.$2"; }

prom() {
	curl -fsS --get "$PROM_URL/api/v1/query" --data-urlencode "query=$1" |
		jq -er '.data.result[0].value[1]' || die "no Prometheus result for $1"
}

sql() {
	host exec -i "$PROJECT-postgres-1" psql -v ON_ERROR_STOP=1 -U allowance -d allowance -tAF ' ' -c "$1" ||
		die "query failed: $1"
}
# mock_env <var> reads a setting from the running primary mock, so the header reports what ran.
mock_env() { host inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$PROJECT-mock-openai-1" | sed -n "s/^$1=//p"; }

# calc evaluates an awk expression over its arguments, $1 being the first.
calc() {
	expr=$1
	shift
	awk -v s="$*" "BEGIN { split(s, a, \" \"); print ($expr) }"
}
# spread <lo> <value...> prints "median (min to max)". A value at or below lo, when lo is
# set, prints as "< lo": Prometheus's first bucket ends at 0.1 ms, and histogram_quantile
# only interpolates inside it from 0.
spread() {
	lo=$1
	shift
	printf '%s\n' "$@" | sort -g | awk -v lo="$lo" 'function f(x) { return lo != "" && x <= lo + 0 ? "< " lo : sprintf("%.2f", x) }
		{ a[NR] = $1 } END { printf "%s (%s to %s)", f(a[int((NR + 1) / 2)]), f(a[1]), f(a[NR]) }'
}
f2() { awk -v x="$1" 'BEGIN { printf "%.2f", x }'; }
hq() { awk -v x="$1" 'BEGIN { if (x <= 0.1) print "< 0.1"; else printf "%.2f", x }'; }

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
	commit=$(git -C "$here/.." rev-parse --short HEAD)
	git -C "$here/.." diff --quiet HEAD -- . ':(exclude)bench/results' || commit="$commit with uncommitted changes"
	image=$(host inspect -f '{{.Image}}' "$gw" | cut -c8-19)
	{
		echo "# Load test: $label"
		echo
		echo "Run $(date -u +%Y-%m-%dT%H:%M:%SZ) at commit $commit, gateway image $image, $K6_IMAGE."
		echo "Gateway host: $cpus CPUs, $mem GiB as Docker reports it. Mock, as the running container is set: $(mock_env MOCK_DELAY) to first byte, $(mock_env MOCK_CHUNKS) chunks, $(mock_env MOCK_CHUNK_DELAY) between chunks."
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
		pre50=$(overhead_quantile 0.5 pre $win)
		pre99=$(overhead_quantile 0.99 pre $win)
		st50=$(overhead_quantile 0.5 stream $win)
		st99=$(overhead_quantile 0.99 stream $win)
		set -- $(ledger_overhead "$user")
		l50=$1 l99=$2 lrows=$3
		d50=$(stat "direct-$i" 'http_req_duration.values.med') d99=$(stat "direct-$i" 'http_req_duration.values["p(99)"]')
		g50=$(stat "gateway-$i" 'http_req_duration.values.med') g99=$(stat "gateway-$i" 'http_req_duration.values["p(99)"]')
		gerr=$(stat "gateway-$i" 'http_req_failed.values.rate') derr=$(stat "direct-$i" 'http_req_failed.values.rate')
		gok=$(stat "gateway-$i" 'checks.values.rate')
		a50="$a50 $(calc 'a[1]-a[2]' "$g50 $d50")" a99="$a99 $(calc 'a[1]-a[2]' "$g99 $d99")"
		b50="$b50 $pre50" b99="$b99 $pre99" s50="$s50 $st50" s99="$s99 $st99" c50="$c50 $l50" c99="$c99 $l99"
		rows="$rows| $i | $(f2 "$d50") / $(f2 "$d99") | $(f2 "$g50") / $(f2 "$g99") | **$(f2 "$(calc 'a[1]-a[2]' "$g50 $d50")") / $(f2 "$(calc 'a[1]-a[2]' "$g99 $d99")")** | $(hq "$pre50") / $(hq "$pre99") | $(hq "$st50") / $(hq "$st99") | $l50 / $l99 ($lrows rows) | $derr / $gerr | $gok |
"
		i=$((i + 1))
	done
	{
		echo "## 1. Gateway overhead"
		echo
		echo "$REPEATS pairs at $OVERHEAD_RATE req/s for ${OVERHEAD_DURATION}s each, alternating direct-to-mock and through-the-gateway runs. All times are milliseconds, p50 / p99."
		echo
		echo "- **(a) Added latency:** k6's gateway end-to-end minus direct end-to-end at the same rate. A difference of percentiles, not a percentile of differences. It covers everything the gateway adds, including the extra network hop."
		echo "- **(b) Prometheus:** \`allowance_gateway_overhead_seconds\`, phase \`pre\` (parse, admit, rewrite) and \`stream\` (metering), interpolated within buckets. Two separate histograms: their percentiles do not add."
		echo "- **Ledger, instrumented processing time:** \`overhead_us\` per request (pre + stream summed exactly), from Postgres. It leaves out auth, reading the body, the upstream dial and write, and every write and flush to the client, so it is a lower bound on (a)."
		echo
		echo "| Pair | Direct to mock | Through gateway | (a) Added latency | (b) pre | (b) stream | Ledger processing time | Error rate direct / gateway | Checks passed (gateway) |"
		echo "| --- | --- | --- | --- | --- | --- | --- | --- | --- |"
		printf '%s' "$rows"
		echo
		echo "Median of $REPEATS pairs (min to max), ms:"
		echo
		echo "| Method | p50 | p99 |"
		echo "| --- | --- | --- |"
		# shellcheck disable=SC2086
		{
			echo "| (a) Added latency | $(spread '' $a50) | $(spread '' $a99) |"
			echo "| (b) Prometheus pre | $(spread 0.1 $b50) | $(spread 0.1 $b99) |"
			echo "| (b) Prometheus stream | $(spread 0.1 $s50) | $(spread 0.1 $s99) |"
			echo "| Ledger processing time | $(spread '' $c50) | $(spread '' $c99) |"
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

# step <rate> <try> runs one sustained try through the gateway, then the same rate straight
# to the mock as its control, and sets row, verdict, control, added99, cpu and got.
step() {
	rate=$1 try_name=step-$1-$2
	sample_stats "$out/$try_name.stats.txt" $((STEP_DURATION / 2)) "$try_name" &
	k6 "$try_name" chat.js "TARGET_URL=$GATEWAY_URL" "RATE=$rate" "DURATION=${STEP_DURATION}s" "USER_PREFIX=st-$run-$try_name"
	wait
	sleep 2
	# The window ends 1s before the step did and skips its first 5s, so idle time stays out.
	win=$((STEP_DURATION - 6))
	cpu=$(prom "rate(process_cpu_seconds_total{job=\"allowance\"}[${win}s] offset 3s)")
	rss=$(prom "max_over_time(process_resident_memory_bytes{job=\"allowance\"}[${win}s] offset 3s) / 2^20")
	lost=$(prom "sum(increase(allowance_ledger_rows_total{result=\"dropped\"}[$((STEP_DURATION + 2))s])) + (sum(increase(allowance_settles_total{result!=\"settled\"}[$((STEP_DURATION + 2))s])) or vector(0))")
	k6 "$try_name-direct" chat.js "TARGET_URL=$MOCK_URL" "RATE=$rate" "DURATION=${STEP_DURATION}s"
	got=$(stat "$try_name" 'http_reqs.values.rate')
	p50=$(stat "$try_name" 'http_req_duration.values.med')
	p99=$(stat "$try_name" 'http_req_duration.values["p(99)"]')
	err=$(stat "$try_name" 'http_req_failed.values.rate')
	bad=$(calc '1-a[1]' "$(stat "$try_name" 'checks.values.rate')")
	dropped=$(stat "$try_name" 'dropped_iterations.values.count' 0)
	d99=$(stat "$try_name-direct" 'http_req_duration.values["p(99)"]')
	derr=$(stat "$try_name-direct" 'http_req_failed.values.rate')
	ddropped=$(stat "$try_name-direct" 'dropped_iterations.values.count' 0)
	added99=$(calc 'a[1]-a[2]' "$p99 $d99")
	limit=$ADDED_P99_MAX_MS
	[ -n "$best_added" ] && limit=$(calc "$P99_KNEE * (a[1] > $P99_KNEE_FLOOR_MS ? a[1] : $P99_KNEE_FLOOR_MS)" "$best_added")
	why=""
	[ "$(calc 'a[1] > 0.001 || a[2] > 0.001' "$err $bad")" = 1 ] && why="$why errors or failed checks,"
	[ "$dropped" -gt 0 ] && why="$why dropped iterations,"
	[ "$(calc 'a[1] > 0' "$lost")" = 1 ] && why="$why ledger drops or failed settles,"
	[ "$(calc 'a[1] > a[2]' "$added99 $limit")" = 1 ] && why="$why added p99 over the limit,"
	verdict=pass
	[ -n "$why" ] && verdict="fail:${why%,}"
	control=ok
	[ "$(calc 'a[1] > 0.001 || a[2] > 0' "$derr $ddropped")" = 1 ] && control="failed too (errors $derr, dropped $ddropped)"
	gwstats=$(grep "^$gw " "$out/$try_name.stats.txt" | cut -d' ' -f2- || true)
	k6stats=$(grep "^bench-k6" "$out/$try_name.stats.txt" | cut -d' ' -f2 || true)
	row="| $rate | $2 | $(f2 "$got") | $(f2 "$p50") / $(f2 "$p99") | $(f2 "$d99") | $(f2 "$added99") ($(f2 "$limit")) | $err | $dropped | $lost | $control | $(f2 "$cpu") | $(calc '(a[1] - a[2]) / a[3] * 1000' "$cpu $idle_cpu $got" | awk '{ printf "%.3f", $1 }') | $(f2 "$rss") | $gwstats | $k6stats | $verdict |"
	log "$row"
}

# slope prints the least-squares slope of "rate cores" lines in ms of CPU per request.
slope() {
	echo "$1" | awk 'NF == 2 { n++; sx += $1; sy += $2; sxx += $1 * $1; sxy += $1 * $2 }
		END { if (n < 2) print "n/a"; else printf "%.3f", (n * sxy - sx * sy) / (n * sxx - sx * sx) * 1000 }'
}

sustained() {
	log "sustained: idle for ${IDLE_DURATION}s, then two ${STEP_DURATION}s tries per step at $RATES req/s"
	sleep "$IDLE_DURATION"
	idle_cpu=$(prom "rate(process_cpu_seconds_total{job=\"allowance\"}[$((IDLE_DURATION - 2))s])")
	idle_rss=$(prom "process_resident_memory_bytes{job=\"allowance\"} / 2^20")
	rows="" best_added="" stable="" stable_row="" failure="" points="0 $idle_cpu"
	for rate in $RATES; do
		step_added=""
		for try in 1 2; do
			step "$rate" "$try"
			rows="$rows$row
"
			[ "$verdict" = pass ] || break
			points="$points
$got $cpu"
			step_added=$(calc 'a[2] == "" || a[1] < a[2] ? a[1] : a[2]' "$added99 $step_added")
		done
		if [ "$verdict" != pass ]; then
			failure="$rate req/s, try $try: ${verdict#fail:}. The direct-to-mock control at that rate: $control."
			break
		fi
		stable=$rate stable_row=$row
		best_added=$(calc 'a[2] == "" || a[1] < a[2] ? a[1] : a[2]' "$step_added $best_added")
	done
	{
		echo "## 2. Sustained throughput and 3. CPU and memory"
		echo
		echo "Constant arrival rate. Each step runs two ${STEP_DURATION}s tries, and each try runs the same rate through the gateway and then straight to the mock. A step is stable only when both tries pass. A try fails on errors or failed checks above 0.1%, any dropped iteration (k6 could not start a request on time), any ledger row dropped or settle not \`settled\` during it, or added p99 (gateway p99 minus the direct p99 of the same try) above the limit in brackets: ${ADDED_P99_MAX_MS} ms for the first step, then $P99_KNEE times the lowest added p99 of the stable steps before it, counting that lowest as at least ${P99_KNEE_FLOOR_MS} ms. The search stops at the first failed try. The direct control shows whether the mock or k6 also failed at that rate. CPU is \`rate(process_cpu_seconds_total)\` in cores and RSS is \`process_resident_memory_bytes\`, both over the try without its first 5s and last 1s. CPU above idle subtracts the idle floor. The docker stats columns are one sample at mid-try."
		echo
		echo "Idle floor: $(f2 "$idle_cpu") cores and $(f2 "$idle_rss") MiB RSS over ${IDLE_DURATION}s with no traffic, Prometheus's 1s scrape included."
		echo
		echo "| Target req/s | Try | Achieved req/s | p50 / p99 ms | Direct p99 ms | Added p99 ms (limit) | Error rate | Dropped | Ledger drops + failed settles | Direct control | Gateway CPU (cores) | CPU above idle per request (ms) | Gateway RSS MiB | Gateway docker stats | k6 docker stats | Verdict |"
		echo "| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |"
		printf '%s' "$rows"
		echo
		if [ -n "$stable" ]; then
			echo "**Last stable step: $stable req/s.** Its second try:"
			echo
			echo "$stable_row" | sed 's/^/> /'
		else
			echo "**No step was stable.**"
		fi
		echo
		[ -n "$failure" ] && echo "First failed try: $failure" && echo
		echo "Marginal CPU: $(slope "$points") ms per request, the least-squares slope of gateway cores against achieved req/s over the idle point and every passing try."
		echo
	} >>"$md"
	[ -n "$stable" ] && profile "$stable"
	return 0
}

# profile <rate> reruns a step, not reported, and takes a 20s CPU profile in the middle.
profile() {
	log "profile: 30s at $1 req/s with a CPU profile"
	(sleep 5 && host exec "$gw" wget -qO- 'http://127.0.0.1:6060/debug/pprof/profile?seconds=20' >"$out/cpu.pprof" ||
		die "profile: fetching the CPU profile from $gw failed") &
	k6 profile chat.js "TARGET_URL=$GATEWAY_URL" "RATE=$1" "DURATION=30s" "USER_PREFIX=pf-$run"
	wait
	[ -s "$out/cpu.pprof" ] || die "profile: $out/cpu.pprof is empty"
	command -v go >/dev/null || { log "profile: go not found, kept cpu.pprof without a summary" && return 0; }
	go tool pprof -top -nodecount=25 "$out/cpu.pprof" >"$out/pprof-top.txt" || die "profile: go tool pprof failed"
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
# iso converts Unix nanoseconds to RFC 3339 with all nine digits, as `docker logs -t` prints them.
iso() { jq -nr "$(($1 / 1000000000)) | todate" | sed "s/Z\$/.$(printf %09d $(($1 % 1000000000)))Z/"; }

# edge_cap reads the edge tier's daily_cap, in nano-dollars, from the policy the gateway loaded.
edge_cap() {
	host exec "$gw" cat /etc/allowance/policy.yaml |
		awk '/^  edge:/ { e = 1 } e && /daily_cap:/ { gsub(/[^0-9.]/, "", $2); printf "%.0f", $2 * 1e9; exit }'
}

edge() {
	user=edge-$run
	cap=$(edge_cap)
	[ -n "$cap" ] || die "edge: no daily_cap for the edge tier in the gateway's policy"
	log "edge: $EDGE_VUS VUs for ${EDGE_DURATION}s as one user at a cap of $cap nano-dollars"
	k6 edge edge.js "TARGET_URL=$GATEWAY_URL" "EDGE_USER=$user" "VUS=$EDGE_VUS" "DURATION=${EDGE_DURATION}s"
	# k6 leaves a counter out of the summary until it is first added to.
	admitted=$(stat edge 'edge_admitted.values.count' 0)
	refused=$(stat edge 'edge_refused_day_cap.values.count' 0)
	other=$(stat edge 'edge_other.values.count' 0)
	q="from allowance.requests where app = 'edge' and end_user = '$user'"
	for _ in $(seq 20); do
		[ "$(sql "select count(*) $q")" -ge "$admitted" ] && break
		sleep 1
	done
	set -- $(sql "select count(*), coalesce(sum(charged_nanos), 0), coalesce(sum(cost_nanos), 0), coalesce(max(reserved_nanos), 0),
		count(*) filter (where settle <> 'settled' or charged_nanos is distinct from cost_nanos) $q")
	rows=$1 ledger=$2 cost=$3 maxres=$4 unsettled=$5
	redis=$PROJECT-redis-1
	counter=$(host exec "$redis" redis-cli GET "alw:{edge:$user}:d:$(host exec "$redis" date -u +%F)")
	overspend=$(calc 'a[1] > a[2] ? a[1] - a[2] : 0' "$(calc 'a[1] > a[2] ? a[1] : a[2]' "$counter $ledger") $cap")
	headroom=$((cap - ledger))
	verdict=PASS
	for c in "$overspend -eq 0" "$cost -le $cap" "$counter -eq $ledger" "$rows -eq $admitted" "$other -eq 0" "$unsettled -eq 0" \
		"$admitted -gt 0" "$refused -gt 0" "$headroom -lt $maxres"; do
		# shellcheck disable=SC2086
		[ $c ] || { verdict="FAIL ($c)"; failed=1; }
	done
	{
		echo "## 4. Budget overspend at the edge"
		echo
		echo "$EDGE_VUS concurrent VUs for ${EDGE_DURATION}s, each sending a request every 100ms, all as end user \`$user\` of app \`edge\`, whose daily cap in the policy the gateway loaded is $cap nano-dollars. Admission reserves each request's worst case and settle refunds the unused part, so every settle reopens room that all $EDGE_VUS VUs race for. Amounts in nano-dollars."
		echo
		echo "| Requests | Served | Refused at day cap | Other responses | Ledger rows (unsettled or charge not cost) | Redis day counter | Ledger charged | Ledger provider cost | Cap | **Overspend** | Headroom left | Largest reservation | Verdict |"
		echo "| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |"
		echo "| $((admitted + refused + other)) | $admitted | $refused | $other | $rows ($unsettled) | $counter | $ledger | $cost | $cap | **$overspend** | $headroom | $maxres | $verdict |"
		echo
		echo "PASS needs 0 overspend, the ledger's provider cost (usage times the policy's prices) within the cap, the Redis counter equal to the ledger's charged sum, one settled ledger row per served request charged exactly its cost, only 200s and day-cap 429s, and headroom smaller than one reservation, which shows the run reached the edge."
		echo
	} >>"$md"
	log "edge: $verdict, overspend $overspend"
}

# fallback kills the primary mock 10s into a 60s run and starts it again at 30s. All times
# come from the gateway host's Docker daemon: its kill and start events for the mock, and
# the timestamps it gave the gateway's log lines.
fallback() {
	mock=$PROJECT-mock-openai-1
	log "fallback: $FALLBACK_RATE req/s for 60s, $mock killed at 10s and started at 30s"
	trap 'host start "$mock" >/dev/null 2>&1 || true' EXIT
	from=$(host info --format '{{.SystemTime}}')
	k6 fallback chat.js "TARGET_URL=$GATEWAY_URL" "RATE=$FALLBACK_RATE" "DURATION=60s" "USER_PREFIX=fb-$run" &
	sleep 10
	host kill "$mock" >/dev/null
	sleep 20
	host start "$mock" >/dev/null
	wait
	event() {
		host events --since "$from" --until "$(host info --format '{{.SystemTime}}')" --filter "container=$mock" \
			--filter "event=$1" --format '{{.TimeNano}}' | head -n 1
	}
	killns=$(event kill) startns=$(event start)
	[ -n "$killns" ] && [ -n "$startns" ] || die "fallback: no kill or start event for $mock"
	killed=$(iso "$killns") started=$(iso "$startns")
	host logs -t --since "$(jq -nr "$((killns / 1000000000 - 5)) | todate")" "$gw" >"$out/fallback-gateway.log" 2>&1
	first_line() { awk -v t="$1" -v re="$2" '$1 >= t && $0 ~ re { print $1; exit }' "$out/fallback-gateway.log"; }
	failure=$(first_line "$killed" 'WARN chat completion.*provider=openai')
	opened=$(first_line "$killed" 'breaker changed provider=openai state=open')
	served=$(first_line "$killed" 'chat completion.*status=200.*provider=anthropic')
	closed=$(first_line "$started" 'breaker changed provider=openai state=closed')
	back=$(first_line "$started" 'chat completion.*status=200.*provider=openai')
	since() { [ -n "$2" ] && echo "$(ms_since "$1" "$2") ms" || echo "not seen"; }
	reqs=$(stat fallback 'http_reqs.values.count')
	failedreqs=$(calc 'int(a[1] * a[2] + 0.5)' "$(stat fallback 'http_req_failed.values.rate') $reqs")
	failedlog=$(grep -c 'WARN chat completion' "$out/fallback-gateway.log" || true)
	{
		echo "## 5. Fallback recovery"
		echo
		echo "$FALLBACK_RATE req/s for 60s. \`mock-openai\` is killed (SIGKILL) at 10s and started at 30s; the route falls back to \`mock-anthropic\`. The breaker opens after 5 consecutive failures and probes after a 10s cooldown that doubles per failed probe."
		echo
		echo "| Kill to first failed request | Kill to breaker open | Kill to first fallback response | Restart to breaker closed | Restart to first primary success | Requests | Failed (k6) | Failed (gateway log) |"
		echo "| --- | --- | --- | --- | --- | --- | --- | --- |"
		echo "| $(since "$killed" "$failure") | $(since "$killed" "$opened") | $(since "$killed" "$served") | $(since "$started" "$closed") | $(since "$started" "$back") | $reqs | $failedreqs | $failedlog |"
		echo
		echo "Kill and restart are the Docker daemon's \`kill\` and \`start\` events for the mock ($killed and $started). Every other time is the daemon's timestamp on a gateway log line, which is written when a response completes, so the fallback column includes the fallback's own answer time. Restart to closed follows the cooldown schedule, not the restart. Requests in flight on the primary when it dies fail with a 504: the gateway does not resend a request the provider may have received. The gateway log from 5s before the kill on is in \`fallback-gateway.log\`."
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
