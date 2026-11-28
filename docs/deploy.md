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
3. In IAM, create a user with console access and the `AdministratorAccess` policy, then assign it an MFA device. Don't use IAM Identity Center: giving it access to the account creates an AWS Organization, which moves a free-plan account to the paid plan and ends its sign-up credits at once.
4. Sign in as that user from the CLI with an AWS CLI v2 recent enough to have `aws login` (`aws login help` works), and use the profile for every command below. `aws login` opens a browser for the console sign-in, so the user needs no access keys. Sign out of a root console session first, or the CLI gets root credentials.

```sh
aws login --profile allowance    # sign in as the IAM user, not root
export AWS_PROFILE=allowance
aws sts get-caller-identity --query Arn --output text   # ends in :user/<name>
```

### 2. Create the budget first

```sh
cd infra/terraform
cp terraform.tfvars.example terraform.tfvars   # set budget_email
terraform init
terraform apply -target=aws_budgets_budget.monthly
```

The budget emails `budget_email` at 80% and 100% of actual spend and at 100% of forecast spend. The default limit is 30 USD a month; set `monthly_budget_usd` to change it. Budgets can take a day to show the first cost. The budget leaves out credits, so it tracks the real spend even while a new account's sign-up credits (100 USD, up to 200, for 6 months) pay for it.

The stack's baseline, at us-east-1 on-demand prices, is about 18 USD a month, 60% of the budget:

| Item | Price | Month (730 h) |
| --- | --- | --- |
| t4g.small | 0.0168 USD/h | 12.26 |
| Public IPv4 for the Elastic IP | 0.005 USD/h | 3.65 |
| 20 GB gp3 root volume | 0.08 USD/GB-month | 1.60 |
| 4 GB gp3 data volume | 0.08 USD/GB-month | 0.32 |
| Daily data snapshots, 7 kept | 0.05 USD/GB-month, at most 4 GB | under 0.20 |
| ECR, Budgets, SSM Standard parameters, the `aws/ssm` key | | about 0 |

AWS offers t4g.small free for 750 hours a month until 31 December 2026, which takes 12.26 off while it lasts. The instance runs in standard credit mode, so sustained load throttles it to its 20% baseline instead of billing surplus credits at 0.04 USD per vCPU-hour.

### 3. Create the secrets by hand

Terraform never sees these values. Each parameter under `/allowance/prod/` becomes an environment variable of the gateway. `read -rs` keeps the value out of your shell history:

```sh
put() { printf '%s: ' "$1"; read -rs v; echo; aws ssm put-parameter --type SecureString --name "/allowance/prod/$1" --value "$v" --overwrite; }
put OPENAI_API_KEY
put GATEWAY_APP_KEYS     # app:key,app:key; every app needs an entry in deploy/prod/policy.yaml
put DATABASE_URL         # Supabase session pooler string with ?sslmode=require (see below)
# put ANTHROPIC_API_KEY, put GEMINI_API_KEY: only if the policy routes to them
```

Use the session pooler's connection string from the Supabase dashboard's Connect dialog (`postgresql://postgres.<project-ref>:<password>@<pooler-host>:5432/postgres?sslmode=require`). The direct host `db.<project-ref>.supabase.co` is IPv6-only unless the project buys the IPv4 add-on, and the instance has no IPv6. A wrong string doesn't stop the gateway, which buffers ledger rows, but the deploy's readiness check fails and the deploy rolls back.

Do not create `/allowance/prod/DOMAIN` or `/allowance/prod/ACME_EMAIL`. Terraform owns them as String parameters. `ACME_EMAIL` is `acme_email`, or `budget_email` when that is empty.

Apply the migrations to Supabase now (see [Migrations](#migrations)).

### 4. Apply

```sh
terraform apply
terraform output
```

`terraform output` prints the Elastic IP, the domain, the instance ID, the ECR repository URL and the deploy role ARN. The deploy workflow needs the last three.

If the account already has a `token.actions.githubusercontent.com` OIDC provider, apply fails with `EntityAlreadyExists`. Set `github_oidc_provider_arn` to its ARN instead, and Terraform reuses it.

The instance has no SSH key and no port 22. Open a shell with `aws ssm start-session --target <instance-id>` (install the Session Manager plugin for the CLI first). The first boot writes the CLI's region, installs Docker and the Compose plugin with retries, formats the data volume if it is new, mounts it at `/var/lib/allowance`, and last writes `/var/local/allowance-bootstrapped`. The deploy waits up to 10 minutes for that file. If it never appears, read `/var/log/cloud-init-output.log`. The first deploy installs everything else.

The instance's role can read every String parameter in the account, because the `AmazonSSMManagedInstanceCore` policy grants `ssm:GetParameter` on `*`. SecureStrings outside `/allowance/prod/` stay sealed, since its KMS grant covers that path only. Keep this account for allowance alone.

### Keeping the budget counters

Redis's counters and Caddy's certificates live on a separate encrypted 4 GB gp3 volume. Data Lifecycle Manager snapshots it every day at 03:00 UTC and keeps 7 snapshots. The instance and the volume both have `prevent_destroy`, and the instance has termination protection, so a plan that would replace either fails instead. The instance also ignores changes to its AMI, user data and subnet.

To replace the instance on purpose, remove its `prevent_destroy`, set `disable_api_termination = false` and apply, then `terraform apply -replace=aws_instance.gateway`. The new instance attaches the same data volume and keeps its filesystem. To restore a snapshot, create a volume from it in the same availability zone, stop allowance, swap the attachment, and start it again.

### The domain

With `domain` unset, the gateway's name is `<elastic-ip>.sslip.io`, such as `203.0.113.7.sslip.io`. sslip.io is a public DNS service that resolves that name to the IP in it, so it needs no DNS setup. Terraform writes the name to the SSM parameter `/allowance/prod/DOMAIN`, where the instance and the deploy workflow read it. Nothing needs editing by hand.

Caddy asks Let's Encrypt for a certificate when it first starts with that name, so the first HTTPS request after the first deploy can wait several seconds or fail once. Let's Encrypt allows 50 new certificates per registered domain every 7 days, counted across all its users, and the registered domain comes from the Public Suffix List. sslip.io isn't on that list, so every sslip.io user shares one count, and Let's Encrypt may refuse the order. Caddy then tries ZeroSSL, using `ACME_EMAIL` for the account, and after that retries both with backoff, at most a day apart, for up to 30 days. Renewals don't count against the shared limit. The deploy's final HTTPS check fails while no certificate exists, but the gateway itself is up.

To see what happened, run `docker compose logs caddy` on the instance. To retry at once, run `docker compose restart caddy`. If neither CA issues, set `domain` in `terraform.tfvars` to a name you own, point its DNS A record at the Elastic IP, run `terraform apply`, then deploy again or run `systemctl restart allowance` on the instance.

Let's Encrypt also issues certificates for a bare IP address, but only 6-day ones from its `shortlived` profile. Caddy's docs say it serves IP addresses from its local CA unless an issuer is configured, and a Caddy issue reports IP issuance failing in older releases. So the stack doesn't serve on the Elastic IP directly.

## The deploy pipeline

`.github/workflows/deploy.yml` deploys the commit you run it on. It starts only by hand (`workflow_dispatch`), and its job runs only on `main`.

1. It prints the OIDC token's `sub`, `workflow`, `actor_id` and `ref` claims, then assumes the deploy role through GitHub's OIDC provider. No AWS keys are stored in GitHub.
2. It builds `linux/arm64` with buildx and pushes it to ECR tagged with the commit SHA. A rerun for the same commit finds that tag and deploys the image already there, since tags are immutable.
3. It sends `deploy/prod/` and the image digest to the instance with `ssm send-command` (`AWS-RunShellScript`), failing first if the bundle is over 48 KB as base64. The command waits up to 10 minutes for first-boot bootstrap, unpacks the bundle into a new directory, and runs `deploy.sh <repo>@sha256:<digest>` from there. After a successful deploy it installs and enables `allowance.service`, and starts it if it isn't active, so `ExecStop` drains the gateway at the next shutdown.
4. It waits up to 31 minutes for the command and prints its output, then fails unless it succeeded. An error from the status call, such as `AccessDenied`, fails at once. If the job fails or is cancelled while the command runs, it cancels the command.
5. It checks `https://<domain>/readyz` through Caddy, with the domain read from `/allowance/prod/DOMAIN`.

The deploy role can read the output of every Run Command in the account, and the run's log shows the gateway's last log lines on failure. Neither may ever contain a secret, so the gateway never logs config values.

### Who can deploy

The repository is private and owned by a user account. GitHub offers required reviewers for private repositories only on Enterprise, which a user account cannot have, and deployment branch rules and environment variables only on Pro or Team, so the workflow uses no environment. The gate is in AWS instead. The deploy role's trust policy requires all of these claims:

| Claim | Value |
| --- | --- |
| `aud` | `sts.amazonaws.com` |
| `sub` | `repo:abmbodj@93449335/Allowance@1461678353:ref:refs/heads/main` |
| `workflow` | `deploy` |
| `actor_id` | `93449335`, the repository owner |

This repository was created after 15 July 2026, so GitHub puts the owner and repository IDs in `sub`. A job with no environment has its ref there. So only the `deploy` workflow on `main`, started by the owner, gets credentials. A run from another branch, or one a collaborator starts, is refused. Starting a workflow needs write access, and changing `main` needs a push to it. Protect `main` if the plan allows it.

No OIDC subject customization is needed. Check the prefix once with `gh api repos/abmbodj/allowance/actions/oidc/customization/sub`, which should print `"use_default":true` and `"sub_claim_prefix":"repo:abmbodj@93449335/Allowance@1461678353"`. If someone later customizes the subject, update `github_oidc_sub_prefix` and the trust policy to match.

### Set up GitHub once

Add these repository variables (Settings > Secrets and variables > Actions > Variables) from `terraform output`:

| Variable | Value |
| --- | --- |
| `AWS_REGION` | The `region` you applied with, `us-east-1` by default. |
| `AWS_DEPLOY_ROLE_ARN` | `deploy_role_arn` |
| `INSTANCE_ID` | `instance_id` |

### Deploy

Apply any new migration to Supabase first. Then run the workflow from Actions > deploy > Run workflow on `main`, or with `gh workflow run deploy.yml --ref main`. The gateway is down for its drain and restart, up to about 70 seconds, because the instance runs one gateway container.

If `configure-aws-credentials` reports that it is not authorized to assume the role, compare the claims the first step printed with the table above.

### Roll back

`deploy.sh` rolls back by itself. When the new gateway does not become ready, it starts the image in `.env.good` again and the run fails. The run's log shows the gateway's last log lines.

To go back to an earlier release by hand, find its digest from your machine (each tag is a commit SHA, and ECR keeps the last 10 images):

```sh
aws ecr describe-images --repository-name allowance --output text \
  --query 'reverse(sort_by(imageDetails,&imagePushedAt))[].[imageTags[0],imageDigest]'
```

Then deploy it from a Session Manager shell:

```sh
sudo /opt/allowance/deploy.sh <ecr_repository_url>@sha256:<digest>
```

`/opt/allowance/.env.good` names the last image that passed. A manual deploy keeps the config files of the last workflow run.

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
