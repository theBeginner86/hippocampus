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

// Package node assembles one database node: WAL + Raft + engine. It is the
// single place where those pieces are wired together, shared by the server
// binary, the tests and the benchmark harness.
package node

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/thebeginner86/hippocampus/internal/consensus/raft"
	"github.com/thebeginner86/hippocampus/internal/engine"
	"github.com/thebeginner86/hippocampus/internal/wal"
)

type Options struct {
	ID      string
	Peers   []string // other node IDs; empty means a single-node group
	DataDir string
	Fsync   wal.Policy
	Trans   raft.Transport // may be nil for a single-node group

	ElectionMin time.Duration
	ElectionMax time.Duration
	Heartbeat   time.Duration

	Engine engine.Config // Security must be set
	Logf   func(format string, args ...any)

	// ApplyWrap, if set, wraps the state-machine apply callback. Tests and
	// benchmarks use it to inject a slow or stalled apply stage.
	ApplyWrap func(apply func(wal.Entry)) func(wal.Entry)
}

type Node struct {
	Raft   *raft.Node
	Engine *engine.Engine
	Log    *wal.Log
}

func Start(o Options) (*Node, error) {
	if err := os.MkdirAll(o.DataDir, 0o755); err != nil {
		return nil, err
	}
	l, err := wal.Open(filepath.Join(o.DataDir, "hippocampus.wal"), o.Fsync)
	if err != nil {
		return nil, fmt.Errorf("open wal: %w", err)
	}
	eng := engine.New(o.Engine)
	apply := eng.Apply
	if o.ApplyWrap != nil {
		apply = o.ApplyWrap(apply)
	}
	rn, err := raft.NewNode(raft.Config{
		ID: o.ID, Peers: o.Peers, Log: l,
		MetaPath:    filepath.Join(o.DataDir, "raft.meta"),
		Trans:       o.Trans,
		ElectionMin: o.ElectionMin, ElectionMax: o.ElectionMax, Heartbeat: o.Heartbeat,
		Apply:        apply,
		OnRoleChange: eng.OnRoleChange,
		ReadIndex:    eng.HandleReadIndex,
		Logf:         o.Logf,
	})
	if err != nil {
		l.Close()
		return nil, err
	}
	eng.SetNode(rn)
	eng.Start()
	rn.Start()
	return &Node{Raft: rn, Engine: eng, Log: l}, nil
}

// Stop shuts the node down in dependency order.
func (n *Node) Stop() {
	n.Engine.Close()
	n.Raft.Stop()
	n.Log.Close()
}
