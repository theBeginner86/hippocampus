#!/usr/bin/env bash
# E3a: how much does field-level coalescing remove, as a function of skew (theta)
# and group-commit window (batch size)? Pure writes, fsync=no (no disk noise), so
# the numbers depend only on the workload and batch size, not on the machine.
source "$(dirname "$0")/lib.sh"; build
RESULTS="$OUT/mechanism.jsonl"; : > "$RESULTS"
DUR="${DURATION:-4s}"
COMMON=(-conns 64 -duration "$DUR" -warmup 1s -hashes 100 -fields 8 -write-ratio 1.0 -value-size 100)
run() { # theta linger_us coalesce
  start_hippo 6421 no HIPPO_COALESCE=$3 HIPPO_BATCH_LINGER_US=$2 HIPPO_MAX_INFLIGHT=2
  bench "theta=$1/linger=${2}us/coalesce=$3" 127.0.0.1:6421 "${COMMON[@]}" -theta "$1"
  stop_pid $LAST_PID
}
for linger in 250 1000 4000; do
  run 0.99 $linger false                      # control: no coalescing
  for theta in 0 0.5 0.8 0.99; do run $theta $linger true; done
done
python3 - "$RESULTS" <<'PY'
import sys,json,re
print("\n%-36s %9s %10s %9s %12s"%("config","writes/s","ops/batch","logged%","payload B/op"))
for l in open(sys.argv[1]):
    r=json.loads(l); d=r["server_delta"]
    sub=max(1,d["ops_submitted"])
    print("%-36s %9.0f %10.1f %8.1f%% %12.1f"%(r["label"],r["writes_per_sec"],sub/max(1,d["batches"]),d["ops_logged"]/sub*100,d["payload_bytes"]/sub))
PY
