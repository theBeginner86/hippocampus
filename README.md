# Hippocampus

A small in-memory key/hash store written in Go. It speaks RESP (Redis clients
work for the supported commands), persists through a write-ahead log, and can run
as a Raft-replicated group.

See [CHANGES.md](CHANGES.md) for the design, the bugs fixed, and known limitations.

## Run

```
go build -o hippocampus ./cmd
HIPPOCAMPUS_PORT=6379 HIPPOCAMPUS_DATA_DIR=./data ./hippocampus          # single node
```

Commands: `PING SET GET DEL HSET HGET HGETALL HDEL GETALL INFO`.

## Configuration (environment variables)

| Variable | Default | Meaning |
|---|---|---|
| `HIPPOCAMPUS_MODE` | `single` | `single` or `cluster` |
| `HIPPOCAMPUS_PORT` / `HIPPOCAMPUS_NODE_ID` / `HIPPOCAMPUS_DATA_DIR` | `6379` / `node-1` / `/data` | |
| `STORAGE_AOF_FSYNC` | `everysec` | `always` (ack after fsync) · `everysec` · `no` |
| `HIPPOCAMPUS_ENCRYPTION_KEY` | – | Required in cluster mode (all nodes equal). Single node: generated into the data dir. |
| `CLUSTER_PEERS` | – | `id:host:rpcPort:dataPort,...` (may include this node) |
| `RAFT_RPC_PORT`, `RAFT_MIN_ELECTION_TIMEOUT`, `RAFT_MAX_ELECTION_TIMEOUT`, `RAFT_HEARTBEAT_INTERVAL` | `7000`, `150`, `300`, `50` (ms) | need `2*heartbeat <= min <= max` |
| `HIPPO_COALESCE` | `true` | drop writes superseded within a batch |
| `HIPPO_FOLLOWER_READS` / `HIPPO_READ_SCOPE` | `false` / `field` | linearizable follower reads; `global`\|`key`\|`field` |
| `HIPPO_MAX_INFLIGHT` / `HIPPO_MAX_BATCH` / `HIPPO_BATCH_LINGER_US` | `2` / `512` / `0` | batching and pipeline depth |

A write sent to a follower returns `-NOTLEADER <id> <host:port>`.

## Test and benchmark

```
go vet ./... && go test -race ./...
benchmark/exp_baseline.sh          # needs redis-server for the Redis rows
```
