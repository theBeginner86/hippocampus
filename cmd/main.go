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

package main

import (
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/thebeginner86/hippocampus/internal/config"
	"github.com/thebeginner86/hippocampus/internal/consensus/raft"
	"github.com/thebeginner86/hippocampus/internal/engine"
	"github.com/thebeginner86/hippocampus/internal/node"
	"github.com/thebeginner86/hippocampus/internal/security"
	"github.com/thebeginner86/hippocampus/internal/server"
	"github.com/thebeginner86/hippocampus/internal/wal"
)

func fatalf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
	os.Exit(1)
}

func main() {
	cfg, err := config.Load()
	if err != nil {
		fatalf("Failed to load configuration: %v", err)
	}
	fmt.Printf("Starting Hippocampus: %s\n", cfg)

	if err := os.MkdirAll(cfg.Storage.DataDir, 0o755); err != nil {
		fatalf("Failed to create data directory: %v", err)
	}

	clustered := cfg.IsClusterMode() && cfg.RAFT.Enabled
	if cfg.IsClusterMode() && !cfg.RAFT.Enabled {
		fmt.Println("WARNING: cluster mode with RAFT_ENABLED=false: running as a single node")
	}

	// Encryption key: explicit in cluster mode (all nodes must agree), generated
	// into the data directory for a single node.
	key, err := security.LoadKey(cfg.Engine.EncryptionKey, cfg.Storage.DataDir, !clustered)
	if err != nil {
		fatalf("%v", err)
	}
	sec, err := security.New(key)
	if err != nil {
		fatalf("%v", err)
	}
	policy, err := wal.ParsePolicy(cfg.Storage.AofFsyncPolicy)
	if err != nil {
		fatalf("%v", err)
	}
	scope, err := engine.ParseScopeMode(cfg.Engine.ReadScope)
	if err != nil {
		fatalf("%v", err)
	}

	opts := node.Options{
		ID:          cfg.NodeID,
		DataDir:     cfg.Storage.DataDir,
		Fsync:       policy,
		ElectionMin: time.Duration(cfg.RAFT.MinElectionTimeout) * time.Millisecond,
		ElectionMax: time.Duration(cfg.RAFT.MaxElectionTimeout) * time.Millisecond,
		Heartbeat:   time.Duration(cfg.RAFT.HeartbeatInterval) * time.Millisecond,
		Engine: engine.Config{
			Security:      sec,
			Coalesce:      cfg.Engine.Coalesce,
			MaxBatch:      cfg.Engine.MaxBatch,
			MaxInflight:   cfg.Engine.MaxInflight,
			BatchLinger:   cfg.Engine.BatchLinger,
			FollowerReads: cfg.Engine.FollowerReads,
			ReadScope:     scope,
		},
		Logf: func(f string, a ...any) { fmt.Printf(f+"\n", a...) },
	}

	clientAddrs := map[string]string{}
	if clustered {
		rpcAddrs := map[string]string{}
		for _, p := range cfg.Cluster.Peers {
			clientAddrs[p.NodeID] = net.JoinHostPort(p.Host, p.DataPort)
			if p.NodeID == cfg.NodeID {
				continue
			}
			opts.Peers = append(opts.Peers, p.NodeID)
			rpcAddrs[p.NodeID] = net.JoinHostPort(p.Host, p.RpcPort)
		}
		fmt.Printf("Initializing Raft cluster: this node %q, %d other peers\n", cfg.NodeID, len(opts.Peers))
		opts.Trans = raft.NewRPCTransport(rpcAddrs)
	} else {
		fmt.Println("Running in single-node mode")
	}

	nd, err := node.Start(opts)
	if err != nil {
		fatalf("Failed to start node: %v", err)
	}
	if clustered {
		srv, err := raft.ServeRPC(":"+cfg.RAFT.RpcPort, nd.Raft)
		if err != nil {
			fatalf("Failed to start Raft RPC listener: %v", err)
		}
		defer srv.Close()
		fmt.Printf("[RAFT] RPC listening on :%s\n", cfg.RAFT.RpcPort)
	}

	ln, err := net.Listen("tcp", ":"+cfg.Port)
	if err != nil {
		fatalf("Failed to listen: %v", err)
	}
	fmt.Printf("Listening on port :%s (fsync=%s, coalesce=%v, follower_reads=%v, read_scope=%s)\n",
		cfg.Port, policy, cfg.Engine.Coalesce, cfg.Engine.FollowerReads, scope)

	srv := server.New(nd, cfg.NodeID, clientAddrs)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		fmt.Println("\nShutting down...")
		srv.Close()
	}()
	if err := srv.Serve(ln); err != nil {
		fmt.Printf("Serve error: %v\n", err)
	}
	nd.Stop()
	fmt.Println("Stopped.")
}
