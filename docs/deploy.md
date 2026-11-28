# Deploying allowance

Production is one EC2 instance (t4g.small, arm64) that runs the stack in `deploy/prod/` with Docker Compose. Caddy terminates HTTPS and proxies to the gateway. Redis keeps the budget counters, and Caddy its certificates, on the instance's data volume. Prometheus keeps 15 days of metrics on loopback. Postgres is Supabase, reached through `DATABASE_URL`.

## The instance

Everything lives in `/opt/allowance`, a copy of `deploy/prod/` plus the files the scripts generate:

| File | Written by | Holds |
| --- | --- | --- |
| `.env` | `deploy.sh` | `GATEWAY_IMAGE=<repo>@sha256:<digest>`, the image that runs now, and a hash of each mounted config file. Compose reads it for interpolation. |
| `.env.good` | `deploy.sh` | The last image whose deploy passed the readiness check. Rollbacks and boots start it. |
| `gateway.env` | `render-env.sh` | Every SSM parameter under `/allowance/prod/` except `DOMAIN` and `ACME_EMAIL`, mode 0600. |
| `caddy.env` | `render-env.sh` | `DOMAIN` and `ACME_EMAIL`, mode 0600. |

`render-env.sh` reads the parameters with `aws ssm get-parameters-by-path --with-decryption`. Each parameter's last path segment is its variable name, so `/allowance/prod/OPENAI_API_KEY` becomes `OPENAI_API_KEY`. Compose reads both files with `format: raw`, so a `$` in a value stays literal. The script writes both files completely before it replaces the old ones, so a failed read keeps the last good files.

The deploy workflow unpacks each bundle into a new directory and runs `deploy.sh <repo>@sha256:<digest>` from there. `deploy.sh` holds `/opt/allowance.lock` for the whole run, so a second deploy, or the boot unit, waits up to 10 minutes and then gives up.

1. It refuses anything that is not pinned by digest.
2. In the unpacked bundle it renders the env files and runs `docker compose config`. A failed SSM read or a bundle Compose can't parse fails the deploy here, before anything in `/opt/allowance` changes.
3. It logs in to ECR when the image is in ECR, then pulls the image.
4. It copies the bundle into `/opt/allowance`, one rename per file.
5. It writes `.env` and brings the stack up. It waits up to 180 seconds for the gateway's healthcheck (`GET /healthz`), then up to 60 seconds for `GET /readyz`, which answers only while Redis and Postgres both answer.
6. On success it copies `.env` to `.env.good` and removes the other pulled gateway images that no container uses.
7. Otherwise it prints the gateway's last 40 log lines and starts the image in `.env.good` again. If no image has passed yet, it stops the gateway. Either way it exits 1.

Compose recreates a service when its image, its environment or its section of `compose.yaml` changes. It doesn't notice a changed bind-mounted file, so `.env` also carries a hash of `policy.yaml`, `Caddyfile` and `prometheus.yml`, and each service's label names its file's hash. A deploy that changes only the Caddyfile therefore recreates Caddy and nothing else. Running the same deploy twice changes nothing. A rollback restores the image only. The config files stay at the version the failed deploy installed.

`allowance.service` runs `deploy.sh` with no argument at boot. That starts the image in `.env.good`, not `.env`, so a deploy interrupted before its readiness check does not come back after a reboot. It runs `docker compose stop` at shutdown. Stopping from the unit, before Docker stops, gives the gateway its full 60-second drain. The containers also restart on a crash (`restart: unless-stopped`), and each keeps at most three 10 MB log files.

Redis runs with `appendfsync everysec` and `noeviction` in `/var/lib/allowance/redis`, with `maxmemory 256mb`. At that limit Redis refuses writes, and the gateway refuses requests with `budget_unavailable` instead of losing a counter. Caddy keeps its certificates and ACME account in `/var/lib/allowance/caddy`. `/var/lib/allowance` is the instance's separate data volume. Compose refuses to start either service if its directory is missing, so they never fall back to the root volume.

Caddy asks Let's Encrypt for the certificate. With `ACME_EMAIL` set, it falls back to ZeroSSL when Let's Encrypt refuses, and then retries with backoff for up to 30 days. It serves HTTP/1.1 and HTTP/2 only, because the security group opens 443/tcp and not UDP.

Only Caddy publishes ports (80 and 443). The gateway's metrics listener (9464) is reachable only from Prometheus on the Compose network. Prometheus listens on `127.0.0.1:9090`. To query it, open a Session Manager port forward to port 9090.

### Test the instance side locally

`deploy/prod-test.sh` runs these scripts against a local stand-in for the instance: a registry, a fake `aws` with fixed parameters, the mock provider, a local Postgres, and Caddy on `https://localhost:18443` with its internal CA. Each deploy runs from a freshly unpacked copy of the bundle, as on the instance. It checks a failed first deploy, an upgrade, a no-op redeploy, a config-only deploy, a failed SSM read, a broken bundle, a rollback, a boot after an interrupted deploy, the lock, and a gateway that can't reach Postgres. After most steps it sends a chat request through Caddy and checks its ledger row. It needs Linux with Docker and the Compose plugin, `flock` and `sha256sum`, and removes everything it started. With Colima, run it inside the VM: `colima ssh -- sh -c 'cd <repo> && deploy/prod-test.sh'`.

### Run the instance commands by hand

From a Session Manager shell (`aws ssm start-session --target <instance-id>`), as root:

```sh
systemctl status allowance                     # the unit
cd /opt/allowance && docker compose ps         # the containers
cat .env .env.good                             # current and last good image
/opt/allowance/deploy.sh <repo>@sha256:<digest>  # deploy or roll back to any digest still in ECR
systemctl restart allowance                    # re-read SSM after you change a parameter
```

### Migrations

The gateway refuses to start against a schema that lacks a migration it needs. Apply each file in `internal/ledger/migrations/` to Supabase by hand, in order, before you deploy an image that needs it:

```sh
psql "$DATABASE_URL" -f internal/ledger/migrations/0001_requests.sql
```
