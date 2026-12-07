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

// Package raft is a from-scratch implementation of the Raft consensus
// algorithm (Ongaro & Ousterhout, 2014) specialised for this database.
//
// It implements: leader election with randomised timeouts, log replication
// with conflict-hint backtracking, commit by majority match in the current
// term, ordered application via a callback, persistent term/vote, and leader
// no-op on election. For read serving it adds leader stickiness (followers
// refuse votes while they have recently heard from a leader) and time-based
// leader leases, which together make lease reads safe under bounded clock
// drift. Cluster membership is static and the log is never compacted; see
// CHANGES.md for the limitations.
package raft

import (
	"context"
	"math/rand"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/thebeginner86/hippocampus/internal/wal"
)

type Config struct {
	ID    string
	Peers []string // IDs of the other nodes (static membership)

	Log      *wal.Log
	MetaPath string
	Trans    Transport

	ElectionMin time.Duration
	ElectionMax time.Duration
	Heartbeat   time.Duration

	MaxBatchEntries int // per AppendEntries; default 512
	MaxBatchBytes   int // per AppendEntries; default 4 MiB

	// Apply is called for every committed entry, strictly in log order, from a
	// single goroutine. Entries with empty Data are leader no-ops.
	Apply func(e wal.Entry)
	// OnRoleChange is called (in order, from a dedicated goroutine) on role
	// transitions.
	OnRoleChange func(role Role, term int64)
	// ReadIndex serves a follower's read-index request on the leader.
	ReadIndex func(payload []byte) (int64, error)

	Logf func(format string, args ...any)
}

type roleEvent struct {
	role Role
	term int64
}

type Node struct {
	cfg  Config
	log  *wal.Log
	meta *metaStore
	tr   Transport

	mu               sync.Mutex
	term             int64
	votedFor         string
	role             Role
	leader           string
	leaderSince      time.Time
	commitIndex      int64
	lastApplied      int64
	appliedCh        chan struct{} // closed and replaced whenever lastApplied advances
	applyCond        *sync.Cond
	lastHeard        time.Time
	electionDeadline time.Time
	nextIndex        map[string]int64
	matchIndex       map[string]int64
	ackSent          map[string]time.Time // send time of latest acked AppendEntries (this term)
	lastSentCommit   map[string]int64
	kicks            map[string]chan struct{}
	termStartIdx     int64
	selfMatch        int64
	stopped          bool

	stopCh chan struct{}
	events chan roleEvent
	wg     sync.WaitGroup
	rng    *rand.Rand

	elections atomic.Int64
	wins      atomic.Int64
}

func NewNode(cfg Config) (*Node, error) {
	if cfg.MaxBatchEntries <= 0 {
		cfg.MaxBatchEntries = 512
	}
	if cfg.MaxBatchBytes <= 0 {
		cfg.MaxBatchBytes = 4 << 20
	}
	if cfg.ElectionMin <= 0 {
		cfg.ElectionMin = 150 * time.Millisecond
	}
	if cfg.ElectionMax <= cfg.ElectionMin {
		cfg.ElectionMax = 2 * cfg.ElectionMin
	}
	if cfg.Heartbeat <= 0 {
		cfg.Heartbeat = cfg.ElectionMin / 3
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	n := &Node{
		cfg: cfg, log: cfg.Log, tr: cfg.Trans,
		meta:           &metaStore{path: cfg.MetaPath},
		appliedCh:      make(chan struct{}),
		nextIndex:      map[string]int64{},
		matchIndex:     map[string]int64{},
		ackSent:        map[string]time.Time{},
		lastSentCommit: map[string]int64{},
		kicks:          map[string]chan struct{}{},
		stopCh:         make(chan struct{}),
		events:         make(chan roleEvent, 256),
		rng:            rand.New(rand.NewSource(time.Now().UnixNano() ^ int64(len(cfg.ID))*7919)),
	}
	n.applyCond = sync.NewCond(&n.mu)
	var err error
	if n.term, n.votedFor, err = n.meta.load(); err != nil {
		return nil, err
	}
	n.lastHeard = time.Now()
	n.resetElectionDeadlineLocked()
	return n, nil
}

func (n *Node) quorum() int { return (len(n.cfg.Peers)+1)/2 + 1 }

// Start launches the node's goroutines. With no peers the node elects itself
// immediately.
func (n *Node) Start() {
	n.wg.Add(4)
	go n.tickLoop()
	go n.applyLoop()
	go n.selfSyncLoop()
	go n.eventLoop()
	if len(n.cfg.Peers) == 0 {
		n.mu.Lock()
		n.startElectionLocked()
		n.mu.Unlock()
	}
}

// Stop halts the node. It does not close the log.
func (n *Node) Stop() {
	n.mu.Lock()
	if n.stopped {
		n.mu.Unlock()
		return
	}
	n.stopped = true
	close(n.stopCh)
	n.applyCond.Broadcast()
	n.mu.Unlock()
	n.wg.Wait()
}

// ---- timers & election ------------------------------------------------

func (n *Node) resetElectionDeadlineLocked() {
	span := n.cfg.ElectionMax - n.cfg.ElectionMin
	d := n.cfg.ElectionMin + time.Duration(n.rng.Int63n(int64(span)+1))
	n.electionDeadline = time.Now().Add(d)
}

func (n *Node) tickLoop() {
	defer n.wg.Done()
	t := time.NewTicker(5 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-n.stopCh:
			return
		case <-t.C:
		}
		n.mu.Lock()
		now := time.Now()
		if n.role == Leader {
			// CheckQuorum: a leader that cannot reach a majority steps down
			// instead of accepting proposals that can never commit.
			if now.Sub(n.leaderSince) > n.cfg.ElectionMax && !n.quorumContactLocked(now, n.cfg.ElectionMax) {
				n.cfg.Logf("[%s] leader lost quorum contact, stepping down (term %d)", n.cfg.ID, n.term)
				n.becomeFollowerLocked(n.term)
			}
		} else if now.After(n.electionDeadline) && len(n.cfg.Peers) > 0 {
			n.startElectionLocked()
		}
		n.mu.Unlock()
	}
}

func (n *Node) persistLocked() {
	if err := n.meta.save(n.term, n.votedFor); err != nil {
		// Continuing could violate the one-vote-per-term rule after a crash.
		panic("raft: cannot persist term/vote: " + err.Error())
	}
}

func (n *Node) startElectionLocked() {
	n.term++
	n.votedFor = n.cfg.ID
	n.persistLocked()
	n.role = Candidate
	n.leader = ""
	n.resetElectionDeadlineLocked()
	n.elections.Add(1)
	term := n.term
	votes := 1
	if votes >= n.quorum() {
		n.becomeLeaderLocked()
		return
	}
	n.emitLocked(Candidate)
	args := &RequestVoteArgs{
		Term: term, CandidateID: n.cfg.ID,
		LastLogIndex: n.log.LastIndex(), LastLogTerm: n.log.LastTerm(),
	}
	for _, p := range n.cfg.Peers {
		go func(p string) {
			ctx, cancel := context.WithTimeout(context.Background(), n.cfg.ElectionMax)
			defer cancel()
			rep, err := n.tr.RequestVote(ctx, p, args)
			if err != nil {
				return
			}
			n.mu.Lock()
			defer n.mu.Unlock()
			if n.stopped || n.term != term || n.role != Candidate {
				return
			}
			if rep.Term > n.term {
				n.becomeFollowerLocked(rep.Term)
				return
			}
			if rep.Granted {
				votes++
				if votes >= n.quorum() {
					n.becomeLeaderLocked()
				}
			}
		}(p)
	}
}

func (n *Node) becomeFollowerLocked(term int64) {
	changed := n.role != Follower
	if term > n.term {
		n.term = term
		n.votedFor = ""
		n.leader = ""
		n.persistLocked()
	}
	if n.leader == n.cfg.ID {
		n.leader = "" // a deposed leader must not keep advertising itself
	}
	n.role = Follower
	if changed {
		n.emitLocked(Follower)
	}
	n.resetElectionDeadlineLocked()
}

func (n *Node) becomeLeaderLocked() {
	n.role = Leader
	n.leader = n.cfg.ID
	n.leaderSince = time.Now()
	n.wins.Add(1)
	last := n.log.LastIndex()
	// A fresh map per term: replicator goroutines of an earlier term exit when
	// they notice the term changed.
	n.kicks = map[string]chan struct{}{}
	n.ackSent = map[string]time.Time{}
	for _, p := range n.cfg.Peers {
		n.nextIndex[p] = last + 1
		n.matchIndex[p] = 0
		n.lastSentCommit[p] = 0
	}
	// Commit a no-op from the new term: Raft only commits prior-term entries
	// indirectly, and reads need a barrier proving this leader has applied
	// everything an earlier leader may have acknowledged.
	idx := last + 1
	if err := n.log.Append(wal.Entry{Index: idx, Term: n.term}); err != nil {
		n.cfg.Logf("[%s] cannot append leader no-op: %v", n.cfg.ID, err)
		n.becomeFollowerLocked(n.term)
		return
	}
	n.termStartIdx = idx
	n.selfMatch = n.log.DurableIndex()
	n.cfg.Logf("[%s] became leader for term %d", n.cfg.ID, n.term)
	n.emitLocked(Leader)
	term := n.term
	for _, p := range n.cfg.Peers {
		ch := make(chan struct{}, 1)
		n.kicks[p] = ch
		n.wg.Add(1)
		go n.replicate(p, term, ch)
	}
	n.advanceCommitLocked()
}

func (n *Node) emitLocked(r Role) {
	ev := roleEvent{role: r, term: n.term}
	select {
	case n.events <- ev:
	default:
		go func() { n.events <- ev }()
	}
}

func (n *Node) eventLoop() {
	defer n.wg.Done()
	for {
		select {
		case <-n.stopCh:
			return
		case ev := <-n.events:
			if n.cfg.OnRoleChange != nil {
				n.cfg.OnRoleChange(ev.role, ev.term)
			}
		}
	}
}

// ---- leader: replication & commit -------------------------------------

func (n *Node) kickAllLocked() {
	for _, ch := range n.kicks {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (n *Node) replicate(peer string, term int64, kick chan struct{}) {
	defer n.wg.Done()
	var lastSend time.Time
	for {
		n.mu.Lock()
		if n.stopped || n.role != Leader || n.term != term {
			n.mu.Unlock()
			return
		}
		next := n.nextIndex[peer]
		commit := n.commitIndex
		needCommit := n.lastSentCommit[peer] < commit
		n.mu.Unlock()
		last := n.log.LastIndex()

		sinceSend := time.Since(lastSend)
		if next > last && !needCommit && sinceSend < n.cfg.Heartbeat {
			select {
			case <-kick:
			case <-time.After(n.cfg.Heartbeat - sinceSend):
			case <-n.stopCh:
				return
			}
			continue
		}

		prev := next - 1
		args := &AppendEntriesArgs{
			Term: term, LeaderID: n.cfg.ID,
			PrevLogIndex: prev, PrevLogTerm: n.log.Term(prev),
			LeaderCommit: commit,
		}
		if next <= last {
			hi := next + int64(n.cfg.MaxBatchEntries)
			if hi > last+1 {
				hi = last + 1
			}
			ents := n.log.Slice(next, hi)
			size := 0
			for i, e := range ents {
				size += len(e.Data) + 32
				if size > n.cfg.MaxBatchBytes && i > 0 {
					ents = ents[:i]
					break
				}
			}
			args.Entries = ents
		}

		lastSend = time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 4*n.cfg.Heartbeat+50*time.Millisecond)
		rep, err := n.tr.AppendEntries(ctx, peer, args)
		cancel()
		if err != nil {
			select {
			case <-time.After(n.cfg.Heartbeat / 2):
			case <-n.stopCh:
				return
			}
			continue
		}

		n.mu.Lock()
		if n.stopped || n.role != Leader || n.term != term {
			n.mu.Unlock()
			return
		}
		if rep.Term > n.term {
			n.becomeFollowerLocked(rep.Term)
			n.mu.Unlock()
			return
		}
		if rep.Success {
			m := prev + int64(len(args.Entries))
			if m > n.matchIndex[peer] {
				n.matchIndex[peer] = m
			}
			if n.nextIndex[peer] < n.matchIndex[peer]+1 {
				n.nextIndex[peer] = n.matchIndex[peer] + 1
			}
			if commit > n.lastSentCommit[peer] {
				n.lastSentCommit[peer] = commit
			}
			n.ackSent[peer] = lastSend
			n.advanceCommitLocked()
		} else {
			ni := rep.ConflictIndex
			if rep.ConflictTerm > 0 {
				for i := n.log.LastIndex(); i >= 1; i-- {
					t := n.log.Term(i)
					if t == rep.ConflictTerm {
						ni = i + 1
						break
					}
					if t < rep.ConflictTerm {
						break
					}
				}
			}
			if ni < n.matchIndex[peer]+1 {
				ni = n.matchIndex[peer] + 1
			}
			if ni < 1 {
				ni = 1
			}
			n.nextIndex[peer] = ni
			n.ackSent[peer] = lastSend // a reply, even a rejection, proves contact
		}
		n.mu.Unlock()
	}
}

// advanceCommitLocked commits the highest index replicated on a majority,
// provided it belongs to the current term (Raft §5.4.2).
func (n *Node) advanceCommitLocked() {
	if n.role != Leader {
		return
	}
	m := make([]int64, 0, len(n.cfg.Peers)+1)
	m = append(m, n.selfMatch)
	for _, p := range n.cfg.Peers {
		m = append(m, n.matchIndex[p])
	}
	sort.Slice(m, func(i, j int) bool { return m[i] > m[j] })
	N := m[n.quorum()-1]
	if N > n.commitIndex && n.log.Term(N) == n.term {
		n.commitIndex = N
		n.applyCond.Broadcast()
		n.kickAllLocked() // propagate the new commit index promptly
	}
}

// selfSyncLoop tracks the local log's durable index; the leader counts itself
// toward a quorum only for entries that are durable on its own disk.
func (n *Node) selfSyncLoop() {
	defer n.wg.Done()
	for {
		select {
		case <-n.stopCh:
			return
		case <-n.log.DurableNotify():
		}
		d := n.log.DurableIndex()
		n.mu.Lock()
		n.selfMatch = d
		n.advanceCommitLocked()
		n.mu.Unlock()
	}
}

// quorumContactLocked reports whether a majority (including self) was
// acknowledged within the window.
func (n *Node) quorumContactLocked(now time.Time, window time.Duration) bool {
	if len(n.cfg.Peers) == 0 {
		return true
	}
	c := 1
	for _, p := range n.cfg.Peers {
		if t, ok := n.ackSent[p]; ok && now.Sub(t) < window {
			c++
		}
	}
	return c >= n.quorum()
}

// leaseValidLocked: the leader may serve linearizable reads locally while a
// majority acknowledged a message sent less than leaseDur ago. Followers
// ignore vote requests for ElectionMin after hearing from a leader, so no new
// leader can be elected within that window; leaseDur is a fraction of it to
// absorb clock-rate drift.
func (n *Node) leaseValidLocked(now time.Time) bool {
	if n.role != Leader {
		return false
	}
	if len(n.cfg.Peers) == 0 {
		return true
	}
	return n.quorumContactLocked(now, n.leaseDur())
}

func (n *Node) leaseDur() time.Duration { return n.cfg.ElectionMin * 6 / 10 }

// ---- apply loop -------------------------------------------------------

func (n *Node) applyLoop() {
	defer n.wg.Done()
	n.mu.Lock()
	defer n.mu.Unlock()
	for {
		for n.lastApplied >= n.commitIndex && !n.stopped {
			n.applyCond.Wait()
		}
		if n.stopped {
			return
		}
		lo, hi := n.lastApplied+1, n.commitIndex
		if hi-lo > 255 {
			hi = lo + 255
		}
		n.mu.Unlock()
		ents := n.log.Slice(lo, hi+1)
		for _, e := range ents {
			if n.cfg.Apply != nil {
				n.cfg.Apply(e)
			}
		}
		n.mu.Lock()
		n.lastApplied = hi
		close(n.appliedCh)
		n.appliedCh = make(chan struct{})
	}
}

// ---- RPC handlers -----------------------------------------------------

func (n *Node) HandleRequestVote(a *RequestVoteArgs) (*RequestVoteReply, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	now := time.Now()
	rep := &RequestVoteReply{Term: n.term}

	// Leader stickiness (Raft thesis §4.2.3): while we believe a leader is
	// alive, ignore candidates entirely, without even adopting their term.
	if n.role == Leader && n.quorumContactLocked(now, n.cfg.ElectionMin) {
		return rep, nil
	}
	if n.role != Leader && n.leader != "" && now.Sub(n.lastHeard) < n.cfg.ElectionMin {
		return rep, nil
	}
	if a.Term < n.term {
		return rep, nil
	}
	if a.Term > n.term {
		n.becomeFollowerLocked(a.Term)
		rep.Term = n.term
	}
	upToDate := a.LastLogTerm > n.log.LastTerm() ||
		(a.LastLogTerm == n.log.LastTerm() && a.LastLogIndex >= n.log.LastIndex())
	if (n.votedFor == "" || n.votedFor == a.CandidateID) && upToDate {
		n.votedFor = a.CandidateID
		n.persistLocked() // durable before the vote leaves this node
		n.resetElectionDeadlineLocked()
		rep.Granted = true
	}
	return rep, nil
}

func (n *Node) HandleAppendEntries(a *AppendEntriesArgs) (*AppendEntriesReply, error) {
	n.mu.Lock()
	rep := &AppendEntriesReply{Term: n.term}
	if a.Term < n.term {
		n.mu.Unlock()
		return rep, nil
	}
	if a.Term > n.term || n.role != Follower {
		n.becomeFollowerLocked(a.Term)
	}
	rep.Term = n.term
	n.leader = a.LeaderID
	n.lastHeard = time.Now()
	n.resetElectionDeadlineLocked()

	last := n.log.LastIndex()
	if a.PrevLogIndex > last {
		rep.ConflictIndex = last + 1
		n.mu.Unlock()
		return rep, nil
	}
	if a.PrevLogIndex > 0 {
		if t := n.log.Term(a.PrevLogIndex); t != a.PrevLogTerm {
			rep.ConflictTerm = t
			i := a.PrevLogIndex
			for i > 1 && n.log.Term(i-1) == t {
				i--
			}
			rep.ConflictIndex = i
			n.mu.Unlock()
			return rep, nil
		}
	}

	// Skip entries we already have; truncate at the first real conflict.
	i := 0
	for ; i < len(a.Entries); i++ {
		e := a.Entries[i]
		if e.Index != a.PrevLogIndex+1+int64(i) {
			n.mu.Unlock()
			return rep, nil // malformed batch; reject
		}
		if e.Index > n.log.LastIndex() {
			break
		}
		if n.log.Term(e.Index) == e.Term {
			continue
		}
		if e.Index <= n.commitIndex {
			// Would overwrite a committed entry: a safety violation upstream.
			n.cfg.Logf("[%s] REFUSING to truncate committed entry %d", n.cfg.ID, e.Index)
			n.mu.Unlock()
			return rep, nil
		}
		if err := n.log.Truncate(e.Index); err != nil {
			n.mu.Unlock()
			return nil, err
		}
		break
	}
	if i < len(a.Entries) {
		if err := n.log.Append(a.Entries[i:]...); err != nil {
			n.mu.Unlock()
			return nil, err
		}
	}
	lastNew := a.PrevLogIndex + int64(len(a.Entries))
	// Advance commit only up to entries verified to match the leader's log.
	if a.LeaderCommit > n.commitIndex {
		c := a.LeaderCommit
		if lastNew < c {
			c = lastNew
		}
		if c > n.commitIndex {
			n.commitIndex = c
			n.applyCond.Broadcast()
		}
	}
	rep.Success = true
	n.mu.Unlock()

	// A follower must not acknowledge entries before they are durable (under
	// the log's policy). Wait outside n.mu so a slow fsync doesn't block the
	// node; concurrent appends share the same group-committed fsync.
	if len(a.Entries) > 0 {
		if err := n.log.AwaitDurable(lastNew); err != nil {
			return nil, err
		}
	}
	return rep, nil
}

func (n *Node) HandleReadIndex(a *ReadIndexArgs) (*ReadIndexReply, error) {
	if n.cfg.ReadIndex == nil {
		return &ReadIndexReply{Err: "read index not supported"}, nil
	}
	idx, err := n.cfg.ReadIndex(a.Payload)
	if err != nil {
		return &ReadIndexReply{Err: err.Error()}, nil
	}
	return &ReadIndexReply{Index: idx}, nil
}

// ---- client-facing API ------------------------------------------------

// Propose appends data to the log if this node is the leader. register, if
// non-nil, runs with the entry's (index, term) before the entry can possibly
// be applied, so callers can attach completion state without a race.
func (n *Node) Propose(data []byte, register func(index, term int64)) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.stopped {
		return ErrStopped
	}
	if n.role != Leader {
		return &NotLeaderError{Leader: n.leader}
	}
	idx := n.log.LastIndex() + 1
	if err := n.log.Append(wal.Entry{Index: idx, Term: n.term, Data: data}); err != nil {
		return err
	}
	if register != nil {
		register(idx, n.term)
	}
	n.kickAllLocked()
	return nil
}

// LeaderReady reports whether this node can serve linearizable reads from its
// local state right now: it is the leader, its lease is valid, and it has
// applied everything up to and including its term's no-op.
func (n *Node) LeaderReady() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.role == Leader && n.termStartIdx > 0 && n.lastApplied >= n.termStartIdx &&
		n.leaseValidLocked(time.Now())
}

// Leader returns the ID of the node this node believes is the leader.
func (n *Node) Leader() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.leader
}

func (n *Node) CommitIndex() int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.commitIndex
}

func (n *Node) LastApplied() int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.lastApplied
}

// WaitApplied blocks until the local state machine has applied index.
func (n *Node) WaitApplied(ctx context.Context, index int64) error {
	for {
		n.mu.Lock()
		if n.lastApplied >= index {
			n.mu.Unlock()
			return nil
		}
		ch := n.appliedCh
		n.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		case <-n.stopCh:
			return ErrStopped
		}
	}
}

// RequestReadIndex asks another node (the leader) for a read index.
func (n *Node) RequestReadIndex(ctx context.Context, to string, payload []byte) (int64, error) {
	rep, err := n.tr.ReadIndex(ctx, to, &ReadIndexArgs{Payload: payload})
	if err != nil {
		return 0, err
	}
	if rep.Err != "" {
		return 0, &RemoteError{Msg: rep.Err}
	}
	return rep.Index, nil
}

// RemoteError wraps an error string returned by a peer.
type RemoteError struct{ Msg string }

func (e *RemoteError) Error() string { return e.Msg }

type Status struct {
	ID          string
	Role        Role
	Term        int64
	Leader      string
	CommitIndex int64
	LastApplied int64
	LastIndex   int64
	Elections   int64
}

func (n *Node) Status() Status {
	n.mu.Lock()
	defer n.mu.Unlock()
	return Status{
		ID: n.cfg.ID, Role: n.role, Term: n.term, Leader: n.leader,
		CommitIndex: n.commitIndex, LastApplied: n.lastApplied,
		LastIndex: n.log.LastIndex(), Elections: n.elections.Load(),
	}
}
