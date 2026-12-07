//  Copyright 2024 Pranav Singh
//
//  Licensed under the Apache License, Version 2.0 (the "License");
//  you may not use this file except in compliance with the License.
//  You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
//  Unless required by applicable law or agreed to in writing, software
//  distributed under the License is distributed on an "AS IS" BASIS,
//  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//  See the License for the specific language governing permissions and
//  limitations under the License.

// hippolab runs an in-process 3-node cluster over a simulated network with a
// configurable one-way latency and measures follower reads. It isolates the
// replication and read-index logic from TCP and process effects, so the effect
// of the read-scope mode can be studied under a controlled network delay.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/thebeginner86/hippocampus/internal/benchutil"
	"github.com/thebeginner86/hippocampus/internal/consensus/raft"
	"github.com/thebeginner86/hippocampus/internal/engine"
	"github.com/thebeginner86/hippocampus/internal/node"
	"github.com/thebeginner86/hippocampus/internal/security"
	"github.com/thebeginner86/hippocampus/internal/wal"
)

type pct struct {
	N      int     `json:"n"`
	P50us  float64 `json:"p50_us"`
	P99us  float64 `json:"p99_us"`
	MeanUs float64 `json:"mean_us"`
}

func summarize(l []int64) pct {
	if len(l) == 0 {
		return pct{}
	}
	sort.Slice(l, func(i, j int) bool { return l[i] < l[j] })
	var sum int64
	for _, v := range l {
		sum += v
	}
	at := func(p float64) float64 {
		i := int(p/100*float64(len(l)) + 0.5)
		if i >= len(l) {
			i = len(l) - 1
		}
		return float64(l[i]) / 1000
	}
	return pct{N: len(l), P50us: at(50), P99us: at(99), MeanUs: float64(sum) / float64(len(l)) / 1000}
}

func main() {
	var (
		mode     = flag.String("mode", "field", "leader | global | key | field")
		latency  = flag.Duration("latency", 500*time.Microsecond, "one-way network latency")
		duration = flag.Duration("duration", 5*time.Second, "measured duration")
		writers  = flag.Int("writers", 8, "closed-loop writer goroutines (HSET on the leader)")
		readers  = flag.Int("readers", 8, "closed-loop reader goroutines")
		hashes   = flag.Int("hashes", 100, "hashes")
		fields   = flag.Int("fields", 8, "fields per hash")
		theta    = flag.Float64("theta", 0.99, "zipfian skew of writes")
		readDist = flag.String("read-dist", "same", "same: reads follow the write distribution | uniform: reads spread evenly")
		label    = flag.String("label", "", "label")
		seed     = flag.Int64("seed", 1, "seed")
	)
	flag.Parse()

	scope := engine.ScopeField
	followerReads := true
	switch *mode {
	case "leader":
		followerReads = false
	case "global":
		scope = engine.ScopeGlobal
	case "key":
		scope = engine.ScopeKey
	case "field":
	default:
		fmt.Fprintln(os.Stderr, "bad mode")
		os.Exit(2)
	}
	sec, _ := security.New([]byte("lab-key"))
	nw := raft.NewMemNetwork()
	nw.SetLatency(*latency)
	ids := []string{"n1", "n2", "n3"}
	nodes := map[string]*node.Node{}
	tmp, _ := os.MkdirTemp("", "hippolab")
	defer os.RemoveAll(tmp)
	for _, id := range ids {
		var peers []string
		for _, p := range ids {
			if p != id {
				peers = append(peers, p)
			}
		}
		nd, err := node.Start(node.Options{
			ID: id, Peers: peers, DataDir: fmt.Sprintf("%s/%s", tmp, id), Fsync: wal.No,
			Trans:       nw.Transport(id),
			ElectionMin: 400 * time.Millisecond, ElectionMax: 800 * time.Millisecond, Heartbeat: 50 * time.Millisecond,
			Engine: engine.Config{Security: sec, Coalesce: true, FollowerReads: followerReads, ReadScope: scope},
		})
		if err != nil {
			panic(err)
		}
		nw.Register(id, nd.Raft)
		nodes[id] = nd
	}
	defer func() {
		for _, nd := range nodes {
			nd.Stop()
		}
	}()
	var leader *node.Node
	for deadline := time.Now().Add(10 * time.Second); leader == nil && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		for _, nd := range nodes {
			if nd.Raft.LeaderReady() {
				leader = nd
			}
		}
	}
	if leader == nil {
		fmt.Fprintln(os.Stderr, "no leader")
		os.Exit(1)
	}
	var followers []*node.Node
	for _, nd := range nodes {
		if nd != leader {
			followers = append(followers, nd)
		}
	}
	readTargets := followers
	if *mode == "leader" {
		readTargets = []*node.Node{leader}
	}

	ctx := context.Background()
	n := *hashes * *fields
	val := "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"
	for i := 0; i < n; i++ {
		leader.Engine.Write(ctx, engine.Op{Kind: engine.KHSet, Key: "h" + strconv.Itoa(i / *fields), Field: "f" + strconv.Itoa(i%*fields), Value: val})
	}
	for _, f := range followers { // let followers catch up before measuring
		for f.Raft.LastApplied() < leader.Raft.LastApplied() {
			time.Sleep(time.Millisecond)
		}
	}

	zg := benchutil.NewZipf(n, *theta)
	var stop, measuring atomic.Bool
	var wg sync.WaitGroup
	var wcount atomic.Int64
	rl := make([][]int64, *readers)
	var rerr atomic.Int64
	for w := 0; w < *writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			r := rand.New(rand.NewSource(*seed*100 + int64(w)))
			for !stop.Load() {
				i := zg.Next(r)
				err := leader.Engine.Write(ctx, engine.Op{Kind: engine.KHSet, Key: "h" + strconv.Itoa(i / *fields), Field: "f" + strconv.Itoa(i%*fields), Value: val})
				if err == nil && measuring.Load() {
					wcount.Add(1)
				}
			}
		}(w)
	}
	for rd := 0; rd < *readers; rd++ {
		wg.Add(1)
		go func(rd int) {
			defer wg.Done()
			r := rand.New(rand.NewSource(*seed*100 + 50 + int64(rd)))
			tgt := readTargets[rd%len(readTargets)]
			for !stop.Load() {
				var i int
				if *readDist == "uniform" {
					i = r.Intn(n)
				} else {
					i = zg.Next(r)
				}
				t0 := time.Now()
				_, err := tgt.Engine.Read(ctx, engine.Op{Kind: engine.KHGet, Key: "h" + strconv.Itoa(i / *fields), Field: "f" + strconv.Itoa(i%*fields)})
				d := time.Since(t0).Nanoseconds()
				if !measuring.Load() {
					continue
				}
				if err != nil {
					rerr.Add(1)
				} else {
					rl[rd] = append(rl[rd], d)
				}
			}
		}(rd)
	}
	time.Sleep(time.Second) // warmup
	var before []engine.Stats
	for _, f := range readTargets {
		before = append(before, f.Engine.Stats())
	}
	measuring.Store(true)
	t0 := time.Now()
	time.Sleep(*duration)
	measuring.Store(false)
	secs := time.Since(t0).Seconds()
	var after []engine.Stats
	for _, f := range readTargets {
		after = append(after, f.Engine.Stats())
	}
	stop.Store(true)
	wg.Wait()

	var all []int64
	for _, l := range rl {
		all = append(all, l...)
	}
	var reads, waited, waitNs, rpcNs int64
	for i := range after {
		reads += after[i].FollowerReads - before[i].FollowerReads
		waited += after[i].FollowerWaited - before[i].FollowerWaited
		waitNs += after[i].FollowerWaitNs - before[i].FollowerWaitNs
		rpcNs += after[i].FollowerRPCNs - before[i].FollowerRPCNs
	}
	out := map[string]any{
		"label": *label, "mode": *mode, "latency_us": latency.Microseconds(), "read_dist": *readDist,
		"theta": *theta, "writers": *writers, "readers": *readers,
		"writes_per_sec": float64(wcount.Load()) / secs, "reads_per_sec": float64(len(all)) / secs,
		"read_errors": rerr.Load(), "reads": summarize(all),
		"follower_reads": reads, "follower_waited": waited,
	}
	if reads > 0 {
		out["waited_fraction"] = float64(waited) / float64(reads)
		out["mean_wait_us"] = float64(waitNs) / float64(max64(waited, 1)) / 1000
		out["mean_readindex_rpc_us"] = float64(rpcNs) / float64(reads) / 1000
	}
	json.NewEncoder(os.Stdout).Encode(out)
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
