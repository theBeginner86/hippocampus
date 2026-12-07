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

package raft

import (
	"context"
	"errors"
	"sync"
	"time"
)

// MemNetwork is an in-process transport with fault injection: partitions,
// node outages, and per-message latency. Tests and the benchmark harness use
// it to run multi-node clusters deterministically on one machine.
type MemNetwork struct {
	mu      sync.Mutex
	nodes   map[string]Handler
	blocked map[[2]string]bool
	down    map[string]bool
	latency time.Duration
}

var ErrUnreachable = errors.New("raft: peer unreachable")

func NewMemNetwork() *MemNetwork {
	return &MemNetwork{
		nodes:   map[string]Handler{},
		blocked: map[[2]string]bool{},
		down:    map[string]bool{},
	}
}

func (m *MemNetwork) Register(id string, h Handler) {
	m.mu.Lock()
	m.nodes[id] = h
	m.mu.Unlock()
}

// SetLatency sets the one-way delay applied to every message.
func (m *MemNetwork) SetLatency(d time.Duration) {
	m.mu.Lock()
	m.latency = d
	m.mu.Unlock()
}

// Isolate cuts all traffic to and from id.
func (m *MemNetwork) Isolate(id string) {
	m.mu.Lock()
	m.down[id] = true
	m.mu.Unlock()
}

// Block drops messages from one node to another (one direction).
func (m *MemNetwork) Block(from, to string) {
	m.mu.Lock()
	m.blocked[[2]string{from, to}] = true
	m.mu.Unlock()
}

// Heal removes every partition and outage.
func (m *MemNetwork) Heal() {
	m.mu.Lock()
	m.blocked = map[[2]string]bool{}
	m.down = map[string]bool{}
	m.mu.Unlock()
}

func (m *MemNetwork) route(ctx context.Context, from, to string) (Handler, error) {
	m.mu.Lock()
	h, ok := m.nodes[to]
	cut := !ok || m.down[from] || m.down[to] || m.blocked[[2]string{from, to}]
	lat := m.latency
	m.mu.Unlock()
	if cut {
		return nil, ErrUnreachable
	}
	if lat > 0 {
		select {
		case <-time.After(lat):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return h, nil
}

// Transport returns the client-side transport for node self.
func (m *MemNetwork) Transport(self string) Transport { return &memTransport{m: m, self: self} }

type memTransport struct {
	m    *MemNetwork
	self string
}

// call runs fn on the destination, then applies the reply-path delay/partition
// check, so a message can be delivered yet its reply lost (as on a real net).
func memCall[R any](t *memTransport, ctx context.Context, to string, fn func(Handler) (R, error)) (R, error) {
	var zero R
	h, err := t.m.route(ctx, t.self, to)
	if err != nil {
		return zero, err
	}
	type result struct {
		r   R
		err error
	}
	ch := make(chan result, 1)
	go func() {
		r, err := fn(h)
		ch <- result{r, err}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			return zero, res.err
		}
		if _, err := t.m.route(ctx, to, t.self); err != nil {
			return zero, err
		}
		return res.r, nil
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

func (t *memTransport) RequestVote(ctx context.Context, to string, a *RequestVoteArgs) (*RequestVoteReply, error) {
	c := *a
	return memCall(t, ctx, to, func(h Handler) (*RequestVoteReply, error) { return h.HandleRequestVote(&c) })
}

func (t *memTransport) AppendEntries(ctx context.Context, to string, a *AppendEntriesArgs) (*AppendEntriesReply, error) {
	c := *a
	return memCall(t, ctx, to, func(h Handler) (*AppendEntriesReply, error) { return h.HandleAppendEntries(&c) })
}

func (t *memTransport) ReadIndex(ctx context.Context, to string, a *ReadIndexArgs) (*ReadIndexReply, error) {
	c := *a
	return memCall(t, ctx, to, func(h Handler) (*ReadIndexReply, error) { return h.HandleReadIndex(&c) })
}
