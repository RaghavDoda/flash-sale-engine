# The Interview Story: Flash-Sale Engine

> - Use this to *tell* the project from start to finish in an interview.
> - Each row points to the deep-dive section in [PROJECT_GUIDE.md](PROJECT_GUIDE.md) (shown as §N) for follow-up questions.

---

## 1. What the project is and what problem it solves

- **What it is:** the backend for a **flash sale**, where a small number of items (for example 100 sneakers) go on sale at a fixed time and thousands of people click "Buy" in the same second (§1)
- **Real-world examples:** Amazon Lightning Deals, Flipkart Big Billion Days, concert tickets, iPhone launch sales
- **What the user does:**
  1. Sees live stock
  2. Clicks **Reserve**, which holds 1 item for 10 minutes
  3. Pays
  4. If they don't pay within 10 minutes, the item goes back on sale
- **Main problem 1: overselling under a traffic spike** (§2)
  - 5,000 people try to buy 100 items at the same instant
  - Naive "read stock → check > 0 → decrement": two requests both read "1 left", so 101 or more items get sold (a race condition)
  - Pushing everyone through the database instead makes it lock up and time out
- **Main problem 2: double charging** (§2)
  - Users double-click "Pay", networks retry, and servers crash mid-payment
  - The payment provider can even charge the card and then time out before replying
  - Each of these can charge the customer twice, or lose a sale that was actually paid for
- **Goal:** sell **exactly** the stock (never more), respond in **under 50 ms**, and charge **exactly once**, even when things fail

---

## 2. How each problem is solved

### Problem 1: no overselling, and fast, under a spike

| Step | What happens | Technique used | Why this technique | Deep dive |
|---|---|---|---|---|
| 1 | Too many requests arrive at once | **Rate limiting** (token bucket) | Turns away excess traffic with "429 Too Many Requests" before it touches any database; a token bucket allows short bursts, which suits sales | §12 |
| 2 | The same user spams the button | **Per-user rate limit** | One user or bot can't hog capacity; others get a fair chance | §12 |
| 3 | Need a very fast stock check | **Redis** (in-memory store) | Answers in microseconds; a disk database would be too slow and would lock up under 5,000 simultaneous writes | §3, §11.3 |
| 4 | "Check stock, then decrement" must never be split | **Lua script inside Redis** (atomic operation) | Redis runs the whole script as one uninterruptible step, so no two requests can both see "1 left", which removes the race condition | §7.2, §7.3 |
| 5 | One user shouldn't reserve twice | **Hold key per user** (checked inside the same script) | Clicking twice returns the *same* reservation instead of taking another item | §10.1 |
| 6 | Most requests are losers (sold out) | **Losers never touch the database** | Only about 100 winners write to Postgres; the other ~4,900 get "sold out" straight from Redis, which keeps it fast | §8.1 |
| 7 | Need a trusted permanent record | **PostgreSQL as the source of truth** | Redis is fast but held in memory; Postgres stores the real orders and sold count safely on disk | §6, §11 |
| 8 | A safety net in case the code has a bug | **Database constraints**: `CHECK stock >= 0`, plus updates that only succeed `WHERE stock >= 1` | Even buggy code can't push stock below zero; the database itself refuses | §6.1 |
| 9 | Unpaid reservations must free up | **TTL (auto-expiry) + a sorted set of expiry times + a background sweeper** | Every second the sweeper finds holds older than 10 minutes, returns the item to stock and marks the order EXPIRED | §8.3 |
| 10 | Redis and Postgres might drift apart | **Reconciler** job (every 30 s) | Checks that `Redis available + holds == Postgres unsold`, and rebuilds Redis from Postgres if Redis lost its data | §8.5, §8.6 |
| 11 | Redis goes down | **Fail closed** | Return "503, try again" instead of guessing; downtime is better than overselling | §18 |
| 12 | Keep it fast at thousands of requests per second | **Batching Redis calls (pipelining) + a sold-out shortcut** | Sends many commands in one network round trip, and skips the script once a product is known to be sold out, so p95 stays at 15.6 ms at 5,000 req/s | §13 |

### Problem 2: charge exactly once, even on retries and crashes

| Step | What happens | Technique used | Why this technique | Deep dive |
|---|---|---|---|---|
| 1 | The client must identify a payment attempt | **Idempotency key** (sent as a request header) | The same key on a retry means "this is the same payment, not a new one" | §10.2 |
| 2 | Double-click: 5 identical requests at once | **Redis lock** (`SET key NX` with a 30 s expiry) | Only the first request proceeds; the others get "409, already in progress, retry in 1 s" immediately | §10.2 |
| 3 | Retry after the payment already finished | **Unique constraint on the key in Postgres + the saved response** | The database stores the key once (UNIQUE) along with the response; a retry gets the **same saved answer**, with no second charge | §6.1, §10.3 |
| 4 | Same key reused for a different order | **Request hash check** | Returns a "422" error instead of accidentally replaying the wrong payment | §10.2 |
| 5 | Two different keys try to pay the same order | **Partial unique index**: only one *active* payment per order | The database refuses a second live payment for the same order, while still allowing earlier failed attempts | §6.2 |
| 6 | Payment starts just as the 10-minute hold expires | **Atomic "claim" in Redis** | Checkout moves the hold into a "paying" set; only one side can win (the payment claims it or the sweeper expires it, never both) | §9 |
| 7 | Payment succeeds | **Single database transaction** | Order COMPLETED, stock − 1 and payment SUCCEEDED happen together or not at all, so the data is never half-updated | §8.2 |
| 8 | Payment declined | **Compensation** | Mark the order FAILED and **return the item to stock** for the next buyer | §8.2 |
| 9 | The provider charged but timed out before replying | **"UNKNOWN" state + 202 response** | Don't guess and don't retry blindly; the client is told "processing" | §8.2 |
| 10 | Server crashed mid-payment | **Recovery worker** (background job) | Finds payments stuck in UNKNOWN or PROCESSING, asks the provider what really happened using the same key, and finishes them | §8.4 |
| 11 | A late charge arrives after we gave up | **Fencing** | Recovery first records "declined" at the provider if no charge exists yet, so a late charge can't succeed afterwards | §8.4, §10.2 |
| 12 | Only one server should run recovery | **Leader lease** (a Redis lock with expiry) | With 3 servers only one runs it at a time; if that server dies, another takes over | §8.7 |
| 13 | Illegal status changes | **Database triggers** (state machine) | The database rejects things like COMPLETED → EXPIRED, even if the code tries | §6.3 |

---

## 3. How you prove it works

| Proof | Result | Deep dive |
|---|---|---|
| k6 load test: 10,000 users fire at once | Exactly **100/100 sold**, zero oversell, zero errors | §16.1, §17 |
| k6 rate test: ramp to 5,000 requests/second | **p95 15.6 ms**, p99 31.8 ms (server side) | §17 |
| 5 double-clicks on each of 100 orders | 100 charges, **zero double charges** | §17 |
| Payment provider declines 20% and times out on 10% after charging | Every payment settled correctly by recovery | §17 |
| Failure drills: stop and wipe Redis, slow the database by 200 ms, kill the server mid-payment | Final check passed every time: sold == completed orders, no drift, no double charges | §17, §18 |
| Go tests with 5,000 goroutines plus the race detector | Exactly 100 created, no data races | §16 |

---

## 4. One-line summary for interviews

- Redis **atomically decides** who gets an item.
- Postgres **permanently records** what was sold.
- Idempotency keys plus database constraints make **each payment happen exactly once**.
- Background workers **clean up** expirations and crashes.

---

## 5. 60-second spoken version

1. "I built the backend for a flash sale: 100 items, thousands of buyers in the same second."
2. "Two hard problems: overselling under a spike, and charging a customer twice when requests are retried or servers crash."
3. "For overselling, I rate-limit at the door, then do the stock check and decrement atomically in Redis with a Lua script, so no two requests can both grab the last item."
4. "Only the winners write to Postgres, which is the source of truth and has constraints so stock can never go negative."
5. "Unpaid reservations expire after 10 minutes through a background sweeper, and a reconciler keeps Redis and Postgres in sync."
6. "For payments, every request carries an idempotency key. A Redis lock blocks concurrent duplicates, and a unique constraint plus a saved response makes retries return the original result."
7. "If the payment provider times out, I mark the payment UNKNOWN, and a recovery worker later asks the provider what happened and finishes it exactly once."
8. "I proved it with k6: 10,000 simultaneous users sold exactly 100 items, p95 latency was 15.6 ms at 5,000 requests per second, and there were zero double charges even when I killed the server mid-payment."
