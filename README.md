# Distributed Flash-Sale & Idempotent Payment Engine

A high-throughput flash-sale backend in **Go**, with a **Next.js** frontend. It demonstrates:

- **Sub-50 ms reservations during traffic spikes.** Redis Lua scripts act as an atomic admission gate.
- **Zero overselling and zero inventory drift.** Postgres is the source of truth, enforced by `CHECK` constraints, conditional updates, partial unique indexes and state-machine triggers.
- **Exactly-once payments.** Three layers of idempotency, plus a crash-recovery worker that asks the payment provider for the truth.
- **Synthetic scale.** A k6 suite pushes thousands of virtual users, scripted failure drills test outages, and an auto-generated benchmark report records the results.

Everything except the frontend runs locally for free. The frontend is deployed on Vercel (Hobby).

<!-- RESULTS:START -->
## Results (local laptop: Intel Core Ultra 7 165H, 22 logical CPUs, WSL2 + Docker, single Redis and Postgres)

| Scenario | Load | Outcome | Latency |
|---|---|---|---|
| **Flash-sale rate spike** (`reserve_rate`) | ramp to **5,000 req/s**, 112k requests | exactly **100/100** sold, `invariant_ok` | server **p95 15.6 ms / p99 31.8 ms**; client p95 32 ms |
| Flash-sale rate spike | ramp to 2,000 req/s, 45k requests | 100/100, `invariant_ok` | server p95 4.5 ms; client p50 1.4 ms, p95 10.9 ms |
| Thundering herd (`reserve_spike`) | **10,000 VUs**, 50k users, all at t=0 | 100/100, 0 errors, **0 oversell, 0 drift** | server p95 28 ms; client p95 753 ms (queueing in k6 and the kernel at 10k simultaneous connections) |
| Thundering herd | 5,000 VUs, 25k users | 100/100, `invariant_ok` | server p95 32 ms |
| **3 API replicas behind nginx** (`scale3_*`) | 2,000 VUs herd, then 2.8k req/s | 100/100 across processes, `invariant_ok` | server p95 31.9 ms (rate run) |
| Ingress shedding (`RATE_LIMIT_GLOBAL_RPS=2000`) | 2,000 VUs | **51.7% shed with `429`**, still 100/100 | server p95 21 ms |
| Soak (70% catalog, 30% reserve) | 1,000 req/s for 1 min | 0% failed | p50 0.96 ms, p95 1.9 ms |
| Saturation point | ramp to 8,000 req/s (6.5k achieved) | 100/100, `invariant_ok` | p95 above SLO: the laptop's limit |
| Go micro-benchmarks | `BenchmarkReserveScript` | auto-pipelined **37 µs/op** vs 68 µs/op unbatched | |

Exactly-once checkout, chaos recovery (20% declines, 10% timeout-after-success), expiry, and the Redis-outage, Postgres-latency and API-crash drills all **PASS**. Full tables are in [loadtest/results/REPORT.md](loadtest/results/REPORT.md) and [loadtest/results/DRILLS.md](loadtest/results/DRILLS.md).

> **Two load shapes, two questions.** `reserve_rate` ramps the *arrival rate*, which is how latency SLOs are defined, and it enforces server p95 < 50 ms and p99 < 100 ms. `reserve_spike` fires every VU in the same millisecond to prove *correctness* under maximum contention. Its client latency is dominated by burst size divided by single-threaded Redis throughput, plus k6 and the kernel accepting 10k connections at once on the same laptop.
<!-- RESULTS:END -->

---

## Architecture

```mermaid
flowchart LR
  subgraph Browser
    UI[Next.js on Vercel<br/>client-side calls only]
  end
  subgraph Local["Your machine (WSL2 / Docker)"]
    LB[nginx<br/>scale profile]
    subgraph API["Go API (Gin) x N"]
      RL[Global + per-user<br/>token buckets]
      RES[Reserve]
      CHK[Checkout]
      W[Workers: sweeper,<br/>reconciler, recovery]
      SSE[SSE hub]
    end
    R[(Redis<br/>Lua gate, holds, idempotency locks,<br/>PSP ledger)]
    P[(Postgres<br/>orders, payments, inventory)]
    PSP[[Mock PSP<br/>chaos-configurable]]
    PR[Prometheus] --> GF[Grafana]
  end
  UI -- REST + SSE --> LB --> RL
  UI -. or direct :8080 .-> RL
  RL --> RES --> R
  RES -- winners only --> P
  CHK --> R
  CHK --> PSP
  CHK --> P
  W --> R
  W --> P
  SSE --> R
  PR -. scrape /metrics .-> API
```

### Request path for `POST /api/v1/reservations`
1. The **global token bucket** sheds excess traffic with `429` and `Retry-After` before any storage call. The **per-user bucket** (scoped per route) limits double-clickers and bots.
2. **`reserve.lua`** runs atomically in Redis. It checks for an existing hold (idempotent per user), checks stock, runs `DECRBY`, sets a hold key with `PX ttl`, and adds `ZADD holds <expires_at> uid|order_id`. It uses Redis `TIME`, so clock skew between API nodes doesn't matter.
   - **Auto-pipelining:** concurrent reserve calls are coalesced by a pool of workers into one `EVALSHA` pipeline per round trip. There are no timers, so an idle system adds no latency. On this machine pipelining raises Redis throughput from 39k to 546k ops/s, and the batcher reloads scripts after `NOSCRIPT`, for example after a Redis restart.
   - **Sold-out fast path:** after an instance sees `SOLD_OUT`, it skips the 63 µs Lua script for `SOLD_OUT_CACHE_MS` (250 ms). It only `GET`s the caller's own hold key, about 1 µs, so existing holders still get their idempotent `200` replay. This path can only *deny*, never grant, so it can't oversell. Units returned by expiry become visible within 250 ms.
3. **Sold-out requests return `409` without ever touching Postgres.** Only the winners (≈ stock count) insert a `PENDING` order.
4. If the Postgres insert fails, a compensating `release.lua` returns the unit to Redis. If Redis is down, the request **fails closed** with `503`; it never falls back to an unguarded path.

### Request path for `POST /api/v1/checkout` (exactly-once)
| Layer | Mechanism | Protects against |
|---|---|---|
| 1 | Redis `SET idem:<uid>:<key> <sha256(body)> NX EX 30` | Concurrent duplicates while one request is still running (double-clicks). They get `409 REQUEST_IN_PROGRESS` with `Retry-After: 1` |
| 2 | `payments.idempotency_key UNIQUE` and a stored **byte-identical** response | Retries after completion. The stored status and body are replayed with `Idempotent-Replayed: true`. The same key with a different body returns `422` |
| 3 | Partial unique index `payments(order_id) WHERE status IN (PROCESSING, SUCCEEDED, UNKNOWN)` | A second idempotency key for an already-paying or paid order returns `409 PAYMENT_ALREADY_EXISTS` |
| 4 | Payment provider (PSP) ledger is idempotent by key, plus **fencing** in recovery | Double charges after timeouts or crashes |

Flow:
1. Take the lock.
2. Insert a `PROCESSING` payment row.
3. **`claim.lua`** moves the hold from `holds` to `paying`, with a lease. This fails with `410` if the hold has expired.
4. Call the PSP with a deadline.
5. On success, one Postgres transaction marks the order `COMPLETED`, runs `inventory.stock_count - 1 WHERE stock_count >= 1`, and marks the payment `SUCCEEDED` with the stored response. Then **`commit.lua`** runs.
6. On a decline, the payment and order are marked `FAILED` and **`release.lua`** returns the unit.
7. On a timeout, the payment is marked `UNKNOWN` and the API returns `202`. The **recovery worker** then *fences* the PSP key. If the charge never landed, it records a decline so a late in-flight charge can't succeed. It then settles the payment either way.

### Invariants (checked continuously)
```
redis_available + |holds| + |paying|  ==  pg.inventory.stock_count            (zero drift)
initial_stock - pg.stock_count        ==  count(orders WHERE status=COMPLETED)  (zero oversell)
every order has at most 1 SUCCEEDED payment                                     (zero double charge)
```
`GET /api/v1/admin/sale/verify?product_id=…` reports all three. The reconciler checks them every 30 s and exports `inventory_drift`. It only alerts if drift persists across two checks, because a single check can catch a commit between its Postgres and Redis steps. If Redis loses its data, the reconciler **rebuilds Redis from Postgres**: pending orders become holds (or paying entries, if a payment is live), and stock is set to `pg_stock - holds`.

### Races resolved by a single atomic `ZREM`
The sweeper (expiry), checkout (`claim`), payment failure (`release`) and success (`commit`) all start by trying to remove the member `uid|order_id` from a sorted set inside a Lua script. Exactly one of them can succeed, so a unit can never be returned twice or sold after it expired. `TestClaimExpireReleaseRace` fires claim, expire and release concurrently at the expiry boundary 1,000 times and checks that `available + holds + paying == 1` after every iteration.

### Failure modes
| Failure | Behaviour |
|---|---|
| Redis down | Reservations and checkouts return `503` (fail closed). Reads that need stock return `503`. No oversell is possible |
| Postgres slow or down | Winners' order inserts fail; the compensating release returns the unit, and the client gets `503`. Sold-out traffic is unaffected (it never reaches Postgres) |
| PSP declines | `402`; the unit goes back to stock and the order becomes `FAILED` |
| PSP times out after charging | `202 UNKNOWN`; recovery finds `SUCCEEDED` in the PSP ledger and completes the order exactly once |
| API crash mid-checkout | Payment left `PROCESSING`; after the lease expires, recovery fences and settles it |
| Redis data loss | The reconciler rebuilds stock and holds from Postgres |
| Client double-click or retry storm | One charge; the rest get `409` (in progress) or a replayed response |
| Hold expires | The sweeper (on every replica, made safe by `ZREM`) returns the unit and marks the order `EXPIRED`; checkout returns `410` |

---

## Repository layout
```
backend/    Go API (Gin, go-redis v9, pgx v5, goose migrations embedded, Prometheus)
  cmd/api/                     serve | migrate
  internal/store/redisstore/   Lua scripts (reserve/claim/commit/release/expire) + wrappers
  internal/store/pg/           Postgres source of truth
  internal/service/            reservation, checkout, admin/verify, workers
  internal/httpapi/            router, handlers, auth + rate-limit middleware, SSE
  internal/integration/        5k-goroutine oversell, race, exactly-once, recovery tests
  migrations/                  SQL DDL with constraints + state-machine triggers
frontend/   Next.js (App Router, Tailwind) — catalog, live stock, hold countdown, chaos checkout, ops dashboard
loadtest/   k6 scenarios (rate SLO, herd, retry, double-click, chaos, expiry, soak), failure drills, REPORT.md + DRILLS.md
infra/      docker-compose (postgres, redis, toxiproxy, prometheus, grafana; profiles app/scale), nginx, dashboards
tools/      benchreport (k6 JSON -> REPORT.md)
scripts/    wsl-env.sh (runs Go inside WSL against container IPs)
docs/       API.md (full contract), PROJECT_GUIDE.md (end-to-end developer & interview guide), INTERVIEW_STORY.md (problem → solution walkthrough)
Taskfile.yml
```

## Quick start (local)
Prerequisites: Go ≥ 1.26, Node LTS, Docker (Docker Desktop, or Docker Engine inside WSL2), k6, and [go-task](https://taskfile.dev).

```powershell
task up            # postgres, redis, toxiproxy, prometheus (:9090), grafana (:3001)
task dev           # Go API on :8080 (auto-migrates and seeds 3 demo products)
task dev:web       # Next.js on :3000
task test          # unit tests
task test:integration
task test:race     # race detector (runs in a golang container)
task loadtest:rate    # latency SLO: ramp to 5,000 req/s
task loadtest:spike   # correctness: thundering herd (VUS=1000 USERS=5000 by default)
task verify        # invariant report (SKU=FLASH-001)
task drills        # redis-down, pg-latency, api-crash (stop `task dev` first)
task up:scale      # 3 API replicas behind nginx on :8090
task bench         # full benchmark matrix -> loadtest/results/REPORT.md
```

> **Windows + Docker-in-WSL note:** in WSL's default NAT networking mode, every Windows→WSL `localhost` call goes through a relay. That adds about 1.3 ms per Redis round trip and caps throughput below 1k ops/s. The Taskfile therefore runs Go and k6 **inside WSL** when Docker is only available there. [`scripts/wsl-env.sh`](scripts/wsl-env.sh) also points the API at the containers' bridge IPs, which bypasses `docker-proxy` and nearly halves Redis round-trip time. Alternatively, set `networkingMode=mirrored` in `%UserProfile%\.wslconfig`.

## Deploying the frontend to Vercel (free)
1. Push this repo to GitHub, then import it in Vercel with **Root Directory = `frontend`**.
2. Set the environment variable `NEXT_PUBLIC_API_BASE_URL`. Use `http://localhost:8080` when you demo from your own machine, or the URL printed by `task tunnel` (a free Cloudflare quick tunnel) to share the demo.
3. Make sure the backend's `CORS_ORIGINS` includes your Vercel URL. `https://*.vercel.app` is allowed by default.

All API calls run in the browser, because Vercel's servers can't reach your laptop. The backend answers Chrome's Private Network Access preflight with `Access-Control-Allow-Private-Network: true`. The UI shows an "API unreachable" banner whenever the local API is down.

## API
Base path `/api/v1`. The full contract is in [docs/API.md](docs/API.md).

| Endpoint | Notes |
|---|---|
| `POST /auth/guest` | HS256 guest JWT |
| `GET /products`, `GET /products/:id` | Live stock from Redis |
| `GET /stream/stock` | SSE; one poller fans out to all clients |
| `POST /reservations` | `{product_id}`: `201` new, `200` replay, `409 SOLD_OUT`/`ALREADY_PURCHASED`, `429`, `503` |
| `POST /checkout` | `{order_id}` + `Idempotency-Key`: `200`, `202 UNKNOWN`, `402`, `409`, `410`, `422` |
| `GET /orders`, `GET /orders/:id` | Owner only |
| `GET /ops/stats` | RPS, p50/p95/p99, pool stats, per-product drift |
| `POST /admin/sale/reset`, `GET /admin/sale/verify`, `GET/PUT /admin/psp` | Bearer `ADMIN_TOKEN` |
| `/healthz`, `/readyz`, `/metrics` | |

## Configuration
See [backend/.env.example](backend/.env.example). Key knobs:
- `HOLD_TTL_SECONDS` (600)
- `RATE_LIMIT_GLOBAL_RPS` / `_BURST`
- `RATE_LIMIT_USER_RPS` / `_BURST`
- `PSP_*` chaos settings (also adjustable at runtime)
- `PG_MAX_CONNS`
- `REDIS_POOL_SIZE`, `REDIS_MIN_IDLE_CONNS`
- `REDIS_PIPELINE_WORKERS`
- `SOLD_OUT_CACHE_MS`
- `PPROF_ADDR` (debug-only profiling listener)

## Known trade-offs
- **Single Redis is the throughput ceiling.** On this laptop each reserve script takes about 63 µs of Redis CPU, which caps it at roughly 15k winners/s. The engine saturates around 6.5k req/s end to end with k6 running on the same machine. Scaling further means sharding sales across Redis nodes; the `{product_id}` hash tag already keeps each product's keys in one cluster slot.
- **The sold-out cache is per instance and eventually consistent.** A unit returned by expiry or a decline can be invisible for up to `SOLD_OUT_CACHE_MS`. It never causes an oversell.
- **Token buckets are per instance.** With N replicas, the effective global limit is N × the configured limit, so the `scale` profile divides it by 3. A Redis-backed limiter (GCRA) would be the next step.
- **One unit per user per product.** This is enforced by the `orders_one_active_per_user_product` partial unique index. Quantity > 1 would need `DECRBY qty` and a multi-unit commit.
- **The mock PSP keeps its ledger in Redis** to simulate an external system that survives API crashes. A real PSP would be queried over HTTP using the same idempotency key.
