#!/bin/sh
# deploy.sh [REPO@sha256:DIGEST] renders the env files and brings the stack up, waiting
# for the gateway's healthcheck. Given an image, it first pulls it and records it in .env,
# keeping the image it replaces in .env.prev. If the new gateway does not become healthy,
# it restores .env.prev, brings that image back up and exits 1. allowance.service runs it
# with no argument to start whatever .env records.
set -eu
cd "$(dirname "$0")"

up() {
	# A failed SSM read keeps the last rendered files, so a boot during an SSM outage still starts.
	./render-env.sh || echo "deploy: render-env failed; using the last env files" >&2
	docker compose up -d --wait --wait-timeout 180 --remove-orphans
}

if [ $# -eq 0 ]; then
	up
	exit
fi

image=$1
digest=${image##*@sha256:}
case $image in *@sha256:*) ;; *) digest= ;; esac
case $digest in *[!0-9a-f]*) digest= ;; esac
if [ ${#digest} -ne 64 ]; then
	echo "deploy: want REPO@sha256:<64 hex digits>, got $image" >&2
	exit 2
fi

registry=${image%%/*}
case $registry in
*.dkr.ecr.*.amazonaws.com)
	aws ecr get-login-password --region "$(echo "$registry" | cut -d. -f4)" |
		docker login --username AWS --password-stdin "$registry"
	;;
esac
docker pull "$image"

new="GATEWAY_IMAGE=$image"
if [ -f .env ] && [ "$(cat .env)" != "$new" ]; then
	cp .env .env.prev
fi
printf '%s\n' "$new" >.env.tmp
mv .env.tmp .env

if up; then
	echo "deploy: $image is up and healthy"
	exit 0
fi
echo "deploy: $image did not become healthy" >&2
docker compose logs --tail 40 gateway >&2 || true
if [ -f .env.prev ] && [ "$(cat .env.prev)" != "$new" ]; then
	cp .env.prev .env
	if up; then
		echo "deploy: rolled back to $(cat .env)" >&2
	else
		echo "deploy: rollback to $(cat .env) did not become healthy either" >&2
	fi
else
	echo "deploy: no earlier image recorded, nothing to roll back to" >&2
fi
exit 1
