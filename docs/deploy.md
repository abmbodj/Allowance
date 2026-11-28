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

## The deploy pipeline

`.github/workflows/deploy.yml` deploys the commit you run it on. It starts only by hand (`workflow_dispatch`), and its job runs in the `production` environment.

1. It assumes the deploy role through GitHub's OIDC provider. No AWS keys are stored in GitHub. The role trusts only jobs of this repository in the `production` environment.
2. It builds `linux/arm64` with buildx and pushes it to ECR tagged with the commit SHA. A rerun for the same commit finds that tag and deploys the image already there, since tags are immutable.
3. It sends `deploy/prod/` and the image digest to the instance with `ssm send-command` (`AWS-RunShellScript`). The command unpacks the files into `/opt/allowance`, installs and enables `allowance.service`, and runs `deploy.sh <repo>@sha256:<digest>`.
4. It waits for the command and prints its output, then fails unless it succeeded.
5. It checks `https://<domain>/healthz`, with the domain read from `/allowance/prod/DOMAIN`.

### Set up GitHub once

1. In the repository's Settings > Environments, create `production`.
2. Add yourself under Required reviewers. Every run then waits for your approval before it can assume the deploy role. That approval is the production gate.
3. Under Deployment branches and tags, allow `main` only.
4. Add these environment variables from `terraform output`:

| Variable | Value |
| --- | --- |
| `AWS_REGION` | The `region` you applied with, `us-east-1` by default. |
| `AWS_DEPLOY_ROLE_ARN` | `deploy_role_arn` |
| `INSTANCE_ID` | `instance_id` |

### Deploy

Apply any new migration to Supabase first. Then run the workflow from Actions > deploy > Run workflow, or with `gh workflow run deploy.yml --ref main`, and approve it when GitHub asks. The gateway is down for its drain and restart, up to about 70 seconds, because the instance runs one gateway container.

### Roll back

`deploy.sh` rolls back by itself. When the new gateway fails its healthcheck, it starts the previous image again and the run fails. The run's log shows the gateway's last log lines.

To go back to an earlier release by hand, find its digest from your machine (each tag is a commit SHA, and ECR keeps the last 10 images):

```sh
aws ecr describe-images --repository-name allowance --output text \
  --query 'reverse(sort_by(imageDetails,&imagePushedAt))[].[imageTags[0],imageDigest]'
```

Then deploy it from a Session Manager shell:

```sh
sudo /opt/allowance/deploy.sh <ecr_repository_url>@sha256:<digest>
```

`/opt/allowance/.env.prev` names the image the last deploy replaced. A manual deploy keeps the config files of the last workflow run.

### Benchmark on the instance

The numbers of record in the README come from this instance, with k6 on a separate machine in the same region. The bench ports are closed unless you open them.

1. Set `bench_cidr` to the k6 machine's address, such as `203.0.113.7/32`, and run `terraform apply`. That admits ports 18080, 19090 and 19091 from that address only.
2. Copy `deploy/bench/` and `internal/ledger/migrations/` to the instance, keeping their paths, and tag the deployed image as the bench image: `docker tag <ecr_repository_url>@sha256:<digest> allowance:bench`.
3. On the instance, start the stack without a build: `BENCH_BIND=0.0.0.0 docker compose -p allowance-bench -f deploy/bench/compose.yaml up -d --no-build`. It runs beside production, so stop production first (`systemctl stop allowance`) when the numbers must not share the CPU.
4. `bench/run.sh` sends its `docker` commands to `GATEWAY_DOCKER_HOST`. There is no SSH, so forward the Docker socket over Session Manager instead. On the instance, `socat TCP-LISTEN:2375,bind=127.0.0.1,fork UNIX-CONNECT:/var/run/docker.sock` (install it with `dnf install -y socat`). On the k6 machine:

```sh
aws ssm start-session --target <instance-id> --document-name AWS-StartPortForwardingSession \
  --parameters portNumber=2375,localPortNumber=2375 &
GATEWAY_URL=http://<elastic-ip>:18080 MOCK_URL=http://<elastic-ip>:19090 PROM_URL=http://<elastic-ip>:19091 \
GATEWAY_DOCKER_HOST=tcp://127.0.0.1:2375 bench/run.sh ec2-t4g.small
```

5. Afterwards stop socat, remove the bench stack (`docker compose -p allowance-bench -f deploy/bench/compose.yaml down -v`), start production again if you stopped it, and set `bench_cidr = ""` and apply to close the ports.
