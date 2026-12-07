#!/usr/bin/env bash
# 3-node Hippocampus cluster (real processes, loopback): total read throughput when reads go to
# the leader only vs. spread over the followers (linearizable follower reads), with and without writes.
set -u
REPO="${REPO:-$HOME/hippocampus}"; BIN=/tmp/hc-bin; WORK=/tmp/hc-work/cluster; OUT="${OUT:-$HOME/hc-results}"
DUR="${DURATION:-6s}"; CONNS="${CONNS:-48}"; SCOPE="${SCOPE:-field}"
mkdir -p "$BIN" "$OUT"; rm -rf "$WORK"; mkdir -p "$WORK"
(cd "$REPO" && go build -o "$BIN/hippo" ./cmd && go build -o "$BIN/hippobench" ./cmd/hippobench) || exit 1
RES="$OUT/read_scaleout.jsonl"; : > "$RES"
wait_port() { for _ in $(seq 1 100); do (echo > /dev/tcp/127.0.0.1/$1) 2>/dev/null && return 0; sleep 0.1; done; return 1; }
info() { # port field
  python3 - "$1" "$2" <<'PY'
import socket,sys
try:
    s=socket.create_connection(("127.0.0.1",int(sys.argv[1])),timeout=2); s.sendall(b"*1\r\n$4\r\nINFO\r\n"); s.settimeout(2); d=s.recv(65536).decode()
    for ln in d.split("\r\n"):
        if ln.startswith(sys.argv[2]+":"): print(ln.split(":",1)[1]); break
except Exception: pass
PY
}
PIDS=(); cleanup() { for p in "${PIDS[@]:-}"; do [ -n "$p" ] && kill "$p" 2>/dev/null; done; wait 2>/dev/null; }; trap cleanup EXIT
CLI=(6701 6702 6703); RPC=(7701 7702 7703)
PEERS="n1:127.0.0.1:${RPC[0]}:${CLI[0]},n2:127.0.0.1:${RPC[1]}:${CLI[1]},n3:127.0.0.1:${RPC[2]}:${CLI[2]}"
for i in 0 1 2; do
  env HIPPOCAMPUS_MODE=cluster HIPPOCAMPUS_NODE_ID=n$((i+1)) HIPPOCAMPUS_PORT=${CLI[$i]} HIPPOCAMPUS_DATA_DIR="$WORK/n$i" \
      RAFT_RPC_PORT=${RPC[$i]} CLUSTER_PEERS="$PEERS" HIPPOCAMPUS_ENCRYPTION_KEY=scaleout-key STORAGE_AOF_FSYNC=everysec \
      RAFT_MIN_ELECTION_TIMEOUT=500 RAFT_MAX_ELECTION_TIMEOUT=1000 RAFT_HEARTBEAT_INTERVAL=100 \
      HIPPO_FOLLOWER_READS=true HIPPO_READ_SCOPE=$SCOPE "$BIN/hippo" >"$WORK/n$i.log" 2>&1 & PIDS+=($!)
done
LEADER=""; for _ in $(seq 1 150); do for i in 0 1 2; do [ "$(info ${CLI[$i]} role)" = "leader" ] && LEADER=$i; done; [ -n "$LEADER" ] && break; sleep 0.2; done
[ -z "$LEADER" ] && { echo "no leader elected; see $WORK/*.log"; exit 1; }
sleep 1
F=(); for i in 0 1 2; do [ "$i" != "$LEADER" ] && F+=(127.0.0.1:${CLI[$i]}); done
L=127.0.0.1:${CLI[$LEADER]}
echo "leader=$L followers=${F[*]} read-scope=$SCOPE"
run() { # label read-addrs write-ratio
  "$BIN/hippobench" -write-addr "$L" -read-addrs "$2" -conns "$CONNS" -duration "$DUR" -warmup 2s \
     -write-ratio "$3" -hashes 100 -fields 8 -theta 0.99 -label "$1" -json >> "$RES"
}
for wr in 0.0 0.1; do
  run "leader-only/wr=$wr"      "$L"                      $wr
  run "followers-only/wr=$wr"   "${F[0]},${F[1]}"         $wr
  run "all-three/wr=$wr"        "$L,${F[0]},${F[1]}"      $wr
done
python3 - "$RES" <<'PY'
import sys,json
print("\n%-26s %12s %12s %10s %10s %14s"%("config","reads/s","writes/s","read p50us","read p99us","waited/reads"))
for l in open(sys.argv[1]):
    r=json.loads(l); d=r["server_delta"]
    fr=d.get("follower_reads",0); w=d.get("follower_reads_waited",0)
    print("%-26s %12.0f %12.0f %10.0f %10.0f %14s"%(r["label"],r["reads_per_sec"],r["writes_per_sec"],r["reads"]["p50_us"],r["reads"]["p99_us"],("%d/%d"%(w,fr)) if fr else "-"))
PY
