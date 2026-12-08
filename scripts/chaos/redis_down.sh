#!/usr/bin/env bash
# Stage 5 chaos run: three gateways share one Redis; Redis is stopped at
# STOP_AT seconds and started again at START_AT, under constant load from
# three tenants (scripts/k6/redis_down.js). Writes per-second results.
#   scripts/chaos/redis_down.sh
# Needs Postgres and Redis from `make up`, DATABASE_URL and REDIS_URL set.
# Stops and restarts the compose redis service.
set -euo pipefail
: "${DATABASE_URL:?set DATABASE_URL (see .env.example) and run make up}"
: "${REDIS_URL:?set REDIS_URL (see .env.example) and run make up}"
cd "$(dirname "$0")/../.."
out=${OUT:-/tmp/tollgate-chaos}/redis-down; mkdir -p "$out"
STOP_AT=${STOP_AT:-10}; START_AT=${START_AT:-25}; DURATION=${DURATION:-40}

go build -o bin/gateway ./cmd/gateway && go build -o bin/mockllm ./cmd/mockllm && go build -o bin/gwctl ./cmd/gwctl
docker compose start redis >/dev/null
key() { bin/gwctl key create -tenant "$1" -name "redis-down $1" 2>/dev/null; }
KEY_LIMITED=$(key chaos-limited); KEY_BUDGET=$(key chaos-budget); KEY_PLAIN=$(key chaos)
export KEY_LIMITED KEY_BUDGET KEY_PLAIN

pids=()
cleanup() {
  kill "${pids[@]}" 2>/dev/null || true; wait 2>/dev/null || true
  docker compose start redis >/dev/null
  for k in "$KEY_LIMITED" "$KEY_BUDGET" "$KEY_PLAIN"; do bin/gwctl key revoke -prefix "${k:6:8}" 2>/dev/null || true; done
}
trap cleanup EXIT
for port in 8081 8082 8083; do bin/mockllm -addr 127.0.0.1:$port 2>/dev/null & pids+=($!); done

gateways=()
for port in 8080 8090 8100; do
  # The chaos config with this instance's address, three expected
  # instances (fallback divisor), prices so that the budget is charged, and
  # the repository's tenant directory.
  sed -e "s/127.0.0.1:8080/127.0.0.1:$port/" \
      -e "s|dir: tenants|dir: $PWD/config/tenants|" \
      -e "s/expected_instances: 1/expected_instances: 3/" \
      -e 's/region: \(..\), base_url/region: \1, price: {input_per_mtok: 1, output_per_mtok: 2}, base_url/' \
      config/chaos-breaker-on.yaml >"$out/gateway-$port.yaml"
  bin/gateway -config "$out/gateway-$port.yaml" 2>"$out/gateway-$port.log" & pids+=($!)
  gateways+=("http://127.0.0.1:$port")
  curl -s --retry 20 --retry-connrefused --retry-delay 0 "http://127.0.0.1:$port/healthz" >/dev/null
done

# Every 0.5s: each instance's fallback gauge, as "unix_ms port value".
( while true; do
    for port in 8080 8090 8100; do
      v=$(curl -s "http://127.0.0.1:$port/metrics" | awk '/^tollgate_redis_fallback_active /{print $2}')
      echo "$(python3 -c 'import time; print(int(time.time()*1000))') $port ${v:-NA}"
    done
    sleep 0.5
  done ) >"$out/fallback.txt" & pids+=($!)

( sleep "$STOP_AT"; echo "stop $(python3 -c 'import time; print(int(time.time()*1000))')"; docker compose stop -t 0 redis >/dev/null 2>&1
  echo "stopped $(python3 -c 'import time; print(int(time.time()*1000))')"
  sleep $((START_AT - STOP_AT)); echo "start $(python3 -c 'import time; print(int(time.time()*1000))')"; docker compose start redis >/dev/null 2>&1
  echo "started $(python3 -c 'import time; print(int(time.time()*1000))')" ) >"$out/events.txt" & pids+=($!)

start_ms=$(python3 -c 'import time; print(int(time.time()*1000))')
GATEWAYS=$(IFS=,; echo "${gateways[*]}") DURATION="${DURATION}s" K6_CSV_TIME_FORMAT=unix_milli \
  k6 run -q --out csv="$out/run.csv" scripts/k6/redis_down.js >"$out/k6.txt" 2>&1
for port in 8080 8090 8100; do curl -s "http://127.0.0.1:$port/metrics" >"$out/metrics-$port.txt"; done
python3 scripts/chaos/redis_down.py "$out" "$start_ms" | tee "$out/analysis.txt"
