#!/usr/bin/env bash
# E2: single-node comparison with Redis and with the ORIGINAL implementation.
# usage: benchmark/exp_baseline.sh [old-binary]   (old-binary optional)
source "$(dirname "$0")/lib.sh"; build
RESULTS="$OUT/baseline.jsonl"; : > "$RESULTS"
COMMON=(-conns 32 -duration "${DURATION:-6s}" -warmup 1s -hashes 100 -fields 8 -theta 0.99 -write-ratio 0.5 -value-size 100)

for fs in everysec always; do
  start_hippo 6401 $fs HIPPO_COALESCE=true;  bench "hippocampus/$fs/coalesce" 127.0.0.1:6401 "${COMMON[@]}"; stop_pid $LAST_PID
  start_redis 6402 $fs;                      bench "redis/$fs"                127.0.0.1:6402 "${COMMON[@]}"; stop_pid $LAST_PID
done
if [ -n "${1:-}" ]; then   # the original code only ever syncs once per second
  HIPPO_BIN="$1" start_hippo 6403 everysec STORAGE_AOF_FILE="$WORK/old.aof"
  bench "original/everysec" 127.0.0.1:6403 "${COMMON[@]}" -no-pipeline-preload; stop_pid $LAST_PID
fi
