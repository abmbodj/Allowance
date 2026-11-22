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
