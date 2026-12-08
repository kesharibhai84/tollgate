#!/usr/bin/env bash
# Run one chaos experiment: fresh mocks and gateway, k6 load, analysis.
#   scripts/chaos/run.sh errors on    # fault: errors|hang   breaker: on|off
# Needs Postgres and Redis (make up) and DATABASE_URL and REDIS_URL set.
set -euo pipefail
: "${DATABASE_URL:?set DATABASE_URL (see .env.example) and run make up}"
: "${REDIS_URL:?set REDIS_URL (see .env.example) and run make up}"
fault=${1:?fault: errors or hang}; breaker=${2:?breaker: on or off}
cd "$(dirname "$0")/../.."
out=${OUT:-/tmp/tollgate-chaos}; mkdir -p "$out"
name="$fault-breaker-$breaker"

go build -o bin/gateway ./cmd/gateway && go build -o bin/mockllm ./cmd/mockllm && go build -o bin/gwctl ./cmd/gwctl
TOLLGATE_KEY=$(bin/gwctl key create -tenant chaos -name "chaos $name" 2>/dev/null); export TOLLGATE_KEY
pids=()
cleanup() { kill "${pids[@]}" 2>/dev/null || true; wait 2>/dev/null || true; }
trap cleanup EXIT
for port in 8081 8082 8083; do bin/mockllm -addr 127.0.0.1:$port 2>/dev/null & pids+=($!); done
bin/gateway -config "config/chaos-breaker-$breaker.yaml" 2>"$out/$name.gateway.log" & pids+=($!)
curl -s --retry 20 --retry-connrefused --retry-delay 0 http://127.0.0.1:8080/healthz >/dev/null

K6_CSV_TIME_FORMAT=unix_milli FAULT=$fault k6 run -q --out csv="$out/$name.csv" scripts/k6/chaos.js >"$out/$name.k6.txt" 2>&1
curl -s http://127.0.0.1:8080/metrics >"$out/$name.metrics.txt"
python3 scripts/chaos/analyze.py "$out/$name.csv" "$out/$name.metrics.txt" | tee "$out/$name.analysis.txt"
bin/gwctl key revoke -prefix "${TOLLGATE_KEY:6:8}" 2>/dev/null
