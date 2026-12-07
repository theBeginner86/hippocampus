package benchutil

import (
	"io"
	"net"
	"testing"
	"time"
)

func echoServer(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go io.Copy(c, c)
		}
	}()
	return ln.Addr().String()
}

func roundTrip(c net.Conn, msg string, wait time.Duration) (string, bool) {
	c.Write([]byte(msg))
	c.SetReadDeadline(time.Now().Add(wait))
	buf := make([]byte, len(msg))
	n, err := io.ReadFull(c, buf)
	return string(buf[:n]), err == nil
}

func TestProxyForwardsThenDrops(t *testing.T) {
	p, err := NewProxy(echoServer(t))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	c, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got, ok := roundTrip(c, "hello", time.Second); !ok || got != "hello" {
		t.Fatalf("forwarding: %q %v", got, ok)
	}
	p.SetDrop(true)
	if _, ok := roundTrip(c, "lost!", 300*time.Millisecond); ok {
		t.Fatal("traffic must be silently dropped during a partition")
	}
	// The connection is not torn down: a partition is silence, not an error.
	c.SetWriteDeadline(time.Now().Add(time.Second))
	if _, err := c.Write([]byte("x")); err != nil {
		t.Fatalf("write during partition should not error: %v", err)
	}
}

func TestProxyCloseUnblocks(t *testing.T) {
	p, _ := NewProxy(echoServer(t))
	c, _ := net.Dial("tcp", p.Addr())
	p.Close()
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("read should fail after the proxy closes")
	}
}
