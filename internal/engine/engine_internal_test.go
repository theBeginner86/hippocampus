package engine

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"
)

func randOps(rng *rand.Rand, n int) []Op {
	ops := make([]Op, n)
	for i := range ops {
		key := fmt.Sprintf("k%d", rng.Intn(3))
		field := fmt.Sprintf("f%d", rng.Intn(3))
		val := fmt.Sprintf("v%d", i)
		switch rng.Intn(4) {
		case 0:
			ops[i] = Op{Kind: KSet, Key: key, Value: val}
		case 1:
			ops[i] = Op{Kind: KDel, Key: key}
		case 2:
			ops[i] = Op{Kind: KHSet, Key: key, Field: field, Value: val}
		default:
			ops[i] = Op{Kind: KHDel, Key: key, Field: field}
		}
	}
	return ops
}

func snapshot(s *Store) map[string]string {
	out := map[string]string{}
	for i := range s.shards {
		for k, v := range s.shards[i].strs {
			out["s/"+k] = v
		}
		for k, m := range s.shards[i].hashes {
			for f, v := range m {
				out["h/"+k+"/"+f] = v
			}
		}
	}
	return out
}

// The property the whole optimisation rests on: applying only the surviving
// writes yields exactly the state of applying every write, for any sequence.
func TestCoalescePreservesFinalState(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	dropped := 0
	for trial := 0; trial < 20000; trial++ {
		ops := randOps(rng, 1+rng.Intn(40))
		full, reduced := NewStore(), NewStore()
		for _, o := range ops {
			full.apply(o)
		}
		red := coalesce(ops)
		dropped += len(ops) - len(red)
		for _, o := range red {
			reduced.apply(o)
		}
		if !reflect.DeepEqual(snapshot(full), snapshot(reduced)) {
			t.Fatalf("trial %d: coalescing changed state\nops=%v\nreduced=%v", trial, ops, red)
		}
	}
	if dropped == 0 {
		t.Fatal("property test never exercised a drop")
	}
}

func TestCoalesceKeepsDistinctFields(t *testing.T) {
	ops := []Op{
		{Kind: KHSet, Key: "user", Field: "name", Value: "a"},
		{Kind: KHSet, Key: "user", Field: "age", Value: "1"},
		{Kind: KHSet, Key: "user", Field: "name", Value: "b"},
		{Kind: KSet, Key: "user", Value: "string namespace is independent"},
	}
	got := coalesce(ops)
	if len(got) != 3 {
		t.Fatalf("want 3 survivors, got %v", got)
	}
	if got[0].Field != "age" || got[1].Value != "b" || got[2].Kind != KSet {
		t.Fatalf("survivors/order wrong: %v", got)
	}
	// A key-level scope would have collapsed the two fields into one write and
	// lost the 'age' update; field-level scopes must not.
}

func TestCodecRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	for i := 0; i < 500; i++ {
		ops := randOps(rng, rng.Intn(30))
		ops = append(ops, Op{Kind: KSet, Key: "bin\x00\r\n", Value: string([]byte{0, 255, 1, 13, 10})})
		got, err := decodeBatch(encodeBatch(ops))
		if err != nil || !reflect.DeepEqual(got, ops) {
			t.Fatalf("round trip failed: %v", err)
		}
	}
	if _, err := decodeBatch([]byte{5, 1}); err == nil {
		t.Fatal("truncated batch must error")
	}
	if _, err := decodeBatch(nil); err == nil {
		t.Fatal("empty input must error")
	}
}

func TestSlotsFieldVsKey(t *testing.T) {
	w := Op{Kind: KHSet, Key: "h", Field: "f1"}
	slots := opSlots(w)
	if len(slots) != 2 {
		t.Fatal("hash write must advance field slot and whole-key slot")
	}
	if slotOf(nsHash, "h", "f1", false) != slots[0] || slotOf(nsHash, "h", "", true) != slots[1] {
		t.Fatal("slot mapping inconsistent")
	}
	if slotOf(nsHash, "h", "f2", false) == slots[0] {
		t.Fatal("different fields should (almost surely) map to different slots")
	}
	if slotOf(nsStr, "h", "", true) == slotOf(nsHash, "h", "", true) {
		t.Fatal("string and hash namespaces must not share a slot")
	}
}

func TestStoreSemantics(t *testing.T) {
	s := NewStore()
	s.apply(Op{Kind: KHSet, Key: "h", Field: "a", Value: "1"})
	s.apply(Op{Kind: KHSet, Key: "h", Field: "b", Value: "2"})
	if p, ok := s.hgetall("h"); !ok || len(p) != 2 || p[0][0] != "a" {
		t.Fatalf("hgetall: %v", p)
	}
	s.apply(Op{Kind: KHDel, Key: "h", Field: "a"})
	s.apply(Op{Kind: KHDel, Key: "h", Field: "b"})
	if _, ok := s.hgetall("h"); ok {
		t.Fatal("hash with no fields must not exist")
	}
	s.apply(Op{Kind: KSet, Key: "h", Value: "x"})
	if _, ok := s.hget("h", "a"); ok {
		t.Fatal("string and hash namespaces must be independent")
	}
}
