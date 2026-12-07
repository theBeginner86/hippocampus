#!/usr/bin/env bash
# E3: effect of field-level write coalescing vs skew and pipeline depth.
# Single node, fsync=always (so commit latency is real), 90% writes to hash fields.
source "$(dirname "$0")/lib.sh"; build
RESULTS="$OUT/coalesce.jsonl"; : > "$RESULTS"
REPS="${REPS:-2}"; DUR="${DURATION:-5s}"
COMMON=(-conns 64 -duration "$DUR" -warmup 1s -hashes 100 -fields 8 -write-ratio 0.9 -value-size 100)

run() { # theta coalesce inflight
  start_hippo 6411 always HIPPO_COALESCE=$2 HIPPO_MAX_INFLIGHT=$3
  bench "theta=$1/coalesce=$2/inflight=$3" 127.0.0.1:6411 "${COMMON[@]}" -theta "$1"
  stop_pid $LAST_PID
}
for rep in $(seq 1 "$REPS"); do
  for theta in 0 0.5 0.99; do for co in false true; do run $theta $co 2; done; done
  for inf in 1 4; do run 0.99 true $inf; done
done
python3 - "$RESULTS" <<'PY'
import sys,json,collections
rows=collections.defaultdict(list)
for l in open(sys.argv[1]):
    r=json.loads(l); rows[r["label"]].append(r)
print("\n%-34s %10s %9s %9s %10s %9s %9s"%("config","writes/s","logged%","fsyncs","wal MB","w p50us","w p99us"))
for k,rs in rows.items():
    m=lambda f:sum(f(r) for r in rs)/len(rs)
    d=lambda r,key:r["server_delta"].get(key,0)
    logged=m(lambda r:d(r,"ops_logged")/max(1,d(r,"ops_submitted"))*100)
    print("%-34s %10.0f %8.1f%% %9.0f %10.2f %9.0f %9.0f"%(k,m(lambda r:r["writes_per_sec"]),logged,m(lambda r:d(r,"wal_fsyncs")),m(lambda r:d(r,"wal_bytes"))/1e6,m(lambda r:r["writes"]["p50_us"]),m(lambda r:r["writes"]["p99_us"])))
PY
