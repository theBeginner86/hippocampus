package raft

import (
	"context"
	"fmt"
	"math/rand"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/thebeginner86/hippocampus/internal/wal"
)

type tnode struct {
	id   string
	node *Node
	log  *wal.Log
	dir  string

	mu      sync.Mutex
	applied []wal.Entry // non-empty entries only, in apply order
}

type tcluster struct {
	t      *testing.T
	net    *MemNetwork
	ids    []string
	nodes  map[string]*tnode
	policy wal.Policy
}

func newCluster(t *testing.T, n int, policy wal.Policy) *tcluster {
	c := &tcluster{t: t, net: NewMemNetwork(), nodes: map[string]*tnode{}, policy: policy}
	for i := 1; i <= n; i++ {
		c.ids = append(c.ids, fmt.Sprintf("n%d", i))
	}
	for _, id := range c.ids {
		c.nodes[id] = &tnode{id: id, dir: t.TempDir()}
		c.start(id)
	}
	t.Cleanup(func() {
		for _, id := range c.ids {
			c.stop(id)
		}
	})
	return c
}

func (c *tcluster) start(id string) {
	tn := c.nodes[id]
	var peers []string
	for _, p := range c.ids {
		if p != id {
			peers = append(peers, p)
		}
	}
	l, err := wal.Open(filepath.Join(tn.dir, "wal"), c.policy)
	if err != nil {
		c.t.Fatal(err)
	}
	tn.log = l
	tn.mu.Lock()
	tn.applied = nil
	tn.mu.Unlock()
	node, err := NewNode(Config{
		ID: id, Peers: peers, Log: l, MetaPath: filepath.Join(tn.dir, "meta"),
		Trans:       c.net.Transport(id),
		ElectionMin: 100 * time.Millisecond, ElectionMax: 200 * time.Millisecond,
		Heartbeat: 25 * time.Millisecond,
		Apply: func(e wal.Entry) {
			if len(e.Data) == 0 {
				return
			}
			tn.mu.Lock()
			tn.applied = append(tn.applied, e)
			tn.mu.Unlock()
		},
	})
	if err != nil {
		c.t.Fatal(err)
	}
	tn.node = node
	c.net.Register(id, node)
	node.Start()
}

func (c *tcluster) stop(id string) {
	tn := c.nodes[id]
	if tn.node != nil {
		tn.node.Stop()
		tn.log.Close()
		tn.node = nil
	}
}

func (c *tcluster) waitLeader(d time.Duration) *tnode {
	c.t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		for _, id := range c.ids {
			if tn := c.nodes[id]; tn.node != nil && tn.node.LeaderReady() {
				return tn
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	c.t.Fatalf("no ready leader within %v", d)
	return nil
}

func (tn *tnode) appliedCopy() []wal.Entry {
	tn.mu.Lock()
	defer tn.mu.Unlock()
	return append([]wal.Entry(nil), tn.applied...)
}

func (tn *tnode) propose(data string) (int64, int64, error) {
	var idx, term int64
	err := tn.node.Propose([]byte(data), func(i, tm int64) { idx, term = i, tm })
	return idx, term, err
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (c *tcluster) waitAppliedAll(idx int64, d time.Duration) {
	c.t.Helper()
	for _, id := range c.ids {
		tn := c.nodes[id]
		if tn.node == nil {
			continue
		}
		waitFor(c.t, d, id+" to apply", func() bool { return tn.node.LastApplied() >= idx })
	}
}

// checkConsistent asserts State Machine Safety across all running nodes: any
// two nodes that applied an entry at the same position applied the same one.
func (c *tcluster) checkConsistent() {
	c.t.Helper()
	var ref []wal.Entry
	var refID string
	for _, id := range c.ids {
		tn := c.nodes[id]
		if tn.node == nil {
			continue
		}
		a := tn.appliedCopy()
		if ref == nil || len(a) > len(ref) {
			if ref != nil {
				c.compare(refID, ref, id, a)
			}
			ref, refID = a, id
			continue
		}
		c.compare(id, a, refID, ref)
	}
}

func (c *tcluster) compare(shortID string, short []wal.Entry, longID string, long []wal.Entry) {
	for i := range short {
		if short[i].Index != long[i].Index || short[i].Term != long[i].Term || string(short[i].Data) != string(long[i].Data) {
			c.t.Fatalf("DIVERGENCE at applied position %d: %s has (idx %d term %d %q), %s has (idx %d term %d %q)",
				i, shortID, short[i].Index, short[i].Term, short[i].Data, longID, long[i].Index, long[i].Term, long[i].Data)
		}
	}
}

func TestElectionAndOrderedReplication(t *testing.T) {
	c := newCluster(t, 3, wal.No)
	l := c.waitLeader(3 * time.Second)
	var last int64
	for i := 0; i < 200; i++ {
		idx, _, err := l.propose(fmt.Sprintf("cmd-%03d", i))
		if err != nil {
			t.Fatal(err)
		}
		last = idx
	}
	c.waitAppliedAll(last, 3*time.Second)
	c.checkConsistent()
	for _, id := range c.ids {
		a := c.nodes[id].appliedCopy()
		if len(a) != 200 {
			t.Fatalf("%s applied %d entries", id, len(a))
		}
		for i, e := range a {
			if string(e.Data) != fmt.Sprintf("cmd-%03d", i) {
				t.Fatalf("%s: order violated at %d: %q", id, i, e.Data)
			}
		}
	}
}

func TestFollowerRejectsProposal(t *testing.T) {
	c := newCluster(t, 3, wal.No)
	l := c.waitLeader(3 * time.Second)
	for _, id := range c.ids {
		if id == l.id {
			continue
		}
		_, _, err := c.nodes[id].propose("x")
		nl, ok := err.(*NotLeaderError)
		if !ok {
			t.Fatalf("want NotLeaderError, got %v", err)
		}
		waitFor(t, time.Second, "leader hint", func() bool { return c.nodes[id].node.Leader() == l.id })
		_ = nl
	}
}

func TestFailoverDiscardsUncommittedAndKeepsCommitted(t *testing.T) {
	c := newCluster(t, 3, wal.No)
	old := c.waitLeader(3 * time.Second)
	var last int64
	for i := 0; i < 20; i++ {
		last, _, _ = old.propose(fmt.Sprintf("committed-%d", i))
	}
	c.waitAppliedAll(last, 3*time.Second)

	// Partition the leader away, then let it accept writes that cannot commit.
	c.net.Isolate(old.id)
	var orphanIdx int64
	for i := 0; i < 5; i++ {
		idx, _, err := old.propose(fmt.Sprintf("orphan-%d", i))
		if err != nil {
			break // it may already have stepped down via CheckQuorum
		}
		orphanIdx = idx
	}
	// The majority side elects a new leader and keeps going.
	var nl *tnode
	waitFor(t, 3*time.Second, "new leader", func() bool {
		for _, id := range c.ids {
			if id != old.id && c.nodes[id].node.LeaderReady() {
				nl = c.nodes[id]
				return true
			}
		}
		return false
	})
	var after int64
	for i := 0; i < 10; i++ {
		after, _, _ = nl.propose(fmt.Sprintf("after-%d", i))
	}
	for _, id := range c.ids {
		if id != old.id {
			n := c.nodes[id].node
			waitFor(t, 3*time.Second, id+" applies", func() bool { return n.LastApplied() >= after })
		}
	}

	// Heal: the old leader must converge and drop its orphans.
	c.net.Heal()
	waitFor(t, 5*time.Second, "old leader catch up", func() bool { return old.node.LastApplied() >= after })
	c.checkConsistent()
	for _, e := range old.appliedCopy() {
		if len(e.Data) >= 6 && string(e.Data[:6]) == "orphan" {
			t.Fatalf("uncommitted entry %q was applied (orphan idx up to %d)", e.Data, orphanIdx)
		}
	}
	got := map[string]bool{}
	for _, e := range old.appliedCopy() {
		got[string(e.Data)] = true
	}
	for i := 0; i < 20; i++ {
		if !got[fmt.Sprintf("committed-%d", i)] {
			t.Fatalf("committed entry %d lost across failover", i)
		}
	}
}

func TestMinorityCannotCommit(t *testing.T) {
	c := newCluster(t, 5, wal.No)
	l := c.waitLeader(3 * time.Second)
	// Leave the leader with only one follower (2 of 5).
	keep := ""
	for _, id := range c.ids {
		if id != l.id {
			if keep == "" {
				keep = id
				continue
			}
			c.net.Isolate(id)
		}
	}
	idx, _, err := l.propose("must-not-commit")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if l.node.CommitIndex() >= idx {
		t.Fatal("entry committed without a majority")
	}
	if l.node.LeaderReady() {
		t.Fatal("leader without quorum must not claim a valid lease")
	}
}

func TestSingleNodeRestartReplays(t *testing.T) {
	c := newCluster(t, 1, wal.Always)
	l := c.waitLeader(2 * time.Second)
	var last int64
	for i := 0; i < 50; i++ {
		last, _, _ = l.propose(fmt.Sprintf("v%d", i))
	}
	waitFor(t, 3*time.Second, "apply", func() bool { return l.node.LastApplied() >= last })
	termBefore := l.node.Status().Term
	c.stop("n1")
	c.start("n1")
	l = c.waitLeader(2 * time.Second)
	waitFor(t, 3*time.Second, "replay", func() bool { return len(l.appliedCopy()) == 50 })
	if l.node.Status().Term <= termBefore {
		t.Fatalf("term must keep increasing across restart: %d -> %d", termBefore, l.node.Status().Term)
	}
	for i, e := range l.appliedCopy() {
		if string(e.Data) != fmt.Sprintf("v%d", i) {
			t.Fatalf("replay order wrong at %d", i)
		}
	}
}

func TestVoteAndTermPersist(t *testing.T) {
	dir := t.TempDir()
	mk := func() (*Node, *wal.Log) {
		l, _ := wal.Open(filepath.Join(dir, "wal"), wal.No)
		n, err := NewNode(Config{ID: "a", Peers: []string{"b", "c"}, Log: l, MetaPath: filepath.Join(dir, "meta"),
			Trans: NewMemNetwork().Transport("a")})
		if err != nil {
			t.Fatal(err)
		}
		return n, l
	}
	n, l := mk()
	rep, _ := n.HandleRequestVote(&RequestVoteArgs{Term: 5, CandidateID: "b"})
	if !rep.Granted {
		t.Fatal("first vote must be granted")
	}
	l.Close()

	n, l = mk() // simulated crash + restart
	defer l.Close()
	if n.Status().Term != 5 {
		t.Fatalf("term lost across restart: %d", n.Status().Term)
	}
	rep, _ = n.HandleRequestVote(&RequestVoteArgs{Term: 5, CandidateID: "c"})
	if rep.Granted {
		t.Fatal("double vote in one term after restart")
	}
	rep, _ = n.HandleRequestVote(&RequestVoteArgs{Term: 5, CandidateID: "b"})
	if !rep.Granted {
		t.Fatal("re-vote for the same candidate is allowed")
	}
}

func TestStaleCandidateLogRejected(t *testing.T) {
	dir := t.TempDir()
	l, _ := wal.Open(filepath.Join(dir, "wal"), wal.No)
	defer l.Close()
	l.Append(wal.Entry{Index: 1, Term: 2, Data: []byte("x")}, wal.Entry{Index: 2, Term: 2, Data: []byte("y")})
	n, _ := NewNode(Config{ID: "a", Peers: []string{"b"}, Log: l, MetaPath: filepath.Join(dir, "meta"),
		Trans: NewMemNetwork().Transport("a")})
	rep, _ := n.HandleRequestVote(&RequestVoteArgs{Term: 3, CandidateID: "b", LastLogIndex: 1, LastLogTerm: 2})
	if rep.Granted {
		t.Fatal("must not vote for a candidate with a shorter log")
	}
	rep, _ = n.HandleRequestVote(&RequestVoteArgs{Term: 4, CandidateID: "b", LastLogIndex: 1, LastLogTerm: 1})
	if rep.Granted {
		t.Fatal("must not vote for a candidate with an older last term")
	}
}

// Lease safety: with no clock drift, two nodes must never both believe they
// can serve linearizable local reads at the same moment.
func TestLeaseNeverOverlaps(t *testing.T) {
	c := newCluster(t, 3, wal.No)
	l := c.waitLeader(3 * time.Second)
	c.net.Isolate(l.id)
	deadline := time.Now().Add(1500 * time.Millisecond)
	sawNew := false
	for time.Now().Before(deadline) {
		ready := 0
		for _, id := range c.ids {
			if c.nodes[id].node.LeaderReady() {
				ready++
				if id != l.id {
					sawNew = true
				}
			}
		}
		if ready > 1 {
			t.Fatal("two nodes held a valid read lease simultaneously")
		}
		time.Sleep(time.Millisecond)
	}
	if !sawNew {
		t.Fatal("expected the majority side to elect a ready leader")
	}
}

func TestRPCTransportEndToEnd(t *testing.T) {
	ids := []string{"a", "b", "c"}
	addrs := map[string]string{}
	var servers []*RPCServer
	nodes := map[string]*Node{}
	var logs []*wal.Log
	var mu sync.Mutex
	applied := map[string]int{}
	// Reserve ports first so each node knows every peer's address.
	handlers := map[string]*Node{}
	for _, id := range ids {
		dir := t.TempDir()
		l, _ := wal.Open(filepath.Join(dir, "wal"), wal.No)
		logs = append(logs, l)
		id := id
		n, err := NewNode(Config{ID: id, Peers: without(ids, id), Log: l, MetaPath: filepath.Join(dir, "meta"),
			ElectionMin: 150 * time.Millisecond, ElectionMax: 300 * time.Millisecond, Heartbeat: 40 * time.Millisecond,
			Apply: func(e wal.Entry) {
				if len(e.Data) > 0 {
					mu.Lock()
					applied[id]++
					mu.Unlock()
				}
			}})
		if err != nil {
			t.Fatal(err)
		}
		handlers[id] = n
		srv, err := ServeRPC("127.0.0.1:0", n)
		if err != nil {
			t.Fatal(err)
		}
		servers = append(servers, srv)
		addrs[id] = srv.Addr()
		nodes[id] = n
	}
	for _, id := range ids {
		handlers[id].tr = NewRPCTransport(addrs)
		handlers[id].Start()
	}
	defer func() {
		for _, n := range nodes {
			n.Stop()
		}
		for _, s := range servers {
			s.Close()
		}
		for _, l := range logs {
			l.Close()
		}
	}()
	var leader *Node
	waitFor(t, 4*time.Second, "leader over TCP", func() bool {
		for _, n := range nodes {
			if n.LeaderReady() {
				leader = n
				return true
			}
		}
		return false
	})
	for i := 0; i < 30; i++ {
		if err := leader.Propose([]byte(fmt.Sprintf("tcp-%d", i)), nil); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, 4*time.Second, "replication over TCP", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return applied["a"] == 30 && applied["b"] == 30 && applied["c"] == 30
	})
	// Follower read-index plumbing.
	var follower string
	for id, n := range nodes {
		if n != leader {
			follower = id
		}
	}
	leader.cfg.ReadIndex = func(p []byte) (int64, error) { return 42, nil }
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	idx, err := nodes[follower].RequestReadIndex(ctx, leader.cfg.ID, []byte("p"))
	if err != nil || idx != 42 {
		t.Fatalf("read index over RPC: %d %v", idx, err)
	}
}

func without(ids []string, id string) []string {
	var out []string
	for _, x := range ids {
		if x != id {
			out = append(out, x)
		}
	}
	return out
}

// Randomised chaos: repeated partitions and heals while clients write. The
// only thing asserted is the property Raft exists to provide: no two nodes
// ever apply different entries at the same position, and nothing applied is
// later lost.
func TestChaosStateMachineSafety(t *testing.T) {
	if testing.Short() {
		t.Skip("chaos test skipped in -short mode")
	}
	for _, policy := range []wal.Policy{wal.No, wal.Always} {
		t.Run(policy.String(), func(t *testing.T) {
			c := newCluster(t, 5, policy)
			c.waitLeader(3 * time.Second)
			rng := rand.New(rand.NewSource(7))
			stop := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(1)
			go func() { // writer: always tries whoever claims leadership
				defer wg.Done()
				i := 0
				for {
					select {
					case <-stop:
						return
					default:
					}
					for _, id := range c.ids {
						if tn := c.nodes[id]; tn.node != nil && tn.node.Status().Role == Leader {
							tn.propose(fmt.Sprintf("w%d", i))
							i++
						}
					}
					time.Sleep(time.Millisecond)
				}
			}()
			end := time.Now().Add(3 * time.Second)
			for time.Now().Before(end) {
				switch rng.Intn(3) {
				case 0:
					c.net.Isolate(c.ids[rng.Intn(5)])
				case 1:
					a, b := c.ids[rng.Intn(5)], c.ids[rng.Intn(5)]
					c.net.Block(a, b)
				case 2:
					c.net.Heal()
				}
				time.Sleep(time.Duration(50+rng.Intn(200)) * time.Millisecond)
				c.checkConsistent()
			}
			close(stop)
			wg.Wait()
			c.net.Heal()
			l := c.waitLeader(5 * time.Second)
			idx, _, _ := l.propose("final")
			c.waitAppliedAll(idx, 8*time.Second)
			c.checkConsistent()
			t.Logf("applied %d entries on every node", len(l.appliedCopy()))
		})
	}
}

// The scenario leader stickiness exists for: C is cut off from the leader A
// (so its election timer fires) but can still reach B. Without stickiness B
// would grant C's vote while A still holds a valid lease from B's acks, giving
// two nodes that both believe they may serve local reads.
func TestLeaseSafetyAgainstDisruptiveCandidate(t *testing.T) {
	c := newCluster(t, 3, wal.No)
	a := c.waitLeader(3 * time.Second)
	var others []string
	for _, id := range c.ids {
		if id != a.id {
			others = append(others, id)
		}
	}
	cID := others[0]
	c.net.Block(a.id, cID)
	c.net.Block(cID, a.id)

	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		ready := 0
		for _, id := range c.ids {
			if c.nodes[id].node.LeaderReady() {
				ready++
			}
		}
		if ready > 1 {
			t.Fatal("two nodes held a valid read lease simultaneously")
		}
		time.Sleep(500 * time.Microsecond)
	}
	// A disruptive candidate must not have unseated a healthy leader.
	if !a.node.LeaderReady() {
		t.Fatal("healthy leader was disrupted by a candidate that only B could hear")
	}
	if c.nodes[cID].node.Status().Term <= a.node.Status().Term-1 && c.nodes[cID].node.Status().Elections == 0 {
		t.Log("note: candidate never campaigned (timing)")
	}
}
