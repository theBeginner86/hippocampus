#!/usr/bin/env bash
# E5: do ACKNOWLEDGED writes survive a failover?  Crash and partition-then-crash scenarios,
# Hippocampus (3 nodes) vs Redis (primary + replica) in three configurations.
# Needs redis-server on PATH. Everything is local; nothing leaves 127.0.0.1.
source "$(dirname "$0")/lib.sh"; build
RESULTS="$OUT/failover.jsonl"; : > "$RESULTS"
TRIALS="${TRIALS:-8}"; PART="${PARTITION:-3s}"
FO="$BIN/hippofailover"; [ -x "$FO" ] || (cd "$ROOT" && go build -o "$FO" ./cmd/hippofailover)
common=(-hippo "$BIN/hippo" -redis "$(command -v redis-server)" -trials "$TRIALS" -out "$RESULTS" -work "$WORK/failover")
"$FO" "${common[@]}" -scenarios crash
"$FO" "${common[@]}" -scenarios partition -partition "$PART"
