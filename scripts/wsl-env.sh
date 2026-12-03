#!/usr/bin/env bash
# Runs a command inside WSL with Go/k6 on PATH. When the infra containers are local, Go processes
# talk to their container IPs directly, bypassing docker-proxy (~1.8x faster Redis round trips).
export PATH="$HOME/.local/go/bin:$HOME/go/bin:$HOME/.local/bin:/usr/local/go/bin:$PATH"
if [ "${FS_DIRECT_CONTAINER_IP:-1}" = "1" ] && command -v docker >/dev/null 2>&1; then
  cip() { docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1" 2>/dev/null; }
  r=$(cip flashsale-redis-1); p=$(cip flashsale-postgres-1)
  if [ -z "${REDIS_URL:-}" ] && [ -n "$r" ]; then export REDIS_URL="redis://$r:6379/0"; fi
  if [ -z "${DATABASE_URL:-}" ] && [ -n "$p" ]; then export DATABASE_URL="postgres://flash:flash@$p:5432/flashsale?sslmode=disable"; fi
fi
exec "$@"
