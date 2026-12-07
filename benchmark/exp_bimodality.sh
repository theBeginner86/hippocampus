#!/usr/bin/env bash
# Probe: is the system-level throughput of the fsync=always write path bimodal on this
# machine, independent of coalescing? Alternates coalesce off/on, 3 reps each.
source "$(dirname "$0")/lib.sh"; build
for rep in 1 2 3; do for co in false true; do
  start_hippo 6411 always HIPPO_COALESCE=$co HIPPO_MAX_INFLIGHT=2
  "$BIN/hippobench" -write-addr 127.0.0.1:6411 -label "co=$co rep=$rep" -json -conns 64 -duration 4s -warmup 1s -hashes 100 -fields 8 -write-ratio 0.9 -theta 0.5 | python3 -c '
import sys,json
r=json.loads(sys.stdin.read()); d=r["server_delta"]
print("%-14s writes/s=%6.0f  ops/batch=%5.1f  batches=%6d fsyncs=%6d  entries/fsync=%5.1f  w_p50=%5.0fus"%(r["label"],r["writes_per_sec"],d["ops_submitted"]/max(1,d["batches"]),d["batches"],d["wal_fsyncs"],d["wal_entries"]/max(1,d["wal_fsyncs"]),r["writes"]["p50_us"]))'
  stop_pid $LAST_PID
done; done
