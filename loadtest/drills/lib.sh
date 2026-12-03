#!/usr/bin/env bash
# Shared helpers for failure drills. Run inside WSL/Linux with Docker; Go and curl required.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
COMPOSE=(docker compose -f "$ROOT/infra/docker-compose.yml")
API="${API_URL:-http://localhost:8080}"
ADMIN_TOKEN="${ADMIN_TOKEN:-dev-admin-token}"
WORK="${TMPDIR:-/tmp}/flashsale-drill"
export PATH="$HOME/.local/go/bin:$HOME/go/bin:$HOME/.local/bin:/usr/local/go/bin:$PATH"
mkdir -p "$WORK"

log()  { printf '\n[drill] %s\n' "$*"; }
fail() { printf '\n[drill] FAIL: %s\n' "$*"; exit 1; }
json() { python3 -c "import sys,json;d=json.load(sys.stdin);print(d$1)"; }

container_ip() { docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1"; }

build_api() {
  log "building API"
  (cd "$ROOT/backend" && go build -o "$WORK/api" ./cmd/api)
}

# start_api [ENV=VALUE ...] — starts the API in the background and waits for /readyz.
start_api() {
  stop_api KILL
  local redis_ip pg_ip
  redis_ip=$(container_ip flashsale-redis-1); pg_ip=$(container_ip flashsale-postgres-1)
  env REDIS_URL="redis://$redis_ip:6379/0" \
      DATABASE_URL="postgres://flash:flash@$pg_ip:5432/flashsale?sslmode=disable" \
      RATE_LIMIT_GLOBAL_RPS=1000000 RATE_LIMIT_GLOBAL_BURST=1000000 \
      INSTANCE_ID=drill "$@" \
      nohup "$WORK/api" >>"$WORK/api.log" 2>&1 &
  echo $! >"$WORK/api.pid"
  for _ in $(seq 1 60); do
    curl -fsS "$API/readyz" >/dev/null 2>&1 && return 0
    sleep 0.5
  done
  tail -20 "$WORK/api.log"; fail "API did not become ready"
}

# stop_api [SIGNAL] — TERM for graceful shutdown, KILL to simulate a crash.
stop_api() {
  local sig="${1:-TERM}"
  if [[ -f "$WORK/api.pid" ]]; then
    kill "-$sig" "$(cat "$WORK/api.pid")" 2>/dev/null || true
    rm -f "$WORK/api.pid"
    sleep 1
  fi
}

reset_sale() { # reset_sale SKU STOCK -> prints product_id
  curl -fsS -X POST "$API/api/v1/admin/sale/reset" -H "Authorization: Bearer $ADMIN_TOKEN" \
    -H 'Content-Type: application/json' -d "{\"sku\":\"$1\",\"stock\":$2}" | json "['product_id']"
}

verify() { curl -fsS "$API/api/v1/admin/sale/verify?product_id=$1" -H "Authorization: Bearer $ADMIN_TOKEN"; }

# wait_invariant PRODUCT_ID TIMEOUT_S — polls until invariant_ok and no pending orders remain unsettled.
wait_invariant() {
  local v
  for _ in $(seq 1 "$2"); do
    v=$(verify "$1" || true)
    if [[ -n "$v" ]] && [[ $(echo "$v" | json "['invariant_ok']") == "True" ]]; then echo "$v"; return 0; fi
    sleep 1
  done
  echo "$v"; return 1
}

guest_token() { curl -fsS -X POST "$API/api/v1/auth/guest" | json "['token']"; }

reserve_status() { # reserve_status TOKEN PRODUCT_ID -> HTTP code
  curl -sS -o /dev/null -w '%{http_code}' -m 5 -X POST "$API/api/v1/reservations" \
    -H "Authorization: Bearer $1" -H 'Content-Type: application/json' -d "{\"product_id\":\"$2\"}"
}

k6run() { # k6run SCRIPT [k6 args...]
  docker run --rm -i --network host -v "$ROOT:/w" -w /w grafana/k6 run "$@"
}

trap 'stop_api TERM' EXIT
