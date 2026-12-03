# Load tests and failure drills

All scenarios target `http://localhost:8080` by default and reset `FLASH-001` through the admin API in `setup()`. Set `BASE_URL`, `ADMIN_TOKEN`, `JWT_SECRET`, `STOCK` and `SKU` with `-e` as needed. Results land in `loadtest/results/`. Run `task report` to regenerate [REPORT.md](results/REPORT.md); the drill results are in [DRILLS.md](results/DRILLS.md).

## Scenarios

Run them through the Taskfile. It uses the `grafana/k6` image with host networking, inside WSL when Docker lives there:

```powershell
task loadtest:rate RATE=5000            # latency SLO under a ramping arrival-rate spike
task loadtest:spike VUS=5000 USERS=25000 # correctness under a thundering herd
task loadtest:retry
task loadtest:double-click
task loadtest:chaos
task loadtest:expiry                     # API must run with HOLD_TTL_SECONDS=30
task loadtest:soak RATE=1000 DURATION=1m
task bench                               # full matrix + Go benchmarks + REPORT.md
```

For pure oversell and latency tests, start the API with `RATE_LIMIT_GLOBAL_RPS=1000000 RATE_LIMIT_GLOBAL_BURST=1000000`. To demonstrate ingress shedding, lower the limit instead (for example `RATE_LIMIT_GLOBAL_RPS=2000 RATE_LIMIT_GLOBAL_BURST=500`).

| Script | Load shape | Pass criteria |
|---|---|---|
| `reserve_rate.js` | `ramping-arrival-rate` from 0 to `RATE` req/s over 5 s, held for 20 s; one unique user per request | ≤ `STOCK` holds, 0 unexpected statuses, server p95 < 50 ms and p99 < 100 ms, client p95 < 100 ms, invariant OK |
| `reserve_spike.js` | `shared-iterations`: every VU fires at t=0 and 10% retry immediately | ≤ `STOCK` holds, retries replay the same `order_id`, 0 drift, no oversell, pending orders == holds + paying. Latency is reported but not gated: it is bounded by burst size ÷ single-threaded Redis throughput |
| `reserve_retry.js` | Each user retries 3–10 times | Exactly one `201` per user; every retry is a `200` with the same `order_id` |
| `checkout_double_click.js` | Reserve, then 5 identical concurrent checkouts with one key | One non-replayed success per order; the rest are `Idempotent-Replayed: true` or `409`; order `COMPLETED` |
| `checkout_chaos.js` | PSP set to 20% declines and 10% timeout-after-success | Recovery settles every `UNKNOWN` payment; teardown waits for `invariant_ok` with no pending orders, then restores PSP defaults |
| `expiry.js` | Reserve the full stock and never pay | After TTL + sweep, every hold is expired and stock is back to `STOCK` |
| `soak.js` | `constant-arrival-rate`: 70% catalog reads, 30% reservations | < 1% failed requests (`409`/`429` are expected outcomes), p99 < 200 ms |

## Failure drills

`task drills` runs all three: `drill:redis-down`, `drill:pg-latency` and `drill:api-crash`. Each drill builds and starts its own API, so stop `task dev` first. The bash scripts in [`drills/`](drills/) run inside WSL or Linux and print `PASS` or `FAIL`.

## Windows notes

- With Docker only inside WSL, run the API and k6 **inside WSL**. The Taskfile does this automatically. The Windows→WSL localhost relay costs about 1.3 ms per round trip and caps throughput below 1k ops/s.
- If you run k6 natively on Windows at more than about 10k VUs, widen the ephemeral port range once from an elevated shell: `netsh int ipv4 set dynamicport tcp start=10000 num=55535`.
- Keep k6 HTTP keep-alive on (the default). Keep `PG_MAX_CONNS`, `REDIS_POOL_SIZE`, `REDIS_PIPELINE_WORKERS` and `GOMAXPROCS` the same between runs you want to compare.