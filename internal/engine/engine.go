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

package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/thebeginner86/hippocampus/internal/consensus/raft"
	"github.com/thebeginner86/hippocampus/internal/security"
	"github.com/thebeginner86/hippocampus/internal/wal"
)

var (
	// ErrOverwritten: a different leader's entry took this entry's log slot, so
	// the write definitely did NOT happen.
	ErrOverwritten = errors.New("write not applied: entry overwritten by a new leader")
	// ErrLeadershipLost: leadership changed while the write was in flight, so
	// it may or may not have been committed.
	ErrLeadershipLost = errors.New("leadership lost before the write was confirmed; outcome unknown")
	ErrLeaderNotReady = errors.New("leader not ready for linearizable reads (no valid lease yet); retry")
	ErrClosed         = errors.New("engine closed")
)

type Config struct {
	Security *security.Security

	// Coalesce drops writes superseded by a later write to the same scope in
	// the same batch before they reach the log.
	Coalesce bool
	// MaxBatch caps operations per log entry (default 512).
	MaxBatch int
	// MaxInflight bounds proposed-but-unapplied entries (default 2). While the
	// limit is reached, arriving writes queue and become the next batch, so
	// batches grow with load: this is group commit at the proposal layer.
	MaxInflight int
	// BatchLinger optionally waits this long for more writes before closing a
	// batch (default 0: purely load-driven batching).
	BatchLinger time.Duration

	// FollowerReads lets non-leaders serve linearizable reads by fetching a
	// read index from the leader. ReadScope sets how fine-grained that index is.
	FollowerReads bool
	ReadScope     ScopeMode

	// WriteTimeout bounds how long a client waits for a write (default 5s).
	WriteTimeout time.Duration
}

type Stats struct {
	OpsSubmitted   int64 // writes accepted from clients
	OpsLogged      int64 // writes that reached the log (after coalescing)
	OpsCoalesced   int64 // OpsSubmitted - OpsLogged
	Batches        int64 // log entries proposed
	PayloadBytes   int64 // bytes of proposed entry payloads
	LeaderReads    int64
	FollowerReads  int64
	FollowerWaited int64 // follower reads that had to wait for apply
	FollowerWaitNs int64 // total ns spent waiting for apply
	FollowerRPCNs  int64 // total ns spent fetching the read index
	AppliedEntries int64
	AppliedOps     int64
}

type request struct {
	op   Op
	done chan error
}

type pendingEntry struct {
	term int64
	reqs []*request
}

type Engine struct {
	cfg   Config
	node  *raft.Node
	store *Store
	tbl   *scopeTable

	queue    chan *request
	inflight chan struct{}
	stop     chan struct{}
	wg       sync.WaitGroup

	mu      sync.Mutex
	pending map[int64]*pendingEntry

	st Stats
}

func New(cfg Config) *Engine {
	if cfg.MaxBatch <= 0 {
		cfg.MaxBatch = 512
	}
	if cfg.MaxInflight <= 0 {
		cfg.MaxInflight = 2
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = 5 * time.Second
	}
	return &Engine{
		cfg: cfg, store: NewStore(), tbl: newScopeTable(),
		queue:    make(chan *request, 8192),
		inflight: make(chan struct{}, cfg.MaxInflight),
		stop:     make(chan struct{}),
		pending:  map[int64]*pendingEntry{},
	}
}

// SetNode attaches the Raft node (created after the engine, since the node's
// apply callback is the engine's).
func (e *Engine) SetNode(n *raft.Node) { e.node = n }

// Start launches the batcher.
func (e *Engine) Start() {
	e.wg.Add(1)
	go e.batchLoop()
}

func (e *Engine) Close() {
	select {
	case <-e.stop:
		return
	default:
		close(e.stop)
	}
	e.wg.Wait()
	e.failAll(ErrClosed)
}

func (e *Engine) Stats() Stats {
	return Stats{
		OpsSubmitted:   atomic.LoadInt64(&e.st.OpsSubmitted),
		OpsLogged:      atomic.LoadInt64(&e.st.OpsLogged),
		OpsCoalesced:   atomic.LoadInt64(&e.st.OpsCoalesced),
		Batches:        atomic.LoadInt64(&e.st.Batches),
		PayloadBytes:   atomic.LoadInt64(&e.st.PayloadBytes),
		LeaderReads:    atomic.LoadInt64(&e.st.LeaderReads),
		FollowerReads:  atomic.LoadInt64(&e.st.FollowerReads),
		FollowerWaited: atomic.LoadInt64(&e.st.FollowerWaited),
		FollowerWaitNs: atomic.LoadInt64(&e.st.FollowerWaitNs),
		FollowerRPCNs:  atomic.LoadInt64(&e.st.FollowerRPCNs),
		AppliedEntries: atomic.LoadInt64(&e.st.AppliedEntries),
		AppliedOps:     atomic.LoadInt64(&e.st.AppliedOps),
	}
}

// ---- write path -------------------------------------------------------

// Write submits one write and blocks until it is committed and applied.
func (e *Engine) Write(ctx context.Context, op Op) error {
	if !op.Kind.IsWrite() {
		return fmt.Errorf("engine: %v is not a write", op.Kind)
	}
	if op.Kind == KSet || op.Kind == KHSet {
		sealed, err := e.cfg.Security.Seal(op.Value, op.aad())
		if err != nil {
			return err
		}
		op.Value = sealed
	} else {
		op.Value = ""
	}
	if _, has := ctx.Deadline(); !has {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.cfg.WriteTimeout)
		defer cancel()
	}
	r := &request{op: op, done: make(chan error, 1)}
	select {
	case e.queue <- r:
	case <-ctx.Done():
		return ctx.Err()
	case <-e.stop:
		return ErrClosed
	}
	select {
	case err := <-r.done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("%w (timed out waiting for commit; outcome unknown)", ctx.Err())
	case <-e.stop:
		return ErrClosed
	}
}

func (e *Engine) batchLoop() {
	defer e.wg.Done()
	for {
		var first *request
		select {
		case first = <-e.queue:
		case <-e.stop:
			return
		}
		batch := []*request{first}
		if e.cfg.BatchLinger > 0 {
			timer := time.NewTimer(e.cfg.BatchLinger)
		linger:
			for len(batch) < e.cfg.MaxBatch {
				select {
				case r := <-e.queue:
					batch = append(batch, r)
				case <-timer.C:
					break linger
				case <-e.stop:
					timer.Stop()
					return
				}
			}
			timer.Stop()
		}
		// Wait for a pipeline slot. While blocked here, new writes pile up in
		// the queue and are swept into this batch below: the busier (or the
		// slower the disk/network), the larger and more coalescible the batch.
		select {
		case e.inflight <- struct{}{}:
		case <-e.stop:
			for _, r := range batch {
				r.done <- ErrClosed
			}
			return
		}
	drain:
		for len(batch) < e.cfg.MaxBatch {
			select {
			case r := <-e.queue:
				batch = append(batch, r)
			default:
				break drain
			}
		}
		e.propose(batch)
	}
}

func (e *Engine) propose(batch []*request) {
	ops := make([]Op, len(batch))
	for i, r := range batch {
		ops[i] = r.op
	}
	if e.cfg.Coalesce {
		ops = coalesce(ops)
	}
	data := encodeBatch(ops)
	atomic.AddInt64(&e.st.OpsSubmitted, int64(len(batch)))
	atomic.AddInt64(&e.st.OpsLogged, int64(len(ops)))
	atomic.AddInt64(&e.st.OpsCoalesced, int64(len(batch)-len(ops)))
	atomic.AddInt64(&e.st.Batches, 1)
	atomic.AddInt64(&e.st.PayloadBytes, int64(len(data)))

	err := e.node.Propose(data, func(idx, term int64) {
		e.mu.Lock()
		e.pending[idx] = &pendingEntry{term: term, reqs: batch}
		e.mu.Unlock()
	})
	if err != nil {
		<-e.inflight
		for _, r := range batch {
			r.done <- err
		}
	}
}

// OnRoleChange must be passed to the Raft node. When this node stops being
// leader, writes still waiting for confirmation are failed (their outcome is
// unknown: a new leader may yet commit them).
func (e *Engine) OnRoleChange(role raft.Role, term int64) {
	if role != raft.Leader {
		e.failAll(ErrLeadershipLost)
	}
}

func (e *Engine) failAll(err error) {
	e.mu.Lock()
	pend := e.pending
	e.pending = map[int64]*pendingEntry{}
	e.mu.Unlock()
	for _, p := range pend {
		for _, r := range p.reqs {
			r.done <- err
		}
		select {
		case <-e.inflight:
		default:
		}
	}
}

// Apply is the Raft apply callback: called for every committed entry, in log
// order, on a single goroutine.
func (e *Engine) Apply(ent wal.Entry) {
	if len(ent.Data) == 0 {
		return // leader no-op
	}
	ops, err := decodeBatch(ent.Data)
	if err != nil {
		panic(fmt.Sprintf("engine: committed entry %d is undecodable: %v", ent.Index, err))
	}
	for _, o := range ops {
		// Advance the scope table BEFORE the write is acknowledged: a read
		// that starts after the ack must see an index >= this entry's.
		for _, s := range opSlots(o) {
			atomic.StoreInt64(&e.tbl.slots[s], ent.Index)
		}
		e.store.apply(o)
	}
	atomic.AddInt64(&e.st.AppliedEntries, 1)
	atomic.AddInt64(&e.st.AppliedOps, int64(len(ops)))

	e.mu.Lock()
	p := e.pending[ent.Index]
	delete(e.pending, ent.Index)
	e.mu.Unlock()
	if p == nil {
		return // entry proposed by a previous leader / already failed
	}
	var res error
	if p.term != ent.Term {
		res = ErrOverwritten
	}
	for _, r := range p.reqs {
		r.done <- res
	}
	<-e.inflight
}

// ---- read path --------------------------------------------------------

type Result struct {
	Found bool
	Value string
	Pairs [][2]string // HGETALL / GETALL: flat (field,value) / (key,value) pairs
}

// Read serves a read command linearizably.
func (e *Engine) Read(ctx context.Context, op Op) (Result, error) {
	if op.Kind.IsWrite() {
		return Result{}, fmt.Errorf("engine: %v is not a read", op.Kind)
	}
	if e.node.LeaderReady() {
		atomic.AddInt64(&e.st.LeaderReads, 1)
		return e.localRead(op)
	}
	st := e.node.Status()
	if st.Role == raft.Leader {
		// Briefly wait for the lease/barrier instead of failing: it refreshes
		// every heartbeat.
		deadline := time.Now().Add(100 * time.Millisecond)
		for time.Now().Before(deadline) {
			if e.node.LeaderReady() {
				atomic.AddInt64(&e.st.LeaderReads, 1)
				return e.localRead(op)
			}
			select {
			case <-time.After(time.Millisecond):
			case <-ctx.Done():
				return Result{}, ctx.Err()
			}
		}
		return Result{}, ErrLeaderNotReady
	}
	if !e.cfg.FollowerReads {
		return Result{}, &raft.NotLeaderError{Leader: st.Leader}
	}
	return e.followerRead(ctx, op, st.Leader)
}

const (
	riGlobal byte = 0
	riSlot   byte = 1
)

// readPayload encodes what the follower needs the leader to bound.
func (e *Engine) readPayload(op Op) []byte {
	mode := e.cfg.ReadScope
	if op.Kind == KGetAll {
		mode = ScopeGlobal // a full scan has no single scope
	}
	if mode == ScopeGlobal {
		return []byte{riGlobal}
	}
	var s uint32
	switch op.Kind {
	case KGet:
		s = slotOf(nsStr, op.Key, "", true)
	case KHGetAll:
		s = slotOf(nsHash, op.Key, "", true)
	case KHGet:
		if mode == ScopeKey {
			s = slotOf(nsHash, op.Key, "", true)
		} else {
			s = slotOf(nsHash, op.Key, op.Field, false)
		}
	}
	b := make([]byte, 5)
	b[0] = riSlot
	binary.LittleEndian.PutUint32(b[1:], s)
	return b
}

// HandleReadIndex is the leader side of a follower read: it returns the index
// the follower must have applied before answering. Install it as the Raft
// node's ReadIndex hook.
//
// Why this is linearizable: a write is acknowledged only after the leader has
// applied it, and Apply advances the scope table before acknowledging. So any
// write acknowledged before the follower's read began is already reflected in
// the slot value returned here, and the follower waits until it has applied
// that index. A leader that has just been elected only answers once it has
// applied its term's no-op, which covers every entry an earlier leader could
// have acknowledged. The lease check (see raft.Node.LeaderReady) ensures this
// node is still the leader.
func (e *Engine) HandleReadIndex(payload []byte) (int64, error) {
	if !e.node.LeaderReady() {
		return 0, ErrLeaderNotReady
	}
	if len(payload) == 0 {
		return 0, errors.New("empty read-index payload")
	}
	switch payload[0] {
	case riGlobal:
		return e.node.CommitIndex(), nil
	case riSlot:
		if len(payload) != 5 {
			return 0, errors.New("bad read-index payload")
		}
		s := binary.LittleEndian.Uint32(payload[1:])
		if s >= uint32(len(e.tbl.slots)) {
			return 0, errors.New("bad slot")
		}
		return atomic.LoadInt64(&e.tbl.slots[s]), nil
	}
	return 0, errors.New("unknown read-index mode")
}

func (e *Engine) followerRead(ctx context.Context, op Op, leader string) (Result, error) {
	if leader == "" {
		return Result{}, raft.ErrNoLeader
	}
	t0 := time.Now()
	idx, err := e.node.RequestReadIndex(ctx, leader, e.readPayload(op))
	if err != nil {
		return Result{}, err
	}
	t1 := time.Now()
	atomic.AddInt64(&e.st.FollowerRPCNs, int64(t1.Sub(t0)))
	if e.node.LastApplied() < idx {
		if err := e.node.WaitApplied(ctx, idx); err != nil {
			return Result{}, err
		}
		atomic.AddInt64(&e.st.FollowerWaited, 1)
		atomic.AddInt64(&e.st.FollowerWaitNs, int64(time.Since(t1)))
	}
	atomic.AddInt64(&e.st.FollowerReads, 1)
	return e.localRead(op)
}

func (e *Engine) open(sealed string, o Op) (string, error) {
	return e.cfg.Security.Open(sealed, o.aad())
}

func (e *Engine) localRead(op Op) (Result, error) {
	switch op.Kind {
	case KGet:
		v, ok := e.store.get(op.Key)
		if !ok {
			return Result{}, nil
		}
		p, err := e.open(v, op)
		return Result{Found: true, Value: p}, err
	case KHGet:
		v, ok := e.store.hget(op.Key, op.Field)
		if !ok {
			return Result{}, nil
		}
		p, err := e.open(v, op)
		return Result{Found: true, Value: p}, err
	case KHGetAll:
		pairs, ok := e.store.hgetall(op.Key)
		if !ok {
			return Result{}, nil
		}
		out := make([][2]string, len(pairs))
		for i, kv := range pairs {
			p, err := e.open(kv[1], Op{Kind: KHSet, Key: op.Key, Field: kv[0]})
			if err != nil {
				return Result{}, err
			}
			out[i] = [2]string{kv[0], p}
		}
		return Result{Found: true, Pairs: out}, nil
	case KGetAll:
		pairs := e.store.getall()
		out := make([][2]string, len(pairs))
		for i, kv := range pairs {
			p, err := e.open(kv[1], Op{Kind: KSet, Key: kv[0]})
			if err != nil {
				return Result{}, err
			}
			out[i] = [2]string{kv[0], p}
		}
		return Result{Found: true, Pairs: out}, nil
	}
	return Result{}, fmt.Errorf("engine: unsupported read %v", op.Kind)
}
