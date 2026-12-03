#!/usr/bin/env bash
# Drill: Redis outage (fail-closed) and Redis data loss (rebuild from Postgres).
source "$(dirname "$0")/lib.sh"

build_api
start_api RECONCILE_INTERVAL_SECONDS=2
PID=$(reset_sale DRILL-REDIS 50)
TOKEN=$(guest_token)

log "phase 1: 10 holds before the outage"
for i in $(seq 1 10); do
  code=$(reserve_status "$(guest_token)" "$PID"); [[ $code == 201 ]] || fail "pre-outage reserve returned $code"
done

log "phase 2: stop Redis -> reservations must fail closed with 503"
"${COMPOSE[@]}" stop redis >/dev/null
code=$(reserve_status "$TOKEN" "$PID")
"${COMPOSE[@]}" start redis >/dev/null
[[ $code == 503 ]] || fail "expected 503 during Redis outage, got $code"
for _ in $(seq 1 30); do curl -fsS "$API/readyz" >/dev/null 2>&1 && break; sleep 1; done
v=$(wait_invariant "$PID" 30) || fail "invariant not restored after Redis restart: $v"
log "after restart (AOF): $v"

log "phase 3: FLUSHALL (total Redis data loss) -> reconciler rebuilds from Postgres"
docker exec flashsale-redis-1 redis-cli FLUSHALL >/dev/null
v=$(wait_invariant "$PID" 30) || fail "Redis state not rebuilt: $v"
holds=$(echo "$v" | json "['active_holds']"); avail=$(echo "$v" | json "['redis_available']")
[[ $holds == 10 && $avail == 40 ]] || fail "rebuild mismatch: holds=$holds available=$avail"
code=$(reserve_status "$TOKEN" "$PID"); [[ $code == 201 ]] || fail "post-rebuild reserve returned $code"
v=$(wait_invariant "$PID" 10) || fail "invariant broken after rebuild: $v"
log "rebuilt: $v"
echo "PASS: redis-down (503 fail-closed, AOF restart, FLUSHALL rebuild: holds=10 available=40)"
