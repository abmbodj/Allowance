#!/bin/sh
# Kills the OpenAI mock 20s into a two-minute loadgen run and starts it again at 60s, on
# the local compose stack. Watch http://localhost:3000/d/allowance while it runs: traffic
# moves to Anthropic, OpenAI's breaker opens, its probes fail at about 30s and 50s with
# the cooldown doubling, and the probe at about 90s closes it. Loadgen prints the success
# ratio and fails unless the ledger, Prometheus and its own tally agree per tier and at
# least 95% of admitted requests were served. Any exit, Ctrl-C included, starts
# mock-openai again.
#
# Streams do not hang up early here (-hangup 0): one that hangs up just as its provider
# dies settles at its reservation, which loadgen cannot tally. Extra arguments go to loadgen.
set -eu
cd "$(dirname "$0")/.."
compose="docker compose -f deploy/compose.yaml"
bin=$(mktemp -d)
cleanup() {
	kill "${loadgen:-}" 2>/dev/null || true
	$compose start mock-openai >/dev/null 2>&1 || true
	rm -rf "$bin"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
go build -o "$bin/loadgen" ./cmd/loadgen

"$bin/loadgen" -requests 4800 -rps 40 -hangup 0 -min-success 0.95 "$@" &
loadgen=$!
sleep 20
echo "outage.sh: killing mock-openai"
$compose kill mock-openai
sleep 40
echo "outage.sh: starting mock-openai"
$compose start mock-openai
wait "$loadgen"
