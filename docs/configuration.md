# Configuration

Every setting is an environment variable. The policy file sets the models, prices, routes, apps and tiers: [config/policy.example.yaml](../config/policy.example.yaml) is a commented example, and [deploy/prod/policy.yaml](../deploy/prod/policy.yaml) is production's.

| Variable | Meaning |
| --- | --- |
| `OPENAI_BASE_URL` | Upstream origin, default `https://api.openai.com`. |
| `OPENAI_API_KEY` | Upstream key. Required. |
| `ANTHROPIC_BASE_URL`, `ANTHROPIC_API_KEY` | Anthropic origin, default `https://api.anthropic.com`, and key. Configured only when the key is set. Startup fails when the policy prices a model on `provider: anthropic` without it. |
| `GEMINI_BASE_URL`, `GEMINI_API_KEY` | Gemini origin, default `https://generativelanguage.googleapis.com`, and key. The same rules as Anthropic's. |
| `GATEWAY_APP_KEYS` | `app:key,app:key`. Required. Every app needs an entry in the policy. |
| `GATEWAY_ADDR` | Listen address, default `:8080`. |
| `REDIS_URL` | Redis for budgets, such as `redis://localhost:6379/0`. |
| `ALLOWANCE_POLICY` | Path to the policy YAML. See [config/policy.example.yaml](../config/policy.example.yaml). |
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
