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

## Benchmark

The load test runs the gateway against mock providers that answer after a fixed 50ms, so the numbers measure the gateway's own code. Budgets (Redis) and the ledger (Postgres) stay on, as in production. k6 runs from the pinned `grafana/k6:1.3.0` image, and every VU is its own end user.

| Number | Scenario | How |
| --- | --- | --- |
| Gateway overhead, p50 and p99 | `overhead` | 5 alternating pairs at 100 req/s: k6 straight to the mock, then through the gateway. Reported three ways: (a) the difference of k6's end-to-end percentiles, (b) `allowance_gateway_overhead_seconds` from Prometheus (`pre` is parse, admit and rewrite, `stream` is metering), and the ledger's exact per-request `overhead_us` (pre plus stream). |
| Sustained requests per second | `sustained` | 30s steps from 100 to 2000 req/s. A step fails on errors or failed checks above 0.1%, any dropped iteration, or p99 above 1.5 times the lowest p99 before it. A failing step runs once more. The last stable step is the number. |
| CPU and memory at that load | `sustained` | `process_cpu_seconds_total` and `process_resident_memory_bytes` per step, a mid-step `docker stats` sample, and a CPU profile from a separate run at the last stable rate. |
| Budget overspend | `edge` | 100 VUs for 10s as one user whose daily cap fits about twenty requests. Fails unless Redis and the ledger agree and charge no more than the cap. |
| Fallback recovery | `fallback` | 100 req/s for 60s. `mock-openai` is killed at 10s and started at 30s. Times come from the gateway host's Docker daemon, so the k6 machine's clock does not matter. |

### Reproduce

```sh
docker compose -p allowance-bench -f deploy/bench/compose.yaml up -d --build
bench/run.sh <label>                # all four scenarios, about 8 to 15 minutes
bench/run.sh <label> edge fallback  # or a subset
```

The run writes `bench/results/<label>/results.md` and every raw k6 summary next to it. It needs `sh`, `curl`, `jq` and Docker, plus Go to print the profile. The bench project uses its own name, image tag and ports (gateway 18080, mock 19090, Prometheus 19091), so it runs beside the dev stack.

To run k6 from a separate machine, as the numbers of record should be, start the stack on the gateway host with `BENCH_BIND=0.0.0.0` behind a firewall that admits only the k6 machine, then on the k6 machine:

```sh
GATEWAY_URL=http://<host>:18080 MOCK_URL=http://<host>:19090 PROM_URL=http://<host>:19091 \
HOST_EXEC="ssh <user>@<host>" bench/run.sh ec2-<instance-type>
```

`HOST_EXEC` prefixes every `docker` command the script runs on the gateway host: logs, `kill`, `start`, `exec` into Redis and Postgres, and `docker stats`.

### Results

**EC2 (numbers of record): not run yet.** They come from the instance type deployed in milestone 6, with k6 on a separate machine in the same region.

| Number | EC2 `<instance type>` |
| --- | --- |
| Gateway overhead p50 / p99 | pending |
| Sustained req/s (p99 at that rate) | pending |
| CPU / RSS at that rate | pending |
| Budget overspend | pending |
| Fallback: kill to first fallback response / to breaker open | pending |

**Local, for development only.** Colima VM with 2 vCPU and 2 GB on an Apple M2, shared with other containers, with k6 on the same VM. k6 competes with the gateway for the same two cores, so these numbers overstate overhead and understate throughput. Full output: [bench/results/local/results.md](bench/results/local/results.md).

| Number | Local result |
| --- | --- |
| Gateway overhead p50 / p99, ledger (exact per request) | 0.61 / 4.91 ms (median of 5 runs; p99 range 4.08 to 6.58) |
| Gateway overhead p50 / p99, Prometheus `pre` + `stream` | 0.47 + 0.10 / 4.84 + 0.98 ms (bucket-interpolated, separate histograms) |
| Gateway overhead p50 / p99, k6 difference | 1.29 / 4.30 ms (p99 range -20.62 to 19.78: too noisy on a shared host to use) |
| Sustained req/s | 400 req/s, 0 errors, p99 90 ms. 600 req/s failed twice on p99 and dropped iterations. |
| CPU / RSS at 400 req/s | 0.19 cores / 39 MiB |
| Budget overspend | 0 nano-dollars: 9,366 requests, 16 served, 9,350 refused at the cap, Redis = ledger = 768,000 of 1,000,000 |
| Fallback recovery | kill to breaker open 0 ms, to first fallback response 148 ms (includes the fallback's own 50 ms); 7 of 6,001 requests failed, the ones in flight on the killed mock |

What the local run does and does not show:

- The k6 difference includes the second hop through Docker's network and the client's own scheduling, and its p99 swings by 40 ms between runs here. The ledger figure is the gateway's own time per request and is the one to quote.
- The gateway was not the limiter at 600 req/s: it used 0.21 cores, and the VM was about 55% idle by `vmstat`. The failures came as stalls with dropped k6 iterations, and a lone rerun at 600 req/s passed. The limiter on this host is inconclusive. The likely cause is the shared, memory-starved VM, not the gateway.
- The CPU profile at 400 req/s: about 30% of gateway CPU is write and read syscalls, mostly one flush per streamed chunk (`relay`), 14% is the Redis reserve and settle scripts (`EvalSha`), 14% is the Go scheduler and 12% is allocation. JSON parsing is under 10%. At 0.17 cores for 400 req/s the gateway spends about 0.44 ms of CPU per request.
- In-flight requests on a provider that dies fail with a 504, because the gateway does not resend a request the provider may have received. Requests that start after the first failure go to the fallback.
