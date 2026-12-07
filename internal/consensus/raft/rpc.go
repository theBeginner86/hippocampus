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
	"fmt"
	"net"
	"net/rpc"
	"sync"
	"time"
)

// ---- server -----------------------------------------------------------

type rpcService struct{ h Handler }

func (s *rpcService) RequestVote(a *RequestVoteArgs, r *RequestVoteReply) error {
	rep, err := s.h.HandleRequestVote(a)
	if err != nil {
		return err
	}
	*r = *rep
	return nil
}

func (s *rpcService) AppendEntries(a *AppendEntriesArgs, r *AppendEntriesReply) error {
	rep, err := s.h.HandleAppendEntries(a)
	if err != nil {
		return err
	}
	*r = *rep
	return nil
}

func (s *rpcService) ReadIndex(a *ReadIndexArgs, r *ReadIndexReply) error {
	rep, err := s.h.HandleReadIndex(a)
	if err != nil {
		return err
	}
	*r = *rep
	return nil
}

// RPCServer serves Raft RPCs over TCP using net/rpc. Each server has its own
// rpc.Server, so several nodes can coexist in one process (tests).
type RPCServer struct {
	ln net.Listener
}

func ServeRPC(addr string, h Handler) (*RPCServer, error) {
	srv := rpc.NewServer()
	if err := srv.RegisterName("Raft", &rpcService{h: h}); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go srv.ServeConn(c)
		}
	}()
	return &RPCServer{ln: ln}, nil
}

func (s *RPCServer) Addr() string { return s.ln.Addr().String() }
func (s *RPCServer) Close() error { return s.ln.Close() }

// ---- client -----------------------------------------------------------

// RPCTransport dials peers lazily and reconnects after any failure.
type RPCTransport struct {
	addrs map[string]string // node ID -> host:port of its Raft RPC listener

	mu    sync.Mutex
	conns map[string]*rpc.Client
}

func NewRPCTransport(addrs map[string]string) *RPCTransport {
	return &RPCTransport{addrs: addrs, conns: map[string]*rpc.Client{}}
}

func (t *RPCTransport) client(to string) (*rpc.Client, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if c := t.conns[to]; c != nil {
		return c, nil
	}
	addr, ok := t.addrs[to]
	if !ok {
		return nil, fmt.Errorf("raft: unknown peer %q", to)
	}
	conn, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err != nil {
		return nil, err
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		tc.SetNoDelay(true)
	}
	c := rpc.NewClient(conn)
	t.conns[to] = c
	return c, nil
}

func (t *RPCTransport) drop(to string, c *rpc.Client) {
	t.mu.Lock()
	if t.conns[to] == c {
		delete(t.conns, to)
	}
	t.mu.Unlock()
	c.Close()
}

func (t *RPCTransport) call(ctx context.Context, to, method string, args, reply any) error {
	c, err := t.client(to)
	if err != nil {
		return err
	}
	done := make(chan *rpc.Call, 1)
	c.Go("Raft."+method, args, reply, done)
	select {
	case call := <-done:
		if call.Error != nil {
			t.drop(to, c)
			return call.Error
		}
		return nil
	case <-ctx.Done():
		t.drop(to, c) // also fails the in-flight call so it can't write into reply later
		return ctx.Err()
	}
}

func (t *RPCTransport) RequestVote(ctx context.Context, to string, a *RequestVoteArgs) (*RequestVoteReply, error) {
	r := &RequestVoteReply{}
	if err := t.call(ctx, to, "RequestVote", a, r); err != nil {
		return nil, err
	}
	return r, nil
}

func (t *RPCTransport) AppendEntries(ctx context.Context, to string, a *AppendEntriesArgs) (*AppendEntriesReply, error) {
	r := &AppendEntriesReply{}
	if err := t.call(ctx, to, "AppendEntries", a, r); err != nil {
		return nil, err
	}
	return r, nil
}

func (t *RPCTransport) ReadIndex(ctx context.Context, to string, a *ReadIndexArgs) (*ReadIndexReply, error) {
	r := &ReadIndexReply{}
	if err := t.call(ctx, to, "ReadIndex", a, r); err != nil {
		return nil, err
	}
	return r, nil
}

// Close closes all peer connections.
func (t *RPCTransport) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, c := range t.conns {
		c.Close()
		delete(t.conns, id)
	}
}
