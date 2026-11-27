# Load test: local

Run 2026-11-27T22:25:06Z at commit 189cf28, gateway image cdc56d302ac8, grafana/k6:1.3.0@sha256:3ddc8b1a33a2c3d8edc6e99b6a762ae36cba08788463458f5e6a7703e14eb77d.
Gateway host: 2 CPUs, 1.9 GiB as Docker reports it. Mock, as the running container is set: 50ms to first byte, 8 chunks, 0s between chunks.
Budgets (Redis) and the ledger (Postgres) are on. Every k6 VU is its own end user.

## 1. Gateway overhead

5 pairs at 100 req/s for 20s each, alternating direct-to-mock and through-the-gateway runs. All times are milliseconds, p50 / p99.

- **(a) Added latency:** k6's gateway end-to-end minus direct end-to-end at the same rate. A difference of percentiles, not a percentile of differences. It covers everything the gateway adds, including the extra network hop.
- **(b) Prometheus:** `allowance_gateway_overhead_seconds`, phase `pre` (parse, admit, rewrite) and `stream` (metering), interpolated within buckets. Two separate histograms: their percentiles do not add.
- **Ledger, instrumented processing time:** `overhead_us` per request (pre + stream summed exactly), from Postgres. It leaves out auth, reading the body, the upstream dial and write, and every write and flush to the client, so it is a lower bound on (a).

| Pair | Direct to mock | Through gateway | (a) Added latency | (b) pre | (b) stream | Ledger processing time | Error rate direct / gateway | Checks passed (gateway) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | 52.00 / 62.56 | 53.58 / 64.95 | **1.58 / 2.39** | 0.56 / 4.00 | 0.14 / 0.93 | 0.694 / 3.611 (2001 rows) | 0 / 0 | 1 |
| 2 | 51.92 / 58.89 | 53.51 / 65.32 | **1.59 / 6.43** | 0.53 / 4.51 | 0.13 / 0.81 | 0.670 / 4.282 (2001 rows) | 0 / 0 | 1 |
| 3 | 52.08 / 61.54 | 53.55 / 64.61 | **1.48 / 3.08** | 0.52 / 4.21 | 0.13 / 1.03 | 0.675 / 3.871 (2001 rows) | 0 / 0 | 1 |
| 4 | 52.06 / 58.37 | 53.60 / 65.24 | **1.53 / 6.87** | 0.56 / 4.69 | 0.14 / 0.96 | 0.693 / 4.659 (2000 rows) | 0 / 0 | 1 |
| 5 | 52.07 / 60.16 | 53.69 / 64.34 | **1.62 / 4.18** | 0.59 / 4.81 | 0.13 / 1.13 | 0.720 / 5.450 (2000 rows) | 0 / 0 | 1 |

Median of 5 pairs (min to max), ms:

| Method | p50 | p99 |
| --- | --- | --- |
| (a) Added latency | 1.58 (1.48 to 1.62) | 4.18 (2.39 to 6.87) |
| (b) Prometheus pre | 0.56 (0.52 to 0.59) | 4.51 (4.00 to 4.81) |
| (b) Prometheus stream | 0.13 (0.13 to 0.14) | 0.96 (0.81 to 1.13) |
| Ledger processing time | 0.69 (0.67 to 0.72) | 4.28 (3.61 to 5.45) |

## 2. Sustained throughput and 3. CPU and memory

Constant arrival rate. Each step runs two 30s tries, and each try runs the same rate through the gateway and then straight to the mock. A step is stable only when both tries pass. A try fails on errors or failed checks above 0.1%, any dropped iteration (k6 could not start a request on time), any ledger row dropped or settle not `settled` during it, or added p99 (gateway p99 minus the direct p99 of the same try) above the limit in brackets: 20 ms for the first step, then 1.5 times the lowest added p99 of the stable steps before it, counting that lowest as at least 10 ms. The search stops at the first failed try. The direct control shows whether the mock or k6 also failed at that rate. CPU is `rate(process_cpu_seconds_total)` in cores and RSS is `process_resident_memory_bytes`, both over the try without its first 5s and last 1s. CPU above idle subtracts the idle floor. The docker stats columns are one sample at mid-try.

Idle floor: 0.01 cores and 31.67 MiB RSS over 20s with no traffic, Prometheus's 1s scrape included.

| Target req/s | Try | Achieved req/s | p50 / p99 ms | Direct p99 ms | Added p99 ms (limit) | Error rate | Dropped | Ledger drops + failed settles | Direct control | Gateway CPU (cores) | CPU above idle per request (ms) | Gateway RSS MiB | Gateway docker stats | k6 docker stats | Verdict |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 100 | 1 | 99.84 | 53.46 / 65.94 | 58.29 | 7.65 (20.00) | 0 | 0 | 0 | ok | 0.16 | 1.574 | 31.55 | cpu=16.10% mem=30.22MiB / 1.913GiB | cpu=10.35% | pass |
| 100 | 2 | 99.85 | 53.57 / 62.93 | 58.60 | 4.33 (20.00) | 0 | 0 | 0 | ok | 0.16 | 1.565 | 31.80 | cpu=8.07% mem=26.84MiB / 1.913GiB | cpu=8.70% | pass |
| 200 | 1 | 199.65 | 52.33 / 62.14 | 58.70 | 3.43 (15.00) | 0 | 0 | 0 | ok | 0.21 | 0.998 | 32.05 | cpu=11.04% mem=27.3MiB / 1.913GiB | cpu=14.99% | pass |
| 200 | 2 | 199.67 | 52.28 / 61.91 | 58.38 | 3.53 (15.00) | 0 | 0 | 0 | ok | 0.20 | 0.979 | 32.77 | cpu=18.69% mem=26.59MiB / 1.913GiB | cpu=12.68% | pass |
| 400 | 1 | 399.29 | 51.35 / 58.95 | 57.77 | 1.18 (15.00) | 0 | 0 | 0 | ok | 0.19 | 0.460 | 36.47 | cpu=17.32% mem=29.57MiB / 1.913GiB | cpu=10.79% | pass |
| 400 | 2 | 399.33 | 51.37 / 63.57 | 55.76 | 7.81 (15.00) | 0 | 0 | 0 | ok | 0.19 | 0.459 | 38.57 | cpu=20.74% mem=33.98MiB / 1.913GiB | cpu=15.64% | pass |
| 600 | 1 | 598.96 | 51.14 / 72.59 | 54.99 | 17.60 (15.00) | 0 | 0 | 0 | ok | 0.20 | 0.318 | 41.35 | cpu=19.54% mem=32.57MiB / 1.913GiB | cpu=13.39% | fail: added p99 over the limit |

**Last stable step: 400 req/s.** Its second try:

> | 400 | 2 | 399.33 | 51.37 / 63.57 | 55.76 | 7.81 (15.00) | 0 | 0 | 0 | ok | 0.19 | 0.459 | 38.57 | cpu=20.74% mem=33.98MiB / 1.913GiB | cpu=15.64% | pass |

First failed try: 600 req/s, try 1:  added p99 over the limit. The direct-to-mock control at that rate: ok.

Marginal CPU: 0.301 ms per request, the least-squares slope of gateway cores against achieved req/s over the idle point and every passing try.

### CPU profile at 400 req/s

A separate, unreported 30s run; 20s profile. Top functions by cumulative time are in `pprof-top.txt`, the profile in `cpu.pprof`.

```
File: allowance
Build ID: 2f16a1bedf7a2613dbbb4417c286120a6d9d4ca4
Type: cpu
Time: 2026-11-27 17:36:39 EST
Duration: 20s, Total samples = 3.50s (17.50%)
Showing nodes accounting for 1.17s, 33.43% of 3.50s total
Dropped 226 nodes (cum <= 0.02s)
Showing top 30 nodes out of 364
      flat  flat%   sum%        cum   cum%
         0     0%     0%      1.97s 56.29%  net/http.(*conn).serve
         0     0%     0%      1.65s 47.14%  net/http.HandlerFunc.ServeHTTP
         0     0%     0%      1.65s 47.14%  net/http.serverHandler.ServeHTTP
         0     0%     0%      1.61s 46.00%  github.com/abmbodj/allowance/internal/gateway.(*Gateway).ServeHTTP
         0     0%     0%      1.61s 46.00%  github.com/abmbodj/allowance/internal/gateway.(*Gateway).chatCompletions
         0     0%     0%      1.61s 46.00%  net/http.(*ServeMux).ServeHTTP
     1.12s 32.00% 32.00%      1.12s 32.00%  internal/runtime/syscall/linux.Syscall6
     0.02s  0.57% 32.57%      0.98s 28.00%  syscall.Syscall
         0     0% 32.57%      0.95s 27.14%  internal/poll.ignoringEINTRIO (inline)
         0     0% 32.57%      0.92s 26.29%  github.com/abmbodj/allowance/internal/gateway.(*Gateway).serve
         0     0% 32.57%      0.92s 26.29%  syscall.RawSyscall6
         0     0% 32.57%      0.71s 20.29%  github.com/abmbodj/allowance/internal/gateway.relay
         0     0% 32.57%      0.66s 18.86%  internal/poll.(*FD).Write
         0     0% 32.57%      0.65s 18.57%  syscall.Write (inline)
         0     0% 32.57%      0.65s 18.57%  syscall.write
         0     0% 32.57%      0.61s 17.43%  bufio.(*Writer).Flush
     0.01s  0.29% 32.86%      0.60s 17.14%  runtime.systemstack
         0     0% 32.86%      0.57s 16.29%  net.(*conn).Write
         0     0% 32.86%      0.57s 16.29%  net.(*netFD).Write
         0     0% 32.86%      0.47s 13.43%  runtime.mcall
     0.01s  0.29% 33.14%      0.45s 12.86%  runtime.findRunnable
         0     0% 33.14%      0.45s 12.86%  runtime.schedule
     0.01s  0.29% 33.43%      0.43s 12.29%  runtime.park_m
         0     0% 33.43%      0.40s 11.43%  github.com/redis/go-redis/v9.(*Script).EvalSha
         0     0% 33.43%      0.40s 11.43%  github.com/redis/go-redis/v9.(*Script).Run
         0     0% 33.43%      0.40s 11.43%  github.com/redis/go-redis/v9.cmdable.EvalSha
         0     0% 33.43%      0.40s 11.43%  github.com/redis/go-redis/v9.cmdable.eval
```

## 4. Budget overspend at the edge

100 concurrent VUs for 10s, each sending a request every 100ms, all as end user `edge-1795818306` of app `edge`, whose daily cap in the policy the gateway loaded is 1000000 nano-dollars. Admission reserves each request's worst case and settle refunds the unused part, so every settle reopens room that all 100 VUs race for. Amounts in nano-dollars.

| Requests | Served | Refused at day cap | Other responses | Ledger rows (unsettled or charge not cost) | Redis day counter | Ledger charged | Ledger provider cost | Cap | **Overspend** | Headroom left | Largest reservation | Verdict |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 9446 | 16 | 9430 | 0 | 16 (0) | 768000 | 768000 | 768000 | 1000000 | **0** | 232000 | 262500 | PASS |

PASS needs 0 overspend, the ledger's provider cost (usage times the policy's prices) within the cap, the Redis counter equal to the ledger's charged sum, one settled ledger row per served request charged exactly its cost, only 200s and day-cap 429s, and headroom smaller than one reservation, which shows the run reached the edge.

## 5. Fallback recovery

100 req/s for 60s. `mock-openai` is killed (SIGKILL) at 10s and started at 30s; the route falls back to `mock-anthropic`. The breaker opens after 5 consecutive failures and probes after a 10s cooldown that doubles per failed probe.

| Kill to first failed request | Kill to breaker open | Kill to first fallback response | Restart to breaker closed | Restart to first primary success | Requests | Failed (k6) | Failed (gateway log) |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 10 ms | 15 ms | 100 ms | 9416 ms | 9417 ms | 6000 | 7 | 7 |

Kill and restart are the Docker daemon's `kill` and `start` events for the mock (2026-11-27T22:37:27.976501107Z and 2026-11-27T22:37:48.681322189Z). Every other time is the daemon's timestamp on a gateway log line, which is written when a response completes, so the fallback column includes the fallback's own answer time. Restart to closed follows the cooldown schedule, not the restart. Requests in flight on the primary when it dies fail with a 504: the gateway does not resend a request the provider may have received. The gateway log from 5s before the kill on is in `fallback-gateway.log`.

