# Load test: local

Run 2026-11-27T21:42:45Z at commit 86700cf, grafana/k6:1.3.0.
Gateway host: 2 CPUs, 1.9 GiB as Docker reports it. Mock: 50ms to first byte, 8 chunks, no chunk delay.
Budgets (Redis) and the ledger (Postgres) are on. Every k6 VU is its own end user.

> **Local run, not the benchmark of record.** Colima VM with 2 vCPU and 2 GB on an Apple M2, shared with other running containers (about 50 MB of memory free during the run), and k6 on the same VM as the gateway. The load generator competes with the gateway for CPU, so latency and overhead here are inflated and the sustained rate is a lower bound. A 600 req/s step passed on a lone rerun (p99 61 ms) after failing twice here. This note was added after the run; everything below it is the script's output.

## 1. Gateway overhead

5 pairs at 100 req/s for 20s each, alternating direct-to-mock and through-the-gateway runs. All times are milliseconds, p50 / p99.

- **(a) k6 difference:** gateway end-to-end minus direct end-to-end at the same rate. A difference of percentiles, not a percentile of differences.
- **(b) Prometheus:** `allowance_gateway_overhead_seconds`, phase `pre` (parse, admit, rewrite) and `stream` (metering), interpolated within buckets.
- **Ledger:** `overhead_us` per request (pre + stream summed exactly), from Postgres.

| Pair | Direct to mock | Through gateway | (a) Difference | (b) pre | (b) stream | Ledger pre+stream | Error rate direct / gateway | Checks passed (gateway) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | 52.12 / 58.97 | 53.58 / 78.75 | **1.47 / 19.78** | 0.56 / 4.93 | 0.12 / 2.07 | 0.691 / 6.584 (2001 rows) | 0 / 0 | 1 |
| 2 | 51.97 / 60.52 | 53.27 / 64.81 | **1.30 / 4.30** | 0.47 / 4.44 | 0.10 / 0.98 | 0.598 / 4.085 (2001 rows) | 0 / 0 | 1 |
| 3 | 52.03 / 59.06 | 53.31 / 63.40 | **1.29 / 4.34** | 0.47 / 4.40 | 0.11 / 1.52 | 0.615 / 4.644 (2001 rows) | 0 / 0 | 1 |
| 4 | 51.98 / 63.33 | 53.12 / 66.17 | **1.14 / 2.84** | 0.45 / 6.17 | 0.09 / 0.93 | 0.585 / 6.305 (2000 rows) | 0 / 0 | 1 |
| 5 | 52.05 / 85.46 | 53.23 / 64.83 | **1.19 / -20.62** | 0.47 / 4.84 | 0.10 / 0.98 | 0.614 / 4.912 (2001 rows) | 0 / 0 | 1 |

Median of 5 pairs (min to max), ms:

| Method | p50 | p99 |
| --- | --- | --- |
| (a) k6 difference | 1.29 (1.14 to 1.47) | 4.30 (-20.62 to 19.78) |
| (b) Prometheus pre | 0.47 (0.45 to 0.56) | 4.84 (4.40 to 6.17) |
| (b) Prometheus stream | 0.10 (0.09 to 0.12) | 0.98 (0.93 to 2.07) |
| Ledger pre+stream | 0.61 (0.58 to 0.69) | 4.91 (4.08 to 6.58) |

## 2. Sustained throughput and 3. CPU and memory

Constant arrival rate, 30s per step, stopping at the first step with errors or failed checks above 0.1%, any dropped iteration (k6 could not start a request on time), or p99 above 1.5 times the lowest p99 of the stable steps before it. A step that fails is run once more, and the search stops only if the repeat fails too. CPU is `rate(process_cpu_seconds_total)` in cores, RSS is `process_resident_memory_bytes`, both over the step without its first 5s and last 1s. The docker stats columns are one sample at mid-step.

| Target req/s | Achieved req/s | p50 / p99 ms | p99 minus mock delay | Error rate | Dropped | Gateway CPU (cores) | Gateway RSS MiB | Gateway docker stats | k6 docker stats | Verdict |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 100 | 99.83 | 53.52 / 63.00 | 13.00 | 0 | 0 | 0.17 | 34.20 | cpu=12.36% mem=20.32MiB / 1.913GiB | cpu=16.03% | stable |
| 200 | 199.67 | 52.19 / 63.92 | 13.92 | 0 | 0 | 0.20 | 35.47 | cpu=19.93% mem=24.72MiB / 1.913GiB | cpu=19.88% | stable |
| 400 | 399.32 | 51.34 / 90.07 | 40.07 | 0 | 0 | 0.19 | 38.99 | cpu=17.50% mem=28.7MiB / 1.913GiB | cpu=11.51% | stable |
| 600 | 598.97 | 51.24 / 106.33 | 56.33 | 0 | 0 | 0.21 | 42.27 | cpu=20.24% mem=33.47MiB / 1.913GiB | cpu=13.01% | unstable |
| 600 | 598.61 | 51.31 / 138.46 | 88.46 | 0 | 10 | 0.22 | 42.28 | cpu=22.39% mem=34.39MiB / 1.913GiB | cpu=24.03% | unstable |

**Last stable step: 400 req/s.**

> | 400 | 399.32 | 51.34 / 90.07 | 40.07 | 0 | 0 | 0.19 | 38.99 | cpu=17.50% mem=28.7MiB / 1.913GiB | cpu=11.51% | stable |

### CPU profile at 400 req/s

A separate, unreported 30s run; 20s profile. Top functions by cumulative time are in `pprof-top.txt`, the profile in `cpu.pprof`.

```
File: allowance
Build ID: a0cd73cfc15bcdaad65365bf3959ab6e3f1cd9b4
Type: cpu
Time: 2026-11-27 16:49:19 EST
Duration: 20s, Total samples = 3.49s (17.45%)
Showing nodes accounting for 1.06s, 30.37% of 3.49s total
Dropped 219 nodes (cum <= 0.02s)
Showing top 30 nodes out of 347
      flat  flat%   sum%        cum   cum%
         0     0%     0%      1.94s 55.59%  net/http.(*conn).serve
         0     0%     0%      1.70s 48.71%  net/http.HandlerFunc.ServeHTTP
         0     0%     0%      1.70s 48.71%  net/http.serverHandler.ServeHTTP
         0     0%     0%      1.66s 47.56%  github.com/abmbodj/allowance/internal/gateway.(*Gateway).ServeHTTP
         0     0%     0%      1.66s 47.56%  github.com/abmbodj/allowance/internal/gateway.(*Gateway).chatCompletions
         0     0%     0%      1.66s 47.56%  net/http.(*ServeMux).ServeHTTP
         0     0%     0%      1.04s 29.80%  github.com/abmbodj/allowance/internal/gateway.(*Gateway).serve
     1.03s 29.51% 29.51%      1.03s 29.51%  internal/runtime/syscall/linux.Syscall6
         0     0% 29.51%      0.90s 25.79%  internal/poll.ignoringEINTRIO (inline)
         0     0% 29.51%      0.90s 25.79%  syscall.Syscall
         0     0% 29.51%      0.84s 24.07%  syscall.RawSyscall6
         0     0% 29.51%      0.72s 20.63%  github.com/abmbodj/allowance/internal/gateway.relay
         0     0% 29.51%      0.72s 20.63%  internal/poll.(*FD).Write
         0     0% 29.51%      0.72s 20.63%  syscall.Write (inline)
         0     0% 29.51%      0.72s 20.63%  syscall.write
         0     0% 29.51%      0.69s 19.77%  bufio.(*Writer).Flush
         0     0% 29.51%      0.67s 19.20%  net.(*conn).Write
         0     0% 29.51%      0.67s 19.20%  net.(*netFD).Write
         0     0% 29.51%      0.58s 16.62%  runtime.systemstack
         0     0% 29.51%      0.52s 14.90%  runtime.mcall
     0.02s  0.57% 30.09%      0.49s 14.04%  runtime.schedule
         0     0% 30.09%      0.48s 13.75%  github.com/redis/go-redis/v9.(*Script).EvalSha
         0     0% 30.09%      0.48s 13.75%  github.com/redis/go-redis/v9.(*Script).Run
         0     0% 30.09%      0.48s 13.75%  github.com/redis/go-redis/v9.cmdable.EvalSha
         0     0% 30.09%      0.48s 13.75%  github.com/redis/go-redis/v9.cmdable.eval
     0.01s  0.29% 30.37%      0.47s 13.47%  runtime.findRunnable
         0     0% 30.37%      0.47s 13.47%  runtime.park_m
```

## 4. Budget overspend at the edge

100 concurrent VUs for 10s, each sending a request every 100ms, all as end user `edge-1795815765` of app `edge`, whose daily cap is 1000000 nano-dollars ($0.001). Admission reserves each request's worst case and settle refunds the unused part, so every settle reopens room that all 100 VUs race for. Amounts in nano-dollars.

| Requests | Served | Refused at day cap | Other responses | Ledger rows (unsettled) | Redis day counter | Ledger charged | Cap | **Overspend** | Headroom left | Largest reservation | Verdict |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 9366 | 16 | 9350 | 0 | 16 (0) | 768000 | 768000 | 1000000 | **0** | 232000 | 262500 | PASS |

PASS needs 0 overspend, the Redis counter equal to the ledger's sum, one settled ledger row per served request, only 200s and day-cap 429s, and headroom smaller than one reservation, which shows the run reached the edge.

## 5. Fallback recovery

100 req/s for 60s. `mock-openai` is killed (SIGKILL) at 10s and started at 30s; the route falls back to `mock-anthropic`. The breaker opens after 5 consecutive failures and probes after a 10s cooldown that doubles per failed probe.

| Kill to first response served by the fallback | Kill to breaker open | Restart to breaker closed | Breaker closed to first response from the primary | Requests | Failed (k6) | Failed (gateway log) |
| --- | --- | --- | --- | --- | --- | --- |
| 148 ms | 0 ms | 9170 ms | 0 ms | 6001 | 7 | 7 |

Times are from the Docker daemon on the gateway host: the container's exit and start times and the timestamps of the gateway's log lines, written when a response completes. The kill is the earlier of the container's exit and the first failed attempt on it, so the first column includes the fallback's own 50ms answer. Restart to closed follows the cooldown schedule, not the restart. Requests in flight on the primary when it dies fail with a 504: the gateway does not resend a request the provider may have received. The gateway log from the kill on is in `fallback-gateway.log`.

