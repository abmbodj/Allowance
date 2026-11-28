# Allowance

Allowance is an LLM gateway that caps each end user's spend by subscription tier. It is an OpenAI-compatible proxy for `POST /v1/chat/completions`. Clients authenticate with an app key and must send `X-End-User-ID`. Before forwarding, it reserves the request's worst-case cost against the user's rate limit and daily and monthly caps in Redis, and after the reply it settles to the cost the provider reported. The design is in [docs/design/m3-budgets.md](docs/design/m3-budgets.md).

## Configuration

| Variable | Meaning |
| --- | --- |
| `OPENAI_BASE_URL` | Upstream origin, default `https://api.openai.com`. |
| `OPENAI_API_KEY` | Upstream key. Required. |
| `ANTHROPIC_BASE_URL`, `ANTHROPIC_API_KEY` | Anthropic origin, default `https://api.anthropic.com`, and key. Configured only when the key is set. Startup fails when the policy prices a model on `provider: anthropic` without it. |
| `GEMINI_BASE_URL`, `GEMINI_API_KEY` | Gemini origin, default `https://generativelanguage.googleapis.com`, and key. The same rules as Anthropic's. |
| `GATEWAY_APP_KEYS` | `app:key,app:key`. Required. Every app needs an entry in the policy. |
| `GATEWAY_ADDR` | Listen address, default `:8080`. |
| `REDIS_URL` | Redis for budgets, such as `redis://localhost:6379/0`. |
| `ALLOWANCE_POLICY` | Path to the policy YAML. See [config/policy.example.yaml](config/policy.example.yaml). |
| `DATABASE_URL` | Postgres for the ledger of every admitted request. Requires budgets. Apply `internal/ledger/migrations/` by hand first. |
| `METRICS_ADDR` | Prometheus listener, default `:9464`. `off` disables it. |

`REDIS_URL` and `ALLOWANCE_POLICY` go together. With neither set, the gateway forwards requests with no spend limit and logs a warning at startup. With both set, it refuses to start when the policy is invalid, when an app in `GATEWAY_APP_KEYS` has no policy, when Redis is unreachable, or when Redis's `maxmemory-policy` is not `noeviction`. If Redis disables `CONFIG`, the gateway can't check that setting and warns instead.

Run Redis with AOF `appendfsync everysec`. A crash can lose up to one second of charges.

Apps push tier changes with their app key. `version` must grow per user, for example the billing event time in milliseconds:

```sh
curl -X PUT localhost:8080/v1/end-users/u1/tier -H 'Authorization: Bearer riven-key' \
  -d '{"tier":"supporter","version":1763380000000}'
# {"applied":true,"tier":"supporter","version":1763380000000}
```

## Running locally

```sh
docker run -d --name allowance-redis -p 6379:6379 redis:7.4
MOCK_CHUNKS=10 MOCK_CHUNK_DELAY=200ms go run ./cmd/mockprovider   # :9090; MOCK_DELAY sets time to first byte

OPENAI_BASE_URL=http://localhost:9090 OPENAI_API_KEY=sk-test GATEWAY_APP_KEYS=riven:riven-key \
REDIS_URL=redis://localhost:6379 ALLOWANCE_POLICY=config/policy.example.yaml go run ./cmd/allowance

curl -N localhost:8080/v1/chat/completions -H 'Authorization: Bearer riven-key' -H 'X-End-User-ID: u1' \
  -d '{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}],"stream":true}'
```

Test with `go test -race ./...`. The budget, gateway and ledger tests start Redis and Postgres with testcontainers, so they need Docker.

## Local stack with the ledger and Grafana

```sh
docker compose -f deploy/compose.yaml up -d --build --remove-orphans
go run ./cmd/loadgen        # prints per-tier agreement of ledger, Prometheus and its own tally
open http://localhost:3000/d/allowance   # admin / admin
```

The stack runs one mock container per provider: `mock-openai`, `mock-anthropic` and `mock-gemini`. `deploy/policy.yaml` routes `gpt-5.4-mini` to OpenAI, then Anthropic, then Gemini. `--remove-orphans` removes the single `mockprovider` container from older checkouts.

`deploy/outage.sh` runs loadgen for two minutes, kills `mock-openai` at 20s and starts it again at 60s. Requests move to Anthropic, and OpenAI's breaker opens. Its probes fail at about 30s and 50s as the cooldown doubles, and the probe at about 90s closes it. Loadgen prints the success ratio of admitted requests and the count served by each model. It still fails unless the ledger, Prometheus and its own tally agree per tier. Requests that failed at the kill are counted as admitted but not priced, since loadgen saw no usage for them, unless the body broke after its usage chunk, which the gateway charged. The run also fails when fewer than 95% of admitted requests were served (`-min-success 0.95`), and any exit, Ctrl-C included, starts `mock-openai` again.

On SIGTERM the gateway drains requests (up to 30s), waits for their settles (15s) and flushes the ledger (10s), 55s in all. Give the process a stop grace period of at least 60s wherever you run it: `deploy/compose.yaml` sets `stop_grace_period: 60s`, and Kubernetes needs `terminationGracePeriodSeconds: 60`. The 10s Docker and 30s Kubernetes defaults kill it mid-drain, and the holds still open expire charged in full.

Postgres applies the migrations only to an empty volume. After pulling a new migration, apply it to the running stack before rebuilding the gateway, which refuses a schema without it:

```sh
docker compose -f deploy/compose.yaml exec -T postgres psql -U allowance -d allowance < internal/ledger/migrations/0003_routes.sql
```

0003 is safe to apply while the old gateway runs: its rows still land, with provider `openai` and a null route. Its two backfill updates rewrite every existing row in one statement each. On a large table, skip them and run them in batches afterward, for example `update allowance.requests set route = model where id in (select id from allowance.requests where route is null limit 10000)` until it updates nothing, and the same for `cache_write_input_tokens`.

The ledger design is in [docs/design/m4-ledger.md](docs/design/m4-ledger.md).

## Deploying

Production is one arm64 EC2 instance running `deploy/prod/` with Docker Compose, created by `infra/terraform/` and deployed by the manual `deploy` workflow. [docs/deploy.md](docs/deploy.md) covers the instance, bootstrapping a new AWS account, the pipeline and rollback.

## Benchmark

The load test runs the gateway against mock providers that answer after a fixed 50ms, so the numbers measure the gateway's own code. Budgets (Redis) and the ledger (Postgres) stay on, as in production. k6 runs from the `grafana/k6:1.3.0` image, pinned by digest like every image in the bench stack, and every VU is its own end user.

| Number | Scenario | How |
| --- | --- | --- |
| Added latency, p50 and p99 | `overhead` | 5 alternating pairs at 100 req/s: k6 straight to the mock, then through the gateway. Added latency is the gateway's k6 percentile minus the direct one. The run also reports the gateway's instrumented processing time, from `allowance_gateway_overhead_seconds` in Prometheus (`pre` is parse, admit and rewrite, `stream` is metering) and from the ledger's per-request `overhead_us`. That time leaves out auth, the body read, the upstream dial and write, and every write and flush to the client, so it is a lower bound on added latency, not a substitute for it. |
| Sustained requests per second | `sustained` | Steps from 100 to 2000 req/s. Each step runs two 30s tries, each through the gateway and then straight to the mock at the same rate. A step is stable only when both tries pass. A try fails on errors or failed checks above 0.1%, any dropped iteration, any ledger drop or failed settle, or added p99 (gateway p99 minus that direct p99) over 20 ms on the first step, then over 1.5 times the lowest earlier added p99, counted as at least 10 ms. The direct run is the control that shows whether the mock or k6 failed too. The last stable step is the number. |
| CPU and memory at that load | `sustained` | A 20s idle window gives the CPU floor. Each try reports `process_cpu_seconds_total` and `process_resident_memory_bytes`, CPU above the floor per request, and a mid-step `docker stats` sample. The run fits marginal CPU per request across the idle point and every passing try, then takes a CPU profile in a separate run at the last stable rate. |
| Budget overspend | `edge` | 100 VUs for 10s as one user whose daily cap fits about twenty requests. The cap is read from the policy the gateway loaded. Fails unless Redis and the ledger agree, the ledger's provider cost and charge stay within the cap, and every served request has one settled row charged exactly its cost. |
| Fallback recovery | `fallback` | 100 req/s for 60s. `mock-openai` is killed at 10s and started at 30s. Every time is measured from the Docker daemon's own `kill` and `start` events, on the same clock as the gateway's log timestamps, so the k6 machine's clock does not matter. |

### Reproduce

```sh
docker compose -p allowance-bench -f deploy/bench/compose.yaml up -d --build
bench/run.sh <label>                # all four scenarios; the local run took 13 minutes
bench/run.sh <label> edge fallback  # or a subset
```

The run writes `bench/results/<label>/results.md` and every raw k6 summary next to it. The header records the commit (and whether the tree had uncommitted changes), the gateway image, and the mock settings read from the running container. It needs `sh`, `curl`, `jq` and Docker, plus Go to print the profile. A missing metric or a failed query stops the run. The bench project uses its own name, image tag and ports (gateway 18080, mock 19090, Prometheus 19091), so it runs beside the dev stack.

To run k6 from a separate machine, as the numbers of record should be, start the stack on the gateway host with `BENCH_BIND=0.0.0.0`. That publishes the gateway (with the fixed bench keys), the mock and Prometheus's query API with no authentication, so the instance's security group must admit ports 18080, 19090 and 19091 from the k6 machine's IP only, and SSH from wherever you run the script. The production instance has no SSH, so [docs/deploy.md](docs/deploy.md#benchmark-on-the-instance) forwards the Docker socket over Session Manager instead. Then on the k6 machine:

```sh
GATEWAY_URL=http://<host>:18080 MOCK_URL=http://<host>:19090 PROM_URL=http://<host>:19091 \
GATEWAY_DOCKER_HOST=ssh://<user>@<host> bench/run.sh ec2-<instance-type>
```

`GATEWAY_DOCKER_HOST` is where the script sends every `docker` command for the gateway host: logs, events, `kill`, `start`, `exec` into Redis and Postgres, and `docker stats`. It uses Docker's own SSH transport, so the `<user>` must be able to run `docker` on the host without sudo. k6 itself runs on the local Docker.

### Results

**EC2 (numbers of record): not run yet.** They come from the instance type deployed in milestone 6, with k6 on a separate machine in the same region.

| Number | EC2 `<instance type>` |
| --- | --- |
| Added latency p50 / p99 | pending |
| Sustained req/s (p99 at that rate) | pending |
| CPU floor / marginal CPU per request / RSS at that rate | pending |
| Budget overspend | pending |
| Fallback: kill to breaker open / to first fallback response | pending |

The resume's "Y ms p99 gateway overhead" is the added latency p99 from the EC2 run, with its range across pairs. If that range is wider than the median, quote the p50 instead.

**Local, for development only.** Colima VM with 2 vCPU and 2 GB on an Apple M2, shared with other containers, with k6 on the same VM. k6 competes with the gateway for the same two cores, so these numbers overstate latency and understate throughput. Full output: [bench/results/local/results.md](bench/results/local/results.md).

| Number | Local result |
| --- | --- |
| Added latency p50 / p99 (k6 gateway minus direct) | 1.58 / 4.18 ms, median of 5 pairs; p50 range 1.48 to 1.62, p99 range 2.39 to 6.87 |
| Instrumented processing time p50 / p99, ledger | 0.69 / 4.28 ms, median of 5 pairs; p99 range 3.61 to 5.45 |
| Instrumented processing time, Prometheus | `pre` 0.56 / 4.51 ms and `stream` 0.13 / 0.96 ms (p50 / p99, bucket-interpolated; separate histograms whose percentiles do not add) |
| Sustained req/s | 400 req/s, both tries passed with 0 errors and 0 drops; p99 58.95 and 63.57 ms, added p99 1.18 and 7.81 ms. 600 req/s failed its first try on added p99 (17.60 ms over a 15 ms limit) while its direct control passed. |
| CPU at 400 req/s | 0.19 cores in both tries; idle floor 0.01 cores |
| Marginal CPU per request | 0.30 ms (least-squares slope over the idle point and the 6 passing tries) |
| RSS at 400 req/s | 36 to 39 MiB; 32 MiB idle |
| Budget overspend | 0 nano-dollars: 9,446 requests, 16 served, 9,430 refused at the cap; Redis = ledger charged = ledger cost = 768,000 of 1,000,000 |
| Fallback recovery | kill to first failed request 10 ms, to breaker open 15 ms, to first fallback response 100 ms (includes the fallback's own 50 ms); 7 of 6,000 requests failed, the ones in flight on the killed mock; restart to breaker closed 9.4 s (the cooldown schedule) |

What the local run does and does not show:

- Added latency is the number to quote. Its p50 was stable across pairs (1.48 to 1.62 ms) and its p99 moved by a factor of three (2.39 to 6.87 ms). The instrumented processing time covers about 0.7 ms of the 1.6 ms p50. The rest is work the gateway does outside the instrumented phases, such as writing and flushing each chunk to the client, plus the extra network hop through Docker.
- The 600 req/s failure was on added p99, and the direct control at that rate passed, so the mock and k6 kept up. Gateway CPU stayed at 0.20 cores, a tenth of the VM's two cores, so the gateway was not CPU-bound either. This run does not show what limited it, and one failed try at a 15 ms limit is close to this host's noise. Treat 400 req/s as a lower bound for this host.
- CPU is not linear in rate here. CPU above the idle floor per request fell from 1.57 ms at 100 req/s to 0.46 ms at 400 req/s, and gateway CPU barely moved from 200 to 600 req/s (0.19 to 0.21 cores). The 0.30 ms marginal figure is a least-squares fit over that curve, not a per-request constant, so do not extrapolate capacity from it.
- The CPU profile at 400 req/s (3.50 s of samples in 20 s): 28% is syscalls, mostly writes, and `relay` with its per-chunk flush is 20%. The Redis reserve and settle scripts (`EvalSha`) are 11%, the Go scheduler's `findRunnable` 13%, allocation 10%, and JSON decoding about 7%.
- In-flight requests on a provider that dies fail with a 504, because the gateway does not resend a request the provider may have received. Requests that start after the breaker opens go to the fallback.
