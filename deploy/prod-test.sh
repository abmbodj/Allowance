#!/bin/sh
# deploy/prod-test.sh runs deploy/prod's real scripts against a local stand-in for the
# instance: a registry for pull-by-digest, a fake `aws` that returns fixed parameters, the
# mock provider, a local Postgres, and Caddy on https://localhost:18443 with its internal
# CA. Each deploy unpacks the bundle into a fresh directory and runs deploy.sh from there,
# as the workflow's SSM command does. Run it on Linux wherever `docker compose` works (it
# needs flock and sha256sum); everything is removed at the end. BASE_IMAGE=<image> skips
# the build and uses that image as A.
set -eu
repo=${1:-$(cd "$(dirname "$0")/.." && pwd)}
work=$(mktemp -d /tmp/allowance-prodtest.XXXXXX)
reg=127.0.0.1:15000
export COMPOSE_PROJECT_NAME=allowance-prodtest ALLOWANCE_DIR="$work/live" DATA_DIR="$work/data"
cleanup() {
	[ -z "${holder:-}" ] || kill "$holder" 2>/dev/null || true
	# By label, because a failed run can leave no compose.yaml to run `down` with.
	project=label=com.docker.compose.project=allowance-prodtest
	docker ps -aq --filter "$project" | xargs -r docker rm -f >/dev/null 2>&1 || true
	docker network ls -q --filter "$project" | xargs -r docker network rm >/dev/null 2>&1 || true
	docker volume ls -q --filter "$project" | xargs -r docker volume rm >/dev/null 2>&1 || true
	# Redis and Caddy own their data directories, so remove them from a root container.
	docker run --rm --user 0 --entrypoint rm -v "$work:/w" allowance:prodtest-a -rf /w/data >/dev/null 2>&1 || true
	docker rm -f allowance-prodtest-registry >/dev/null 2>&1 || true
	docker rmi -f "$reg/allowance:a" "$reg/allowance:b" "$reg/allowance:bad" allowance:prodtest-a >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT
mkdir -p "$DATA_DIR/redis" "$DATA_DIR/caddy" "$work/bundle" "$work/bin"

cp "$repo"/deploy/prod/* "$work/bundle/"
# The dev stack is project "allowance"; --remove-orphans under that name would delete it.
sed 's/^name: allowance$/name: allowance-prodtest/' "$repo/deploy/prod/compose.yaml" >"$work/bundle/compose.yaml"
grep -q '^name: allowance-prodtest$' "$work/bundle/compose.yaml" || { echo "project rename failed; refusing to run"; exit 1; }
cat >"$work/bin/aws" <<'EOF'
#!/bin/sh
# Stands in for: aws ssm get-parameters-by-path --path /allowance/prod/ ... --output text
# The $ in the app key checks that Compose reads gateway.env without interpolation.
[ "$1 $2" = "ssm get-parameters-by-path" ] || { echo "fake aws: unexpected $*" >&2; exit 1; }
[ -z "${FAKE_SSM_FAIL:-}" ] || { echo "fake aws: AccessDeniedException" >&2; exit 254; }
printf '/allowance/prod/%s\t%s\n' \
	ACME_EMAIL ops@example.test \
	DOMAIN localhost \
	OPENAI_API_KEY sk-mock \
	GATEWAY_APP_KEYS 'riven:test-$key' \
	DATABASE_URL "postgres://allowance:allowance@postgres:${FAKE_DB_PORT:-5432}/allowance?sslmode=disable"
EOF
chmod +x "$work/bin/aws"
export PATH="$work/bin:$PATH"
cat >"$work/bundle/compose.override.yaml" <<EOF
services:
  gateway:
    environment:
      OPENAI_BASE_URL: http://mock:9090
    depends_on:
      postgres: {condition: service_healthy}
      mock: {condition: service_started}
  caddy:
    ports: !override
      - 127.0.0.1:18443:443
  prometheus:
    ports: !reset []
  mock:
    image: allowance:prodtest-a
    entrypoint: ["/usr/local/bin/mockprovider"]
  postgres:
    image: postgres:17.12@sha256:0d938e975177bef9f1f61f3f9dbcf2e0aa0a139568f66d3415ed8892eb97f6ac
    environment: {POSTGRES_USER: allowance, POSTGRES_PASSWORD: allowance, POSTGRES_DB: allowance}
    volumes:
      - $repo/internal/ledger/migrations:/docker-entrypoint-initdb.d:ro
    healthcheck:
      test: ["CMD", "pg_isready", "-h", "127.0.0.1", "-U", "allowance", "-d", "allowance"]
      interval: 2s
      retries: 30
EOF

echo "== build and push A, B, bad to a local registry"
docker run -d --name allowance-prodtest-registry -p $reg:5000 \
	registry:3.0.0@sha256:6c5666b861f3505b116bb9aa9b25175e71210414bd010d92035ff64018f9457e >/dev/null
if [ -n "${BASE_IMAGE:-}" ]; then docker tag "$BASE_IMAGE" allowance:prodtest-a; else docker build -q -t allowance:prodtest-a "$repo" >/dev/null; fi
printf 'FROM allowance:prodtest-a\nLABEL rev=b\n' | docker build -q -t "$reg/allowance:b" - >/dev/null
printf 'FROM allowance:prodtest-a\nENTRYPOINT ["/bin/false"]\n' | docker build -q -t "$reg/allowance:bad" - >/dev/null
docker tag allowance:prodtest-a "$reg/allowance:a"
for t in a b bad; do docker push -q "$reg/allowance:$t" >/dev/null; done
ref() { docker image inspect -f '{{index .RepoDigests 0}}' "$reg/allowance:$1"; }
A=$(ref a) B=$(ref b) BAD=$(ref bad)
echo "A=$A"; echo "B=$B"; echo "BAD=$BAD"
docker rmi "$reg/allowance:b" "$reg/allowance:bad" >/dev/null

# ship [BUNDLE] IMAGE unpacks a bundle into a fresh directory and deploys from there.
ship() {
	src=$work/bundle
	[ $# -eq 1 ] || { src=$1 && shift; }
	stage=$(mktemp -d "$work/stage.XXXXXX")
	cp -p "$src"/* "$stage/"
	rc=0
	"$stage/deploy.sh" "$1" || rc=$?
	rm -rf "$stage"
	return $rc
}
fails() { if "$@" >"$work/log" 2>&1; then cat "$work/log"; echo "FAIL: expected $* to fail"; exit 1; else echo "exited $? as expected: $({ grep -E '^(deploy|render-env|fake aws):' "$work/log" || tail -1 "$work/log"; } | tr '\n' ' ')"; fi; }
quiet() { "$@" >"$work/log" 2>&1 || { cat "$work/log"; return 1; }; tail -1 "$work/log"; }
live() { (cd "$ALLOWANCE_DIR" && "$@"); }
cid() { docker inspect -f '{{.Id}}' "allowance-prodtest-$1-1" | cut -c1-12; }
running() { docker inspect -f '{{.Config.Image}} running={{.State.Running}}' allowance-prodtest-gateway-1; }
good() { cat "$ALLOWANCE_DIR/.env.good" 2>/dev/null | head -1 || echo "(no .env.good)"; }
# Caddy serves TLS a moment after it starts, so curl retries. A chat request retried after
# a 5xx would leave two ledger rows, which check() rejects.
caddy() { curl -sS -k --retry 20 --retry-delay 1 --retry-all-errors "$@"; }
chat() {
	# shellcheck disable=SC2016 # the literal $ is the point; see bin/aws
	caddy -o /dev/null -w '%{http_code}' https://localhost:18443/v1/chat/completions \
		-H 'Authorization: Bearer test-$key' -H "X-End-User-ID: $1" \
		-d '{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}]}'
}
rows() {
	live docker compose exec -T postgres psql -U allowance -d allowance -Atc \
		"select count(*) from allowance.requests where end_user = '$1' and settle = 'settled'"
}
check() {
	code=$(chat "$1")
	n=0
	while [ "$(rows "$1")" = 0 ] && [ $n -lt 30 ]; do sleep 1; n=$((n + 1)); done
	echo "chat as $1 through Caddy: HTTP $code, settled ledger rows: $(rows "$1"), $(running)"
	[ "$code" = 200 ] && [ "$(rows "$1")" = 1 ]
}

echo "== first deploy is a bad image (expect exit 1, gateway stopped, no .env.good)"
fails ship "$BAD"
echo "gateway: $(running); .env.good: $(good)"
[ ! -f "$ALLOWANCE_DIR/.env.good" ]
running | grep -q 'running=false'

echo "== deploy A"
quiet ship "$A"
private=$(find "$ALLOWANCE_DIR" -maxdepth 1 \( -name gateway.env -o -name caddy.env \) -perm 600 | wc -l)
echo "env files with mode 0600: $private of 2; .env.good: $(good)"
[ "$private" -eq 2 ]
[ "$(good)" = "GATEWAY_IMAGE=$A" ]
echo "readyz through Caddy: $(caddy https://localhost:18443/readyz)"
if docker image inspect "$BAD" >/dev/null 2>&1; then echo "FAIL: the unused bad image was not pruned"; exit 1; fi
echo "the unused bad image was pruned"
check user-a

echo "== deploy B (upgrade)"
quiet ship "$B"
echo ".env.good: $(good)"
[ "$(good)" = "GATEWAY_IMAGE=$B" ]
check user-b

echo "== deploy B again (idempotent)"
before="$(cid gateway) $(cid caddy) $(cid prometheus)"
quiet ship "$B"
after="$(cid gateway) $(cid caddy) $(cid prometheus)"
echo "gateway caddy prometheus containers: $before -> $after"
[ "$before" = "$after" ]

echo "== config-only deploy: a new Caddyfile header and a new policy reach the running stack"
sed 's/^\treverse_proxy gateway:8080$/\theader X-Prodtest-Config two\n&/' "$repo/deploy/prod/Caddyfile" >"$work/bundle/Caddyfile"
sed 's/daily_cap: "0.05"/daily_cap: "0.06"/' "$repo/deploy/prod/policy.yaml" >"$work/bundle/policy.yaml"
quiet ship "$B"
header=$(caddy -o /dev/null -D - https://localhost:18443/healthz | tr -d '\r' | sed -n 's/^x-prodtest-config: //Ip')
policy=$(docker exec allowance-prodtest-gateway-1 grep -c 'daily_cap: "0.06"' /etc/allowance/policy.yaml || true)
echo "containers: $after -> $(cid gateway) $(cid caddy) $(cid prometheus); X-Prodtest-Config: $header; new daily_cap lines in the gateway: $policy"
[ "$header" = two ]
[ "$policy" = 1 ]
[ "$(cid prometheus)" = "${after##* }" ]
[ "$(cid gateway)" != "${after%% *}" ]
check user-config

echo "== a failed SSM read fails the deploy and changes nothing"
sed -i 's/X-Prodtest-Config two/X-Prodtest-Config three/' "$work/bundle/Caddyfile"
(export FAKE_SSM_FAIL=1 && fails ship "$B")
grep -q 'X-Prodtest-Config two' "$ALLOWANCE_DIR/Caddyfile"
echo "live Caddyfile still says two"
sed -i 's/X-Prodtest-Config three/X-Prodtest-Config two/' "$work/bundle/Caddyfile"

echo "== a broken bundle fails before the install"
mkdir "$work/broken"
cp -p "$work/bundle"/* "$work/broken/"
printf 'services: [\n' >>"$work/broken/compose.yaml"
fails ship "$work/broken" "$B"
cmp "$work/bundle/compose.yaml" "$ALLOWANCE_DIR/compose.yaml"
echo "live compose.yaml unchanged"
check user-broken

echo "== deploy bad (expect rollback to .env.good, B)"
fails ship "$BAD"
echo ".env: $(head -1 "$ALLOWANCE_DIR/.env"); .env.good: $(good)"
[ "$(head -1 "$ALLOWANCE_DIR/.env")" = "GATEWAY_IMAGE=$B" ]
[ "$(good)" = "GATEWAY_IMAGE=$B" ]
check user-c

echo "== boot after an interrupted deploy starts .env.good, not .env"
sed -i "s|^GATEWAY_IMAGE=.*|GATEWAY_IMAGE=$BAD|" "$ALLOWANCE_DIR/.env"
quiet "$ALLOWANCE_DIR/deploy.sh"
echo ".env: $(head -1 "$ALLOWANCE_DIR/.env")"
[ "$(head -1 "$ALLOWANCE_DIR/.env")" = "GATEWAY_IMAGE=$B" ]
check user-boot

echo "== a second deploy waits for the lock, then gives up"
flock "$ALLOWANCE_DIR.lock" sleep 30 &
holder=$!
sleep 1
(export DEPLOY_LOCK_WAIT=2 && fails ship "$B")
kill "$holder"
holder=

echo "== a gateway that cannot reach Postgres is not ready, so the deploy fails"
(export FAKE_DB_PORT=5433 && fails ship "$B")
quiet ship "$B"
check user-ready

echo "== rejects a tag"
fails ship "$reg/allowance:a"
echo "PASS"
