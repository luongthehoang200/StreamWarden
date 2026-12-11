#!/bin/bash
# Runs one API and two worker processes, kills a worker with SIGKILL while it is
# busy, and checks that no event was lost or applied twice.
set -euo pipefail
cd "$(dirname "$0")/.."

tmp=$(mktemp -d)
pids=()
cleanup() {
  for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done
  wait 2>/dev/null || true
  rm -rf "$tmp"
}
trap cleanup EXIT

go build -o "$tmp/" ./cmd/...
export ADDR=127.0.0.1:${PORT:-18080} RETRY_AFTER_SECONDS=2

ROLES=api "$tmp/dev" 2>"$tmp/api.log" & pids+=($!)
for _ in $(seq 300); do
  curl -fs "http://$ADDR/readyz" >/dev/null 2>&1 && break
  sleep 0.2
done
curl -fs "http://$ADDR/readyz" >/dev/null || { cat "$tmp/api.log"; exit 1; }
DATABASE_URL=$(sed -n 's/.*DATABASE_URL=//p' "$tmp/api.log")
REDIS_URL=$(sed -n 's/.*REDIS_URL=//p' "$tmp/api.log")
export DATABASE_URL REDIS_URL

ROLES=worker "$tmp/streamwarden" 2>"$tmp/w1.log" & victim=$!; pids+=("$victim")
ROLES=worker "$tmp/streamwarden" 2>"$tmp/w2.log" & pids+=($!)

"$tmp/loadgen" -url "http://$ADDR" -db "$DATABASE_URL" -events "${EVENTS:-60000}" & load=$!
sleep "${KILL_AFTER:-2}"
kill -0 "$load" 2>/dev/null || { echo "load finished before the kill; raise EVENTS"; exit 1; }
kill -9 "$victim"
echo ">>> killed worker $victim with SIGKILL"
wait "$load"
echo "messages taken over from the dead worker: $(sed -n 's/.*took over.*"count":\([0-9]*\).*/\1/p' "$tmp/w2.log" | paste -sd+ - | bc)"
echo "warnings or errors from the surviving worker: $(grep -cE '"level":"(WARN|ERROR)"' "$tmp/w2.log" || true)"
