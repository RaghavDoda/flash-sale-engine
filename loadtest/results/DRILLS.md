# Failure drills

Run with `task drills` (or `task drill:redis-down`, `task drill:pg-latency`, `task drill:api-crash`) while the infra containers are up (`task up`) and nothing else is listening on `:8080`. Each drill builds the API, starts it, injects the failure, and exits non-zero unless every correctness invariant holds afterwards. The scripts are in [`loadtest/drills/`](../drills/).

Last run: 2026-12-03, on a laptop with an Intel Core Ultra 7 165H (22 logical CPUs). Docker Engine, the API and k6 all ran inside WSL2 (Ubuntu 24.04).

| Drill | Injected failure | Expected behaviour | Result |
|---|---|---|---|
| **redis-down** | 1. `docker compose stop redis` while holds exist<br>2. restart Redis (AOF)<br>3. `FLUSHALL`, which wipes all Redis data including the Lua script cache | 1. Reservations return **503 (fail closed)**; nothing is oversold<br>2. The 10 holds survive via AOF<br>3. The reconciler **rebuilds Redis from Postgres**, and the batcher reloads the Lua script after `NOSCRIPT` | **PASS**: 503 during the outage. After the restart: 10 holds, 40 available, drift 0. After `FLUSHALL` the state was rebuilt to `active_holds=10, redis_available=40`, the next reservation returned 201, and `invariant_ok=true` |
| **pg-latency** | Toxiproxy adds 200 ms (±20 ms) to every Postgres response, under a 500-VU herd (3,000 users, 50 units) | Winners slow down; sold-out traffic doesn't, because it never touches Postgres. No oversell | **PASS**: 50/50 reserved, 0 failed requests. p50 16–27 ms (sold-out path); only the winners' tail (p99 ≈ 1.9 s) pays the database latency. `drift=0`, `invariant_ok=true` |
| **api-crash** | `SIGKILL` the API 4 s into a chaotic checkout run (200 users, 200 units, 20% declines, 10% timeout-after-success, PSP latency 300±200 ms), then restart it | Payments left in `PROCESSING`/`UNKNOWN` are settled by the recovery worker, which fences the PSP key. Every unit is either sold once or returned | **PASS**: 150 completed with 150 succeeded payments, 50 failed with their units returned. `double_charged_orders=0`, `paying=0`, `pending_orders=0`, `drift=0`, `invariant_ok=true` |

## Related correctness suites (k6, same run)
| Suite | What it proves | Result |
|---|---|---|
| `checkout_double_click` | 5 identical concurrent checkouts per order (100 orders) | **PASS**: 100 succeeded payments for 100 orders, the rest replayed or `409`, 0 double charges |
| `checkout_chaos` | 20% declines and 10% timeout-after-success, settled by recovery | **PASS**: 88 completed and 12 returned to stock, `invariant_ok` after recovery |
| `expiry` (`HOLD_TTL_SECONDS=30`) | Holds that are never paid return to stock | **PASS**: 100 of 100 expired, `redis_available` back to 100 |
| `reserve_retry` | Every user retries 3–10 times | **PASS**: exactly one hold per user; every retry replayed the same `order_id` |
| Go integration (`task test:integration`) | 5,000-goroutine oversell; claim, expire and release racing 1,000×; 20 concurrent identical checkouts; timeout recovery; byte-identical replay; Redis rebuild; sold-out fast path keeps holder replays | **PASS** (8 tests); also clean under `go test -race` |
