# API Contract

All endpoints, JSON shapes and Redis key layout. Configuration defaults: [backend/.env.example](../backend/.env.example).

## Ports
API 8080 (native or `app` profile) · nginx LB for `scale` profile 8090 · Next.js 3000 · Postgres 5432 · Redis 6379 · Prometheus 9090 · Grafana 3001 · Toxiproxy API 8474, proxies pg 15432→postgres:5432, redis 16379→redis:6379.
Local creds: Postgres user/pass/db = `flash`/`flash`/`flashsale`.

## Auth
- HS256 JWT, claims `{sub: <user_id>, exp, iat}`; header `Authorization: Bearer <jwt>`. Only HS256 accepted.
- Admin endpoints: `Authorization: Bearer <ADMIN_TOKEN>`.
- k6 mints its own JWTs with `JWT_SECRET` (see loadtest/k6/lib/common.js).

## Redis keys (hash-tagged per product)
`fs:{<pid>}:stock` (int) · `fs:{<pid>}:hold:<uid>` (value = order_id, PX ttl) · `fs:{<pid>}:holds` (ZSET member `"<uid>|<order_id>"`, score = expires_at ms) · `fs:{<pid>}:paying` (ZSET same member, score = lease expiry ms) · `idem:<uid>:<key>` (checkout lock, value=request hash hex, EX 30) · `psp:charge:<payment_idempotency_key>` (HASH: status SUCCEEDED|DECLINED, reference, amount — the mock PSP's durable ledger) · `fs:lock:<worker>` (leader lease).

## REST API — base `/api/v1`, JSON, errors = `{"error":{"code":"SOLD_OUT","message":"..."}}`
Every response carries `Server-Timing: app;dur=<ms float>` and `X-Request-ID`. 429 responses carry `Retry-After`.
| Method/Path | Auth | Request | Responses |
|---|---|---|---|
| `GET /healthz` (no prefix) | – | – | 200 `{"status":"ok"}` |
| `GET /readyz` (no prefix) | – | – | 200 / 503 (pings PG+Redis) |
| `GET /metrics` (no prefix) | – | – | Prometheus text |
| `POST /auth/guest` | – | – | 200 `{"token","user_id","expires_at"}` |
| `GET /products` | – | – | 200 `{"products":[Product]}` |
| `GET /products/:id` | – | – | 200 `Product` / 404 |
| `GET /stream/stock` | – | SSE | `event: stock` `data: {"ts":<ms>,"stock":{"<pid>":<available>,...}}` every 500 ms when changed + heartbeat comment every 15 s |
| `POST /reservations` | user | body `{"product_id"}`, optional `Idempotency-Key` header | 201 new hold / 200 existing hold → `Reservation`; 409 `SOLD_OUT` or `ALREADY_PURCHASED`; 404 `PRODUCT_NOT_FOUND`; 503 `SALE_NOT_ACTIVE`/`UNAVAILABLE`; 429 `RATE_LIMITED` |
| `GET /orders/:id` | user (owner) | – | 200 `Order` / 404 |
| `GET /orders` | user | – | 200 `{"orders":[Order]}` (latest 20 for user) |
| `POST /checkout` | user | body `{"order_id"}`, **required** `Idempotency-Key` (8–128 chars) | 200 `Payment` SUCCEEDED; 402 `PAYMENT_DECLINED` (Payment FAILED); 202 Payment UNKNOWN (PSP timeout, recovery will settle); 409 `REQUEST_IN_PROGRESS` (+`Retry-After: 1`) or `ORDER_NOT_PAYABLE` or `PAYMENT_ALREADY_EXISTS`; 410 `HOLD_EXPIRED`; 422 `IDEMPOTENCY_KEY_REUSED` (same key, different body); 400 `IDEMPOTENCY_KEY_REQUIRED`. Replayed responses: identical status+body plus header `Idempotent-Replayed: true` |
| `GET /ops/stats` | – | – | 200 `OpsStats` |
| `POST /admin/sale/reset` | admin | `{"sku":"FLASH-001","stock":100,"name"?:string,"price_minor"?:int}` | 200 `{"product_id","sku","stock"}` (upsert product by sku, delete its orders+payments, reset inventory & Redis keys) |
| `GET /admin/sale/verify?product_id=` | admin | – | 200 `Verify` |
| `GET /admin/psp` / `PUT /admin/psp` | admin | `{"latency_ms","jitter_ms","fail_rate","timeout_after_success_rate"}` | 200 current PSP chaos config (runtime-adjustable) |

CORS: allow listed origins (support `*` wildcard subdomain patterns), methods GET/POST/PUT/OPTIONS, headers `Authorization, Content-Type, Idempotency-Key`, expose `Server-Timing, X-Request-ID, Idempotent-Replayed, Retry-After`, and on preflight also send `Access-Control-Allow-Private-Network: true` when requested.

### JSON shapes (snake_case; money in minor units int64; times RFC3339)
- `Product`: `{"product_id","sku","name","description","price_minor","currency","initial_stock","available","sold"}` (`available` = Redis stock, `sold` = initial_stock − pg stock_count)
- `Reservation`: `{"order_id","product_id","user_id","status":"PENDING","amount_minor","currency","expires_at","replayed":bool}`
- `Order`: `{"order_id","product_id","user_id","status","amount_minor","currency","expires_at","created_at","updated_at","payment":Payment|null}`
- `Payment`: `{"payment_id","order_id","status":"SUCCEEDED|FAILED|UNKNOWN|PROCESSING","amount_minor","currency","psp_reference","created_at"}`
- `OpsStats`: `{"instance_id","uptime_s","rps_1s","rps_10s","reservation_latency_ms":{"p50","p95","p99","max"},"checkout_latency_ms":{"p50","p95","p99","max"},"outcomes":{"reserved","replayed","sold_out","rate_limited","errors","checkout_succeeded","checkout_failed","checkout_replayed","checkout_conflict"},"pg_pool":{"total_conns","acquired_conns","idle_conns","max_conns","acquire_count","empty_acquire_count","acquire_duration_ms"},"redis_pool":{"hits","misses","timeouts","total_conns","idle_conns","stale_conns"},"products":[{"product_id","sku","name","initial_stock","available","active_holds","paying","sold","drift"}]}`
- `Verify`: `{"product_id","initial_stock","pg_stock_count","completed_orders","pending_orders","expired_orders","failed_orders","succeeded_payments","double_charged_orders","redis_available","active_holds","paying","drift","oversold":bool,"invariant_ok":bool,"checked_at"}` where `drift = redis_available + active_holds + paying − pg_stock_count`, `oversold = completed_orders > initial_stock || pg_stock_count < 0 || redis_available < 0 || initial_stock − pg_stock_count != completed_orders`, `invariant_ok = !oversold && drift == 0 && double_charged_orders == 0`.

## Demo seed
On startup with `SEED_DEMO=true`, if no products exist: seed `FLASH-001` "Limited Edition Sneakers" (₹4,999 → 499900, stock 100), `FLASH-002` "Wireless Earbuds Pro" (₹2,499, stock 50), `FLASH-003` "Mechanical Keyboard" (₹6,999, stock 25), currency INR; and initialize Redis stock keys. k6 spike uses sku `FLASH-001` via `/admin/sale/reset`.
