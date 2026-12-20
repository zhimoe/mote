#!/bin/sh
# Initializes a 3-master Redis Cluster once. Safe to re-run on restarts:
# persisted nodes.conf makes every node report cluster_known_nodes > 1, in which
# case we only wait for cluster_state:ok instead of re-running cluster create.
set -eu
NODES="172.31.0.11 172.31.0.12 172.31.0.13"
for ip in $NODES; do
  until redis-cli -h "$ip" -p 6379 ping >/dev/null 2>&1; do
    sleep 0.5
  done
done

# Give restarted nodes a moment to load their persisted cluster configuration.
sleep 2
info="$(redis-cli -h 172.31.0.11 -p 6379 cluster info 2>/dev/null || true)"
known="$(printf '%s\n' "$info" | tr -d '\r' | awk -F: '/^cluster_known_nodes:/ {print $2}')"
state="$(printf '%s\n' "$info" | tr -d '\r' | awk -F: '/^cluster_state:/ {print $2}')"

if [ "${known:-1}" -gt 1 ] || [ "${state:-fail}" = "ok" ]; then
  i=0
  until redis-cli -h 172.31.0.11 -p 6379 cluster info 2>/dev/null | grep -q 'cluster_state:ok'; do
    i=$((i + 1))
    if [ "$i" -gt 60 ]; then
      echo "existing redis cluster did not become healthy" >&2
      exit 1
    fi
    sleep 0.5
  done
  echo "redis cluster already initialized"
  exit 0
fi

redis-cli --cluster create 172.31.0.11:6379 172.31.0.12:6379 172.31.0.13:6379 --cluster-replicas 0 --cluster-yes
i=0
until redis-cli -h 172.31.0.11 -p 6379 cluster info 2>/dev/null | grep -q 'cluster_state:ok'; do
  i=$((i + 1))
  if [ "$i" -gt 60 ]; then
    echo "redis cluster did not become healthy" >&2
    exit 1
  fi
  sleep 0.5
done
echo "redis cluster ready"
