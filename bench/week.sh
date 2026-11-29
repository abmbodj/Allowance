#!/bin/sh
# Prints the README's production numbers for one app over a window of real traffic:
# added latency, cost per user, cap refusals and fallback rate. Read-only.
#
#   bench/week.sh <from> [to]       RFC 3339 times, to defaults to now; at most 15 days apart
#
# Sources:
#   - the ledger (allowance.requests) through DATABASE_URL, read from SSM when unset
#   - the instance's Prometheus (loopback only) through SSM Run Command, for refusals,
#     which never reach the ledger because a refused request takes no hold
#   - optionally the client's own trace table, for requests that never reached the
#     gateway: set CLIENT_SUPABASE_URL and CLIENT_SERVICE_ROLE_KEY to count Locy's
#     companion_usage rows by provider (openai_via_allowance or openai_fallback)
#
# Needs aws (profile and region set), psql, curl and jq.
set -eu

from=${1:?usage: bench/week.sh <from> [to]}
to=${2:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}
APP=${APP:-locy}
INSTANCE_ID=${INSTANCE_ID:-i-05cdc14ce137362ef}
SSM_PREFIX=${SSM_PREFIX:-/allowance/prod}

log() { echo "week: $*" >&2; }

secs=$(jq -nr --arg f "$from" --arg t "$to" '($t | fromdate) - ($f | fromdate)')
[ "$secs" -gt 0 ] || { log "to must be after from" && exit 1; }
[ "$secs" -le 1296000 ] || { log "the window is longer than Prometheus's 15 days" && exit 1; }

if [ -z "${DATABASE_URL:-}" ]; then
	DATABASE_URL=$(aws ssm get-parameter --name "$SSM_PREFIX/DATABASE_URL" --with-decryption --query Parameter.Value --output text)
fi
# psql substitutes :'var' only in input it reads, not in -c, so the query goes in on stdin.
sql() { printf '%s\n' "$1" | psql "$DATABASE_URL" -X -q -v ON_ERROR_STOP=1 -v app="$APP" -v from="$from" -v to="$to"; }

# prom <query> evaluates an instant query at the window's end on the instance's Prometheus.
prom() {
	url="http://127.0.0.1:9090/api/v1/query?time=$to&query=$(jq -rn --arg q "$1" '$q | @uri')"
	params=$(jq -nc --arg c "curl -fsS '$url'" '{commands: [$c]}')
	id=$(aws ssm send-command --instance-ids "$INSTANCE_ID" --document-name AWS-RunShellScript \
		--parameters "$params" --query Command.CommandId --output text)
	aws ssm wait command-executed --command-id "$id" --instance-id "$INSTANCE_ID" 2>/dev/null || true
	aws ssm get-command-invocation --command-id "$id" --instance-id "$INSTANCE_ID" \
		--query StandardOutputContent --output text
}

echo "# $APP from $from to $to"
echo

echo "## Ledger: requests, users and cost"
sql "
select tier, count(*) as requests, count(distinct end_user) as users,
  round(sum(cost_nanos) / 1e9, 4) as cost_usd,
  round(sum(cost_nanos) / 1e9 / nullif(count(distinct end_user), 0), 5) as cost_per_user_usd,
  round((percentile_cont(0.5) within group (order by per_user))::numeric / 1e9, 5) as median_user_usd,
  round(max(per_user) / 1e9, 4) as max_user_usd
from (select *, sum(cost_nanos) over (partition by end_user) as per_user from allowance.requests
      where app = :'app' and started_at >= :'from' and started_at < :'to') r
group by rollup (tier) order by tier nulls last;"

echo "## Ledger: added latency (overhead_us: parse, admit, rewrite and metering), ms"
sql "
select stream, count(*) as requests,
  round((percentile_cont(0.5) within group (order by overhead_us) / 1000)::numeric, 2) as overhead_p50,
  round((percentile_cont(0.99) within group (order by overhead_us) / 1000)::numeric, 2) as overhead_p99,
  round((percentile_cont(0.5) within group (order by ttfb_ms))::numeric, 0) as upstream_ttfb_p50,
  round((percentile_cont(0.5) within group (order by duration_ms))::numeric, 0) as duration_p50
from allowance.requests where app = :'app' and started_at >= :'from' and started_at < :'to'
group by rollup (stream) order by stream nulls last;"

echo "## Ledger: outcomes, settles and gateway-side fallback (target_index > 0)"
sql "
select outcome, settle, provider, target_index, count(*) from allowance.requests
where app = :'app' and started_at >= :'from' and started_at < :'to'
group by 1, 2, 3, 4 order by 5 desc;"

echo "## Prometheus: cap refusals and forwarded requests over the window"
win=${secs}s
echo "Refusals by tier and kind:"
prom "sum by (tier, kind) (increase(allowance_refusals_total{app=\"$APP\"}[$win]))" |
	jq -r '.data.result[] | "  \(.metric.tier) \(.metric.kind): \(.value[1] | tonumber | round)"'
echo "Forwarded by fallback and code:"
prom "sum by (fallback, code) (increase(allowance_requests_total{app=\"$APP\"}[$win]))" |
	jq -r '.data.result[] | "  fallback=\(.metric.fallback) code=\(.metric.code): \(.value[1] | tonumber | round)"'
echo

if [ -n "${CLIENT_SUPABASE_URL:-}" ] && [ -n "${CLIENT_SERVICE_ROLE_KEY:-}" ]; then
	echo "## Client: model calls by how they reached OpenAI (companion_usage.provider)"
	count() {
		curl -fsS -o /dev/null -D - -X HEAD \
			-H "apikey: $CLIENT_SERVICE_ROLE_KEY" -H "Authorization: Bearer $CLIENT_SERVICE_ROLE_KEY" -H "Prefer: count=exact" \
			--get "$CLIENT_SUPABASE_URL/rest/v1/companion_usage" --data-urlencode "select=id" \
			--data-urlencode "provider=eq.$1" --data-urlencode "created_at=gte.$from" --data-urlencode "created_at=lt.$to" |
			tr -d '\r' | sed -n 's/^[Cc]ontent-[Rr]ange: .*\///p'
	}
	via=$(count openai_via_allowance) fb=$(count openai_fallback) direct=$(count openai)
	echo "  via gateway $via, fallback to OpenAI $fb, direct (not in the gateway's share) $direct"
	jq -nr --argjson v "$via" --argjson f "$fb" \
		'if $v + $f > 0 then "  fallback rate: \($f / ($v + $f) * 10000 | round / 100)% of gateway-routed calls" else "  no gateway-routed calls" end'
fi
