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

// hippobench is a closed-loop RESP load generator for Hippocampus and Redis.
//
// It models hash-structured data with skewed popularity: H hashes of F fields,
// with (hash,field) pairs drawn from a YCSB-style Zipfian distribution. Writes
// (HSET) go to one address (the leader); reads (HGET/HGETALL) go to one or
// more read addresses (leader and/or followers). It reports per-operation
// latency percentiles and the change in each server's INFO counters, so the
// effect of coalescing and group commit can be read directly.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/thebeginner86/hippocampus/internal/benchutil"
	"github.com/thebeginner86/hippocampus/resp"
)

type conn struct {
	c  net.Conn
	rd *resp.Resp
	bw *bufio.Writer
}

func dial(addr string) (*conn, error) {
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		return nil, err
	}
	if tc, ok := c.(*net.TCPConn); ok {
		tc.SetNoDelay(true)
	}
	return &conn{c: c, rd: resp.NewResp(c), bw: bufio.NewWriterSize(c, 16*1024)}, nil
}

func (c *conn) send(args ...string) {
	arr := make([]resp.Value, len(args))
	for i, a := range args {
		arr[i] = resp.Value{Type: "bulk", Bulk: a}
	}
	c.bw.Write((&resp.Value{Type: "array", Array: arr}).Marshal())
}

func (c *conn) flush() error { return c.bw.Flush() }

func (c *conn) do(args ...string) (*resp.Value, error) {
	c.send(args...)
	if err := c.flush(); err != nil {
		return nil, err
	}
	v, err := c.rd.Read()
	if err != nil {
		return nil, err
	}
	if v.Type == "error" {
		return v, fmt.Errorf("%s", v.String)
	}
	return v, nil
}

func info(addr string) map[string]float64 {
	c, err := dial(addr)
	if err != nil {
		return nil
	}
	defer c.c.Close()
	v, err := c.do("INFO")
	if err != nil || v.Type != "bulk" {
		return nil
	}
	out := map[string]float64{}
	for _, ln := range strings.Split(v.Bulk, "\n") {
		ln = strings.TrimSpace(ln)
		if i := strings.IndexByte(ln, ':'); i > 0 {
			if f, err := strconv.ParseFloat(ln[i+1:], 64); err == nil {
				out[ln[:i]] = f
			}
		}
	}
	return out
}

type lat []int64

func (l lat) pct(p float64) float64 {
	if len(l) == 0 {
		return 0
	}
	i := int(p/100*float64(len(l)) + 0.5)
	if i >= len(l) {
		i = len(l) - 1
	}
	return float64(l[i]) / 1000 // microseconds
}

type opStats struct {
	Count  int     `json:"count"`
	Errors int64   `json:"errors"`
	P50us  float64 `json:"p50_us"`
	P90us  float64 `json:"p90_us"`
	P99us  float64 `json:"p99_us"`
	P999us float64 `json:"p999_us"`
	MeanUs float64 `json:"mean_us"`
}

func summarize(l lat, errs int64) opStats {
	sort.Slice(l, func(i, j int) bool { return l[i] < l[j] })
	var sum int64
	for _, v := range l {
		sum += v
	}
	s := opStats{Count: len(l), Errors: errs, P50us: l.pct(50), P90us: l.pct(90), P99us: l.pct(99), P999us: l.pct(99.9)}
	if len(l) > 0 {
		s.MeanUs = float64(sum) / float64(len(l)) / 1000
	}
	return s
}

type result struct {
	Label        string             `json:"label"`
	Config       map[string]any     `json:"config"`
	Seconds      float64            `json:"seconds"`
	OpsPerSec    float64            `json:"ops_per_sec"`
	WritesPerSec float64            `json:"writes_per_sec"`
	ReadsPerSec  float64            `json:"reads_per_sec"`
	Writes       opStats            `json:"writes"`
	Reads        opStats            `json:"reads"`
	ServerDelta  map[string]float64 `json:"server_delta"`
}

func main() {
	var (
		writeAddr = flag.String("write-addr", "127.0.0.1:6379", "address that receives writes (the leader)")
		readAddrs = flag.String("read-addrs", "", "comma-separated read targets (default: write-addr)")
		conns     = flag.Int("conns", 32, "concurrent client connections")
		duration  = flag.Duration("duration", 10*time.Second, "measured duration")
		warmup    = flag.Duration("warmup", 2*time.Second, "warmup before measuring")
		hashes    = flag.Int("hashes", 100, "number of hashes")
		fields    = flag.Int("fields", 8, "fields per hash")
		theta     = flag.Float64("theta", 0.99, "zipfian skew in [0,1); 0 = uniform")
		layout    = flag.String("layout", "cluster", "cluster: hot items share a hash; spread: hot items span hashes")
		wratio    = flag.Float64("write-ratio", 0.5, "fraction of operations that are writes")
		vsize     = flag.Int("value-size", 100, "value size in bytes")
		readOp    = flag.String("read-op", "hget", "hget | hgetall")
		label     = flag.String("label", "", "label stored in the result")
		asJSON    = flag.Bool("json", false, "print one JSON line instead of text")
		seed      = flag.Int64("seed", 1, "base random seed")
		noPipe    = flag.Bool("no-pipeline-preload", false, "preload one request at a time (for servers that cannot handle pipelining)")
	)
	flag.Parse()

	reads := []string{*writeAddr}
	if *readAddrs != "" {
		reads = strings.Split(*readAddrs, ",")
	}
	statAddrs := map[string]bool{*writeAddr: true}
	for _, a := range reads {
		statAddrs[a] = true
	}
	n := *hashes * *fields
	zg := benchutil.NewZipf(n, *theta)
	pick := func(r *rand.Rand) (string, string) {
		i := zg.Next(r)
		if *layout == "spread" {
			return "h" + strconv.Itoa(i%*hashes), "f" + strconv.Itoa(i / *hashes)
		}
		return "h" + strconv.Itoa(i / *fields), "f" + strconv.Itoa(i%*fields)
	}
	value := strings.Repeat("x", *vsize)

	// Preload so reads find data: pipelined for speed.
	{
		c, err := dial(*writeAddr)
		if err != nil {
			fmt.Fprintln(os.Stderr, "cannot reach", *writeAddr, err)
			os.Exit(1)
		}
		chunk := 200
		if *noPipe {
			chunk = 1
		}
		for i := 0; i < n; i += chunk {
			end := i + chunk
			if end > n {
				end = n
			}
			for j := i; j < end; j++ {
				c.send("HSET", "h"+strconv.Itoa(j / *fields), "f"+strconv.Itoa(j%*fields), value)
			}
			if err := c.flush(); err != nil {
				fmt.Fprintln(os.Stderr, "preload:", err)
				os.Exit(1)
			}
			for j := i; j < end; j++ {
				if v, err := c.rd.Read(); err != nil || v.Type == "error" {
					fmt.Fprintln(os.Stderr, "preload failed:", v, err)
					os.Exit(1)
				}
			}
		}
		c.c.Close()
	}

	before := map[string]map[string]float64{}
	for a := range statAddrs {
		before[a] = info(a)
	}

	var measuring atomic.Bool
	var stop atomic.Bool
	var werr, rerr atomic.Int64
	wl := make([]lat, *conns)
	rl := make([]lat, *conns)
	var wg sync.WaitGroup
	for w := 0; w < *conns; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			r := rand.New(rand.NewSource(*seed*1000 + int64(w)))
			wc, err := dial(*writeAddr)
			if err != nil {
				return
			}
			defer wc.c.Close()
			rc := wc
			if ra := reads[w%len(reads)]; ra != *writeAddr {
				if rc, err = dial(ra); err != nil {
					return
				}
				defer rc.c.Close()
			}
			for !stop.Load() {
				h, f := pick(r)
				isWrite := r.Float64() < *wratio
				c := rc
				var args []string
				switch {
				case isWrite:
					c, args = wc, []string{"HSET", h, f, value}
				case *readOp == "hgetall":
					args = []string{"HGETALL", h}
				default:
					args = []string{"HGET", h, f}
				}
				t0 := time.Now()
				_, err := c.do(args...)
				d := time.Since(t0).Nanoseconds()
				if !measuring.Load() {
					continue
				}
				switch {
				case err != nil && isWrite:
					werr.Add(1)
				case err != nil:
					rerr.Add(1)
				case isWrite:
					wl[w] = append(wl[w], d)
				default:
					rl[w] = append(rl[w], d)
				}
			}
		}(w)
	}
	time.Sleep(*warmup)
	measuring.Store(true)
	t0 := time.Now()
	time.Sleep(*duration)
	measuring.Store(false)
	secs := time.Since(t0).Seconds()
	stop.Store(true)
	wg.Wait()

	var allW, allR lat
	for i := range wl {
		allW = append(allW, wl[i]...)
		allR = append(allR, rl[i]...)
	}
	res := result{
		Label: *label, Seconds: secs,
		Config: map[string]any{
			"conns": *conns, "hashes": *hashes, "fields": *fields, "theta": *theta, "layout": *layout,
			"write_ratio": *wratio, "value_size": *vsize, "read_op": *readOp,
			"write_addr": *writeAddr, "read_addrs": reads, "duration_s": duration.Seconds(),
		},
		Writes: summarize(allW, werr.Load()), Reads: summarize(allR, rerr.Load()),
		ServerDelta: map[string]float64{},
	}
	res.WritesPerSec = float64(res.Writes.Count) / secs
	res.ReadsPerSec = float64(res.Reads.Count) / secs
	res.OpsPerSec = res.WritesPerSec + res.ReadsPerSec
	for a := range statAddrs {
		after := info(a)
		for k, v := range after {
			if b, ok := before[a][k]; ok && v != b {
				res.ServerDelta[k] += v - b
			}
		}
	}
	if *asJSON {
		json.NewEncoder(os.Stdout).Encode(res)
		return
	}
	fmt.Printf("== %s ==\n", res.Label)
	fmt.Printf("throughput: %.0f ops/s  (writes %.0f/s, reads %.0f/s) over %.1fs, %d conns\n", res.OpsPerSec, res.WritesPerSec, res.ReadsPerSec, secs, *conns)
	fmt.Printf("writes: n=%d err=%d  p50=%.0fus p90=%.0fus p99=%.0fus p99.9=%.0fus\n", res.Writes.Count, res.Writes.Errors, res.Writes.P50us, res.Writes.P90us, res.Writes.P99us, res.Writes.P999us)
	fmt.Printf("reads : n=%d err=%d  p50=%.0fus p90=%.0fus p99=%.0fus p99.9=%.0fus\n", res.Reads.Count, res.Reads.Errors, res.Reads.P50us, res.Reads.P90us, res.Reads.P99us, res.Reads.P999us)
	keys := make([]string, 0, len(res.ServerDelta))
	for k := range res.ServerDelta {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		switch k {
		case "ops_submitted", "ops_logged", "ops_coalesced", "batches", "payload_bytes", "wal_fsyncs", "wal_bytes", "wal_entries",
			"follower_reads", "follower_reads_waited", "total_commands_processed":
			fmt.Printf("  server %-24s %.0f\n", k, res.ServerDelta[k])
		}
	}
}
