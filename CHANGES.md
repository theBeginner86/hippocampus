# Changes in this working tree

Nothing here is committed. This document describes the difference between
`master` (commit `1671f7e`) and this working tree, why each change was made, how
it was verified, and what is still missing.

## 1. Bugs fixed

| # | Area | Problem in `master` | Fix |
|---|------|---------------------|-----|
| 1 | Write path | The map was updated and the AOF appended under **two different locks**, so concurrent writes to one key could be ordered differently in memory and on disk. After a restart, replay produced a different value than the live server had served. | Order is defined once, by the log. Everything is applied in log order. Regression test `TestReplayMatchesLiveStateUnderConcurrency`. |
| 2 | AOF | Only a once-per-second `fsync` existed, and it ran **while holding the write lock**, stalling every writer. `STORAGE_AOF_FSYNC` was parsed but never used. | `always` / `everysec` / `no` are real. `fsync` runs outside the lock and is shared by every entry appended since the previous one (group commit). |
| 3 | HGETALL | Released the read lock, then iterated the live map: a data race that can crash with `concurrent map iteration and map write`. | Copy under the lock. |
| 4 | GETALL | Returned raw ciphertext. | Decrypts. |
| 5 | Crypto | AES-CFB with a **fixed IV**, a hard-coded key in source, no authentication; the paper called it "base64". | AES-256-GCM, fresh random nonce per value, ciphertext bound to its (namespace, key, field). Key from `HIPPOCAMPUS_ENCRYPTION_KEY` or a generated `0600` key file (single node). Required in cluster mode. |
| 6 | RESP reader | Bulk payloads read with a bare `Read` (short reads corrupt large or fragmented values); an unknown type byte desynchronised the stream silently. | `io.ReadFull`, strict CRLF checks, size limits, protocol errors close the connection. |
| 7 | Server | A **new buffered reader per request** discarded pipelined bytes. | One reader/writer per connection; replies are flushed only when no pipelined request is waiting. |
| 8 | Errors | Error values built with `Bulk:` marshalled as an empty `-`. | `String` with `Bulk` fallback. |
| 9 | Raft | Election never sent `RequestVote` (`voteGranted := false`); heartbeats were empty with `PrevLogIndex: 0`; client writes were never replicated; no commit or apply; follower overwrote entry terms/indexes and never truncated conflicts; term/vote not persisted. | Complete rewrite (see §2). |
| 10 | Config | The Helm chart lists **every** replica (including the node itself) in `CLUSTER_PEERS`; the code added 1 for itself, so 3 replicas computed a cluster of 4. Peer RPC address hard-coded `:7000`. | `Config.OtherPeers()` filters self; ports come from the peer list. |
| 11 | Config | No validation of fsync policy / timings. | Validated at load. |

Found *by the benchmark counters*, not by reading code: my first WAL version never
fsynced under `everysec` (the `dirty` flag was only set for `always`). Fixed, with a
regression test that fails without the fix.

## 2. New architecture

```
client ── RESP ──▶ internal/server ──▶ internal/engine ──Propose──▶ internal/consensus/raft ──▶ internal/wal
                                           ▲   (batching,              │  (election, replication,    (CRC-framed log,
                                           │    coalescing,            │   commit, lease)             group-commit fsync)
                                           └──── Apply (in log order) ◀┘
```

* `internal/wal` – durable ordered log; torn-tail and corruption recovery.
* `internal/consensus/raft` – Raft: election, replication with conflict hints,
  commit by majority in the current term, leader no-op, persistent term/vote,
  leader stickiness + time-based leases. Transports: `net/rpc` over TCP, and an
  in-process `MemNetwork` with partitions and latency for tests.
* `internal/engine` – state machine, write path, read paths (below).
* `internal/node` – wires WAL + Raft + engine.
* `internal/server` – RESP front end. Single node = a Raft group of one, so there
  is one code path.
* `cmd/hippobench` – RESP load generator (works against Redis too).
  `cmd/hippolab` – in-process 3-node lab with injectable network latency.

New commands: `DEL`, `HDEL`, `INFO` (counters). `DEL`/`HDEL`/`SET`/`HSET` return `OK`
(they are blind writes; existence is not reported).

## 3. The new idea: field-level conflict scopes

Every operation touches a *scope*: `(key)` in the string namespace,
`(key, field)` for `HSET/HDEL/HGET`, `(key)` for `HGETALL`. All writes are blind
overwrites, so writes to different scopes commute and all but the last write to one
scope in a batch are redundant. Two things use this:

1. **Write coalescing** (`HIPPO_COALESCE`, default on). Writes superseded by a later
   write to the same scope in the same batch never reach the log. The scope must be
   field-level: a key-level scope would wrongly merge `HSET`s to different fields.
2. **Scope-aware linearizable follower reads** (`HIPPO_FOLLOWER_READS`,
   `HIPPO_READ_SCOPE=global|key|field`). A follower asks the leader for the highest
   committed index that touched *this read's scope* and waits only for that, instead
   of for everything the leader has committed. Correctness argument is in the
   comment on `Engine.HandleReadIndex`.

What this does **not** do: it does not reduce commit latency. A write is still
acknowledged after a Raft quorum commit. A faster fast path (as in CURP/EPaxos)
needs client participation and is future work.

## 4. Verification

* `go vet ./...` clean, `go test -race ./...` green.
* Raft: election, ordered replication, failover, uncommitted-entry discard,
  minority cannot commit, restart, vote persistence, lease overlap tests, and a
  randomised partition/heal chaos test asserting no two nodes ever apply different
  entries at one position (5 nodes, `no` and `always` fsync).
* Engine: a property test (20,000 random sequences) that coalescing never changes
  final state; a per-register linearizability checker (itself self-tested against
  stale, regressing and phantom reads) run on real 3-node clusters with writes via
  the leader and reads via leader and followers in all three read-scope modes.
* **Mutation checks**: Raft bugs (no conflict truncation, vote not persisted,
  no leader stickiness) and engine bugs (follower ignores read index, `HGETALL`
  under-bounded, key-level coalescing) are each caught by at least one test.
  Two gaps were found this way and closed (`HGETALL` bound; stickiness).
* **Known uncovered mutant**: counting the leader's own entry toward quorum before
  it is durable is not caught (needs an fsync-delay hook).
* Helm templates were edited but **not rendered** (no Helm in the build sandbox).
  Run `helm template` before deploying.

## 5. Known limitations

* **No log compaction / snapshots.** The whole log is kept in memory and replayed on
  every start.
* Static membership. No joint consensus, pre-vote, or leader transfer. Do not scale
  a Raft StatefulSet with an HPA (it changes the quorum); the chart's HPA targets
  the single-node Deployment and is off by default.
* Lease reads assume bounded clock-rate drift and no multi-hundred-ms process pauses.
* Encryption protects values **at rest** only. Keys/fields are plaintext, and there
  is no TLS for client or Raft traffic yet (the paper's "in transit" objective is
  not met).
* **Breaking change:** the on-disk format changed (`hippocampus.wal`, GCM). Old
  `database.aof` files are not read, and there is no migration tool.
* The chart's default volume is `emptyDir`; use a PVC for real durability.

## 5b. Failover durability test (`cmd/hippofailover`)

Starts real server processes, drives 8 concurrent writers that record every write the
server *acknowledged*, injects a fault, kills the primary/leader with SIGKILL, fails over,
and reads every acknowledged write back from the new primary. Scenarios: `crash`, and
`partition` (primary/leader cut off from its replicas for 3 s by a proxy that silently
drops traffic, writers keep going, then it is killed). Systems: Hippocampus (3 nodes,
fsync always), and Redis 7.0.15 (primary + 1 replica, appendfsync always) with default
asynchronous replication, with `WAIT 1` after each write, and with
`min-replicas-to-write 1` / `min-replicas-max-lag 1`. Redis is promoted by hand right after
the kill (generous to Redis: no failure-detection time). 8 trials per cell.

| System | Crash: trials with loss / lost | Partition: trials with loss / lost |
|---|---|---|
| Hippocampus | 0/8 / 0 | 0/8 / 0 |
| Redis (async) | 3/8 / 3 | 8/8 / 574,099 |
| Redis + WAIT 1 | 0/8 / 0 | 0/8 / 0 |
| Redis + min-replicas | 3/8 / 7 | 8/8 / 382,427 |

Read this carefully: Redis **with WAIT also lost nothing**, so the difference is that
Hippocampus gives this by default (and automatically elects a new leader), not that Redis
cannot be made safe. The cost on the Hippocampus side is availability: the isolated leader
acknowledged at most 7 writes during the partition, and after a crash writes were
unavailable for 0.6-2.6 s while a leader was elected. Not tested: power loss (SIGKILL keeps
OS-buffered data), Sentinel/Cluster, several replicas, asymmetric partitions.
Run `benchmark/exp_failover.sh`; raw trials are in `benchmark/results/failover.jsonl`.

## 6. Reproducing the measurements

```
go build ./... && go test -race ./...
benchmark/exp_baseline.sh [path-to-original-binary]   # vs Redis / original
benchmark/exp_mechanism.sh                             # coalescing vs skew & batch size
benchmark/exp_coalesce.sh                              # system-level (noisy on 1 core)
benchmark/exp_follower_reads.sh                        # read scope under latency
benchmark/exp_failover.sh                              # acknowledged writes across failover (needs redis-server)
```
Raw results from the build sandbox (1 vCPU, shared with the client) are in
`benchmark/results/`. **Re-run on your own multi-core machine before quoting any
absolute number**; the mechanism ratios (fraction coalesced, fraction of reads that
wait) are workload-determined and should reproduce, throughput will not.
