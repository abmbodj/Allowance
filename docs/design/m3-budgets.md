# M3: per-user budgets

Allowance caps each end user's LLM spend by subscription tier. Several replicas share one provider key and one Redis, and no user may spend past their cap, even when their requests race across replicas. This document is the contract for M3. The Lua scripts in `internal/budget/` are part of it and have been run against Redis 7.4.

## Problem

M1 forwards opaque request bodies and reports how each request ended (`ok`, `client_gone`, `upstream_unavailable`, `upstream_truncated`). M3 must refuse a request before it costs money whenever it could push the user past a rate limit, a daily cap or a monthly cap. The real cost is known only after the provider replies, and sometimes never, for example when a replica crashes. So the gateway reserves the worst case first and settles to the real cost after.

Decisions fixed before design:

- The reservation is the worst case. The gateway clamps `max_completion_tokens` to the tier and refuses users slightly early near their cap.
- Apps push tier changes to the gateway. Riven's Stripe and RevenueCat handlers already map events to users and tiers, and only Riven's `users` table can do that mapping.
- Limits are a per-user request rate plus daily and monthly cost caps, enforced in Redis Lua.
- Refusals are OpenAI-shaped errors, 429 with `Retry-After` when waiting helps.
- When the client disconnects, the gateway keeps reading upstream to the usage chunk and charges the actual cost.

## Usage

Riven pushes a tier after its webhook handler updates `users.subscription_tier`:

```ts
await fetch(`${GATEWAY}/v1/end-users/${userId}/tier`, {
  method: "PUT",
  headers: { Authorization: `Bearer ${RIVEN_GATEWAY_KEY}`, "Content-Type": "application/json" },
  body: JSON.stringify({ tier: "supporter", version: event.created * 1000 }),
});
// 200 {"tier":"supporter","version":1763380000000,"applied":true}
// A replay or an older push is also 200, with "applied":false and the state that won.
```

Chat completions are unchanged for the app. New refusals:

| Status | Code | When |
| --- | --- | --- |
| 429 + Retry-After | `rate_limited` | The tier's request rate is exceeded. |
| 429 + Retry-After | `daily_budget_exceeded`, `monthly_budget_exceeded` | The worst case would pass the cap. Retry-After points at the UTC period reset. |
| 403 | `model_not_in_tier` | The tier doesn't allow the model. |
| 400 | `request_exceeds_tier_budget` | One request's worst case is larger than a whole period's cap, so waiting never helps. |
| 400 | `unsupported_parameter` | A request field whose cost can't be bounded (audio output, `prediction`, `web_search_options`, non-default `service_tier`). |
| 503 + Retry-After | `budget_unavailable` | Redis is unreachable. The gateway fails closed. |

The gateway handler is the only caller of the budget package:

```go
chat, err := openai.ParseChat(body)
if err != nil { badRequest(w, err); return }

hold, err := g.budget.Admit(ctx, budget.Account{App: c.App, User: c.EndUserID}, chat.Demand())
if err != nil { writeBudgetError(w, err); return }

upstream := chat.Rewrite(hold.MaxOutputTokens()) // clamp max_completion_tokens, force include_usage
status, out, usage := g.forward(w, r, upstream, chat.HideUsage())
hold.Settle(settlement(status, out, usage))      // detached, retried, idempotent
```

The public surface of `internal/budget` is `Admit`, `Hold.Settle` and `SetTier`. Keys, scripts, prices, periods, tiers and TTLs stay behind it.

## Shape

### Redis keys

Every key for one account shares the `{app:user}` hash tag, so one script touches one slot and Redis Cluster works unchanged. End-user IDs can't contain `:`, `{` or `}` (M1 validates them).

```
alw:{app:user}:tier               HASH   name, version            no TTL, written only by settier.lua
alw:{app:user}:rate               STRING GCRA arrival time, µs on the Redis clock
alw:{app:user}:d:<YYYY-MM-DD>     STRING committed nano-dollars for the UTC day     expires 2 days after the day ends
alw:{app:user}:m:<YYYY-MM>        STRING committed nano-dollars for the UTC month   expires 35 days after the month ends
alw:{app:user}:h:<hold id>        HASH   a amount, t tier, m max output; s charged, v bound violated once settled   TTL = hold lifetime
```

### The invariant

A period counter equals settled spend plus live reservations. Reserve adds the full reservation. Settle applies `actual - reserved` and marks the hold settled with its charge. Expiry deletes the hold and nothing else, so an unsettled hold stays charged in full.

Why spend can't pass the cap:

1. Admission is one Lua call that increments the counter only when `counter + amount <= cap`. Redis runs scripts one at a time, so racing replicas queue. After every admission, `counter <= cap`.
2. Each hold's real cost is at most its reservation, because the input bound below is a true upper bound and the gateway writes the clamped `max_completion_tokens` into the upstream request.
3. Each hold leaves the counter exactly once. Settle records its charge on the hold, so a second settle finds the record and changes nothing, and a settle after expiry finds no hold and changes nothing. Expiry changes no counter.
4. So the real provider cost in a period is at most its counter, which is at most the cap.

Step 2 is the only step that rests on modelling. If it ever fails, settle charges the real excess anyway and returns a flag the gateway logs as an error.

A crashed or frozen replica can only over-charge its user, never let them overspend. There is no heartbeat, no sweeper and no refund-on-expiry path. The hold TTL is the request lifetime cap (15 minutes) plus the settle retry window plus a margin, so a healthy replica always settles first.

### Admission in one round trip

The stored tier decides the clamp and the amount, and Go can't read it without a race. So Go prices the request under every tier of the app (two or three, pure and in memory) and passes the table as ARGV. `reserve.lua` reads the stored tier, picks its row, falls back to the default tier when the user is unknown or the stored tier left the config, runs GCRA on Redis `TIME`, checks the day and month caps, and commits the rate slot, both counters and the hold together or not at all.

Reserve is idempotent on the hold id. A retry after an ambiguous network error finds the hold key and returns admitted without charging again.

Period attribution uses the gateway's clock, because Lua must be told every key it touches. The hold records which day and month keys it was charged to, so a stream that crosses midnight settles against yesterday. Clock skew can move a request across midnight by milliseconds but can't break any single counter's cap.

### Input bound without a tokenizer

OpenAI's tokenizers are byte-level BPE, so every token covers at least one byte. The bound is:

```
input_tokens <= body_bytes - image_payload_bytes + images * image_token_cap + segments * segment_overhead + base_overhead
```

Field names, JSON escaping and unknown fields all add bytes, so the bound stays an over-count when OpenAI adds request fields. On English text it over-reserves input about 4x, which costs a user near their cap a slightly early refusal and is refunded at settle. Output is exact: `min(request ?? tier default, tier max)`, multiplied by `n`.

### Money

`budget.Nanos` is int64 nano-dollars. Config gives prices per million tokens as decimal strings, and load converts them to exact integer nano-dollars per token ($0.75/M is 750, $4.50/M is 4500). Cost is integer multiplication with no rounding. Load rejects any price that isn't a whole number of nano-dollars per token, and any cap above 2^53 nano-dollars, so Lua's doubles stay exact.

### Settlement

| Observed | Charge |
| --- | --- |
| Usage seen in the response, under any outcome | The actual cost. |
| `upstream_unavailable`, or a non-2xx upstream status | Nothing. |
| Anything else (2xx without usage, `upstream_truncated`) | The full reservation. |

To see usage in every success case:

- **Always meter.** The gateway forces `stream_options.include_usage` on streams. When the client didn't ask for it, the meter drops the final usage-only event, so the client sees the stream it asked for.
- **Drain on disconnect.** The upstream request runs on `context.WithoutCancel(r.Context())` bounded by the 15 minute request lifetime. When the client leaves, the gateway stops writing and keeps reading to the usage chunk. This replaces M1's cancel-on-disconnect. The operator pays for the undelivered rest of a stopped reply, and in return the user's charge and the M4 ledger match the provider's invoice.

Settle runs on a detached context with three attempts over about two seconds. If every attempt fails, the hold expires charged in full. A retry is safe even when an earlier attempt ran and only its reply was lost: the hold stays until its TTL with the first settle's charge, and a replay returns that charge and moves nothing. The same holds for the driver's own retries.

### Tier pushes

`settier.lua` stores `{name, version}` only when the version is newer. Equal or older pushes return the stored state with `applied:false`. The version is an app-chosen integer that only grows per user. Riven uses the provider event time in milliseconds, and the backfill script uses `users.updated_at`. A tier change applies from the next admission. Counters carry over, so a downgrade below current spend refuses until the period resets.

### Packages

```
internal/budget    Policy (YAML), Nanos, Demand, quotes (pure). Admit, Hold.Settle, SetTier (Redis). Embedded Lua.
internal/openai    ParseChat, Chat.Demand, Chat.Rewrite, the usage meter and usage-chunk hiding.
internal/gateway   Wiring, the tier endpoint, the settlement table, error mapping.
```

`budget` knows no wire format. M2 adds `internal/anthropic`, which produces the same `Demand` and `Usage`.

Not in M3: an in-process tier cache, background goroutines, a remaining-budget endpoint (M4, with the ledger), per-app aggregate caps.

## Synthesis decision

Two design candidates ran, one on Opus and one on Sonnet. A Fable run failed when its usage credits ran out. No cross-judge ran, because every available judge model came from the same vendor as the orchestrator. The base was picked against a rubric: proof soundness, interface depth, moving parts, retry safety, tier race and verification.

- **Base: the Opus candidate.** A hold is a TTL key whose expiry leaves it charged, settle marks the hold settled in place, and every tier's quote goes to Lua in one round trip. It has fewer moving parts than the alternative and its scripts had already been run against Redis.
- **Grafted from the Sonnet candidate:**
  - reserve is idempotent on the hold id;
  - money is exact nano-dollars per token instead of rounded micro-dollars;
  - the test plan gains a deterministic clock and a differential test of the Lua against a Go reference model.
- **Rejected from the Sonnet candidate:**
  - the hold state machine with lazy reaping, which does the same job with more code;
  - a guessed tier with a second round trip on mismatch;
  - charging the full reservation on disconnect, which the user decided against.

Verification of the merged `reserve.lua` on Redis 7.4:

- 100 parallel reserves at a cap of 1000 with an amount of 95 admitted exactly 10 and refused 90 at the day cap. The counter ended at 950.
- Three replays of one hold id charged once.
- A new hold id charged again.

## Tradeoffs accepted

- We accept charging a crashed replica's holds in full, in exchange for zero overspend with no heartbeat, sweeper or refund path.
- We accept about 4x over-reservation of English input, in exchange for a bound that follows from how the tokenizer works and needs no tokenizer dependency.
- We accept that a user blocked only by their own in-flight requests gets a Retry-After for the period reset, not for when those requests settle.
- We accept paying for the undelivered rest of a stopped stream, in exchange for charges that match the provider's invoice.
- We accept 503s while Redis is down, in exchange for the zero-overspend claim holding without exceptions.
- We accept sending every tier's quote to Lua on each request, in exchange for one round trip and no tier race.

## Alternatives considered

- **Holds in a per-user sorted set, swept inside every script.** Equally safe when expiry charges, but every script carries reaping code. It would buy only a precise Retry-After for users blocked by their own in-flight requests.
- **Expiry refunds the hold, with a lease heartbeat.** This is the common design and it is unsafe. A replica frozen past its lease settles after other requests have spent the refunded room.
- **Cancel upstream on disconnect and charge the reservation.** Cheaper for the operator, but a Stop press bills the full reservation, and the ledger stops matching the invoice.
- **Read the tier, then reserve.** A tier push between the two calls admits a request under stale caps, and it doubles Redis latency.
- **A tokenizer at request time.** It adds a large dependency, still has no answer for images, and is still an estimate for tools. It is kept only as a test-time check on the byte bound.

## Open questions

- **Redis durability.** An async failover can lose the last increments, and a restart without AOF resets counters. The plan is AOF `everysec` with that one-second window written down in the README.
- **Riven's M6 fallback.** If Riven treats a 503 `budget_unavailable` as "call OpenAI directly", the system fails open by Riven's choice. That exception should be stated in M6.
- **The `image_token_cap` value for gpt-5.4-mini.** It must come from OpenAI's image sizing rules. A value that is too low is the likeliest way step 2 fails.
- **Billing on non-2xx.** The settlement table assumes OpenAI bills nothing for a non-2xx response. A response-header timeout on a non-stream request is the case to confirm.

## Test plan

- `TestContention_100ParallelAtEdge` uses three `Budget` instances against one testcontainers Redis, with a cap that fits exactly 10 holds. 100 goroutines are released together. The test expects exactly 10 admissions, a poller never sees the counter above the cap, and after settling the counter equals the sum of actual costs.
- A differential test runs 10,000 random reserve, settle, expire and tier operations against both Redis and a Go reference model of the invariant, on a fake clock.
- Settle tests cover a double settle, a settle after expiry, a bound violation, and settling nothing.
- Tier push tests cover out-of-order pushes, replays, an unknown tier name, and a stored tier that has left the config.
- GCRA tests check that a burst is admitted exactly and that refusals don't use up a slot.
- Period tests cover a hold that crosses midnight and settles against the day it was charged to, and a month rollover.
- Meter tests check that the usage chunk is hidden when the client didn't ask for it, that a disconnect drains to usage, and that a truncation keeps the reservation.
- A property test checks the input bound. A test-time tokenizer must never count more tokens than the byte bound.

## Next step

Build `internal/budget` against these scripts, with the contention test first, before any gateway wiring.
