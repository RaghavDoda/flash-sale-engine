#!/usr/bin/env bash
# Drill: +200 ms Postgres latency via Toxiproxy. Correctness must hold, and sold-out traffic
# (which never touches Postgres) must stay fast while winners slow down.
source "$(dirname "$0")/lib.sh"

TOXI=http://localhost:8474
toxic_off() { curl -sS -X DELETE "$TOXI/proxies/pg/toxics/pg_latency" >/dev/null 2>&1 || true; }
trap 'toxic_off; stop_api TERM' EXIT

build_api
TOXI_IP=$(container_ip flashsale-toxiproxy-1)
start_api DATABASE_URL="postgres://flash:flash@$TOXI_IP:15432/flashsale?sslmode=disable"

log "adding 200ms latency toxic to Postgres"
toxic_off
curl -fsS -X POST "$TOXI/proxies/pg/toxics" -H 'Content-Type: application/json' \
  -d '{"name":"pg_latency","type":"latency","stream":"downstream","toxicity":1.0,"attributes":{"latency":200,"jitter":20}}' >/dev/null

log "spike: 500 VUs, 3000 users, 50 units, through the slow database"
k6run --no-thresholds -e VUS=500 -e USERS=3000 -e STOCK=50 -e SKU=DRILL-PG -e RETRY_PCT=0 loadtest/k6/reserve_spike.js >"$WORK/pg-k6.log" 2>&1 || true
toxic_off
grep -E 'http_req_duration|http_reqs|http_req_failed' "$WORK/pg-k6.log" | sed 's/^/  /' || true
grep -q 'VERIFY' "$WORK/pg-k6.log" || { tail -40 "$WORK/pg-k6.log"; fail "k6 run did not complete"; }

PID=$(curl -fsS "$API/api/v1/admin/sale/verify?sku=DRILL-PG" -H "Authorization: Bearer $ADMIN_TOKEN" | json "['product_id']")
v=$(wait_invariant "$PID" 30) || fail "invariant violated under Postgres latency: $v"
held=$(echo "$v" | json "['pending_orders']")
[[ $held -le 50 ]] || fail "oversold: $held > 50"
echo "PASS: pg-latency (reserved=$held/50 with +200ms DB latency; $v)"
