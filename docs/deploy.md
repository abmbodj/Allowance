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

## Bootstrap a new AWS account

`infra/terraform/` creates everything except the secrets. It needs Terraform 1.13 or later and the AWS CLI v2. State stays local in `infra/terraform/terraform.tfstate`, which git ignores. Keep a backup of it: without it Terraform can't manage the resources it made. The state holds no secrets.

### 1. Secure the account

1. Create the AWS account. If sign-up offers a choice of plan, a credit-only free plan can block services. Check that it allows EC2, ECR, Systems Manager and Budgets before you pick it. If the account offers a spending limit, set one.
2. Turn on MFA for the root user. Use root only for account and billing settings from here on.
3. In IAM Identity Center, create a user, give it the `AdministratorAccess` permission set on this account, and turn on MFA for it.
4. Sign in as that user from the CLI and use the profile for every command below:

```sh
aws configure sso                # name the profile allowance
export AWS_PROFILE=allowance
```

### 2. Create the budget first

```sh
cd infra/terraform
cp terraform.tfvars.example terraform.tfvars   # set budget_email
terraform init
terraform apply -target=aws_budgets_budget.monthly
```

The budget emails `budget_email` at 50%, 80% and 100% of actual spend and at 100% of forecast spend. The default limit is 20 USD a month; set `monthly_budget_usd` to change it. Budgets can take a day to show the first cost.

### 3. Create the secrets by hand

Terraform never sees these values. Each parameter under `/allowance/prod/` becomes an environment variable of the gateway. `read -rs` keeps the value out of your shell history:

```sh
put() { printf '%s: ' "$1"; read -rs v; echo; aws ssm put-parameter --type SecureString --name "/allowance/prod/$1" --value "$v" --overwrite; }
put OPENAI_API_KEY
put GATEWAY_APP_KEYS     # app:key,app:key; every app needs an entry in deploy/prod/policy.yaml
put DATABASE_URL         # Supabase connection string with ?sslmode=require
# put ANTHROPIC_API_KEY, put GEMINI_API_KEY: only if the policy routes to them
```

Do not create `/allowance/prod/DOMAIN`. Terraform owns it.

Apply the migrations to Supabase now (see [Migrations](#migrations)).

### 4. Apply

```sh
terraform apply
terraform output
```

`terraform output` prints the Elastic IP, the domain, the instance ID, the ECR repository URL and the deploy role ARN. The deploy workflow needs the last three.

The instance has no SSH key and no port 22. Open a shell with `aws ssm start-session --target <instance-id>` (install the Session Manager plugin for the CLI first). The first boot installs Docker and the Compose plugin; the first deploy installs everything else.

### The domain

With `domain` unset, the gateway's name is `<elastic-ip>.sslip.io`, such as `203.0.113.7.sslip.io`. sslip.io is a public DNS service that resolves that name to the IP in it, so it needs no DNS setup. Terraform writes the name to the SSM parameter `/allowance/prod/DOMAIN`, where the instance and the deploy workflow read it. Nothing needs editing by hand.

Caddy asks Let's Encrypt for a certificate when it first starts with that name, so the first HTTPS request after the first deploy can wait several seconds or fail once. Let's Encrypt rate-limits certificates per registered domain. If issuance keeps failing, as `docker compose logs caddy` shows, or when you have a real domain, set `domain` in `terraform.tfvars`, point its DNS A record at the Elastic IP, run `terraform apply`, then deploy again or run `systemctl restart allowance` on the instance.
