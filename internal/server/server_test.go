package server_test

import (
	"bytes"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/thebeginner86/hippocampus/internal/consensus/raft"
	"github.com/thebeginner86/hippocampus/internal/engine"
	"github.com/thebeginner86/hippocampus/internal/node"
	"github.com/thebeginner86/hippocampus/internal/security"
	"github.com/thebeginner86/hippocampus/internal/server"
	"github.com/thebeginner86/hippocampus/internal/wal"
	"github.com/thebeginner86/hippocampus/resp"
)

type client struct {
	t  *testing.T
	c  net.Conn
	rd *resp.Resp
}

func dial(t *testing.T, addr string) *client {
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &client{t: t, c: c, rd: resp.NewResp(c)}
}

func cmdBytes(args ...string) []byte {
	arr := make([]resp.Value, len(args))
	for i, a := range args {
		arr[i] = resp.Value{Type: "bulk", Bulk: a}
	}
	return (&resp.Value{Type: "array", Array: arr}).Marshal()
}

func (c *client) send(args ...string) { c.c.Write(cmdBytes(args...)) }

func (c *client) do(args ...string) *resp.Value {
	c.t.Helper()
	c.send(args...)
	c.c.SetReadDeadline(time.Now().Add(8 * time.Second))
	v, err := c.rd.Read()
	if err != nil {
		c.t.Fatalf("%v: %v", args, err)
	}
	return v
}

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := l.Addr().String()
	l.Close()
	return a
}

func sec(t *testing.T) *security.Security {
	s, err := security.New([]byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func startSingle(t *testing.T) string {
	nd, err := node.Start(node.Options{
		ID: "n1", DataDir: t.TempDir(), Fsync: wal.No,
		Engine: engine.Config{Security: sec(t), Coalesce: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	srv := server.New(nd, "n1", nil)
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close(); nd.Stop() })
	deadline := time.Now().Add(3 * time.Second)
	for !nd.Raft.LeaderReady() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	return ln.Addr().String()
}

func isOK(v *resp.Value) bool { return v.Type == "string" && v.String == "OK" }

func TestServerCommands(t *testing.T) {
	c := dial(t, startSingle(t))
	if v := c.do("PING"); v.String != "PONG" {
		t.Fatalf("PING: %+v", v)
	}
	if v := c.do("ping", "hello"); v.Bulk != "hello" {
		t.Fatalf("PING msg: %+v", v)
	}
	if !isOK(c.do("set", "day", "THURSDAY")) { // commands are case-insensitive
		t.Fatal("SET")
	}
	if v := c.do("GET", "day"); v.Bulk != "THURSDAY" {
		t.Fatalf("GET: %+v", v)
	}
	if v := c.do("GET", "nope"); v.Type != "null" {
		t.Fatalf("GET missing: %+v", v)
	}
	c.do("HSET", "name", "first", "Claudio")
	c.do("HSET", "name", "last", "R")
	if v := c.do("HGET", "name", "first"); v.Bulk != "Claudio" {
		t.Fatalf("HGET: %+v", v)
	}
	v := c.do("HGETALL", "name")
	if len(v.Array) != 4 || v.Array[0].Bulk != "first" || v.Array[3].Bulk != "R" {
		t.Fatalf("HGETALL: %+v", v)
	}
	if !isOK(c.do("HDEL", "name", "first")) || c.do("HGET", "name", "first").Type != "null" {
		t.Fatal("HDEL")
	}
	if !isOK(c.do("DEL", "day")) || c.do("GET", "day").Type != "null" {
		t.Fatal("DEL")
	}
	c.do("SET", "a", "1")
	if v := c.do("GETALL"); len(v.Array) != 2 || v.Array[1].Bulk != "1" {
		t.Fatalf("GETALL: %+v", v)
	}
	info := c.do("INFO").Bulk
	for _, want := range []string{"role:leader", "ops_submitted:", "wal_fsyncs:", "fsync_policy:no", "ops_coalesced:"} {
		if !strings.Contains(info, want) {
			t.Errorf("INFO missing %q", want)
		}
	}
}

func TestServerErrors(t *testing.T) {
	c := dial(t, startSingle(t))
	if v := c.do("SET", "onlykey"); v.Type != "error" || !strings.Contains(v.String, "wrong number of arguments") {
		t.Fatalf("arity: %+v", v)
	}
	if v := c.do("FLY"); v.Type != "error" || !strings.Contains(v.String, "unknown command") {
		t.Fatalf("unknown: %+v", v)
	}
	// Garbage must produce an error reply and close the connection, not hang or panic.
	c2 := dial(t, startSingle(t))
	c2.c.Write([]byte("?this is not resp\r\n"))
	c2.c.SetReadDeadline(time.Now().Add(2 * time.Second))
	v, err := c2.rd.Read()
	if err != nil || v.Type != "error" {
		t.Fatalf("protocol error reply: %+v %v", v, err)
	}
}

// Regression: the original server created a new buffered reader for every
// request, discarding pipelined bytes that had already been read ahead.
func TestPipelining(t *testing.T) {
	c := dial(t, startSingle(t))
	var buf bytes.Buffer
	const n = 200
	for i := 0; i < n; i++ {
		buf.Write(cmdBytes("SET", fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i)))
	}
	for i := 0; i < n; i++ {
		buf.Write(cmdBytes("GET", fmt.Sprintf("k%d", i)))
	}
	c.c.Write(buf.Bytes()) // 400 requests in a single write
	c.c.SetReadDeadline(time.Now().Add(10 * time.Second))
	for i := 0; i < n; i++ {
		if v, err := c.rd.Read(); err != nil || !isOK(v) {
			t.Fatalf("SET %d: %+v %v", i, v, err)
		}
	}
	for i := 0; i < n; i++ {
		v, err := c.rd.Read()
		if err != nil || v.Bulk != fmt.Sprintf("v%d", i) {
			t.Fatalf("GET %d: %+v %v", i, v, err)
		}
	}
}

func TestLargeValue(t *testing.T) {
	c := dial(t, startSingle(t))
	big := strings.Repeat("0123456789abcdef", 1<<18) // 4 MiB
	if !isOK(c.do("SET", "big", big)) {
		t.Fatal("SET big")
	}
	if v := c.do("GET", "big"); v.Bulk != big {
		t.Fatalf("large value corrupted (%d bytes back)", len(v.Bulk))
	}
}

// Three nodes over real TCP sockets: Raft RPC, client protocol, redirects and
// linearizable follower reads.
func TestClusterOverTCP(t *testing.T) {
	ids := []string{"a", "b", "c"}
	rpcAddr, cliAddr := map[string]string{}, map[string]string{}
	for _, id := range ids {
		rpcAddr[id], cliAddr[id] = freeAddr(t), freeAddr(t)
	}
	nodes := map[string]*node.Node{}
	for _, id := range ids {
		var peers []string
		for _, p := range ids {
			if p != id {
				peers = append(peers, p)
			}
		}
		nd, err := node.Start(node.Options{
			ID: id, Peers: peers, DataDir: t.TempDir(), Fsync: wal.Always,
			Trans:       raft.NewRPCTransport(rpcAddr),
			ElectionMin: 150 * time.Millisecond, ElectionMax: 300 * time.Millisecond, Heartbeat: 40 * time.Millisecond,
			Engine: engine.Config{Security: sec(t), Coalesce: true, FollowerReads: true, ReadScope: engine.ScopeField},
		})
		if err != nil {
			t.Fatal(err)
		}
		rs, err := raft.ServeRPC(rpcAddr[id], nd.Raft)
		if err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", cliAddr[id])
		if err != nil {
			t.Fatal(err)
		}
		srv := server.New(nd, id, cliAddr)
		go srv.Serve(ln)
		nodes[id] = nd
		t.Cleanup(func() { srv.Close(); rs.Close(); nd.Stop() })
	}
	var leader string
	deadline := time.Now().Add(6 * time.Second)
	for leader == "" && time.Now().Before(deadline) {
		for id, nd := range nodes {
			if nd.Raft.LeaderReady() {
				leader = id
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if leader == "" {
		t.Fatal("no leader over TCP")
	}
	lc := dial(t, cliAddr[leader])
	for i := 0; i < 25; i++ {
		if !isOK(lc.do("HSET", "user:1", fmt.Sprintf("f%d", i%5), fmt.Sprintf("v%d", i))) {
			t.Fatal("HSET via leader")
		}
	}
	for _, id := range ids {
		if id == leader {
			continue
		}
		fc := dial(t, cliAddr[id])
		// Followers serve linearizable reads (FollowerReads enabled).
		for f := 0; f < 5; f++ {
			want := fmt.Sprintf("v%d", 20+f)
			if v := fc.do("HGET", "user:1", fmt.Sprintf("f%d", f)); v.Bulk != want {
				t.Fatalf("follower %s HGET f%d = %+v want %s", id, f, v, want)
			}
		}
		// ...but cannot take writes, and say where the leader is.
		v := fc.do("HSET", "user:1", "x", "y")
		if v.Type != "error" || !strings.HasPrefix(v.String, "NOTLEADER "+leader+" "+cliAddr[leader]) {
			t.Fatalf("redirect reply: %+v", v)
		}
	}
	if !strings.Contains(lc.do("INFO").Bulk, "role:leader") {
		t.Fatal("leader INFO")
	}
}
