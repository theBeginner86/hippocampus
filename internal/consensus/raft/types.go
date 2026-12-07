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
	"fmt"

	"github.com/thebeginner86/hippocampus/internal/wal"
)

type Role int

const (
	Follower Role = iota
	Candidate
	Leader
)

func (r Role) String() string {
	switch r {
	case Follower:
		return "follower"
	case Candidate:
		return "candidate"
	default:
		return "leader"
	}
}

type RequestVoteArgs struct {
	Term         int64
	CandidateID  string
	LastLogIndex int64
	LastLogTerm  int64
}

type RequestVoteReply struct {
	Term    int64
	Granted bool
}

type AppendEntriesArgs struct {
	Term         int64
	LeaderID     string
	PrevLogIndex int64
	PrevLogTerm  int64
	Entries      []wal.Entry
	LeaderCommit int64
}

type AppendEntriesReply struct {
	Term    int64
	Success bool
	// On failure, hints that let the leader skip back over a whole
	// conflicting term instead of probing one index at a time.
	ConflictIndex int64
	ConflictTerm  int64
}

// ReadIndexArgs carries an opaque payload from a follower to the leader. The
// payload is defined by the layer above (the engine); Raft only routes it.
type ReadIndexArgs struct{ Payload []byte }

type ReadIndexReply struct {
	Index int64
	Err   string
}

// Handler is the server side of the transport.
type Handler interface {
	HandleRequestVote(*RequestVoteArgs) (*RequestVoteReply, error)
	HandleAppendEntries(*AppendEntriesArgs) (*AppendEntriesReply, error)
	HandleReadIndex(*ReadIndexArgs) (*ReadIndexReply, error)
}

// Transport is the client side. Implementations: RPCTransport (net/rpc over
// TCP) and MemNetwork (in-process, with fault injection, for tests/benchmarks).
type Transport interface {
	RequestVote(ctx context.Context, to string, a *RequestVoteArgs) (*RequestVoteReply, error)
	AppendEntries(ctx context.Context, to string, a *AppendEntriesArgs) (*AppendEntriesReply, error)
	ReadIndex(ctx context.Context, to string, a *ReadIndexArgs) (*ReadIndexReply, error)
}

var (
	ErrStopped  = errors.New("raft: node stopped")
	ErrNoLeader = errors.New("raft: no known leader")
)

// NotLeaderError is returned by Propose on a non-leader.
type NotLeaderError struct{ Leader string }

func (e *NotLeaderError) Error() string {
	if e.Leader == "" {
		return "raft: not leader (no leader known)"
	}
	return fmt.Sprintf("raft: not leader (leader is %s)", e.Leader)
}
