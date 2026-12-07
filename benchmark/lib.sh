#!/usr/bin/env bash
# Shared helpers for the benchmark scripts. Everything is local: servers listen
# on 127.0.0.1 and use temporary data directories under $WORK.
set -u
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WORK="${WORK:-/tmp/hippo-bench}"
BIN="${BIN:-$WORK/bin}"
OUT="${OUT:-$ROOT/benchmark/results}"
mkdir -p "$BIN" "$OUT" "$WORK"

build() {
  (cd "$ROOT" && go build -o "$BIN/hippo" ./cmd && go build -o "$BIN/hippobench" ./cmd/hippobench && go build -o "$BIN/hippolab" ./cmd/hippolab 2>/dev/null) || true
}

# Optional CPU pinning, e.g.  SERVER_CORES=0-3 CLIENT_CORES=4-7 benchmark/exp_baseline.sh
# Arrays (not functions) are used on purpose: a backgrounded shell function makes $! the PID of a
# subshell, so kill would leave the real server running.
SERVER_CORES="${SERVER_CORES:-}"; CLIENT_CORES="${CLIENT_CORES:-}"
SPIN=(); [ -n "$SERVER_CORES" ] && SPIN=(taskset -c "$SERVER_CORES")
CPIN=(); [ -n "$CLIENT_CORES" ] && CPIN=(taskset -c "$CLIENT_CORES")
port_free() { ! (echo > /dev/tcp/127.0.0.1/$1) 2>/dev/null; }

PIDS=()
cleanup() { for p in "${PIDS[@]:-}"; do [ -n "$p" ] && kill "$p" 2>/dev/null; done; wait 2>/dev/null; }
trap cleanup EXIT

wait_port() { for _ in $(seq 1 100); do (echo > /dev/tcp/127.0.0.1/$1) 2>/dev/null && return 0; sleep 0.1; done; return 1; }

# start_hippo <port> <fsync> [ENV=VAL ...]  -> sets LAST_PID
start_hippo() {
  local port=$1 fsync=$2; shift 2
  local dir="$WORK/hippo-$port"; rm -rf "$dir"
  port_free "$port" || { echo "port $port is already in use (stale server?)"; return 1; }
  "${SPIN[@]}" env HIPPOCAMPUS_PORT="$port" HIPPOCAMPUS_DATA_DIR="$dir" STORAGE_AOF_FSYNC="$fsync" "$@" "${HIPPO_BIN:-$BIN/hippo}" >"$WORK/hippo-$port.log" 2>&1 &
  LAST_PID=$!; PIDS+=("$LAST_PID"); wait_port "$port" || { echo "hippo failed to start"; cat "$WORK/hippo-$port.log"; return 1; }
  sleep 0.3
}

# start_redis <port> <appendfsync>
start_redis() {
  local port=$1 fsync=$2 dir="$WORK/redis-$1"; rm -rf "$dir"; mkdir -p "$dir"
  port_free "$port" || { echo "port $port is already in use (stale server?)"; return 1; }
  "${SPIN[@]}" redis-server --port "$port" --bind 127.0.0.1 --dir "$dir" --appendonly yes --appendfsync "$fsync" --save "" >"$WORK/redis-$port.log" 2>&1 &
  LAST_PID=$!; PIDS+=("$LAST_PID"); wait_port "$port" || { echo "redis failed"; return 1; }
}

stop_pid() { kill "$1" 2>/dev/null; wait "$1" 2>/dev/null; sleep 0.3; }

# bench <label> <addr> [hippobench flags...]  -> appends a JSON line to $RESULTS
bench() {
  local label=$1 addr=$2; shift 2
  "${CPIN[@]}" "$BIN/hippobench" -write-addr "$addr" -label "$label" -json "$@" | tee -a "${RESULTS:?}" | python3 -c '
import sys,json
r=json.loads(sys.stdin.read())
d=r["server_delta"]
extra=""
if "ops_submitted" in d: extra="  logged/submitted=%d/%d fsyncs=%d"%(d.get("ops_logged",0),d.get("ops_submitted",0),d.get("wal_fsyncs",0))
print("%-34s %8.0f ops/s | write p50=%6.0fus p99=%7.0fus | read p50=%6.0fus p99=%7.0fus%s"%(r["label"],r["ops_per_sec"],r["writes"]["p50_us"],r["writes"]["p99_us"],r["reads"]["p50_us"],r["reads"]["p99_us"],extra))'
}
