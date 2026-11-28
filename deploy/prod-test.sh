#!/bin/sh
# deploy/prod-test.sh runs deploy/prod's real scripts against a local stand-in for the
# instance: a registry for pull-by-digest, a fake `aws` that returns fixed parameters, the
# mock provider, a local Postgres, and Caddy on https://localhost:18443 with its internal
# CA. It deploys A, upgrades to B, then deploys an image that never becomes healthy and
# expects a rollback to B. Each step sends a chat request through Caddy and checks its
# ledger row. Run it wherever `docker compose` works; everything is removed at the end.
set -eu
repo=${1:-$(cd "$(dirname "$0")/.." && pwd)}
work=$(mktemp -d /tmp/allowance-prodtest.XXXXXX)
reg=127.0.0.1:15000
export COMPOSE_PROJECT_NAME=allowance-prodtest
cleanup() {
	(cd "$work" && docker compose down -v --remove-orphans >/dev/null 2>&1) || true
	docker rm -f allowance-prodtest-registry >/dev/null 2>&1 || true
	docker rmi -f "$reg/allowance:a" "$reg/allowance:b" "$reg/allowance:bad" allowance:prodtest-a >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT

cp "$repo"/deploy/prod/* "$work/"
# The dev stack is project "allowance"; --remove-orphans under that name would delete it.
sed 's/^name: allowance$/name: allowance-prodtest/' "$repo/deploy/prod/compose.yaml" >"$work/compose.yaml"
mkdir "$work/bin"
cat >"$work/bin/aws" <<'EOF'
#!/bin/sh
# Stands in for: aws ssm get-parameters-by-path --path /allowance/prod/ ... --output text
# The $ in the app key checks that Compose reads gateway.env without interpolation.
[ "$1 $2" = "ssm get-parameters-by-path" ] || { echo "fake aws: unexpected $*" >&2; exit 1; }
printf '/allowance/prod/%s\t%s\n' \
	DOMAIN localhost \
	OPENAI_API_KEY sk-mock \
	GATEWAY_APP_KEYS 'riven:test-$key' \
	DATABASE_URL 'postgres://allowance:allowance@postgres:5432/allowance?sslmode=disable'
EOF
chmod +x "$work/bin/aws"
export PATH="$work/bin:$PATH"
cat >"$work/compose.override.yaml" <<EOF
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

grep -q '^name: allowance-prodtest$' "$work/compose.yaml" || { echo "project rename failed; refusing to run"; exit 1; }

echo "== build and push A, B, bad to a local registry"
docker run -d --name allowance-prodtest-registry -p $reg:5000 \
	registry:3.0.0@sha256:6c5666b861f3505b116bb9aa9b25175e71210414bd010d92035ff64018f9457e >/dev/null
docker build -q -t allowance:prodtest-a "$repo" >/dev/null
printf 'FROM allowance:prodtest-a\nLABEL rev=b\n' | docker build -q -t "$reg/allowance:b" - >/dev/null
printf 'FROM allowance:prodtest-a\nENTRYPOINT ["/bin/false"]\n' | docker build -q -t "$reg/allowance:bad" - >/dev/null
docker tag allowance:prodtest-a "$reg/allowance:a"
for t in a b bad; do docker push -q "$reg/allowance:$t" >/dev/null; done
ref() { docker image inspect -f '{{index .RepoDigests 0}}' "$reg/allowance:$1"; }
A=$(ref a) B=$(ref b) BAD=$(ref bad)
echo "A=$A"; echo "B=$B"; echo "BAD=$BAD"
docker rmi "$reg/allowance:b" "$reg/allowance:bad" >/dev/null

chat() {
	# shellcheck disable=SC2016 # the literal $ is the point; see bin/aws
	curl -sS -k -o /dev/null -w '%{http_code}' https://localhost:18443/v1/chat/completions \
		-H 'Authorization: Bearer test-$key' -H "X-End-User-ID: $1" \
		-d '{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}]}'
}
rows() {
	(cd "$work" && docker compose exec -T postgres psql -U allowance -d allowance -Atc \
		"select count(*) from allowance.requests where end_user = '$1' and settle = 'settled'")
}
check() {
	code=$(chat "$1")
	n=0
	while [ "$(rows "$1")" = 0 ] && [ $n -lt 30 ]; do sleep 1; n=$((n + 1)); done
	echo "chat as $1 through Caddy: HTTP $code, settled ledger rows: $(rows "$1"), running $(docker inspect -f '{{.Config.Image}}' allowance-prodtest-gateway-1)"
	[ "$code" = 200 ] && [ "$(rows "$1")" = 1 ]
}

echo "== deploy A"
"$work/deploy.sh" "$A"
private=$(find "$work" -maxdepth 1 \( -name gateway.env -o -name caddy.env \) -perm 600 | wc -l)
echo "env files with mode 0600: $private of 2"
[ "$private" -eq 2 ]
check user-a
echo "== deploy B (upgrade)"
"$work/deploy.sh" "$B"
echo ".env: $(cat "$work/.env")"; echo ".env.prev: $(cat "$work/.env.prev")"
check user-b
echo "== deploy B again (idempotent)"
"$work/deploy.sh" "$B" | tail -1
echo "== deploy bad (expect rollback to B)"
if "$work/deploy.sh" "$BAD"; then echo "FAIL: bad image deployed"; exit 1; else echo "deploy.sh exited $?"; fi
echo ".env: $(cat "$work/.env")"
[ "$(cat "$work/.env")" = "GATEWAY_IMAGE=$B" ]
check user-c
echo "== rejects a tag"
if "$work/deploy.sh" "$reg/allowance:a"; then echo "FAIL: deployed a tag"; exit 1; else echo "deploy.sh exited $? for a tag"; fi
echo "PASS"
