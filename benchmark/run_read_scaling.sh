#!/usr/bin/env bash
# Read throughput vs. client connections: Hippocampus vs Redis (default) vs Redis with I/O threads.
# Optional CPU pinning so server and load generator never share cores, e.g.
#   SERVER_CORES=0-3 CLIENT_CORES=4-7 ./run_read_scaling.sh
set -u
REPO="${REPO:-$HOME/hippocampus}"; BIN=/tmp/hc-bin; WORK=/tmp/hc-work; OUT="${OUT:-$HOME/hc-results}"
DUR="${DURATION:-6s}"; CONNS="${CONNS:-1 2 4 8 16 32 64}"
SC="${SERVER_CORES:-}"; CC="${CLIENT_CORES:-}"
mkdir -p "$BIN" "$WORK" "$OUT"
(cd "$REPO" && go build -o "$BIN/hippo" ./cmd && go build -o "$BIN/hippobench" ./cmd/hippobench) || exit 1
RES="$OUT/read_scaling.jsonl"; : > "$RES"
# Arrays, not functions: a backgrounded function makes $! a subshell PID and kill would miss the server.
SPIN=(); [ -n "$SC" ] && SPIN=(taskset -c "$SC"); CPIN=(); [ -n "$CC" ] && CPIN=(taskset -c "$CC")
need_free() { if (echo > /dev/tcp/127.0.0.1/$1) 2>/dev/null; then echo "port $1 is already in use (stale server). Run: pkill -f hc-bin/hippo; pkill redis-server"; exit 1; fi; }
wait_port() { for _ in $(seq 1 100); do (echo > /dev/tcp/127.0.0.1/$1) 2>/dev/null && return 0; sleep 0.1; done; return 1; }
PID=""
stop() { [ -n "$PID" ] && kill "$PID" 2>/dev/null; wait "$PID" 2>/dev/null; PID=""; sleep 0.3; }
trap stop EXIT

run_one() { # label port conns
  "${CPIN[@]}" "$BIN/hippobench" -write-addr 127.0.0.1:$2 -conns "$3" -duration "$DUR" -warmup 2s \
     -write-ratio 0 -hashes 100 -fields 8 -theta 0.99 -label "$1/conns=$3" -json >> "$RES"
}
for c in $CONNS; do
  need_free 6601; need_free 6602; need_free 6603
  rm -rf "$WORK/h"; "${SPIN[@]}" env HIPPOCAMPUS_PORT=6601 HIPPOCAMPUS_DATA_DIR="$WORK/h" STORAGE_AOF_FSYNC=everysec "$BIN/hippo" >/dev/null 2>&1 & PID=$!
  wait_port 6601 && sleep 0.5 && run_one hippocampus 6601 "$c"; stop
  "${SPIN[@]}" redis-server --port 6602 --bind 127.0.0.1 --save "" --appendonly no >/dev/null 2>&1 & PID=$!
  wait_port 6602 && run_one redis 6602 "$c"; stop
  "${SPIN[@]}" redis-server --port 6603 --bind 127.0.0.1 --save "" --appendonly no --io-threads 4 --io-threads-do-reads yes >/dev/null 2>&1 & PID=$!
  wait_port 6603 && run_one redis-io-threads4 6603 "$c"; stop
done
python3 - "$RES" <<'PY'
import sys,json,collections
rows=collections.defaultdict(dict)
for l in open(sys.argv[1]):
    r=json.loads(l); sysn,c=r["label"].split("/conns="); rows[int(c)][sysn]=(r["ops_per_sec"],r["reads"]["p99_us"])
names=["hippocampus","redis","redis-io-threads4"]
print("\n%-6s"%"conns"+"".join("%26s"%n for n in names))
for c in sorted(rows):
    print("%-6d"%c+"".join("%17.0f ops/s %5.0fus"%rows[c].get(n,(0,0)) for n in names))
PY
