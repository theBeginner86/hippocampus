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

// Package server speaks the RESP wire protocol on top of the engine.
package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/thebeginner86/hippocampus/internal/consensus/raft"
	"github.com/thebeginner86/hippocampus/internal/engine"
	"github.com/thebeginner86/hippocampus/internal/node"
	"github.com/thebeginner86/hippocampus/resp"
)

type Server struct {
	nd          *node.Node
	nodeID      string
	clientAddrs map[string]string // node ID -> client address, for NOTLEADER hints

	mu    sync.Mutex
	ln    net.Listener
	conns map[net.Conn]struct{}
	wg    sync.WaitGroup
}

func New(nd *node.Node, nodeID string, clientAddrs map[string]string) *Server {
	return &Server{nd: nd, nodeID: nodeID, clientAddrs: clientAddrs, conns: map[net.Conn]struct{}{}}
}

// Serve accepts connections until the listener is closed.
func (s *Server) Serve(ln net.Listener) error {
	s.mu.Lock()
	s.ln = ln
	s.mu.Unlock()
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		if tc, ok := c.(*net.TCPConn); ok {
			tc.SetNoDelay(true)
		}
		s.mu.Lock()
		s.conns[c] = struct{}{}
		s.mu.Unlock()
		s.wg.Add(1)
		go s.handle(c)
	}
}

// Close stops accepting and closes all client connections.
func (s *Server) Close() {
	s.mu.Lock()
	if s.ln != nil {
		s.ln.Close()
	}
	for c := range s.conns {
		c.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func errValue(msg string) *resp.Value { return &resp.Value{Type: "error", String: msg} }
func okValue() *resp.Value            { return &resp.Value{Type: "string", String: "OK"} }

func (s *Server) handle(c net.Conn) {
	defer s.wg.Done()
	defer func() {
		c.Close()
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
	}()
	// One reader and one writer for the life of the connection. (The original
	// code built a new buffered reader per request, which discarded any
	// pipelined bytes already read ahead.)
	rd := resp.NewResp(c)
	bw := bufio.NewWriterSize(c, 64*1024)
	for {
		req, err := rd.Read()
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && !strings.Contains(err.Error(), "use of closed") {
				bw.Write(errValue("ERR protocol error: " + err.Error()).Marshal())
				bw.Flush()
			}
			return
		}
		var reply *resp.Value
		quit := false
		if req.Type != "array" || len(req.Array) == 0 {
			reply = errValue("ERR expected a command array")
		} else {
			reply, quit = s.dispatch(req.Array)
		}
		bw.Write(reply.Marshal())
		// Hold the flush while more pipelined requests are already buffered.
		if rd.Buffered() == 0 || quit {
			if err := bw.Flush(); err != nil {
				return
			}
		}
		if quit {
			return
		}
	}
}

func bulkArgs(a []resp.Value) []string {
	out := make([]string, len(a))
	for i := range a {
		out[i] = a[i].Bulk
	}
	return out
}

func arity(cmd string, args []string, n int) *resp.Value {
	if len(args) != n {
		return errValue(fmt.Sprintf("ERR wrong number of arguments for '%s' command", strings.ToLower(cmd)))
	}
	return nil
}

func (s *Server) dispatch(arr []resp.Value) (*resp.Value, bool) {
	cmd := strings.ToUpper(arr[0].Bulk)
	args := bulkArgs(arr[1:])
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	switch cmd {
	case "PING":
		if len(args) == 1 {
			return &resp.Value{Type: "bulk", Bulk: args[0]}, false
		}
		return &resp.Value{Type: "string", String: "PONG"}, false
	case "QUIT":
		return okValue(), true
	case "SET":
		if e := arity(cmd, args, 2); e != nil {
			return e, false
		}
		return s.write(ctx, engine.Op{Kind: engine.KSet, Key: args[0], Value: args[1]}), false
	case "DEL":
		if e := arity(cmd, args, 1); e != nil {
			return e, false
		}
		return s.write(ctx, engine.Op{Kind: engine.KDel, Key: args[0]}), false
	case "HSET":
		if e := arity(cmd, args, 3); e != nil {
			return e, false
		}
		return s.write(ctx, engine.Op{Kind: engine.KHSet, Key: args[0], Field: args[1], Value: args[2]}), false
	case "HDEL":
		if e := arity(cmd, args, 2); e != nil {
			return e, false
		}
		return s.write(ctx, engine.Op{Kind: engine.KHDel, Key: args[0], Field: args[1]}), false
	case "GET":
		if e := arity(cmd, args, 1); e != nil {
			return e, false
		}
		return s.read(ctx, engine.Op{Kind: engine.KGet, Key: args[0]}), false
	case "HGET":
		if e := arity(cmd, args, 2); e != nil {
			return e, false
		}
		return s.read(ctx, engine.Op{Kind: engine.KHGet, Key: args[0], Field: args[1]}), false
	case "HGETALL":
		if e := arity(cmd, args, 1); e != nil {
			return e, false
		}
		return s.read(ctx, engine.Op{Kind: engine.KHGetAll, Key: args[0]}), false
	case "GETALL":
		if e := arity(cmd, args, 0); e != nil {
			return e, false
		}
		return s.read(ctx, engine.Op{Kind: engine.KGetAll}), false
	case "INFO":
		return &resp.Value{Type: "bulk", Bulk: s.info()}, false
	case "COMMAND", "CONFIG", "CLIENT", "SELECT":
		// Benchmark tools and client libraries probe these on connect.
		if cmd == "SELECT" || cmd == "CLIENT" {
			return okValue(), false
		}
		return &resp.Value{Type: "array", Array: []resp.Value{}}, false
	}
	return errValue(fmt.Sprintf("ERR unknown command '%s'", arr[0].Bulk)), false
}

func (s *Server) write(ctx context.Context, op engine.Op) *resp.Value {
	if err := s.nd.Engine.Write(ctx, op); err != nil {
		return s.errReply(err)
	}
	return okValue()
}

func (s *Server) read(ctx context.Context, op engine.Op) *resp.Value {
	r, err := s.nd.Engine.Read(ctx, op)
	if err != nil {
		return s.errReply(err)
	}
	if !r.Found {
		if op.Kind == engine.KGetAll {
			return &resp.Value{Type: "array", Array: []resp.Value{}}
		}
		return &resp.Value{Type: "null"}
	}
	if r.Pairs != nil {
		out := make([]resp.Value, 0, 2*len(r.Pairs))
		for _, kv := range r.Pairs {
			out = append(out, resp.Value{Type: "bulk", Bulk: kv[0]}, resp.Value{Type: "bulk", Bulk: kv[1]})
		}
		return &resp.Value{Type: "array", Array: out}
	}
	return &resp.Value{Type: "bulk", Bulk: r.Value}
}

func (s *Server) errReply(err error) *resp.Value {
	var nl *raft.NotLeaderError
	switch {
	case errors.As(err, &nl):
		if nl.Leader == "" {
			return errValue("NOLEADER no leader is currently known, retry shortly")
		}
		return errValue(fmt.Sprintf("NOTLEADER %s %s", nl.Leader, s.clientAddrs[nl.Leader]))
	case errors.Is(err, engine.ErrLeaderNotReady):
		return errValue("TRYAGAIN " + err.Error())
	}
	return errValue("ERR " + err.Error())
}

func (s *Server) info() string {
	rs := s.nd.Raft.Status()
	es := s.nd.Engine.Stats()
	ws := s.nd.Log.Stats()
	lines := []string{
		"# Server",
		"node_id:" + s.nodeID,
		"role:" + rs.Role.String(),
		fmt.Sprintf("term:%d", rs.Term),
		"leader:" + rs.Leader,
		fmt.Sprintf("commit_index:%d", rs.CommitIndex),
		fmt.Sprintf("last_applied:%d", rs.LastApplied),
		fmt.Sprintf("last_log_index:%d", rs.LastIndex),
		fmt.Sprintf("elections:%d", rs.Elections),
		"cluster_enabled:0",
		"# Engine",
		fmt.Sprintf("ops_submitted:%d", es.OpsSubmitted),
		fmt.Sprintf("ops_logged:%d", es.OpsLogged),
		fmt.Sprintf("ops_coalesced:%d", es.OpsCoalesced),
		fmt.Sprintf("batches:%d", es.Batches),
		fmt.Sprintf("payload_bytes:%d", es.PayloadBytes),
		fmt.Sprintf("applied_entries:%d", es.AppliedEntries),
		fmt.Sprintf("applied_ops:%d", es.AppliedOps),
		fmt.Sprintf("leader_reads:%d", es.LeaderReads),
		fmt.Sprintf("follower_reads:%d", es.FollowerReads),
		fmt.Sprintf("follower_reads_waited:%d", es.FollowerWaited),
		fmt.Sprintf("follower_wait_ns:%d", es.FollowerWaitNs),
		fmt.Sprintf("follower_readindex_rpc_ns:%d", es.FollowerRPCNs),
		"# Persistence",
		"fsync_policy:" + s.nd.Log.Policy().String(),
		fmt.Sprintf("wal_appends:%d", ws.Appends),
		fmt.Sprintf("wal_entries:%d", ws.Entries),
		fmt.Sprintf("wal_bytes:%d", ws.BytesWritten),
		fmt.Sprintf("wal_fsyncs:%d", ws.Fsyncs),
	}
	return strings.Join(lines, "\r\n") + "\r\n"
}
