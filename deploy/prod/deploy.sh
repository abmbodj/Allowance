#!/bin/sh
# deploy.sh [REPO@sha256:DIGEST] runs the stack in ALLOWANCE_DIR (/opt/allowance) and waits
# for the gateway to be healthy and then ready, which means Redis and Postgres answer.
#
# Given an image, run it from a freshly unpacked bundle. It renders the env files and checks
# the bundle with `docker compose config` where it was unpacked, pulls the image, copies the
# bundle into ALLOWANCE_DIR and starts the image. A ready gateway records the image in
# .env.good. Otherwise it starts .env.good's image again, or stops the gateway when no image
# has passed yet, and exits 1. A failure before the copy leaves ALLOWANCE_DIR untouched.
#
# With no argument (allowance.service at boot) it starts .env.good's image, so a deploy
# interrupted before its check does not come back after a reboot.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
live=${ALLOWANCE_DIR:-/opt/allowance}
image=${1:-}

if [ -n "$image" ]; then
	digest=${image##*@sha256:}
	case $image in *@sha256:*) ;; *) digest= ;; esac
	case $digest in *[!0-9a-f]*) digest= ;; esac
	if [ ${#digest} -ne 64 ]; then
		echo "deploy: want REPO@sha256:<64 hex digits>, got $image" >&2
		exit 2
	fi
fi

mkdir -p "$live"
live=$(cd "$live" && pwd)
exec 9>"$live.lock"
if ! flock -w "${DEPLOY_LOCK_WAIT:-600}" 9; then
	echo "deploy: another deploy still holds $live.lock" >&2
	exit 1
fi

hash() { cat "$@" | sha256sum | cut -c1-16; }
good() { sed -n 's/^GATEWAY_IMAGE=//p' "$live/.env.good" 2>/dev/null || true; }

# up IMAGE writes .env, then waits for the gateway's healthcheck and for /readyz.
up() {
	{
		echo "GATEWAY_IMAGE=$1"
		echo "GATEWAY_CONFIG=$(hash policy.yaml)"
		echo "CADDY_CONFIG=$(hash Caddyfile)"
		echo "PROMETHEUS_CONFIG=$(hash prometheus.yml)"
	} >.env.tmp
	mv .env.tmp .env
	docker compose up -d --wait --wait-timeout 180 --remove-orphans || return 1
	n=0
	until docker compose exec -T gateway wget -q -O /dev/null http://127.0.0.1:8080/readyz 2>/dev/null; do
		n=$((n + 1))
		if [ $n -ge 30 ]; then
			echo "deploy: the gateway is healthy but not ready: Redis or Postgres does not answer" >&2
			return 1
		fi
		sleep 2
	done
}

if [ -z "$image" ]; then
	cd "$live"
	# A failed SSM read keeps the last rendered files, so a boot during an SSM outage still starts.
	./render-env.sh || echo "deploy: render-env failed; using the last env files" >&2
	image=$(good)
	if [ -z "$image" ]; then
		echo "deploy: no image has passed a deploy yet, so there is nothing to start" >&2
		exit 1
	fi
	up "$image"
	exit
fi

cd "$here"
./render-env.sh
GATEWAY_IMAGE=$image docker compose config -q

registry=${image%%/*}
case $registry in
*.dkr.ecr.*.amazonaws.com)
	aws ecr get-login-password --region "$(echo "$registry" | cut -d. -f4)" |
		docker login --username AWS --password-stdin "$registry"
	;;
esac
docker pull "$image"

if [ "$here" != "$live" ]; then
	for f in *; do
		cp -p "$f" "$live/.$f.new"
		mv "$live/.$f.new" "$live/$f"
	done
fi
cd "$live"

if up "$image"; then
	cp .env .env.good.tmp
	mv .env.good.tmp .env.good
	echo "deploy: $image is up and ready"
	docker image ls --digests --format '{{.Digest}} {{.ID}}' "${image%@*}" | while read -r d id; do
		[ "$d" = "${image##*@}" ] || docker rmi "$id" >/dev/null 2>&1 || true
	done
	exit 0
fi
echo "deploy: $image did not become ready" >&2
docker compose logs --tail 40 gateway >&2 || true
prev=$(good)
if [ -z "$prev" ]; then
	docker compose stop gateway || true
	echo "deploy: no image has passed a deploy yet; stopped the gateway" >&2
elif [ "$prev" = "$image" ]; then
	echo "deploy: $image is also the last image that passed; left it running" >&2
elif up "$prev"; then
	echo "deploy: rolled back to $prev" >&2
else
	echo "deploy: rollback to $prev did not become ready either" >&2
fi
exit 1
