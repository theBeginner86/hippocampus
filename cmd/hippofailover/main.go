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

// hippofailover tests whether ACKNOWLEDGED writes survive a failover.
//
// For each trial it starts real server processes (a 3-node Hippocampus cluster,
// or a Redis primary plus one replica), drives concurrent writers that record
// every write the server acknowledged, injects a fault, kills the primary or
// leader, fails over to a survivor, and then reads back every acknowledged
// write from the new primary. A write that was acknowledged but is missing is
// a lost acknowledged write.
//
// Scenarios:
//
//	crash      kill -9 the primary/leader while writers are running.
//	partition  cut the primary/leader off from its replicas for a while (the
//	           network silently drops traffic) while writers keep going, then
//	           kill it and fail over. This is the failure that asynchronous
//	           replication is exposed to.
//
// Systems: hippocampus, redis-minrep (min-replicas-to-write 1, max lag 1 s),
// redis (asynchronous replication, as configured by
// default), redis-wait (each write is followed by WAIT 1 and counts as
// acknowledged only if a replica confirmed it).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/thebeginner86/hippocampus/internal/benchutil"
	"github.com/thebeginner86/hippocampus/resp"
)

type config struct {
	hippoBin, redisBin string
	work               string
	writers            int
	warm, partition    time.Duration
	fsync              string
	electionMin        int
	electionMax        int
	heartbeat          int
}

// ---- tiny RESP client ---------------------------------------------------

type conn struct {
	c  net.Conn
	rd *resp.Resp
}

func dial(addr string) (*conn, error) {
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return nil, err
	}
	return &conn{c: c, rd: resp.NewResp(c)}, nil
}

func (c *conn) cmd(timeout time.Duration, args ...string) (*resp.Value, error) {
	arr := make([]resp.Value, len(args))
	for i, a := range args {
		arr[i] = resp.Value{Type: "bulk", Bulk: a}
	}
	c.c.SetDeadline(time.Now().Add(timeout))
	if _, err := c.c.Write((&resp.Value{Type: "array", Array: arr}).Marshal()); err != nil {
		return nil, err
	}
	return c.rd.Read()
}

func infoField(addr, field string) string {
	c, err := dial(addr)
	if err != nil {
		return ""
	}
	defer c.c.Close()
	v, err := c.cmd(2*time.Second, "INFO")
	if err != nil || v.Type != "bulk" {
		return ""
	}
	for _, ln := range strings.Split(v.Bulk, "\n") {
		ln = strings.TrimSpace(ln)
		if strings.HasPrefix(ln, field+":") {
			return strings.TrimPrefix(ln, field+":")
		}
	}
	return ""
}

func freePort() int {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func addr(p int) string { return "127.0.0.1:" + strconv.Itoa(p) }

func spawn(bin string, env []string, logPath string, args ...string) (*exec.Cmd, error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), env...)
	f, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = f, f
	return cmd, cmd.Start()
}

func waitUntil(d time.Duration, f func() bool) bool {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if f() {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

// ---- systems --------------------------------------------------------------

type system interface {
	Start() error
	WriteAddr() string
	Partition()
	KillPrimary()
	Failover() (readAddr string, err error)
	Stop()
}

// Hippocampus: 3 nodes; every directed node-to-node Raft link goes through a
// fault-injecting proxy, so any node can be partitioned from the others.
type hippoSys struct {
	cfg     config
	dir     string
	cmds    [3]*exec.Cmd
	cli     [3]int
	rpc     [3]int
	proxies map[[2]int]*benchutil.Proxy
	leader  int
}

func (h *hippoSys) Start() error {
	h.proxies = map[[2]int]*benchutil.Proxy{}
	for i := 0; i < 3; i++ {
		h.cli[i], h.rpc[i] = freePort(), freePort()
	}
	for i := 0; i < 3; i++ {
		for j := 0; j < 3; j++ {
			if i == j {
				continue
			}
			p, err := benchutil.NewProxy(addr(h.rpc[j]))
			if err != nil {
				return err
			}
			h.proxies[[2]int{i, j}] = p
		}
	}
	for i := 0; i < 3; i++ {
		var peers []string
		for j := 0; j < 3; j++ {
			rp := h.rpc[j]
			if j != i {
				rp = h.proxies[[2]int{i, j}].Port()
			}
			peers = append(peers, fmt.Sprintf("n%d:127.0.0.1:%d:%d", j+1, rp, h.cli[j]))
		}
		dir := filepath.Join(h.dir, fmt.Sprintf("n%d", i+1))
		env := []string{
			"HIPPOCAMPUS_MODE=cluster", fmt.Sprintf("HIPPOCAMPUS_NODE_ID=n%d", i+1),
			fmt.Sprintf("HIPPOCAMPUS_PORT=%d", h.cli[i]), "HIPPOCAMPUS_DATA_DIR=" + dir,
			fmt.Sprintf("RAFT_RPC_PORT=%d", h.rpc[i]), "CLUSTER_PEERS=" + strings.Join(peers, ","),
			"HIPPOCAMPUS_ENCRYPTION_KEY=failover-test-key", "STORAGE_AOF_FSYNC=" + h.cfg.fsync,
			fmt.Sprintf("RAFT_MIN_ELECTION_TIMEOUT=%d", h.cfg.electionMin),
			fmt.Sprintf("RAFT_MAX_ELECTION_TIMEOUT=%d", h.cfg.electionMax),
			fmt.Sprintf("RAFT_HEARTBEAT_INTERVAL=%d", h.cfg.heartbeat),
		}
		cmd, err := spawn(h.cfg.hippoBin, env, filepath.Join(h.dir, fmt.Sprintf("n%d.log", i+1)))
		if err != nil {
			return err
		}
		h.cmds[i] = cmd
	}
	ok := waitUntil(30*time.Second, func() bool {
		for i := 0; i < 3; i++ {
			if infoField(addr(h.cli[i]), "role") != "leader" {
				continue
			}
			c, err := dial(addr(h.cli[i]))
			if err != nil {
				continue
			}
			v, err := c.cmd(2*time.Second, "SET", "probe", "ok")
			c.c.Close()
			if err == nil && v.Type == "string" {
				h.leader = i
				return true
			}
		}
		return false
	})
	if !ok {
		return fmt.Errorf("no ready leader")
	}
	return nil
}

func (h *hippoSys) WriteAddr() string { return addr(h.cli[h.leader]) }

func (h *hippoSys) Partition() {
	for k, p := range h.proxies {
		if k[0] == h.leader || k[1] == h.leader {
			p.SetDrop(true)
		}
	}
}

func (h *hippoSys) KillPrimary() { h.cmds[h.leader].Process.Kill() }

func (h *hippoSys) Failover() (string, error) {
	var got string
	ok := waitUntil(40*time.Second, func() bool {
		for i := 0; i < 3; i++ {
			if i == h.leader || infoField(addr(h.cli[i]), "role") != "leader" {
				continue
			}
			c, err := dial(addr(h.cli[i]))
			if err != nil {
				continue
			}
			v, err := c.cmd(2*time.Second, "GET", "probe")
			c.c.Close()
			if err == nil && v.Type != "error" {
				got = addr(h.cli[i])
				return true
			}
		}
		return false
	})
	if !ok {
		return "", fmt.Errorf("no new leader within 40s")
	}
	return got, nil
}

func (h *hippoSys) Stop() {
	for _, c := range h.cmds {
		if c != nil {
			c.Process.Kill()
			c.Wait()
		}
	}
	for _, p := range h.proxies {
		p.Close()
	}
}

// Redis: a primary and one replica; the replication link goes through a proxy.
type redisSys struct {
	minRep  bool // min-replicas-to-write 1, min-replicas-max-lag 1
	cfg     config
	dir     string
	primary *exec.Cmd
	replica *exec.Cmd
	pPort   int
	rPort   int
	proxy   *benchutil.Proxy
}

func (r *redisSys) Start() error {
	r.pPort, r.rPort = freePort(), freePort()
	pd, rd := filepath.Join(r.dir, "primary"), filepath.Join(r.dir, "replica")
	os.MkdirAll(pd, 0o755)
	os.MkdirAll(rd, 0o755)
	var err error
	pargs := []string{"--port", strconv.Itoa(r.pPort), "--bind", "127.0.0.1", "--dir", pd, "--appendonly", "yes",
		"--appendfsync", r.cfg.fsync, "--save", "", "--repl-diskless-sync-delay", "0"}
	if r.minRep {
		// The other documented mitigation: refuse writes when no replica has
		// acknowledged within the last second (the smallest allowed lag).
		pargs = append(pargs, "--min-replicas-to-write", "1", "--min-replicas-max-lag", "1")
	}
	r.primary, err = spawn(r.cfg.redisBin, nil, filepath.Join(r.dir, "primary.log"), pargs...)
	if err != nil {
		return err
	}
	if !waitUntil(10*time.Second, func() bool { return infoField(addr(r.pPort), "redis_version") != "" }) {
		return fmt.Errorf("primary did not start")
	}
	if r.proxy, err = benchutil.NewProxy(addr(r.pPort)); err != nil {
		return err
	}
	r.replica, err = spawn(r.cfg.redisBin, nil, filepath.Join(r.dir, "replica.log"),
		"--port", strconv.Itoa(r.rPort), "--bind", "127.0.0.1", "--dir", rd, "--appendonly", "no", "--save", "",
		"--replicaof", "127.0.0.1", strconv.Itoa(r.proxy.Port()))
	if err != nil {
		return err
	}
	if !waitUntil(20*time.Second, func() bool {
		return infoField(addr(r.rPort), "master_link_status") == "up" && infoField(addr(r.rPort), "master_sync_in_progress") == "0"
	}) {
		return fmt.Errorf("replica did not sync")
	}
	return nil
}

func (r *redisSys) WriteAddr() string { return addr(r.pPort) }
func (r *redisSys) Partition()        { r.proxy.SetDrop(true) }
func (r *redisSys) KillPrimary()      { r.primary.Process.Kill() }

func (r *redisSys) Failover() (string, error) {
	c, err := dial(addr(r.rPort))
	if err != nil {
		return "", err
	}
	defer c.c.Close()
	// Promote immediately: generous to Redis, since Sentinel would need seconds
	// to notice the failure.
	if v, err := c.cmd(3*time.Second, "REPLICAOF", "NO", "ONE"); err != nil || v.Type == "error" {
		return "", fmt.Errorf("promote: %v %v", v, err)
	}
	return addr(r.rPort), nil
}

func (r *redisSys) Stop() {
	for _, c := range []*exec.Cmd{r.primary, r.replica} {
		if c != nil {
			c.Process.Kill()
			c.Wait()
		}
	}
	if r.proxy != nil {
		r.proxy.Close()
	}
}

// ---- writers --------------------------------------------------------------

type ack struct {
	id int64
	t  time.Duration
}

type writers struct {
	mu      sync.Mutex
	acked   []ack
	failed  []time.Duration
	wg      sync.WaitGroup
	stop    atomic.Bool
	ctr     atomic.Int64
	start   time.Time
	connsMu sync.Mutex
	conns   []net.Conn
}

func (w *writers) run(address string, n int, wait bool) {
	w.start = time.Now()
	for i := 0; i < n; i++ {
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			var c *conn
			var localAck []ack
			var localFail []time.Duration
			defer func() {
				w.mu.Lock()
				w.acked = append(w.acked, localAck...)
				w.failed = append(w.failed, localFail...)
				w.mu.Unlock()
			}()
			for !w.stop.Load() {
				if c == nil {
					var err error
					if c, err = dial(address); err != nil {
						return
					}
					w.connsMu.Lock()
					w.conns = append(w.conns, c.c)
					w.connsMu.Unlock()
				}
				id := w.ctr.Add(1)
				s := strconv.FormatInt(id, 10)
				v, err := c.cmd(1500*time.Millisecond, "SET", "fo:"+s, s)
				good := err == nil && v.Type == "string"
				if good && wait {
					v, err = c.cmd(1500*time.Millisecond, "WAIT", "1", "200")
					good = err == nil && v.Type == "integer" && v.Number >= 1
				}
				now := time.Since(w.start)
				if good {
					localAck = append(localAck, ack{id, now})
					continue
				}
				localFail = append(localFail, now)
				if err != nil { // connection state unknown: start over
					c.c.Close()
					c = nil
				}
				time.Sleep(2 * time.Millisecond)
			}
		}()
	}
}

func (w *writers) halt() {
	w.stop.Store(true)
	w.connsMu.Lock()
	for _, c := range w.conns {
		c.Close()
	}
	w.connsMu.Unlock()
	w.wg.Wait()
}

// ---- verification ---------------------------------------------------------

func verify(address string, ids []int64) (missing, mismatch int, err error) {
	c, err := dial(address)
	if err != nil {
		return 0, 0, err
	}
	defer c.c.Close()
	const chunk = 500
	for i := 0; i < len(ids); i += chunk {
		end := i + chunk
		if end > len(ids) {
			end = len(ids)
		}
		var buf []byte
		for _, id := range ids[i:end] {
			s := strconv.FormatInt(id, 10)
			buf = append(buf, (&resp.Value{Type: "array", Array: []resp.Value{{Type: "bulk", Bulk: "GET"}, {Type: "bulk", Bulk: "fo:" + s}}}).Marshal()...)
		}
		c.c.SetDeadline(time.Now().Add(20 * time.Second))
		if _, err := c.c.Write(buf); err != nil {
			return 0, 0, err
		}
		for _, id := range ids[i:end] {
			v, err := c.rd.Read()
			if err != nil {
				return 0, 0, err
			}
			switch {
			case v.Type == "error":
				return 0, 0, fmt.Errorf("verification read failed: %s", v.String)
			case v.Type == "null":
				missing++
			case v.Bulk != strconv.FormatInt(id, 10):
				mismatch++
			}
		}
	}
	return missing, mismatch, nil
}

// ---- trials ---------------------------------------------------------------

type result struct {
	System, Scenario string
	Trial            int
	Acked            int     `json:"acked"`
	AckedBeforeFault int     `json:"acked_before_fault"`
	AckedInWindow    int     `json:"acked_in_window"`
	FailedInWindow   int     `json:"failed_attempts_in_window"`
	Lost             int     `json:"lost_acked"`
	LostInWindow     int     `json:"lost_acked_in_window"`
	Mismatch         int     `json:"mismatched"`
	FailoverMs       float64 `json:"failover_ms"`
	Err              string  `json:"error,omitempty"`
}

func newSystem(name string, cfg config, dir string) system {
	switch name {
	case "hippocampus":
		return &hippoSys{cfg: cfg, dir: dir}
	case "redis", "redis-wait":
		return &redisSys{cfg: cfg, dir: dir}
	case "redis-minrep":
		return &redisSys{cfg: cfg, dir: dir, minRep: true}
	}
	return nil
}

func runTrial(name, scenario string, trial int, cfg config) (res result) {
	res = result{System: name, Scenario: scenario, Trial: trial}
	dir := filepath.Join(cfg.work, fmt.Sprintf("%s-%s-%d", name, scenario, trial))
	os.RemoveAll(dir)
	os.MkdirAll(dir, 0o755)
	sys := newSystem(name, cfg, dir)
	defer sys.Stop()
	if err := sys.Start(); err != nil {
		res.Err = err.Error()
		return
	}
	w := &writers{}
	w.run(sys.WriteAddr(), cfg.writers, name == "redis-wait")
	time.Sleep(cfg.warm)
	var tFault time.Duration
	if scenario == "partition" {
		tFault = time.Since(w.start)
		sys.Partition()
		time.Sleep(cfg.partition)
	} else {
		time.Sleep(time.Duration(rand.Intn(200)) * time.Millisecond)
		tFault = time.Since(w.start)
	}
	tKill := time.Since(w.start)
	t0 := time.Now()
	sys.KillPrimary()
	w.halt()
	readAddr, err := sys.Failover()
	res.FailoverMs = float64(time.Since(t0).Microseconds()) / 1000
	if err != nil {
		res.Err = err.Error()
		return
	}
	sort.Slice(w.acked, func(i, j int) bool { return w.acked[i].id < w.acked[j].id })
	ids := make([]int64, len(w.acked))
	for i, a := range w.acked {
		ids[i] = a.id
	}
	res.Acked = len(ids)
	for _, a := range w.acked {
		if a.t < tFault {
			res.AckedBeforeFault++
		} else if a.t <= tKill {
			res.AckedInWindow++
		}
	}
	for _, f := range w.failed {
		if f >= tFault && f <= tKill {
			res.FailedInWindow++
		}
	}
	missing, mismatch, err := verify(readAddr, ids)
	if err != nil {
		res.Err = err.Error()
		return
	}
	res.Lost, res.Mismatch = missing, mismatch
	// Per-window loss needs the identity of the missing writes.
	if missing > 0 {
		res.LostInWindow = lostInWindow(readAddr, w.acked, tFault, tKill)
	}
	return
}

func lostInWindow(address string, acks []ack, tFault, tKill time.Duration) int {
	var win []int64
	for _, a := range acks {
		if a.t >= tFault && a.t <= tKill {
			win = append(win, a.id)
		}
	}
	m, _, err := verify(address, win)
	if err != nil {
		return -1
	}
	return m
}

func main() {
	var (
		hippoBin = flag.String("hippo", "", "path to the hippocampus server binary")
		redisBin = flag.String("redis", "", "path to redis-server (omit to skip Redis)")
		systems  = flag.String("systems", "hippocampus,redis,redis-wait,redis-minrep", "comma-separated systems")
		scens    = flag.String("scenarios", "crash,partition", "comma-separated scenarios")
		trials   = flag.Int("trials", 5, "trials per system and scenario")
		work     = flag.String("work", "/tmp/hippo-failover", "scratch directory")
		out      = flag.String("out", "", "append one JSON line per trial to this file")
		wr       = flag.Int("writers", 8, "concurrent writers")
		warm     = flag.Duration("warm", time.Second, "write time before the fault")
		part     = flag.Duration("partition", 1500*time.Millisecond, "how long writers keep going while partitioned")
		fsync    = flag.String("fsync", "always", "fsync policy for both systems: always|everysec")
		emin     = flag.Int("election-min", 500, "raft min election timeout (ms)")
		emax     = flag.Int("election-max", 1000, "raft max election timeout (ms)")
		hb       = flag.Int("heartbeat", 100, "raft heartbeat (ms)")
		seed     = flag.Int64("seed", 1, "random seed")
	)
	flag.Parse()
	rand.Seed(*seed)
	cfg := config{hippoBin: *hippoBin, redisBin: *redisBin, work: *work, writers: *wr, warm: *warm,
		partition: *part, fsync: *fsync, electionMin: *emin, electionMax: *emax, heartbeat: *hb}
	var sink *os.File
	if *out != "" {
		sink, _ = os.OpenFile(*out, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	}
	var all []result
	for _, scen := range strings.Split(*scens, ",") {
		for _, name := range strings.Split(*systems, ",") {
			if (name == "hippocampus" && cfg.hippoBin == "") || (strings.HasPrefix(name, "redis") && cfg.redisBin == "") {
				continue
			}
			for t := 1; t <= *trials; t++ {
				r := runTrial(name, scen, t, cfg)
				all = append(all, r)
				b, _ := json.Marshal(r)
				if sink != nil {
					sink.Write(append(b, '\n'))
				}
				fmt.Printf("%-12s %-9s #%d acked=%6d lost=%6d (window: acked=%6d lost=%6d, failed attempts=%5d) failover=%6.0fms %s\n",
					name, scen, t, r.Acked, r.Lost, r.AckedInWindow, r.LostInWindow, r.FailedInWindow, r.FailoverMs, r.Err)
			}
		}
	}
	fmt.Println()
	fmt.Printf("%-12s %-9s %6s %12s %12s %14s %14s\n", "system", "scenario", "trials", "trials w/loss", "total lost", "acked/window", "failed/window")
	type key struct{ s, c string }
	agg := map[key][]result{}
	var order []key
	for _, r := range all {
		k := key{r.System, r.Scenario}
		if _, ok := agg[k]; !ok {
			order = append(order, k)
		}
		agg[k] = append(agg[k], r)
	}
	for _, k := range order {
		rs := agg[k]
		withLoss, lost, ackW, failW, n := 0, 0, 0, 0, 0
		for _, r := range rs {
			if r.Err != "" {
				continue
			}
			n++
			if r.Lost > 0 {
				withLoss++
			}
			lost += r.Lost
			ackW += r.AckedInWindow
			failW += r.FailedInWindow
		}
		if n == 0 {
			fmt.Printf("%-12s %-9s all trials errored\n", k.s, k.c)
			continue
		}
		fmt.Printf("%-12s %-9s %6d %9d/%-3d %12d %14.0f %14.0f\n", k.s, k.c, n, withLoss, n, lost, float64(ackW)/float64(n), float64(failW)/float64(n))
	}
}
