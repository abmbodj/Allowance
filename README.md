<h1 align="center">Allowance</h1>

<p align="center">An LLM gateway that gives each end user of your app a spending cap.</p>

<p align="center">
  <a href="#quick-start"><strong>Quick start</strong></a> ·
  <a href="#how-it-works">How it works</a> ·
  <a href="#in-production">In production</a> ·
  <a href="#documentation">Docs</a>
</p>

Your app has one provider key, and every user spends from it. One heavy free user, a runaway retry loop or a scripted client can spend a month of margin in an afternoon. Allowance sits between your backend and the provider and gives every end user a rate limit plus a daily and a monthly cost cap, set by their subscription tier. A request that could cross a cap is refused before it costs anything.

It speaks the OpenAI chat completions API, so the integration is a base URL and one header. It serves all of [Locy](#in-production)'s users in production.

## What you get

- **Caps that hold under load.** Each request reserves its worst-case cost in Redis before it is forwarded, then settles to what the provider billed. Racing requests from one user across many replicas can't overspend: the edge test sends 100 concurrent clients as one user against a small cap and measures **0** overspend.
- **Drop-in.** OpenAI-compatible `POST /v1/chat/completions`, streaming included. Send `X-End-User-ID` with each request. Nothing else in the request changes.
- **Tiers pushed from your billing.** Your Stripe or RevenueCat webhook sends `PUT /v1/end-users/{id}/tier`. Versioned writes mean a replayed or out-of-order event never downgrades anyone.
- **Failover across providers.** A route like `gpt-5.4-mini → claude-haiku-4-5 → gemini-2.5-flash` moves traffic when a provider fails, with a circuit breaker per provider. Anthropic and Gemini replies are translated back to OpenAI's shape, and each is priced at the model that served it.
- **A ledger of every request.** One Postgres row per admitted request, with the tokens, the provider's cost, what the user was charged, which provider served it and how long the gateway itself took.
- **Metrics.** Prometheus counters and histograms for requests, refusals, cost, overhead and breakers, plus a Grafana dashboard for the local stack.
- **Safe restarts.** On SIGTERM it drains requests, waits for their settles and flushes the ledger, so a deploy doesn't lose charges.

## Quick start

You need Go and Docker. This runs the gateway against a local mock provider, so it spends nothing.

**1. Start Redis and the mock provider.**

```sh
docker run -d --name allowance-redis -p 6379:6379 redis:7.4
go run ./cmd/mockprovider   # :9090
```

**2. Start the gateway** with the example policy, whose `free` tier allows $0.05 a day.

```sh
OPENAI_BASE_URL=http://localhost:9090 OPENAI_API_KEY=sk-test GATEWAY_APP_KEYS=riven:riven-key \
REDIS_URL=redis://localhost:6379 ALLOWANCE_POLICY=config/policy.example.yaml go run ./cmd/allowance
```

**3. Send a request as an end user.**

```sh
curl -N localhost:8080/v1/chat/completions -H 'Authorization: Bearer riven-key' -H 'X-End-User-ID: u1' \
  -d '{"model":"gpt-5.4-mini","messages":[{"role":"user","content":"hi"}],"stream":true}'
```

Against a real provider, point `OPENAI_BASE_URL` at it (the default is OpenAI) and set your own key. [Development](docs/development.md) has the full local stack with Postgres, Prometheus, Grafana and one mock per provider.

## How it works

```mermaid
sequenceDiagram
    participant App as Your backend
    participant GW as Allowance
    participant R as Redis
    participant P as Provider
    participant L as Ledger (Postgres)
    App->>GW: chat completion + X-End-User-ID
    GW->>R: reserve the worst case (rate, day, month)
    alt it could cross a cap
        R-->>GW: refused
        GW-->>App: 429 daily_budget_exceeded
    else room left
        R-->>GW: hold
        GW->>P: forward, max tokens clamped to the tier
        P-->>GW: stream + usage
        GW-->>App: stream, unchanged
        GW->>R: settle to the real cost
        GW->>L: one row per request
    end
```

1. **Admit.** The gateway prices the request's worst case: its input tokens, images included, plus the tier's maximum completion tokens. A Lua script in Redis checks the user's rate limit and both caps and reserves that amount in one atomic step.
2. **Forward.** It clamps `max_completion_tokens` to the tier, asks for usage in the stream, and sends the request along the model's route. If the provider fails before replying, the next one in the route takes it.
3. **Settle.** When the usage arrives, the hold is replaced by the actual cost. If the client hangs up, the gateway keeps reading to the usage chunk, so the user is still charged what the provider billed. A hold that never settles, for example after a crash, expires charged in full, so an error never gives a user free spend.

Refusals use OpenAI's error shape, so existing client code already handles them:

| Status | `code` | When |
| --- | --- | --- |
| 429 | `rate_limited` | Too many requests in the tier's window. |
| 429 | `daily_budget_exceeded` | The request could cross today's cap. |
| 429 | `monthly_budget_exceeded` | The request could cross this month's cap. |
| 403 | `model_not_in_tier` | The tier doesn't include that model. |
| 400 | `request_exceeds_tier_budget` | The request's worst case is larger than a whole day or month of the tier. |

Each 429 carries `Retry-After`: the rate window for `rate_limited`, the next UTC day or month for the caps.

The designs are in [docs/design](docs/design): [budgets](docs/design/m3-budgets.md), [the ledger](docs/design/m4-ledger.md) and [providers and routes](docs/design/m2-providers.md).

## Connect your app

Send each user's requests with your app key and their ID:

```ts
const res = await fetch(`${GATEWAY_URL}/v1/chat/completions`, {
  method: "POST",
  headers: { Authorization: `Bearer ${APP_KEY}`, "X-End-User-ID": user.id, "Content-Type": "application/json" },
  body: JSON.stringify({ model: "gpt-5.4-mini", messages, stream: true }),
});
```

When a user's subscription changes, push their tier. `version` must grow for each user. The billing event's time in milliseconds works:

```sh
curl -X PUT $GATEWAY_URL/v1/end-users/u1/tier -H 'Authorization: Bearer riven-key' \
  -d '{"tier":"supporter","version":1763380000000}'
# {"applied":true,"tier":"supporter","version":1763380000000}
```

A user with no pushed tier gets the app's `default_tier`. Tiers, caps, models and routes live in one policy file:

```yaml
routes:
  gpt-5.4-mini: [gpt-5.4-mini, claude-haiku-4-5, gemini-2.5-flash]

apps:
  riven:
    default_tier: free
    tiers:
      free:
        rate: {requests: 20, per: 1m, burst: 5}
        daily_cap: "0.05"     # dollars
        monthly_cap: "1"
        completion_tokens: {default: 1024, max: 4096}
        models: [gpt-5.4-mini]
```

[Configuration](docs/configuration.md) lists every setting and what the gateway checks at startup.

## In production

Allowance has served [Locy](https://locyapp.com), an iOS app with about 4,000 users, since November 2026. Every one of Locy's chat, title, recap and fact-check calls goes through it. The gateway runs on one `t4g.small` instance (2 vCPU, 2 GB, arm64) behind Caddy. Redis is on the instance, and the ledger is in Supabase Postgres.

Locy's backend falls back to calling OpenAI directly if the gateway is unreachable, fails or is slow to start a stream, so a gateway outage costs caps, not chat.

### A week of real traffic

From 2026-11-29 to 2026-12-06, 100% of Locy's users. Every number comes from [`bench/week.sh`](bench/week.sh), which reads the ledger, the instance's Prometheus and Locy's own trace table.

| Number | Result |
| --- | --- |
| Requests / end users | `TBD` / `TBD` |
| Added latency, p50 / p99 (the gateway's own processing per request) | `TBD` / `TBD` ms |
| Provider cost per active user, mean / median | $`TBD` / $`TBD` for the week |
| Total provider cost | $`TBD` |
| Cap refusals (rate / day / month) | `TBD` / `TBD` / `TBD`, `TBD`% of requests |
| Fallback rate: calls Locy sent straight to OpenAI because the gateway failed | `TBD`% (`TBD` of `TBD`) |
| Requests that never settled | `TBD` |

### Load test on the production instance

The gateway against mock providers that answer in a fixed 50 ms, so the numbers measure the gateway's own code, with budgets and the ledger on. k6 runs from a separate machine in the same region. Method and the full local run: [Benchmark](docs/benchmark.md).

| Number | `t4g.small` |
| --- | --- |
| Added latency, p50 / p99 | `TBD` / `TBD` ms |
| Sustained throughput (p99 at that rate) | `TBD` req/s (`TBD` ms) |
| CPU per request / RSS at that rate | `TBD` ms / `TBD` MiB |
| Budget overspend, 100 concurrent clients as one user | `TBD` |
| Provider killed → breaker open / first fallback response | `TBD` ms / `TBD` ms |

## Documentation

- [Configuration](docs/configuration.md): environment variables, startup checks and Redis durability
- [Development](docs/development.md): the local stack, the outage drill, shutdown and migrations
- [Deploying](docs/deploy.md): the EC2 instance, a new AWS account, the deploy workflow and rollback
- [Benchmark](docs/benchmark.md): what each scenario measures, how to run it, and the local results
- Design: [providers and routes](docs/design/m2-providers.md), [budgets](docs/design/m3-budgets.md), [the ledger](docs/design/m4-ledger.md)

## Repository

```text
cmd/
  allowance/       the gateway
  mockprovider/    OpenAI, Anthropic and Gemini mocks for tests and the bench
  loadgen/         load generator that checks the ledger, Prometheus and its own tally agree
internal/
  gateway/         HTTP handlers, routing, streaming and metering
  budget/          the policy, pricing and the Redis Lua scripts
  provider/        one adapter per provider: OpenAI, Anthropic and Gemini
  openai/          reads and rewrites requests, meters responses
  breaker/         per-provider circuit breaker
  ledger/          batched Postgres writes and migrations
config/            example policy
deploy/            local stack, bench stack and production compose files
infra/terraform/   the AWS instance and its IAM
bench/             k6 scenarios, run.sh and week.sh
```

Run the tests with `go test -race ./...`. The budget, gateway and ledger tests start Redis and Postgres with testcontainers, so they need Docker.
