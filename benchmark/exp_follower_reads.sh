#!/usr/bin/env bash
# E4: linearizable reads at followers: leader-only vs follower reads with a
# global, key-level or field-level read index, under injected network latency.
source "$(dirname "$0")/lib.sh"; build
RESULTS="$OUT/follower_reads.jsonl"; : > "$RESULTS"
LAT="${LATENCY:-500us}"; DUR="${DURATION:-5s}"; REPS="${REPS:-2}"
for rep in $(seq 1 "$REPS"); do
  for dist in same uniform; do
    for mode in leader global key field; do
      "$BIN/hippolab" -mode $mode -read-dist $dist -latency "$LAT" -duration "$DUR" -label "$mode/$dist/rep$rep" >> "$RESULTS"
    done
  done
done
python3 - "$RESULTS" <<'PY'
import sys,json,collections
rows=collections.defaultdict(list)
for l in open(sys.argv[1]):
    r=json.loads(l); rows[(r["read_dist"],r["mode"])].append(r)
print("\n%-9s %-8s %9s %9s %9s %10s %12s"%("reads","mode","reads/s","p50 us","p99 us","waited %","mean wait us"))
for dist in ("same","uniform"):
    for mode in ("leader","global","key","field"):
        rs=rows[(dist,mode)]
        if not rs: continue
        m=lambda f:sum(f(r) for r in rs)/len(rs)
        w=m(lambda r:r.get("waited_fraction",0)*100)
        print("%-9s %-8s %9.0f %9.0f %9.0f %9.1f%% %12.0f"%(dist,mode,m(lambda r:r["reads_per_sec"]),m(lambda r:r["reads"]["p50_us"]),m(lambda r:r["reads"]["p99_us"]),w,m(lambda r:r.get("mean_wait_us",0))))
PY
