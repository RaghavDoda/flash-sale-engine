# Flash-Sale Engine: End-to-End Developer & Interview Guide

> How to use this guide
> - Sections 1–4: what the system is, why it exists, technology choices, architecture
> - Sections 5–12: code map, data model, Redis design, request flows, races, idempotency, consistency, rate limiting
> - Sections 13–18: performance engineering, observability, frontend, testing, results, failure modes
> - Sections 19–22: configuration, API, developer workflow, limits and roadmap
> - Section 23: interview question bank with crisp answers
> - Sections 24–25: numbers cheat sheet to memorize, glossary
> - Start here for the narrative version: [INTERVIEW_STORY.md](INTERVIEW_STORY.md)

---

## 1. Project at a glance

| Item | Value |
|---|---|
| Name | Distributed Flash-Sale & Idempotent Payment Engine |
| One-liner | Sells limited stock to thousands of simultaneous buyers in under 50 ms, **never oversells** and **never double-charges** |
| Backend | Go 1.26 · Gin · go-redis v9 · pgx v5 · goose · Prometheus client |
| Fast path store | Redis 7 (Lua scripts, sorted sets, TTL keys) |
| Source of truth | PostgreSQL 17 (constraints, partial unique indexes, triggers) |
| Frontend | Next.js 15.5 (App Router) · React 19 · Tailwind 4 · deployed to Vercel |
| Load testing | k6 (7 scenarios) + bash failure drills + Go benchmarks |
| Observability | Prometheus · Grafana · `/ops/stats` · `Server-Timing` header · pprof |
| Infra | Docker Compose (postgres, redis, toxiproxy, prometheus, grafana, nginx, API replicas) |
| Repo | `github.com/RaghavDoda/flash-sale-engine` |
| Headline result | 5,000 req/s ramp → exactly 100/100 sold, server p95 15.6 ms, p99 31.8 ms |
| Headline correctness | 10,000 VUs firing in the same millisecond → 100/100 sold, 0 errors, 0 drift |

---

## 2. Problem statement

| Problem | Why it is hard |
|---|---|
| Thousands of users click "Buy" at the same instant for 100 items | Naive `SELECT stock` → `UPDATE stock` is a read-modify-write race → overselling |
| Database can't absorb the spike | 5,000 concurrent row locks on one inventory row serialize everything → timeouts |
| Users double-click / networks retry | Same payment can execute twice → double charge |
| Payment provider can time out *after* charging | Caller doesn't know if money moved → must not charge again, must not lose the sale |
| Users abandon carts | Reserved stock must automatically return to the pool |
| Servers crash mid-payment | In-flight payments must settle exactly once after restart |

### Functional requirements → where implemented

| # | Requirement | Implementation |
|---|---|---|
| F1 | Browse products with live stock | `GET /products`, `GET /stream/stock` (SSE), Next.js catalog |
| F2 | Reserve 1 unit for 10 minutes | `POST /reservations` → `reserve.lua` + `PENDING` order, `HOLD_TTL_SECONDS=600` |
| F3 | Idempotent payment | `POST /checkout` + required `Idempotency-Key` (3-layer idempotency) |
| F4 | Strict order lifecycle | Postgres trigger `enforce_order_transition` (PENDING → COMPLETED/EXPIRED/FAILED only) |
| F5 | Automatic reclamation | TTL hold key + sorted-set expiry index + sweeper worker (`expire.lua`) |

### Non-functional requirements → how met → evidence

| NFR | How | Evidence |
|---|---|---|
| Zero overselling | Atomic Lua gate + PG `CHECK (stock_count >= 0)` + conditional `UPDATE … WHERE stock_count >= 1` | Every k6 run, 5k-goroutine Go test, 3-replica test |
| Sub-50 ms reservations | Redis-only hot path, auto-pipelining, sold-out fast path | `reserve_rate` 5k req/s: server p95 15.6 ms |
| Exactly-once payment | Redis lock + unique key + byte-identical replay + one-live-payment index + PSP fencing | `checkout_double_click`, chaos, crash drill: 0 double charges |
| Synthetic scale | k6 suite + drills + benchreport | `loadtest/results/REPORT.md`, `DRILLS.md` |
| Free to run | Everything local in Docker; only the frontend on Vercel Hobby | `task up` |

---

## 3. Technology choices (and the "why not X")

| Tech | Why chosen | Alternatives considered | Why not |
|---|---|---|---|
| **Go** | Cheap goroutines for 10k+ concurrent conns, low GC pauses, single static binary | Node.js, Java | Node: single-threaded CPU; Java: heavier runtime for a demo |
| **Gin** | Fast router, middleware model, mature | Chi, net/http | All fine; Gin chosen by preference; handlers stay thin |
| **Redis + Lua** | Single-threaded execution = script runs atomically; µs latency | Redis `WATCH/MULTI`, Redlock, PG only | WATCH retries explode under contention; distributed locks add round trips; PG row lock serializes |
| **PostgreSQL** | ACID, partial unique indexes, CHECK constraints, triggers | MySQL, DynamoDB | Partial indexes + triggers give DB-level invariants for free |
| **pgx v5** | Fastest Go PG driver, native pool with stats | database/sql + lib/pq | pgx exposes `pgxpool.Stat()` used in ops dashboard |
| **goose** | SQL migrations embedded in the binary (`//go:embed`) | golang-migrate | Embedding = zero extra deploy artifacts |
| **golang-jwt** | HS256 guest tokens, `alg` whitelist | Sessions/cookies | Vercel origin ≠ API origin → bearer tokens avoid 3rd-party cookie issues |
| **x/time/rate** | Production-grade token bucket | Leaky bucket, sliding window | Token bucket allows bursts (flash sale is bursty) while capping average |
| **Prometheus + Grafana** | Industry standard pull metrics | OpenTelemetry | OTel tracing is a roadmap item |
| **k6** | JS scenarios, arrival-rate executors, thresholds, JSON summary | Locust, JMeter | k6 executors model "requests per second" precisely |
| **Toxiproxy** | Inject latency/outages between API and DB | tc/netem | Toxiproxy has a REST API → scriptable drills |
| **Next.js on Vercel** | Free hosting, App Router, static shells | SPA on Netlify | Vercel Hobby free + Git auto-deploy |

---

## 4. Architecture

```mermaid
flowchart LR
  subgraph Client
    B[Browser<br/>Next.js on Vercel]
  end
  subgraph Local["Local machine (WSL2 + Docker)"]
    N[nginx LB :8090<br/>scale profile]
    subgraph API["Go API x N (:8080)"]
      MW[Middleware chain]
      RS[Reserve service]
      CS[Checkout service]
      WK[Workers]
      HUB[SSE hub]
      BT[Redis batcher]
    end
    R[(Redis 7)]
    P[(PostgreSQL 17)]
    PSP[[Mock PSP<br/>ledger in Redis]]
    TP[Toxiproxy]
    PR[Prometheus :9090] --> G[Grafana :3001]
  end
  B -->|REST + SSE, client-side only| MW
  B -.-> N --> MW
  MW --> RS --> BT --> R
  RS -->|winners only| P
  MW --> CS --> R
  CS --> PSP
  CS --> P
  WK --> R
  WK --> P
  HUB --> R
  PR -.scrape /metrics.-> API
  TP -.drills.-> P
```

### Component responsibilities

| Component | Responsibility | Code |
|---|---|---|
| Middleware chain | Request ID → panic recovery → Server-Timing → Prometheus observe → CORS | `internal/middleware`, `internal/httpapi/api.go` |
| Global limiter | Shed load with 429 before any storage call | `internal/ratelimit` (`Global`) |
| Auth | Verify HS256 JWT, put `user_id` in context | `internal/auth` |
| Per-user limiter | 5 rps / burst 10 per user **per route** | `internal/ratelimit` (`Keyed`) |
| Reserve service | Fast path, Lua reserve, PG insert, compensation | `internal/service/reserve.go` |
| Checkout service | Exactly-once payment state machine | `internal/service/checkout.go` |
| Redis store | Lua wrappers, snapshot, rebuild, leader lock | `internal/store/redisstore` |
| Batcher | Auto-pipelining of hot-path Redis calls | `internal/store/redisstore/batcher.go` |
| PG store | Source-of-truth queries and transactions | `internal/store/pg/pg.go` |
| Workers | Catalog refresh, sweeper, reconciler, payment recovery | `internal/service/workers.go` |
| SSE hub | One poller fan-outs stock to all browsers | `internal/sse/hub.go` |
| Ops stats | Lock-free RPS and latency percentiles | `internal/opsstats` |
| Metrics | Prometheus registry + pool collectors | `internal/metrics` |
| Mock PSP | Chaos-configurable, idempotent charge ledger | `internal/psp/mock.go` |

---

## 5. Repository map

```
backend/
  cmd/api/main.go                 serve | migrate; wiring, graceful shutdown, pprof
  migrations/                     00001_init.sql, 00002_response_body_text.sql (embedded)
  internal/config/                env → Config with validation
  internal/auth/                  HS256 issue/verify
  internal/ratelimit/             Global + sharded Keyed token buckets
  internal/middleware/            RequestID, Recovery, ServerTiming, CORS (+PNA)
  internal/httpapi/               router, handlers, auth/limit middleware, SSE handler
  internal/service/               engine.go, reserve.go, checkout.go, admin.go, workers.go
  internal/store/redisstore/      store.go, batcher.go, lua/{reserve,claim,commit,release,expire}.lua
  internal/store/pg/              pg.go (all SQL)
  internal/psp/                   mock.go
  internal/sse/                   hub.go
  internal/opsstats/              lock-free histograms/counters
  internal/metrics/               Prometheus collectors
  internal/integration/           build tag `integration`: 8 concurrency/correctness tests + benchmarks
frontend/                         Next.js app (app/, components/, lib/)
loadtest/k6/                      7 scenarios + lib/common.js
loadtest/drills/                  redis-down.sh, pg-latency.sh, api-crash.sh, lib.sh
loadtest/results/                 REPORT.md, DRILLS.md (JSON ignored by git)
infra/                            docker-compose.yml, nginx.conf, prometheus.yml, toxiproxy.json, grafana/
tools/benchreport/                k6 JSON → REPORT.md
scripts/wsl-env.sh                run Go inside WSL against container IPs
Taskfile.yml                      all dev/test/bench/drill commands
docs/                             API.md, PROJECT_GUIDE.md
```

---

## 6. Data model (PostgreSQL)

### 6.1 Tables

#### `products`
| Column | Type | Constraint | Why |
|---|---|---|---|
| product_id | UUID | PK | App-generated UUIDv7 (time-ordered → index friendly) |
| sku | TEXT | UNIQUE | Human key; admin reset upserts by SKU |
| name / description | TEXT | NOT NULL | Display |
| price_minor | BIGINT | CHECK > 0 | Money in minor units (paise) → **no floats** |
| currency | CHAR(3) | default INR | ISO-4217 |

#### `inventory`
| Column | Type | Constraint | Why |
|---|---|---|---|
| product_id | UUID | PK, FK → products ON DELETE CASCADE | 1:1 with product |
| stock_count | INT | **CHECK ≥ 0**, CHECK ≤ initial_stock | Units **not yet sold** — DB physically cannot go negative |
| initial_stock | INT | CHECK ≥ 0 | Needed for `sold = initial − stock_count` |

#### `orders`
| Column | Type | Constraint | Why |
|---|---|---|---|
| order_id | UUID | PK | = reservation id (generated before Redis call) |
| user_id | TEXT | NOT NULL | JWT subject |
| product_id | UUID | FK | |
| quantity | INT | CHECK = 1 | One unit per order by design |
| status | TEXT | CHECK IN (PENDING, COMPLETED, EXPIRED, FAILED) | Lifecycle |
| amount_minor / currency | BIGINT / CHAR(3) | CHECK > 0 | Price snapshot at reserve time |
| idempotency_key | TEXT | **UNIQUE** | `<uid>:<Idempotency-Key or order_id>` |
| expires_at | TIMESTAMPTZ | NOT NULL | Same instant as Redis hold expiry |

#### `payments`
| Column | Type | Constraint | Why |
|---|---|---|---|
| payment_id | UUID | PK | |
| order_id | UUID | FK → orders ON DELETE CASCADE | |
| status | TEXT | CHECK IN (PROCESSING, SUCCEEDED, FAILED, UNKNOWN) | Payment lifecycle |
| idempotency_key | TEXT | **UNIQUE** | `<uid>:<client key>` — durable idempotency record |
| request_hash | BYTEA | NOT NULL | sha256(`uid|order_id`) → detects key reuse with different body (422) |
| psp_reference | TEXT | | PSP charge id |
| response_code / response_body | INT / **TEXT** | | Stored final response, replayed **byte-for-byte** (TEXT not JSONB — JSONB reorders keys) |
| attempts | INT | | Incremented when marked UNKNOWN |

### 6.2 Indexes

| Index | Definition | Purpose |
|---|---|---|
| `orders_one_active_per_user_product` | UNIQUE (user_id, product_id) WHERE status IN (PENDING, COMPLETED) | One live order per user per product → `ALREADY_PURCHASED` |
| `orders_pending_expiry` | (expires_at) WHERE status = PENDING | Cheap orphan/expiry scans |
| `orders_product_status` | (product_id, status) | Verify counts |
| `orders_user_created` | (user_id, created_at DESC) | "My orders" |
| `payments_one_live_per_order` | UNIQUE (order_id) WHERE status IN (PROCESSING, SUCCEEDED, UNKNOWN) | **At most one live/successful payment per order even with different keys** |
| `payments_unsettled` | (updated_at) WHERE status IN (PROCESSING, UNKNOWN) | Recovery worker scan |

### 6.3 State machines (enforced by triggers)

```mermaid
stateDiagram-v2
  [*] --> PENDING : reserve
  PENDING --> COMPLETED : payment succeeded
  PENDING --> EXPIRED : sweeper / stale / orphan
  PENDING --> FAILED : payment declined
  COMPLETED --> [*]
  EXPIRED --> [*]
  FAILED --> [*]
```

```mermaid
stateDiagram-v2
  [*] --> PROCESSING : checkout inserts row
  PROCESSING --> SUCCEEDED
  PROCESSING --> FAILED
  PROCESSING --> UNKNOWN : PSP timeout / commit error
  UNKNOWN --> SUCCEEDED : recovery (PSP says charged)
  UNKNOWN --> FAILED : recovery (fenced / declined)
```

| Trigger | Rejects |
|---|---|
| `orders_state_machine` | Any transition not starting from PENDING (e.g. COMPLETED → EXPIRED) with `check_violation` |
| `payments_state_machine` | e.g. SUCCEEDED → FAILED, FAILED → SUCCEEDED |

### 6.4 Migrations

| File | Change |
|---|---|
| `00001_init.sql` | All tables, indexes, trigger functions |
| `00002_response_body_text.sql` | `response_body` JSONB → TEXT for byte-identical replays |
| Runner | goose with `pg_advisory_lock(727274)` so 3 replicas starting together don't race |

---

## 7. Redis design

### 7.1 Keys

| Key | Type | Value / score | TTL | Purpose |
|---|---|---|---|---|
| `fs:{pid}:stock` | string int | available units | none | The gate counter |
| `fs:{pid}:hold:<uid>` | string | order_id | PX = hold TTL (or lease when paying) | Idempotent per-user hold |
| `fs:{pid}:holds` | ZSET | member `uid|oid`, score = expires_at ms | none | Expiry index for the sweeper |
| `fs:{pid}:paying` | ZSET | member `uid|oid`, score = lease expiry ms | none | Holds whose payment is in flight (sweeper ignores) |
| `idem:<uid>:<key>` | string | request hash hex | EX 30 s | In-flight checkout lock |
| `psp:charge:<key>` | hash | status, reference, amount | 7 days | Mock PSP ledger (survives API crash) |
| `fs:lock:<worker>` | string | instance id | PX | Leader lease for reconciler/recovery |

- `{pid}` is a **hash tag** → all keys of one product live in one Redis Cluster slot → multi-key Lua scripts stay legal when sharded
- Each product is independent → horizontal sharding by product is natural

### 7.2 Lua scripts

| Script | KEYS | Logic | Returns |
|---|---|---|---|
| `reserve.lua` | stock, hold:uid, holds | 1. existing hold? → return EXISTING with its expiry · 2. stock missing → SALE_NOT_ACTIVE · 3. stock < 1 → SOLD_OUT · 4. `DECRBY`, `SET hold PX ttl`, `ZADD holds` | `{code, order_id, expires_at_ms, remaining}` code 2/1/0/-1 |
| `claim.lua` | holds, paying, hold:uid | Only if member in `holds` **and** score > now: `ZREM holds`, `ZADD paying now+lease`, extend hold key to lease | 1 claimed / 0 expired |
| `commit.lua` | paying, holds, hold:uid | `ZREM paying` (else holds), `DEL` hold key if it matches | 1 / 0 |
| `release.lua` | stock, paying, holds, hold:uid | `ZREM paying` (else holds); **only if removed** → `INCRBY stock 1` | new stock / -1 |
| `expire.lua` | stock, holds, hold-prefix | `ZRANGEBYSCORE holds -inf now LIMIT n`, for each: `ZREM` won → `DEL` hold, `INCRBY` | expired members |

### 7.3 Why Lua (and not alternatives)

| Option | Problem |
|---|---|
| `GET` then `DECR` from Go | Two round trips; another client can decrement in between → oversell |
| `DECR` and roll back if < 0 | Works for stock but not for "one hold per user" + expiry index atomically |
| `WATCH/MULTI/EXEC` | Optimistic; under 5k contenders almost every transaction aborts and retries |
| Distributed lock (Redlock) | Extra round trips, lock expiry hazards, serializes everyone |
| **Lua** | Runs atomically inside Redis's single thread; one round trip; all checks + writes together |

- Time comes from `redis.call('TIME')` → no clock skew between API instances
- `TIME` is only called when needed (sold-out path skips it → cheaper)

---

## 8. Request flows

### 8.1 Reservation — `POST /api/v1/reservations`

```mermaid
sequenceDiagram
  participant C as Client
  participant A as API
  participant R as Redis
  participant P as Postgres
  C->>A: POST /reservations {product_id} + JWT
  A->>A: global bucket → auth → user bucket
  alt product recently SOLD_OUT (local 250 ms cache)
    A->>R: GET hold:uid (batched)
    alt no hold
      A-->>C: 409 SOLD_OUT (no Lua, no PG)
    end
  end
  A->>R: EVALSHA reserve.lua (batched pipeline)
  alt SOLD_OUT
    A->>A: mark sold-out cache
    A-->>C: 409 SOLD_OUT
  else EXISTING
    A->>P: GET order
    A-->>C: 200 replay (same order_id)
  else RESERVED
    A->>P: TX: expire stale PENDING (expired & no live payment) + INSERT PENDING
    alt insert ok
      A-->>C: 201 reservation {order_id, expires_at}
    else unique(user,product) violated
      A->>R: release.lua (compensate)
      A-->>C: 409 ALREADY_PURCHASED
    else PG error
      A->>R: release.lua (compensate)
      A-->>C: 503 UNAVAILABLE
    end
  end
```

| Outcome | HTTP | Touches PG? |
|---|---|---|
| New hold | 201 | Yes (insert) |
| Same user again | 200 + `replayed:true` | Read only |
| Sold out | 409 `SOLD_OUT` | **No** |
| Already bought/holding (DB backstop) | 409 `ALREADY_PURCHASED` | Yes |
| Unknown product | 404 `PRODUCT_NOT_FOUND` | Cache miss only |
| Stock key missing | 503 `SALE_NOT_ACTIVE` | No |
| Redis down | 503 `UNAVAILABLE` (fail closed) | No |
| Over limit | 429 `RATE_LIMITED` + `Retry-After` | No |

### 8.2 Checkout — `POST /api/v1/checkout`

```mermaid
sequenceDiagram
  participant C as Client
  participant A as API
  participant R as Redis
  participant P as Postgres
  participant S as PSP
  C->>A: POST /checkout {order_id} + Idempotency-Key
  A->>R: SET idem:uid:key hash NX EX 30
  alt lock held
    A->>R: GET lock → hash differs → 422
    A->>P: payment by key → final? replay : 409 Retry-After 1
  end
  A->>P: payment by key exists? → replay
  A->>P: load order (owner, PENDING)
  A->>P: INSERT payment PROCESSING ON CONFLICT(key) DO NOTHING
  A->>R: claim.lua (holds → paying)
  alt hold expired
    A->>P: payment FAILED (stored 410)
    A-->>C: 410 HOLD_EXPIRED
  end
  A->>S: Charge(key, amount) with 2 s timeout
  alt success
    A->>P: TX order COMPLETED + inventory −1 (≥1) + payment SUCCEEDED + stored 200
    A->>R: commit.lua
    A-->>C: 200 payment
  else declined
    A->>P: payment FAILED (stored 402) + order FAILED
    A->>R: release.lua
    A-->>C: 402 PAYMENT_DECLINED
  else timeout / error
    A->>P: payment UNKNOWN
    A-->>C: 202 UNKNOWN (recovery will settle)
  end
  A->>R: DEL idem lock
```

| Status | Code | Stored for replay? | Meaning |
|---|---|---|---|
| 200 | — | Yes | Paid |
| 202 | — | No (state is live) | Outcome unknown; poll `GET /orders/:id` |
| 400 | `IDEMPOTENCY_KEY_REQUIRED` | No | Key missing or not 8–128 chars |
| 402 | `PAYMENT_DECLINED` | Yes | PSP declined; unit returned |
| 404 | `ORDER_NOT_FOUND` | No | Unknown or not the caller's order |
| 409 | `REQUEST_IN_PROGRESS` | No | Duplicate while first is running (`Retry-After: 1`) |
| 409 | `ORDER_NOT_PAYABLE` | No | Order not PENDING (expired/failed/completed) |
| 409 | `PAYMENT_ALREADY_EXISTS` | No | Another key already paying/paid this order |
| 410 | `HOLD_EXPIRED` | Yes | Hold lapsed before claim |
| 422 | `IDEMPOTENCY_KEY_REUSED` | No | Same key, different order |
| 503 | `UNAVAILABLE` | No (row deleted if PSP never called) | Retry with same key is safe |

### 8.3 Expiry (sweeper, every 1 s, on every replica)

| Step | Action |
|---|---|
| 1 | For each product: `expire.lua` with batch 500 |
| 2 | Script: due members → `ZREM` (winner only) → `DEL` hold key → `INCRBY stock` |
| 3 | Go: `UPDATE orders SET EXPIRED WHERE order_id AND status = PENDING` |
| 4 | Loop until batch < 500 |
| Safe on N replicas? | Yes — `ZREM` returns 1 to exactly one caller |

### 8.4 Payment recovery (leader only, every 5 s)

| Step | Action |
|---|---|
| Scan | `UNKNOWN` older than 5 s **or** `PROCESSING` older than payment lease (120 s), limit 200 |
| Fence | `psp.Fence(key)`: if PSP has no record → **record DECLINED atomically** so a late in-flight charge can't succeed later |
| PSP = SUCCEEDED | Run the same success commit (order COMPLETED, inventory −1, payment SUCCEEDED, `commit.lua`) |
| …but order no longer PENDING | Refund at PSP, payment FAILED (stored 409), `release.lua` |
| PSP = DECLINED/REFUNDED | Payment FAILED (stored 402), order FAILED, `release.lua` |

### 8.5 Reconciler (leader only, every 30 s)

| Step | Action |
|---|---|
| Rebuild | If `fs:{pid}:stock` missing → rebuild from PG (see 8.6) |
| Orphans | PENDING orders expired > 30 s ago, not in holds/paying, no live payment → EXPIRED |
| Verify | Compute invariants; set `inventory_*` gauges |
| Alert | Log ERROR only if drift persists **2 consecutive checks** (one check can catch a commit between PG and Redis steps) |

### 8.6 Redis rebuild from Postgres

| Step | Action |
|---|---|
| 1 | Load PENDING orders for the product |
| 2 | Expired & no live payment → mark EXPIRED |
| 3 | Remaining → re-create hold key + ZSET member (live payment → expiry = now + lease) |
| 4 | `stock = pg.stock_count − reserved` via `SETNX` (never overwrite a concurrent rebuild) |

### 8.7 Leader election

| Item | Value |
|---|---|
| Mechanism | `SET fs:lock:<name> <instance> NX PX ttl`; owner renews with `PEXPIRE` |
| Reconciler TTL | 60 s (2 × interval) |
| Recovery TTL | 15 s (3 × interval) |
| Failover | Lock expires → another replica takes over on next tick |
| Why not for sweeper | Not needed — sweeper is safe everywhere via `ZREM` |

---

## 9. Concurrency & race analysis

| Race | Scenario | Guard |
|---|---|---|
| Oversell | 5,000 requests for 100 units | `reserve.lua` atomic check+decrement; PG `CHECK ≥ 0`; `UPDATE … WHERE stock_count >= 1` |
| Same user double-reserve | 50 concurrent requests from one user | Hold key `GET` inside the same script → one 201, 49 × 200 same order |
| Checkout vs expiry | Payment starts at the exact expiry ms | `claim.lua` requires score > now; sweeper requires score ≤ now; both `ZREM` → one winner |
| Double return of a unit | Sweeper + decline release at once | `release`/`expire` only `INCR` if their `ZREM` returned 1 |
| Double charge (same key) | Double-click ×5 | Redis `SET NX` lock + PG unique key + stored replay |
| Double charge (different keys) | Two tabs, two keys | `payments_one_live_per_order` partial unique index → 409 |
| Late PSP success after timeout | Charge lands after we gave up | Recovery `Fence` writes DECLINED first; PSP ledger is first-writer-wins |
| Crash between PG commit and Redis commit | API killed after TX | Paying entry remains → reconciler sees transient drift; recovery/commit retries; DB already correct |
| Reserve insert fails after Redis decrement | PG down mid-reserve | Compensating `release.lua` with a detached context |
| Stale PENDING blocks re-reserve | Hold expired in Redis, sweeper not yet run | Reserve TX expires stale PENDING (only if `expires_at <= now()` and no live payment) |
| Multiple migrators | 3 replicas start together | `pg_advisory_lock` around goose |
| Cache stampede after sell-out | Thousands keep hammering Lua | Per-instance sold-out cache (250 ms) → only `GET hold` |
| Script cache flushed | Redis restart/FLUSHALL → NOSCRIPT | Batcher reloads script and retries **only** the failed commands (never re-runs successful ones) |

---

## 10. Idempotency deep dive

### 10.1 Reservation idempotency

| Mechanism | Effect |
|---|---|
| Hold key per (product, user) in Redis | Retries return the same order (200, `replayed: true`) |
| Optional `Idempotency-Key` header → `orders.idempotency_key` UNIQUE | Same key after expiry returns the original order |
| Partial unique (user, product) WHERE PENDING/COMPLETED | DB-level "one per customer" |

### 10.2 Checkout idempotency (layers)

| Layer | Where | Protects | Lifetime |
|---|---|---|---|
| 1 | Redis `idem:<uid>:<key>` NX EX 30 | Concurrent duplicates (fast reject, no DB load) | 30 s / deleted at end |
| 2 | `payments.idempotency_key` UNIQUE + stored response | Retries after completion, after lock expiry, after restart | Forever |
| 3 | `request_hash` | Key reused for a different order → 422 | Forever |
| 4 | `payments_one_live_per_order` | Different keys for same order | While live/succeeded |
| 5 | PSP ledger keyed by same key + fencing | Double charge at the provider | 7 days |

### 10.3 Idempotency edge cases

| Case | Behaviour |
|---|---|
| Retry while first still running | 409 `REQUEST_IN_PROGRESS`, `Retry-After: 1` |
| Retry after success | Same 200 body, byte-identical, `Idempotent-Replayed: true` |
| Retry after decline | Same 402 body replayed |
| Retry after 202 UNKNOWN | 202 replayed with current state until recovery finalizes, then final 200/402 replayed |
| Redis error before PSP call | Payment row deleted → retry with same key starts fresh |
| Key scoped per user | `<uid>:<key>` → two users can't collide |
| Lock expiry while slow request runs | PG unique key still prevents a second insert |

---

## 11. Consistency model & invariants

### 11.1 Model

| Aspect | Choice |
|---|---|
| Admission | Redis is a **fast gate** (can only grant ≤ available) |
| Truth | Postgres decides what is **sold** |
| Coupling | Synchronous PG write for winners; Redis bookkeeping after commit |
| Drift handling | Reconciler (detect, alert, rebuild) |
| Failure stance | **Fail closed**: no Redis → no reservations |

### 11.2 Invariants

| Invariant | Formula | Checked by |
|---|---|---|
| Zero drift | `redis_available + |holds| + |paying| == pg.stock_count` | `/admin/sale/verify`, reconciler, k6 teardown |
| Zero oversell | `initial − pg.stock_count == completed_orders` and `completed ≤ initial` and `pg.stock ≥ 0` and `redis_available ≥ 0` | same |
| Zero double charge | `count(orders with >1 SUCCEEDED payment) == 0` | same |
| Holds ↔ orders | `pending_orders == active_holds + paying` (at rest) | k6 spike teardown |

### 11.3 Why "Redis gate + PG truth" (vs alternatives)

| Design | Pros | Cons | Verdict |
|---|---|---|---|
| PG only (`SELECT … FOR UPDATE`) | Simple, strongly consistent | One hot row → serialized; p99 explodes at 5k concurrency | Baseline only |
| PG `UPDATE … WHERE stock > 0` | Atomic, no explicit lock | Still row-lock contention on one row | Same bottleneck |
| Redis as truth + async write-behind | Fastest | Redis data loss = lost sales/money records | Risky for payments |
| **Redis gate + PG truth** | Fast rejects, DB sees only ~stock-count writes, DB enforces final correctness | Two stores to reconcile | **Chosen** |
| Queue (Kafka) + single consumer | Natural ordering | Async UX, more infra | Overkill for demo |

---

## 12. Rate limiting

| Limiter | Scope | Default | Placement | Response |
|---|---|---|---|---|
| Global | Whole instance | 50,000 rps, burst 10,000 | Before auth on products/auth/reserve/checkout/orders | 429 + `Retry-After` |
| Per user | `user_id|route` (reserve, checkout separate) | 5 rps, burst 10 | After auth | 429 + `Retry-After` |

| Design detail | Value |
|---|---|
| Algorithm | Token bucket (`golang.org/x/time/rate`), `ReserveN` + `CancelAt` (deny without consuming) |
| Keyed map | 64 shards (maphash), mutex per shard |
| Memory control | Evict buckets idle > 5 min, sweep every 1 min |
| Multi-replica | Per-instance; scale profile sets global ÷ 3 (`16666`) |
| Why token bucket | Allows bursts (flash sale) while capping sustained rate; O(1) |
| Demo | `RATE_LIMIT_GLOBAL_RPS=2000` → 51.7% shed, still 100/100 sold |

---

## 13. Performance engineering (what was measured and fixed)

| # | Symptom | Measurement | Root cause | Fix | Result |
|---|---|---|---|---|---|
| 1 | 215/5000 reserves failed with `i/o timeout` from Windows | Same test inside WSL: 0 errors, 0.46 s | Windows→WSL localhost relay ≈ 1.3 ms/call, ~740 ops/s cap | Run API + k6 inside WSL (Taskfile auto-detects) | Errors → 0 |
| 2 | Server p95 333–548 ms under herd | `redis-benchmark` inside container: 39k GET/s; `EVALSHA` 63 µs/call | Single-threaded Redis on a laptop VM; every burst request runs Lua | Root cause analysis via `INFO commandstats` | — |
| 3 | Per-call RTT high | Benchmark via localhost vs container IP: 277 vs 150 µs/op | `docker-proxy` userland hop | `scripts/wsl-env.sh` points API at container IPs | ~1.8× faster |
| 4 | Syscall-bound Redis | `redis-benchmark -P 16`: 39k → 546k ops/s | One request = one round trip | **Auto-pipelining batcher** (16 workers, max batch 256, no timers) | 68 → 37 µs/op |
| 5 | Post-sell-out traffic still runs Lua | Sold-out requests dominate | 63 µs script per rejected request | **Sold-out fast path** (250 ms local cache, `GET hold` only) | Lua avoided for ~99% of rejects |
| 6 | First burst pays connection dials | Pool empty at t=0 | Lazy go-redis pool | `REDIS_MIN_IDLE_CONNS=32`, `LoadScripts` at boot | Smoother first burst |
| 7 | API idle during spike | pprof: 3 of 22 cores, 33% in syscalls | Not CPU bound → waiting on I/O | Confirms fixes 3–5 were the right levers | — |
| 8 | Soak "29.87% failures" | All failures were 409 | k6 counts 4xx as failed | `http.setResponseCallback(expectedStatuses(200,201,409,429))` | 0% failed |
| 9 | Scale test 823 errors | nginx default 512 conns, 1 worker | Misconfigured LB | `worker_processes auto`, `worker_connections 16384`, `nofile 65535` | 0 errors |
| 10 | Replay body differed | JSONB reorders keys | JSONB normalization | Migration → TEXT | Byte-identical replays |

### 13.1 Auto-pipelining batcher (explain on a whiteboard)

| Property | Detail |
|---|---|
| Queue | Buffered channel (16 × 256) |
| Workers | 16 goroutines; each blocks for 1 op, then drains up to 255 more without waiting |
| Latency at low load | Zero added (no timer) — batch of 1 |
| Throughput at high load | One `write`/`read` syscall pair per batch |
| Ops supported | `reserve` (EVALSHA), `holdGet` (GET) |
| Context | Caller ctx cancelled → returns; orphan hold expires via TTL |
| NOSCRIPT | Reload script, retry only failed commands |
| Toggle | `REDIS_PIPELINE_WORKERS=0` disables |

### 13.2 Sold-out fast path

| Property | Detail |
|---|---|
| Trigger | Lua returned SOLD_OUT, or RESERVED with remaining = 0 |
| Cache | `sync.Map` product → until-nanos (per instance) |
| Fast path | `GET fs:{pid}:hold:<uid>` → none → 409; exists → full path (holder gets 200 replay) |
| Safety | Can only deny; never grants → cannot oversell |
| Staleness | Returned units invisible ≤ 250 ms (`SOLD_OUT_CACHE_MS`) |
| Reset | Admin reset clears the cache |

---

## 14. Observability

### 14.1 Prometheus metrics

| Metric | Type | Labels |
|---|---|---|
| `http_request_duration_seconds` | histogram | route, method, status |
| `reservations_total` | counter | outcome (reserved, replayed, sold_out, already_purchased, error, …) |
| `checkout_total` | counter | outcome (succeeded, declined, unknown, replayed, conflict, hold_expired, …) |
| `ratelimited_total` | counter | scope (global, user) |
| `inventory_available` / `inventory_active_holds` / `inventory_paying` / `inventory_drift` | gauge | sku |
| `holds_expired_total` | counter | — |
| `payments_recovered_total` | counter | result (succeeded, failed, refunded) |
| `pgxpool_acquired_conns`, `_idle_conns`, `_total_conns`, `_max_conns`, `_acquire_total`, `_empty_acquire_total`, `_acquire_duration_seconds_total` | gauge/counter | — |
| `redis_pool_hits_total`, `_misses_total`, `_timeouts_total`, `_total_conns`, `_idle_conns` | counter/gauge | — |
| Go runtime + process | standard | — |

### 14.2 `/api/v1/ops/stats` (dashboard feed)

| Field | Computation |
|---|---|
| rps_1s / rps_10s | Per-second ring counter (64 s), atomics |
| reservation/checkout p50/p95/p99/max | Lock-free per-second histograms: 120 log buckets (×1.15 from 10 µs), merged over last 10 s |
| outcomes | Cumulative atomic counters |
| pg_pool / redis_pool | `pgxpool.Stat()`, `PoolStats()` |
| products[] | Redis snapshot + cached PG stock → live drift |

### 14.3 Other signals

| Signal | Use |
|---|---|
| `Server-Timing: app;dur=<ms>` | Separates server time from network/k6 time (k6 tags it per outcome) |
| `X-Request-ID` | Correlation (propagated by nginx) |
| JSON logs (`slog`) | Structured; drift errors, recovery actions |
| pprof | `PPROF_ADDR=127.0.0.1:6060` (debug only) |
| Grafana (:3001) | Pre-provisioned dashboard: RPS by route, p50/p95/p99, outcomes, 429s, pools, inventory, drift |

---

## 15. Frontend

| Page | Purpose |
|---|---|
| `/` | Catalog with live stock bars, SOLD OUT badge, connection mode indicator |
| `/product/[id]` | Reserve button → reservation card with 10-minute countdown, 201 vs 200 badge, server ms |
| `/checkout/[orderId]` | Pay; **chaos panel**: Double-click ×5, Retry ×3, New key, request log table; PSP chaos sliders (admin token) |
| `/orders` | My orders with status badges |
| `/ops` | Live dashboard: RPS, p50/p95/p99, outcomes, pools, per-product stacked bars, drift; admin reset/verify |

| Module | Detail |
|---|---|
| `lib/auth.ts` | Guest JWT in `localStorage` (`fs_token`, `fs_user_id`, `fs_expires_at`), refresh on 401 |
| `lib/api.ts` | Typed client; returns status, replayed flag, parsed `Server-Timing`, request id; `ApiError` with code/retryAfter |
| `lib/useLiveStock.ts` | `EventSource` → after 3 failures fall back to polling `/products` every 1 s; reconnect backoff up to 10 s |
| Checkout key | One `Idempotency-Key` per attempt stored in `sessionStorage` |
| `ApiStatusBanner` | Shows "API unreachable at <url>" when `/healthz` fails |

| Vercel constraint | Solution |
|---|---|
| Vercel servers can't reach your laptop | **All API calls client-side**; server components render only shells |
| Cross-origin (vercel.app → localhost) | CORS allow-list with `https://*.vercel.app` wildcard matching |
| Chrome Private Network Access | Preflight answers `Access-Control-Allow-Private-Network: true` |
| Share demo with others | `task tunnel` (Cloudflare quick tunnel) → set `NEXT_PUBLIC_API_BASE_URL` |
| Cookies across sites | Not used — bearer tokens |

---

## 16. Testing strategy

| Layer | What | Proves | Command |
|---|---|---|---|
| Unit | config parsing/validation | Bad env fails fast | `task test` |
| Unit | JWT | Rejects wrong secret, expired, `alg=none`, garbage | `task test` |
| Unit | Rate limiters | Burst/deny/refill, idle eviction, exactly-burst under 1,000 goroutines | `task test` |
| Unit | Ops stats | Percentile accuracy ±15%, window reset, concurrent counter exactness | `task test` |
| Unit | Middleware | CORS wildcard (rejects `evilvercel.app`, `x.vercel.app.evil.com`), PNA preflight, Server-Timing on bodyless responses | `task test` |
| Integration | 5,000 goroutines, stock 100 | Exactly 100 created, 4,900 sold-out, invariant OK | `task test:integration` |
| Integration | 50 concurrent same-user reserves | One 201, same order_id for all | ″ |
| Integration | Claim vs expire vs release ×1,000 at the expiry boundary | `available + holds + paying == 1` every iteration | ″ |
| Integration | 20 concurrent identical checkouts | Exactly 1 success; different key rejected; key reuse → 422 | ″ |
| Integration | Timeout-after-success | 202 → recovery → COMPLETED, 1 payment, replay 200 | ″ |
| Integration | Decline + expiry + already purchased | Correct statuses, byte-identical replay, invariant | ″ |
| Integration | Redis rebuild | FLUSH keys → reconcile → exact holds and stock | ″ |
| Integration | Sold-out fast path | Holder still gets 200 replay; returned unit reservable after cache lapses | ″ |
| Race | All of the above with `-race` ×3 | No data races | `task test:race` |
| Benchmarks | Reserve batched vs unbatched, limiters, histogram | 37 µs vs 68 µs/op; 143 ns histogram observe | `task bench:go` |
| Load | 7 k6 scenarios | Latency SLO + correctness at scale | `task loadtest:*`, `task bench` |
| Chaos | 3 drills | Fail-closed, rebuild, crash recovery | `task drills` |
| Frontend | lint + production build | Type-safe, builds for Vercel | `task test:web` |

### 16.1 k6 scenarios

| Script | Executor | Gate |
|---|---|---|
| `reserve_rate.js` | ramping-arrival-rate 0 → RATE in 5 s, hold 20 s | server p95 < 50 ms, p99 < 100 ms, client p95 < 100 ms, ≤ STOCK, invariant |
| `reserve_spike.js` | shared-iterations, all VUs at t=0, 10% retries | ≤ STOCK, replay same order, drift 0, pending == holds+paying |
| `reserve_retry.js` | each user retries 3–10× | exactly one 201 per user |
| `checkout_double_click.js` | reserve + `http.batch` 5 identical checkouts | 1 success per order, 0 double charges |
| `checkout_chaos.js` | PSP 20% fail, 10% timeout-after-success | recovery settles all; invariant within 180 s |
| `expiry.js` | reserve all, never pay (TTL 30 s) | stock returns to STOCK, all EXPIRED |
| `soak.js` | constant-arrival-rate, 70% catalog / 30% reserve | < 1% failed, p99 < 200 ms |

---

## 17. Results (laptop: Core Ultra 7 165H, 22 threads, WSL2)

| Scenario | Load | Correctness | Latency |
|---|---|---|---|
| Rate spike | 2,000 req/s (45k req) | 100/100, invariant OK | server p95 4.5 ms; client p50 1.4 ms, p95 10.9 ms |
| Rate spike | **5,000 req/s (112k req)** | 100/100, invariant OK | **server p95 15.6 ms, p99 31.8 ms**; client p95 32 ms |
| Rate spike | 8,000 req/s target (6.5k achieved) | 100/100, invariant OK | p95 > SLO → saturation point |
| Herd | 1,000 VUs / 5k users | 100/100 | server p95 42 ms |
| Herd | 5,000 VUs / 25k users | 100/100 | server p95 32 ms |
| Herd | **10,000 VUs / 50k users** | 100/100, 0 errors | server p95 28 ms; client p95 753 ms (k6 + kernel accept queue) |
| 3 replicas + nginx | 2,000 VUs herd; 2.8k req/s | 100/100 across processes | server p95 31.9 ms |
| Rate-limited | global 2,000 rps | 51.7% → 429, still 100/100 | server p95 21 ms |
| Soak | 1,000 req/s × 60 s | 0% failed | p50 0.96 ms, p95 1.9 ms |
| Double-click | 100 orders × 5 | 100 payments, 0 double | — |
| Chaos | 20% fail, 10% timeout-after-success | 88 completed, 12 returned, invariant OK | — |
| Redis-down drill | stop + FLUSHALL | 503 fail-closed; rebuild 10 holds / 40 avail | — |
| PG-latency drill | +200 ms DB | 50/50, 0 failed | p50 27 ms (sold-out path unaffected) |
| API-crash drill | SIGKILL mid-checkout | 150 completed / 50 failed, 0 double, drift 0 | — |

---

## 18. Failure modes

| Failure | Detection | Behaviour | Data safety |
|---|---|---|---|
| Redis down | Lua/GET error | 503 everywhere stock is needed | No oversell (fail closed) |
| Redis data loss | Stock key missing | Reconciler rebuilds from PG | PG is truth |
| Redis script cache flushed | NOSCRIPT | Batcher reloads; retries failed ops only | No duplicate execution |
| Postgres slow | Toxiproxy drill | Winners slow; sold-out path unaffected | Constraints still enforced |
| Postgres down | Insert error | Compensating release, 503 | Unit returned |
| PSP declines | Status DECLINED | 402, unit returned, order FAILED | — |
| PSP timeout after charging | `ErrTimeout` | 202 UNKNOWN → recovery → COMPLETED | Exactly one charge |
| API crash mid-checkout | Payment PROCESSING/UNKNOWN stale | Recovery fences + settles | Exactly one charge |
| Client double-click | Same key | 409 / replay | One charge |
| Hold expiry during checkout | Claim fails | 410 | Unit returned once |
| Replica dies | Lease expires | Another replica becomes leader | Workers resume |
| nginx overload | Connection errors | Tuned worker_connections | — |

---

## 19. Configuration reference

| Env var | Default | Purpose |
|---|---|---|
| `PORT` | 8080 | HTTP port |
| `DATABASE_URL` | postgres://flash:flash@localhost:5432/flashsale | PG DSN |
| `REDIS_URL` | redis://localhost:6379/0 | Redis URL |
| `JWT_SECRET` | dev-jwt-secret | HS256 key |
| `ADMIN_TOKEN` | dev-admin-token | Admin bearer |
| `CORS_ORIGINS` | http://localhost:3000,https://*.vercel.app | Allow-list (wildcards) |
| `HOLD_TTL_SECONDS` | 600 | Reservation hold |
| `PAYMENT_LEASE_SECONDS` | 120 | Paying lease / PROCESSING recovery threshold |
| `SWEEP_INTERVAL_MS` | 1000 | Sweeper tick |
| `RECONCILE_INTERVAL_SECONDS` | 30 | Reconciler tick |
| `RATE_LIMIT_GLOBAL_RPS` / `_BURST` | 50000 / 10000 | Ingress bucket |
| `RATE_LIMIT_USER_RPS` / `_BURST` | 5 / 10 | Per user per route |
| `PSP_LATENCY_MS` / `PSP_JITTER_MS` | 80 / 40 | Mock PSP delay |
| `PSP_FAIL_RATE` | 0 | Decline probability |
| `PSP_TIMEOUT_AFTER_SUCCESS_RATE` | 0 | Charge then time out |
| `PSP_TIMEOUT_MS` | 2000 | Client deadline for PSP |
| `PG_MAX_CONNS` | 50 | pgxpool size |
| `REDIS_POOL_SIZE` | 0 (10 × GOMAXPROCS) | go-redis pool |
| `REDIS_MIN_IDLE_CONNS` | 32 | Pre-warmed connections |
| `REDIS_PIPELINE_WORKERS` | 16 | Batcher workers (0 = off) |
| `SOLD_OUT_CACHE_MS` | 250 | Fast-path window (0 = off) |
| `AUTO_MIGRATE` / `SEED_DEMO` | true / true | Boot behaviour |
| `INSTANCE_ID` | hostname | Leader lock owner, ops label |
| `LOG_LEVEL` | info | slog level |
| `PPROF_ADDR` | empty | Debug profiler listener |

### Fixed internal constants

| Constant | Value |
|---|---|
| Idempotency lock TTL | 30 s |
| Unknown payment grace | 5 s |
| Recovery interval | 5 s |
| Catalog refresh | 2 s |
| SSE poll / heartbeat | 500 ms / 15 s |
| SSE subscriber buffer | 8 (slow clients dropped) |
| Sweeper batch | 500 |
| Batcher max batch | 256 |
| Guest JWT TTL | 24 h |
| Orphan threshold | expired > 30 s |

---

## 20. API summary

| Method & path | Auth | Purpose |
|---|---|---|
| `GET /healthz` | — | Liveness |
| `GET /readyz` | — | PG + Redis ping |
| `GET /metrics` | — | Prometheus |
| `POST /api/v1/auth/guest` | — | Guest JWT |
| `GET /api/v1/products` · `/products/:id` | — | Catalog + live stock |
| `GET /api/v1/stream/stock` | — | SSE `event: stock` |
| `POST /api/v1/reservations` | user | Reserve |
| `POST /api/v1/checkout` | user | Pay (Idempotency-Key) |
| `GET /api/v1/orders` · `/orders/:id` | user | Own orders |
| `GET /api/v1/ops/stats` | — | Dashboard |
| `POST /api/v1/admin/sale/reset` | admin | Reset sale by SKU |
| `GET /api/v1/admin/sale/verify` | admin | Invariant report (`product_id` or `sku`) |
| `GET/PUT /api/v1/admin/psp` | admin | Runtime PSP chaos |

Full shapes: [API.md](API.md)

---

## 21. Developer workflow

| Task | Command |
|---|---|
| Start infra | `task up` |
| Run API | `task dev` |
| Run frontend | `task dev:web` |
| Unit / integration / race / web | `task test` · `task test:integration` · `task test:race` · `task test:web` |
| Latency SLO test | `task loadtest:rate RATE=5000` |
| Herd correctness | `task loadtest:spike VUS=5000 USERS=25000` |
| Full benchmark + report | `task bench` |
| Failure drills | `task drills` |
| Reset / verify sale | `task reset SKU=FLASH-001 STOCK=100` · `task verify` |
| Scale-out demo | `task up:scale` → `BASE_URL=http://localhost:8090` |
| Public demo URL | `task tunnel` |
| Stop / wipe | `task down` · `task down:wipe` |

| Windows note | Detail |
|---|---|
| Docker only in WSL | Taskfile auto-detects `wsl docker` and runs Go/k6 inside WSL |
| Why | Windows→WSL relay ≈ 1.3 ms/call |
| Alternative | `.wslconfig` → `networkingMode=mirrored` |

---

## 22. Trade-offs, limitations & roadmap

### 22.1 Known limitations

| Limitation | Impact | Mitigation / next step |
|---|---|---|
| Single Redis = throughput ceiling (~15k Lua/s on laptop) | Saturates ~6.5k req/s end-to-end | Shard products across Redis nodes (hash tags ready) |
| Rate limiter per instance | N replicas → N × limit | Redis GCRA limiter or limiter at the gateway |
| Sold-out cache per instance | ≤ 250 ms stale availability | Pub/Sub invalidation on release/expire |
| One unit per order/user | No quantity > 1 | `DECRBY qty`, multi-unit commit, quantity column |
| Rebuild puts in-flight payments into `holds` (lease-length expiry) | A very slow recovery after Redis loss could see that hold swept | Rebuild into `paying` set instead |
| Mock PSP in Redis | Not a real provider | Swap `psp.Mock` for a Stripe client using the same idempotency key |
| Guest auth only | No real users | OIDC provider |
| No outbox/events | No downstream notifications | Transactional outbox → Kafka |
| Benchmarks on one laptop | k6 competes with API for CPU | Run k6 from a separate machine |

### 22.2 Roadmap (how you'd take it to production)

| Step | Why |
|---|---|
| Redis Cluster / per-sale shard | Horizontal write scaling |
| Waiting room / queue tokens at the edge | Absorb 1M-user spikes before the API |
| CDN-cached catalog + edge sold-out flag | Kill read load |
| Distributed rate limiting | Global fairness across replicas |
| Outbox + CDC (Debezium) | Reliable events for email, analytics, fulfilment |
| OpenTelemetry tracing | End-to-end latency attribution |
| Kubernetes HPA on RPS/p95 | Elastic replicas |
| Real PSP + webhooks | Async confirmation path in addition to recovery polling |

---

## 23. Interview question bank

### 23.1 Design & architecture

| Question | Answer (bullets) |
|---|---|
| Walk me through the architecture | • Go API behind optional nginx<br>• Redis Lua = atomic admission gate<br>• Postgres = source of truth with constraints/triggers<br>• Workers: sweeper, reconciler, recovery<br>• Next.js on Vercel calling the API from the browser |
| Why both Redis and Postgres? | • Redis: µs atomic decisions, absorbs 99% of traffic (rejections)<br>• Postgres: durable, ACID, constraint-enforced truth for money<br>• DB only sees ≈ stock-count writes |
| What happens with 5,000 requests for 100 items? | • ~100 succeed in Lua and insert PENDING<br>• Rest get 409 from Redis (later from the sold-out fast path)<br>• Postgres never sees the 4,900 losers |
| How is overselling impossible? | • Lua check+decrement atomic<br>• PG `CHECK stock_count >= 0`<br>• Commit uses `UPDATE … WHERE stock_count >= 1` and verifies rows affected = 1<br>• Partial unique indexes |
| Where is the source of truth? | • Postgres: `inventory.stock_count` = unsold units, `orders`, `payments`<br>• Redis can be rebuilt from it |
| Why not just Postgres with `SELECT FOR UPDATE`? | • Single hot row → all requests serialize on one lock<br>• Connection pool exhaustion → timeouts at p99 |
| Why is it "distributed"? | • N stateless API replicas share Redis + Postgres<br>• Sweeper safe on all replicas (ZREM winner)<br>• Leader lease for reconciler/recovery<br>• Proven with 3 replicas behind nginx |
| How would you scale to 1M users? | • Waiting room at edge<br>• Shard by product across Redis nodes<br>• CDN catalog + edge sold-out flag<br>• Distributed limiter<br>• Async fulfilment via outbox |

### 23.2 Redis & Lua

| Question | Answer |
|---|---|
| Why Lua instead of MULTI/EXEC? | • MULTI can't branch on values read inside the transaction<br>• WATCH retries collapse under contention<br>• Lua runs atomically with logic |
| Isn't a long Lua script dangerous? | • Yes, it blocks Redis → scripts are O(1)/O(log n), ~63 µs<br>• Expire script bounded by LIMIT 500 |
| Why a sorted set for expiry? | • Keyspace notifications are fire-and-forget, lost on disconnect<br>• ZSET by expiry gives a durable, range-queryable index<br>• `ZREM` doubles as a mutex |
| Why the `{pid}` hash tag? | • Redis Cluster requires all keys of a script in one slot<br>• Hash tag pins a product's keys together |
| What if Redis restarts? | • AOF `everysec` restores state (≤1 s loss)<br>• Script cache empty → NOSCRIPT → batcher reloads<br>• Stock key missing → reconciler rebuilds from PG |
| What if Redis loses the last second of writes? | • Holds may vanish → reconciler expires orphans / rebuild recomputes stock from PG<br>• Sold units live in PG → no money lost |
| Why `redis.call('TIME')`? | • Single clock for all replicas → no skew in expiry comparisons |
| What is auto-pipelining? | • Coalesce concurrent commands into one pipeline<br>• One syscall pair per batch<br>• No timer → zero added latency when idle |

### 23.3 Postgres

| Question | Answer |
|---|---|
| Why partial unique indexes? | • Uniqueness only for "live" rows<br>• One PENDING/COMPLETED order per user/product, but expired/failed history allowed<br>• One live payment per order, failed attempts allowed |
| Why triggers for state transitions? | • Defense in depth: even a buggy query can't move COMPLETED → EXPIRED |
| Why money as BIGINT minor units? | • Floats can't represent 0.1 exactly → rounding errors |
| Why UUIDv7? | • Time-ordered → B-tree inserts append, less page splitting<br>• Generated in app → order id known before the DB write |
| Why store response as TEXT not JSONB? | • JSONB normalizes key order/whitespace → replay not byte-identical |
| How do migrations work with 3 replicas? | • goose embedded; `pg_advisory_lock` serializes migrators |
| Isolation level? | • Default READ COMMITTED; correctness comes from conditional updates + unique constraints, not from SERIALIZABLE |

### 23.4 Idempotency & payments

| Question | Answer |
|---|---|
| How is exactly-once achieved? | • Exactly-once *effect*: at-least-once delivery + idempotent processing<br>• Redis lock, unique key + stored response, request hash, one-live-payment index, PSP idempotency + fencing |
| Why both a Redis lock and a DB unique key? | • Redis lock: cheap rejection of concurrent duplicates<br>• DB key: durable record across restarts/lock expiry |
| What if the same key is used for a different order? | • `request_hash` mismatch → 422 `IDEMPOTENCY_KEY_REUSED` |
| What if two different keys pay the same order? | • `payments_one_live_per_order` → 409 `PAYMENT_ALREADY_EXISTS` |
| PSP times out — what do you return? | • 202 UNKNOWN; payment UNKNOWN; client polls<br>• Recovery asks the PSP by key and settles |
| What is fencing? | • Before trusting "PSP has no record", recovery atomically writes DECLINED in the PSP ledger<br>• A late in-flight charge then sees DECLINED (first writer wins) |
| Why delete the payment row on Redis error? | • PSP was never called → safe to let the same key retry from scratch |
| What if commit to PG fails after PSP success? | • Payment UNKNOWN → recovery retries the commit; if order no longer payable → refund |
| Why is the checkout path in a detached context? | • Client disconnect must not abandon a half-finished payment |

### 23.5 Concurrency

| Question | Answer |
|---|---|
| Checkout and expiry at the same millisecond? | • claim needs score > now, expire needs score ≤ now<br>• Both ZREM → exactly one wins |
| Can a unit be returned twice? | • No: INCR only after a successful ZREM |
| Same user clicks Reserve 50 times concurrently? | • Hold key checked in same script → one 201, 49 × 200 same order |
| How did you prove it? | • 5k-goroutine test, 1,000-iteration race test, `-race` ×3, k6 herds up to 10k VUs |
| Any locks in Go hot path? | • Sharded per-user limiter mutex, atomic histograms, sync.Map caches; no global mutex |

### 23.6 Performance

| Question | Answer |
|---|---|
| How did you find the bottleneck? | • Server-Timing vs client latency<br>• pprof (3/22 cores, syscall-bound)<br>• `INFO commandstats` (EVALSHA 63 µs)<br>• `redis-benchmark` with/without pipelining |
| Why is herd latency higher than rate latency? | • All N requests arrive in 1 ms → queue drains at Redis speed (N × µs)<br>• Latency SLOs are defined on arrival rate, which is what `reserve_rate` measures |
| What did pipelining buy? | • 68 → 37 µs/op; Redis 39k → 546k ops/s in benchmark |
| What does the sold-out fast path trade? | • ≤ 250 ms stale availability per instance<br>• Never correctness (deny-only) |
| Why not cache stock in-process? | • Would need invalidation across replicas and could grant stale units; fast path only denies |

### 23.7 Reliability & failure

| Question | Answer |
|---|---|
| Fail open or fail closed? | • Closed: no Redis → 503; overselling is worse than downtime |
| What if the API crashes mid-payment? | • Payment stuck PROCESSING/UNKNOWN → recovery after lease/grace → fence → settle |
| What if a replica holding the leader lock dies? | • Lease expires (15–60 s) → another replica acquires it |
| How do you detect drift? | • Reconciler formula every 30 s; alert after 2 consecutive non-zero checks; `inventory_drift` gauge |
| Why 2 consecutive checks? | • A single check can land between the PG commit and the Redis commit |

### 23.8 Frontend & security

| Question | Answer |
|---|---|
| Why client-side fetching only? | • Vercel's servers can't reach a laptop API; the browser can |
| What is Private Network Access? | • Chrome blocks public sites calling localhost unless preflight returns `Access-Control-Allow-Private-Network: true` |
| How is the wildcard CORS safe? | • Exact scheme + suffix match; host part may not contain `/ : @`; tests reject `evilvercel.app` and `x.vercel.app.evil.com` |
| JWT risks handled? | • `alg` whitelist (HS256 only), exp required, subject length checked |
| Admin endpoints? | • Separate bearer token; never exposed in UI without the user entering it |
| How does live stock scale to many browsers? | • One SSE hub goroutine polls Redis every 500 ms and fans out; slow clients dropped |

### 23.9 Testing

| Question | Answer |
|---|---|
| How do you test a race condition? | • Release goroutines simultaneously via a closed channel<br>• Repeat 1,000× at the exact boundary<br>• Assert a conservation law after each iteration |
| How do you avoid flaky timing tests? | • Poll for eventual state with a deadline instead of fixed sleeps |
| Why chaos drills? | • Proves behaviour under real failures: Redis stop/flush, DB latency, SIGKILL |
| What does each k6 test gate on? | • Rate: latency SLO + correctness<br>• Herd: correctness only<br>• Teardown always calls `/admin/sale/verify` |

---

## 24. Numbers cheat sheet

| Number | Meaning |
|---|---|
| 600 s | Hold TTL |
| 120 s | Payment lease |
| 30 s | Idempotency lock TTL / reconciler interval |
| 5 s | Recovery interval and UNKNOWN grace |
| 1 s | Sweeper interval |
| 250 ms | Sold-out fast-path window |
| 500 ms | SSE poll |
| 16 × 256 | Batcher workers × max batch |
| 5 rps / 10 | Per-user bucket |
| 50k / 10k | Global bucket rps / burst |
| 63 µs | Reserve Lua cost in Redis (laptop VM) |
| 37 vs 68 µs | Batched vs unbatched reserve |
| 39k → 546k ops/s | Redis without vs with pipelining |
| 15.6 / 31.8 ms | Server p95 / p99 at 5,000 req/s |
| 10,000 VUs | Largest herd, 0 oversell |
| 51.7 % | Shed by 2k rps limiter |
| 0 | Oversells, drift, double charges — in every run |

---

## 25. Glossary

| Term | Meaning |
|---|---|
| Hold | Temporary reservation of 1 unit (Redis key + ZSET member) |
| Paying | Hold claimed by an in-flight checkout (separate ZSET, sweeper ignores) |
| Drift | Difference between Redis accounting and PG unsold stock |
| Fail closed | Refuse service rather than risk incorrect results |
| Fencing | Making a stale actor's late action ineffective (PSP DECLINED record) |
| Auto-pipelining | Batching concurrent commands into one network round trip |
| Thundering herd | Many clients acting at the same instant |
| Arrival rate | Requests per second offered to the system (open model) |
| PNA | Chrome Private Network Access (public site → localhost) |
| UUIDv7 | Time-ordered UUID |
| AOF | Redis append-only persistence |
| Leader lease | Expiring lock so only one replica runs a singleton worker |
