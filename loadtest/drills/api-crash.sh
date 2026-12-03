#!/usr/bin/env bash
# Drill: SIGKILL the API in the middle of a chaotic checkout run, restart it, and require the
# recovery worker to settle every in-flight payment exactly once with zero inventory drift.
source "$(dirname "$0")/lib.sh"

build_api
COMMON=(PAYMENT_LEASE_SECONDS=10 PSP_LATENCY_MS=300 PSP_JITTER_MS=200)
start_api "${COMMON[@]}"

log "starting checkout_chaos (200 users, 200 units, 20% declines, 10% timeout-after-success)"
k6run -e USERS=200 -e STOCK=200 -e VUS=100 -e SKU=DRILL-CRASH loadtest/k6/checkout_chaos.js >"$WORK/crash-k6.log" 2>&1 &
K6=$!

sleep 4
log "SIGKILL API mid-flight (no graceful shutdown)"
stop_api KILL
sleep 3
log "restarting API"
start_api "${COMMON[@]}"

status=0; wait "$K6" || status=$?
grep -E 'chaos_checkout_|RECOVERED|recovery_timeouts' "$WORK/crash-k6.log" | sed 's/^/  /'
PID=$(curl -fsS "$API/api/v1/admin/sale/verify?sku=DRILL-CRASH" -H "Authorization: Bearer $ADMIN_TOKEN" | json "['product_id']")
v=$(wait_invariant "$PID" 60) || fail "invariant violated after crash: $v"
[[ $(echo "$v" | json "['double_charged_orders']") == 0 ]] || fail "double charge detected: $v"
[[ $(echo "$v" | json "['paying']") == 0 ]] || fail "payments left in flight: $v"
# k6 may report requests that hit the dead API as failures; correctness is judged by the invariant.
echo "PASS: api-crash (k6 exit=$status; $v)"
