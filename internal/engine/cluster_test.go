package engine_test

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thebeginner86/hippocampus/internal/consensus/raft"
	"github.com/thebeginner86/hippocampus/internal/engine"
	"github.com/thebeginner86/hippocampus/internal/node"
	"github.com/thebeginner86/hippocampus/internal/security"
	"github.com/thebeginner86/hippocampus/internal/wal"
)

type ecluster struct {
	t     *testing.T
	net   *raft.MemNetwork
	ids   []string
	nodes map[string]*node.Node
	dirs  map[string]string
	opts  func(id string) node.Options
	gates map[string]*atomic.Value // per-node apply gate: a closed channel lets entries through
}

func openGate() chan struct{} { g := make(chan struct{}); close(g); return g }

// stallApply makes node id keep receiving and committing entries but stop
// applying them (an apply backlog); resume releases it.
func (c *ecluster) stallApply(id string) { c.gates[id].Store(make(chan struct{})) }
func (c *ecluster) resumeApply(id string) {
	g := c.gates[id].Load().(chan struct{})
	select {
	case <-g:
	default:
		close(g)
	}
}

func testSec(t testing.TB) *security.Security {
	s, err := security.New([]byte("engine-test-key"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newECluster(t *testing.T, n int, fsync wal.Policy, mut func(*engine.Config)) *ecluster {
	c := &ecluster{t: t, net: raft.NewMemNetwork(), nodes: map[string]*node.Node{}, dirs: map[string]string{}, gates: map[string]*atomic.Value{}}
	for i := 1; i <= n; i++ {
		id := fmt.Sprintf("n%d", i)
		c.ids = append(c.ids, id)
		g := &atomic.Value{}
		g.Store(openGate())
		c.gates[id] = g
	}
	sec := testSec(t)
	c.opts = func(id string) node.Options {
		var peers []string
		for _, p := range c.ids {
			if p != id {
				peers = append(peers, p)
			}
		}
		cfg := engine.Config{Security: sec, MaxInflight: 2}
		if mut != nil {
			mut(&cfg)
		}
		o := node.Options{
			ID: id, Peers: peers, DataDir: c.dirs[id], Fsync: fsync,
			ElectionMin: 100 * time.Millisecond, ElectionMax: 200 * time.Millisecond, Heartbeat: 25 * time.Millisecond,
			Engine: cfg,
			ApplyWrap: func(inner func(wal.Entry)) func(wal.Entry) {
				return func(e wal.Entry) { <-c.gates[id].Load().(chan struct{}); inner(e) }
			},
		}
		if n > 1 {
			o.Trans = c.net.Transport(id)
		}
		return o
	}
	for _, id := range c.ids {
		c.dirs[id] = t.TempDir()
		c.start(id)
	}
	t.Cleanup(func() {
		for _, id := range c.ids {
			c.resumeApply(id) // a stalled applier would block Stop
			c.stop(id)
		}
	})
	return c
}

func (c *ecluster) start(id string) {
	nd, err := node.Start(c.opts(id))
	if err != nil {
		c.t.Fatal(err)
	}
	c.nodes[id] = nd
	c.net.Register(id, nd.Raft)
}

func (c *ecluster) stop(id string) {
	if nd := c.nodes[id]; nd != nil {
		nd.Stop()
		c.nodes[id] = nil
	}
}

func (c *ecluster) leader() *node.Node {
	c.t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		for _, id := range c.ids {
			if nd := c.nodes[id]; nd != nil && nd.Raft.LeaderReady() {
				return nd
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	c.t.Fatal("no ready leader")
	return nil
}

func (c *ecluster) followers(l *node.Node) []*node.Node {
	var out []*node.Node
	for _, id := range c.ids {
		if nd := c.nodes[id]; nd != nil && nd != l {
			out = append(out, nd)
		}
	}
	return out
}

func bg() context.Context { return context.Background() }

func mustWrite(t *testing.T, nd *node.Node, op engine.Op) {
	t.Helper()
	if err := nd.Engine.Write(bg(), op); err != nil {
		t.Fatalf("%v %s: %v", op.Kind, op.Key, err)
	}
}

func mustRead(t *testing.T, nd *node.Node, op engine.Op) engine.Result {
	t.Helper()
	r, err := nd.Engine.Read(bg(), op)
	if err != nil {
		t.Fatalf("%v %s: %v", op.Kind, op.Key, err)
	}
	return r
}

func TestBasicCommands(t *testing.T) {
	c := newECluster(t, 1, wal.No, nil)
	n := c.leader()
	mustWrite(t, n, engine.Op{Kind: engine.KSet, Key: "day", Value: "THURSDAY"})
	if r := mustRead(t, n, engine.Op{Kind: engine.KGet, Key: "day"}); !r.Found || r.Value != "THURSDAY" {
		t.Fatalf("GET: %+v", r)
	}
	mustWrite(t, n, engine.Op{Kind: engine.KHSet, Key: "name", Field: "first", Value: "Claudio"})
	mustWrite(t, n, engine.Op{Kind: engine.KHSet, Key: "name", Field: "last", Value: "R"})
	if r := mustRead(t, n, engine.Op{Kind: engine.KHGet, Key: "name", Field: "first"}); r.Value != "Claudio" {
		t.Fatalf("HGET: %+v", r)
	}
	r := mustRead(t, n, engine.Op{Kind: engine.KHGetAll, Key: "name"})
	if len(r.Pairs) != 2 || r.Pairs[0] != [2]string{"first", "Claudio"} || r.Pairs[1] != [2]string{"last", "R"} {
		t.Fatalf("HGETALL: %+v", r)
	}
	mustWrite(t, n, engine.Op{Kind: engine.KHDel, Key: "name", Field: "first"})
	if r := mustRead(t, n, engine.Op{Kind: engine.KHGet, Key: "name", Field: "first"}); r.Found {
		t.Fatal("HDEL did not delete")
	}
	mustWrite(t, n, engine.Op{Kind: engine.KDel, Key: "day"})
	if r := mustRead(t, n, engine.Op{Kind: engine.KGet, Key: "day"}); r.Found {
		t.Fatal("DEL did not delete")
	}
	if r := mustRead(t, n, engine.Op{Kind: engine.KGet, Key: "missing"}); r.Found {
		t.Fatal("missing key reported as found")
	}
	mustWrite(t, n, engine.Op{Kind: engine.KSet, Key: "a", Value: "1"})
	mustWrite(t, n, engine.Op{Kind: engine.KSet, Key: "b", Value: "2"})
	if r := mustRead(t, n, engine.Op{Kind: engine.KGetAll}); len(r.Pairs) != 2 || r.Pairs[1] != [2]string{"b", "2"} {
		t.Fatalf("GETALL must return decrypted values: %+v", r.Pairs)
	}
	// Binary-safe values round-trip.
	bin := string([]byte{0, 1, 2, 255, '\r', '\n'})
	mustWrite(t, n, engine.Op{Kind: engine.KSet, Key: "bin", Value: bin})
	if r := mustRead(t, n, engine.Op{Kind: engine.KGet, Key: "bin"}); r.Value != bin {
		t.Fatalf("binary value corrupted: %q", r.Value)
	}
}

func TestValuesAreEncryptedAtRest(t *testing.T) {
	c := newECluster(t, 1, wal.Always, nil)
	n := c.leader()
	secret := "super-secret-plaintext-value-12345"
	mustWrite(t, n, engine.Op{Kind: engine.KSet, Key: "k", Value: secret})
	mustWrite(t, n, engine.Op{Kind: engine.KHSet, Key: "h", Field: "f", Value: secret})
	raw, err := os.ReadFile(filepath.Join(c.dirs["n1"], "hippocampus.wal"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(secret)) {
		t.Fatal("plaintext value found in the write-ahead log")
	}
}

func TestRestartRestoresState(t *testing.T) {
	c := newECluster(t, 1, wal.Always, nil)
	n := c.leader()
	for i := 0; i < 100; i++ {
		mustWrite(t, n, engine.Op{Kind: engine.KHSet, Key: "h", Field: fmt.Sprintf("f%d", i%10), Value: fmt.Sprintf("v%d", i)})
	}
	mustWrite(t, n, engine.Op{Kind: engine.KSet, Key: "s", Value: "kept"})
	c.stop("n1")
	c.start("n1")
	n = c.leader()
	if r := mustRead(t, n, engine.Op{Kind: engine.KGet, Key: "s"}); r.Value != "kept" {
		t.Fatalf("string lost across restart: %+v", r)
	}
	for f := 0; f < 10; f++ {
		want := fmt.Sprintf("v%d", 90+f)
		if r := mustRead(t, n, engine.Op{Kind: engine.KHGet, Key: "h", Field: fmt.Sprintf("f%d", f)}); r.Value != want {
			t.Fatalf("f%d = %q want %q", f, r.Value, want)
		}
	}
}

// Regression for the original write path, which updated the map and appended
// to the AOF under two different locks: concurrent writers to one key could
// leave memory and log in different orders, so replay after a restart produced
// a different value than the live server had served. Order is now defined once,
// by the log.
func TestReplayMatchesLiveStateUnderConcurrency(t *testing.T) {
	for _, coalesce := range []bool{false, true} {
		t.Run(fmt.Sprintf("coalesce=%v", coalesce), func(t *testing.T) {
			c := newECluster(t, 1, wal.No, func(cfg *engine.Config) { cfg.Coalesce = coalesce; cfg.BatchLinger = 300 * time.Microsecond })
			n := c.leader()
			var wg sync.WaitGroup
			for w := 0; w < 12; w++ {
				w := w
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; i < 60; i++ {
						op := engine.Op{Kind: engine.KSet, Key: fmt.Sprintf("hot%d", i%3), Value: fmt.Sprintf("w%d-%d", w, i)}
						if i%2 == 0 {
							op = engine.Op{Kind: engine.KHSet, Key: "hash", Field: fmt.Sprintf("f%d", i%3), Value: op.Value}
						}
						if err := n.Engine.Write(bg(), op); err != nil {
							t.Error(err)
							return
						}
					}
				}()
			}
			wg.Wait()
			live := map[string]string{}
			for k := 0; k < 3; k++ {
				live[fmt.Sprintf("s%d", k)] = mustRead(t, n, engine.Op{Kind: engine.KGet, Key: fmt.Sprintf("hot%d", k)}).Value
				live[fmt.Sprintf("h%d", k)] = mustRead(t, n, engine.Op{Kind: engine.KHGet, Key: "hash", Field: fmt.Sprintf("f%d", k)}).Value
			}
			c.stop("n1")
			c.start("n1")
			n = c.leader()
			for k := 0; k < 3; k++ {
				if got := mustRead(t, n, engine.Op{Kind: engine.KGet, Key: fmt.Sprintf("hot%d", k)}).Value; got != live[fmt.Sprintf("s%d", k)] {
					t.Fatalf("hot%d: live=%q replayed=%q", k, live[fmt.Sprintf("s%d", k)], got)
				}
				if got := mustRead(t, n, engine.Op{Kind: engine.KHGet, Key: "hash", Field: fmt.Sprintf("f%d", k)}).Value; got != live[fmt.Sprintf("h%d", k)] {
					t.Fatalf("hash f%d: live=%q replayed=%q", k, live[fmt.Sprintf("h%d", k)], got)
				}
			}
		})
	}
}

func TestCoalescingReducesLogVolume(t *testing.T) {
	run := func(coalesce bool) engine.Stats {
		c := newECluster(t, 1, wal.Always, func(cfg *engine.Config) {
			cfg.Coalesce = coalesce
			cfg.MaxInflight = 1
			cfg.BatchLinger = time.Millisecond
		})
		n := c.leader()
		var wg sync.WaitGroup
		for w := 0; w < 16; w++ {
			w := w
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 40; i++ {
					// 4 hot fields of ONE hash: field-level scopes let these
					// coalesce while still keeping all four fields.
					op := engine.Op{Kind: engine.KHSet, Key: "session", Field: fmt.Sprintf("f%d", (w+i)%4), Value: fmt.Sprintf("%d-%d", w, i)}
					if err := n.Engine.Write(bg(), op); err != nil {
						t.Error(err)
						return
					}
				}
			}()
		}
		wg.Wait()
		r := mustRead(t, n, engine.Op{Kind: engine.KHGetAll, Key: "session"})
		if len(r.Pairs) != 4 {
			t.Fatalf("coalescing lost a field: %v", r.Pairs)
		}
		return n.Engine.Stats()
	}
	off, on := run(false), run(true)
	t.Logf("coalesce=off: submitted=%d logged=%d batches=%d bytes=%d", off.OpsSubmitted, off.OpsLogged, off.Batches, off.PayloadBytes)
	t.Logf("coalesce=on : submitted=%d logged=%d batches=%d bytes=%d", on.OpsSubmitted, on.OpsLogged, on.Batches, on.PayloadBytes)
	if off.OpsCoalesced != 0 || off.OpsLogged != off.OpsSubmitted {
		t.Fatal("coalescing off must log every write")
	}
	if on.OpsCoalesced == 0 || on.OpsLogged >= on.OpsSubmitted {
		t.Fatal("coalescing on a 4-field hot hash should have dropped writes")
	}
}

// A follower must never return a value older than a write the client already
// saw acknowledged, in any read-scope mode, even while unrelated writes churn.
func TestFollowerReadsNeverStaleAfterAck(t *testing.T) {
	for _, mode := range []engine.ScopeMode{engine.ScopeGlobal, engine.ScopeKey, engine.ScopeField} {
		t.Run(mode.String(), func(t *testing.T) {
			c := newECluster(t, 3, wal.No, func(cfg *engine.Config) {
				cfg.FollowerReads = true
				cfg.ReadScope = mode
				cfg.Coalesce = true
			})
			c.net.SetLatency(150 * time.Microsecond)
			l := c.leader()
			fs := c.followers(l)
			stop := make(chan struct{})
			var wg sync.WaitGroup
			for w := 0; w < 3; w++ { // background churn on other scopes
				w := w
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; ; i++ {
						select {
						case <-stop:
							return
						default:
						}
						l.Engine.Write(bg(), engine.Op{Kind: engine.KHSet, Key: "churn", Field: fmt.Sprintf("c%d", w), Value: fmt.Sprint(i)})
					}
				}()
			}
			for i := 1; i <= 150; i++ {
				v := fmt.Sprintf("%06d", i)
				mustWrite(t, l, engine.Op{Kind: engine.KHSet, Key: "churn", Field: "probe", Value: v})
				for _, f := range fs {
					got := mustRead(t, f, engine.Op{Kind: engine.KHGet, Key: "churn", Field: "probe"}).Value
					if got < v {
						t.Fatalf("iteration %d: follower read %q after write %q was acknowledged", i, got, v)
					}
				}
			}
			close(stop)
			wg.Wait()
			st := fs[0].Engine.Stats()
			t.Logf("follower reads=%d waited=%d", st.FollowerReads, st.FollowerWaited)
		})
	}
}

// Deterministic demonstration of what scope-awareness buys. One follower keeps
// receiving and committing entries but its state machine is stalled (an apply
// backlog), so it falls behind the leader. A field-scoped read of an UNTOUCHED
// field is answered at once (the leader says nothing relevant changed since
// the follower's applied point), whereas a key- or global-scoped read index
// forces it to wait for the backlog. A read of the field that DID change must
// wait in every mode: never stale.
func TestScopeAwareReadFromLaggingFollower(t *testing.T) {
	setup := func(mode engine.ScopeMode) *node.Node {
		c := newECluster(t, 3, wal.No, func(cfg *engine.Config) { cfg.FollowerReads = true; cfg.ReadScope = mode })
		l := c.leader()
		mustWrite(t, l, engine.Op{Kind: engine.KHSet, Key: "h", Field: "cold", Value: "old"})
		mustWrite(t, l, engine.Op{Kind: engine.KHSet, Key: "h", Field: "hot", Value: "1"})
		lag := c.followers(l)[0]
		waitUntil(t, func() bool { return lag.Raft.LastApplied() >= l.Raft.LastApplied() })
		c.stallApply(lag.Raft.Status().ID)
		for i := 0; i < 20; i++ { // committed everywhere, applied nowhere on `lag`
			mustWrite(t, l, engine.Op{Kind: engine.KHSet, Key: "h", Field: "hot", Value: fmt.Sprint(100 + i)})
		}
		return lag
	}
	timed := func(nd *node.Node, op engine.Op) (string, error, time.Duration) {
		ctx, cancel := context.WithTimeout(bg(), 400*time.Millisecond)
		defer cancel()
		t0 := time.Now()
		r, err := nd.Engine.Read(ctx, op)
		return r.Value, err, time.Since(t0)
	}
	cold := engine.Op{Kind: engine.KHGet, Key: "h", Field: "cold"}
	hot := engine.Op{Kind: engine.KHGet, Key: "h", Field: "hot"}

	lag := setup(engine.ScopeField)
	if v, err, d := timed(lag, cold); err != nil || v != "old" {
		t.Fatalf("field-scoped read of untouched field: v=%q err=%v (%v)", v, err, d)
	} else {
		t.Logf("field scope : cold field served immediately by the stalled follower in %v", d)
	}
	if v, err, _ := timed(lag, hot); err == nil {
		t.Fatalf("field-scoped read of a changed field returned %q instead of waiting (would be stale)", v)
	}

	lag = setup(engine.ScopeKey)
	if _, err, _ := timed(lag, cold); err == nil {
		t.Fatal("key scope: the cold field shares a key with a changed one and must wait")
	}
	lag = setup(engine.ScopeGlobal)
	if _, err, _ := timed(lag, cold); err == nil {
		t.Fatal("global scope: any backlog must block every read")
	}
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestFollowerReadsDisabledRedirect(t *testing.T) {
	c := newECluster(t, 3, wal.No, nil)
	l := c.leader()
	f := c.followers(l)[0]
	_, err := f.Engine.Read(bg(), engine.Op{Kind: engine.KGet, Key: "x"})
	nl, ok := err.(*raft.NotLeaderError)
	if !ok {
		t.Fatalf("want NotLeaderError, got %v", err)
	}
	_ = nl
	if err := f.Engine.Write(bg(), engine.Op{Kind: engine.KSet, Key: "x", Value: "y"}); err == nil {
		t.Fatal("write on a follower must fail")
	}
}

type histRec struct {
	mu   sync.Mutex
	regs map[string][]hop
}

func (h *histRec) add(reg string, o hop) {
	h.mu.Lock()
	h.regs[reg] = append(h.regs[reg], o)
	h.mu.Unlock()
}

// End-to-end linearizability: concurrent clients write through the leader and
// read from the leader AND the followers, in every read-scope mode, with write
// coalescing on. Every register's history must be linearizable.
func TestLinearizableHistories(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	for _, mode := range []engine.ScopeMode{engine.ScopeGlobal, engine.ScopeKey, engine.ScopeField} {
		t.Run(mode.String(), func(t *testing.T) {
			c := newECluster(t, 3, wal.No, func(cfg *engine.Config) {
				cfg.FollowerReads = true
				cfg.ReadScope = mode
				cfg.Coalesce = true
				cfg.MaxInflight = 1
				cfg.BatchLinger = 200 * time.Microsecond
			})
			c.net.SetLatency(100 * time.Microsecond)
			l := c.leader()
			all := []*node.Node{l}
			all = append(all, c.followers(l)...)
			h := &histRec{regs: map[string][]hop{}}
			var ctr atomic.Int64
			now := func() int64 { return time.Now().UnixNano() }
			regs := []string{"f0", "f1", "f2", "s"}
			var wg sync.WaitGroup
			for cl := 0; cl < 6; cl++ {
				cl := cl
				wg.Add(1)
				go func() {
					defer wg.Done()
					rng := rand.New(rand.NewSource(int64(cl) + 10))
					for i := 0; i < 18; i++ {
						reg := regs[rng.Intn(len(regs))]
						isStr := reg == "s"
						if rng.Intn(2) == 0 {
							val := fmt.Sprintf("v%d", ctr.Add(1))
							op := engine.Op{Kind: engine.KHSet, Key: "h", Field: reg, Value: val}
							if isStr {
								op = engine.Op{Kind: engine.KSet, Key: "s", Value: val}
							}
							call := now()
							err := l.Engine.Write(bg(), op)
							ret := now()
							rec := hop{kind: 'w', val: val, call: call, ret: ret}
							if err != nil { // outcome unknown: may or may not have happened
								rec.ret, rec.optional = inf, true
							}
							h.add(reg, rec)
						} else {
							nd := all[rng.Intn(len(all))]
							op := engine.Op{Kind: engine.KHGet, Key: "h", Field: reg}
							if isStr {
								op = engine.Op{Kind: engine.KGet, Key: "s"}
							}
							call := now()
							r, err := nd.Engine.Read(bg(), op)
							ret := now()
							if err == nil {
								h.add(reg, hop{kind: 'r', val: r.Value, call: call, ret: ret})
							}
						}
						if rng.Intn(6) == 0 { // occasional whole-hash snapshot read
							nd := all[rng.Intn(len(all))]
							call := now()
							r, err := nd.Engine.Read(bg(), engine.Op{Kind: engine.KHGetAll, Key: "h"})
							ret := now()
							if err == nil {
								seen := map[string]string{}
								for _, kv := range r.Pairs {
									seen[kv[0]] = kv[1]
								}
								for _, f := range regs[:3] {
									h.add(f, hop{kind: 'r', val: seen[f], call: call, ret: ret})
								}
							}
						}
					}
				}()
			}
			wg.Wait()
			total := 0
			for reg, ops := range h.regs {
				total += len(ops)
				if !linearizable(ops) {
					t.Fatalf("register %s: history of %d ops is NOT linearizable (mode %s)", reg, len(ops), mode)
				}
			}
			st := all[1].Engine.Stats()
			t.Logf("%d ops checked, all registers linearizable; follower reads=%d waited=%d; leader coalesced=%d/%d",
				total, st.FollowerReads, st.FollowerWaited, l.Engine.Stats().OpsCoalesced, l.Engine.Stats().OpsSubmitted)
		})
	}
}

// HGETALL reads the whole hash, so it must wait for a write to ANY of its
// fields, even in field-scope mode where HGET ignores other fields' writes.
func TestHGetAllWaitsForAnyFieldWrite(t *testing.T) {
	c := newECluster(t, 3, wal.No, func(cfg *engine.Config) { cfg.FollowerReads = true; cfg.ReadScope = engine.ScopeField })
	l := c.leader()
	mustWrite(t, l, engine.Op{Kind: engine.KHSet, Key: "h", Field: "a", Value: "1"})
	lag := c.followers(l)[0]
	waitUntil(t, func() bool { return lag.Raft.LastApplied() >= l.Raft.LastApplied() })
	c.stallApply(lag.Raft.Status().ID)
	mustWrite(t, l, engine.Op{Kind: engine.KHSet, Key: "h", Field: "b", Value: "new"})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if r, err := lag.Engine.Read(ctx, engine.Op{Kind: engine.KHGetAll, Key: "h"}); err == nil {
		t.Fatalf("HGETALL answered %v without waiting for the write to field b (stale snapshot)", r.Pairs)
	}
	// ...while an HGET of the untouched field is still answered immediately.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel2()
	if r, err := lag.Engine.Read(ctx2, engine.Op{Kind: engine.KHGet, Key: "h", Field: "a"}); err != nil || r.Value != "1" {
		t.Fatalf("HGET of untouched field: %v %v", r, err)
	}
}
