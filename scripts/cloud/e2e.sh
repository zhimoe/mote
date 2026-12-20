#!/usr/bin/env bash
# Full end-to-end verification of the local multi-instance stack:
#   1. verify MySQL + 3-master Redis Cluster and two healthy app replicas
#   2. run browser-equivalent API/SSE/artifact/skill/MCP flow through nginx LB
#   3. restart sandboxd (kills all workers) and verify recovery + continuation
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
COMPOSE="$ROOT/deploy/cloud/docker-compose.yml"
cd "$ROOT"

compose() { docker compose -f "$COMPOSE" "$@"; }

if ! curl -fsS http://127.0.0.1:28080/healthz >/dev/null 2>&1; then
  echo "==> Stack not running; building and starting (mote-cloud:local)"
  docker build -f deploy/cloud/Dockerfile -t mote-cloud:local .
  compose up -d
  compose up -d --wait
fi

echo "==> Checking Redis Cluster (cluster mode only)"
cluster_info="$(compose exec -T redis-1 redis-cli -c cluster info)"
echo "$cluster_info" | grep -q 'cluster_state:ok'
known_nodes="$(echo "$cluster_info" | tr -d '\r' | awk -F: '/^cluster_known_nodes:/ {print $2}')"
if [ "${known_nodes:-0}" -lt 3 ]; then
  echo "Redis cluster has fewer than 3 known nodes: $known_nodes" >&2
  exit 1
fi
echo "    cluster_state:ok, known_nodes=$known_nodes"

echo "==> Checking MySQL and app replicas"
compose exec -T mysql mysqladmin ping -h 127.0.0.1 -uroot -proot --silent
app_ids="$(for i in $(seq 1 12); do curl -sS -D - -o /dev/null http://127.0.0.1:28080/healthz | tr -d '\r' | awk -F': ' 'tolower($1)=="x-mote-instance"{print $2}'; done | sort -u)"
count="$(echo "$app_ids" | grep -c . || true)"
if [ "$count" -lt 2 ]; then
  echo "Expected at least 2 app replicas behind LB, saw: $app_ids" >&2
  exit 1
fi
echo "    app replicas behind LB: $(echo "$app_ids" | tr '\n' ' ')"

echo "==> Phase 1: functional E2E through random-routing LB"
MOTE_CLOUD_URL="${MOTE_CLOUD_URL:-http://127.0.0.1:28080}" node scripts/cloud/e2e.mjs main

echo "==> Restarting sandboxd to terminate every worker process"
compose restart sandboxd >/dev/null
for i in $(seq 1 40); do
  if curl -fsS http://127.0.0.1:18095/healthz >/dev/null 2>&1; then break; fi
  sleep 0.5
done
curl -fsS http://127.0.0.1:18095/healthz >/dev/null

echo "==> Phase 2: recovery + continuation on a fresh worker"
MOTE_CLOUD_URL="${MOTE_CLOUD_URL:-http://127.0.0.1:28080}" node scripts/cloud/e2e.mjs recover

echo
echo "ALL CHECKS PASSED"
