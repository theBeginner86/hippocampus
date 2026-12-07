package resp

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestRoundTrip(t *testing.T) {
	big := strings.Repeat("x", 200_000)
	in := &Value{Type: "array", Array: []Value{
		{Type: "bulk", Bulk: "SET"},
		{Type: "bulk", Bulk: "k\r\nwith crlf"},
		{Type: "bulk", Bulk: big},
		{Type: "bulk", Bulk: ""},
	}}
	// OneByteReader forces maximally fragmented reads: the old reader used a
	// bare Read() for bulk payloads and corrupted values in this situation.
	rd := NewResp(iotest.OneByteReader(bytes.NewReader(in.Marshal())))
	out, err := rd.Read()
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Array) != 4 || out.Array[2].Bulk != big || out.Array[1].Bulk != "k\r\nwith crlf" || out.Array[3].Bulk != "" {
		t.Fatalf("round trip mismatch")
	}
}

func TestPipelining(t *testing.T) {
	var buf bytes.Buffer
	for i := 0; i < 3; i++ {
		buf.Write((&Value{Type: "array", Array: []Value{{Type: "bulk", Bulk: "PING"}}}).Marshal())
	}
	rd := NewResp(&buf)
	for i := 0; i < 3; i++ {
		if _, err := rd.Read(); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if _, err := rd.Read(); err != io.EOF {
		t.Fatalf("want EOF, got %v", err)
	}
}

func TestMalformed(t *testing.T) {
	for _, s := range []string{"?junk\r\n", "*2\r\n$3\r\nabc\r\n", "$3\r\nabcXY", "*notanumber\r\n", "$999999999999\r\n"} {
		if _, err := NewResp(strings.NewReader(s)).Read(); err == nil {
			t.Errorf("%q: expected error", s)
		}
	}
}

func TestErrorFallbackAndNull(t *testing.T) {
	if got := string((&Value{Type: "error", Bulk: "ERR boom"}).Marshal()); got != "-ERR boom\r\n" {
		t.Fatalf("got %q", got)
	}
	if got := string((&Value{Type: "null"}).Marshal()); got != "$-1\r\n" {
		t.Fatalf("got %q", got)
	}
	v, err := NewResp(strings.NewReader("$-1\r\n")).Read()
	if err != nil || v.Type != "null" {
		t.Fatalf("null parse: %v %v", v, err)
	}
}
