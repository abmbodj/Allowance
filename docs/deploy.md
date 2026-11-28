# Deploying allowance

Production is one EC2 instance (t4g.small, arm64) that runs the stack in `deploy/prod/` with Docker Compose. Caddy terminates HTTPS and proxies to the gateway. Redis keeps the budget counters on a local volume. Prometheus keeps 15 days of metrics on loopback. Postgres is Supabase, reached through `DATABASE_URL`.

## The instance

Everything lives in `/opt/allowance`, a copy of `deploy/prod/` plus three files the scripts generate:

| File | Written by | Holds |
| --- | --- | --- |
| `.env` | `deploy.sh` | `GATEWAY_IMAGE=<repo>@sha256:<digest>`, the image that runs now. Compose reads it for interpolation. |
| `.env.prev` | `deploy.sh` | The image the last deploy replaced, the rollback target. |
| `gateway.env` | `render-env.sh` | Every SSM parameter under `/allowance/prod/` except `DOMAIN`, mode 0600. |
| `caddy.env` | `render-env.sh` | `DOMAIN`, mode 0600. |

`render-env.sh` reads the parameters with `aws ssm get-parameters-by-path --with-decryption`. Each parameter's last path segment is its variable name, so `/allowance/prod/OPENAI_API_KEY` becomes `OPENAI_API_KEY`. Compose reads both files with `format: raw`, so a `$` in a value stays literal. The script writes both files completely before it replaces the old ones, so a failed read keeps the last good files.

`deploy.sh` with no argument renders the env files and runs `docker compose up -d --wait`, which returns once the gateway's healthcheck (`GET /healthz` from inside the container) passes. `deploy.sh <repo>@sha256:<digest>` deploys an image.

1. It refuses anything that is not pinned by digest.
2. It logs in to ECR when the image is in ECR, then pulls the image.
3. It writes the image to `.env` and moves the old one to `.env.prev`.
4. It brings the stack up and waits up to 180 seconds for the gateway to be healthy. Compose recreates only the services whose image or config changed.
5. If the gateway does not become healthy, it prints the gateway's last log lines, restores `.env.prev`, brings the previous image back up, and exits 1.

Running the same deploy twice changes nothing. A rollback restores the image only. Config files such as `compose.yaml` and `Caddyfile` stay at the version the failed deploy installed.

`allowance.service` runs `deploy.sh` at boot and `docker compose stop` at shutdown. Stopping from the unit, before Docker stops, gives the gateway its full 60-second drain. The containers also restart on a crash (`restart: unless-stopped`).

Redis runs with `appendfsync everysec` and `noeviction` on the `redis` volume, with `maxmemory 256mb`. At that limit Redis refuses writes, and the gateway refuses requests with `budget_unavailable` instead of losing a counter.

Only Caddy publishes ports (80 and 443). The gateway's metrics listener (9464) is reachable only from Prometheus on the Compose network. Prometheus listens on `127.0.0.1:9090`. To query it, open a Session Manager port forward to port 9090.

### Test the instance side locally

`deploy/prod-test.sh` runs these scripts against a local stand-in for the instance: a registry, a fake `aws` with fixed parameters, the mock provider, a local Postgres, and Caddy on `https://localhost:18443` with its internal CA. It deploys one image, upgrades to a second, deploys a third that never becomes healthy, and checks that it rolled back. After each step it sends a chat request through Caddy and checks its ledger row. It needs Docker with the Compose plugin and removes everything it started.

### Run the instance commands by hand

From a Session Manager shell (`aws ssm start-session --target <instance-id>`), as root:

```sh
systemctl status allowance                     # the unit
cd /opt/allowance && docker compose ps         # the containers
cat .env .env.prev                             # current and previous image
/opt/allowance/deploy.sh <repo>@sha256:<digest>  # deploy or roll back to any digest still in ECR
systemctl restart allowance                    # re-read SSM after you change a parameter
```

### Migrations

The gateway refuses to start against a schema that lacks a migration it needs. Apply each file in `internal/ledger/migrations/` to Supabase by hand, in order, before you deploy an image that needs it:

```sh
psql "$DATABASE_URL" -f internal/ledger/migrations/0001_requests.sql
```
