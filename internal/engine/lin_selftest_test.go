package engine_test

import "testing"

// The checker must reject non-linearizable histories, or a passing
// linearizability test means nothing.
func TestLinearizabilityCheckerSelfTest(t *testing.T) {
	ok := func(h []hop) bool { return linearizable(append([]hop(nil), h...)) }
	// w(a) completes, then a read returns the initial value: stale read.
	if ok([]hop{{'w', "a", 0, 10, false}, {'r', "", 20, 30, false}}) {
		t.Error("stale read after completed write accepted")
	}
	// Concurrent write and read: either result is fine.
	if !ok([]hop{{'w', "a", 0, 30, false}, {'r', "", 10, 20, false}}) || !ok([]hop{{'w', "a", 0, 30, false}, {'r', "a", 10, 20, false}}) {
		t.Error("concurrent read rejected")
	}
	// Reads going backwards in time: new value then old value.
	if ok([]hop{{'w', "a", 0, 100, false}, {'r', "a", 10, 20, false}, {'r', "", 30, 40, false}}) {
		t.Error("read regressed to the old value")
	}
	// Two sequential writes then a read of the first: stale.
	if ok([]hop{{'w', "a", 0, 10, false}, {'w', "b", 20, 30, false}, {'r', "a", 40, 50, false}}) {
		t.Error("read of overwritten value accepted")
	}
	// An unknown-outcome write may be observed...
	if !ok([]hop{{'w', "a", 0, inf, true}, {'r', "a", 10, 20, false}}) {
		t.Error("observed optional write rejected")
	}
	// ...or never observed.
	if !ok([]hop{{'w', "a", 0, inf, true}, {'r', "", 10, 20, false}, {'r', "", 30, 40, false}}) {
		t.Error("unobserved optional write rejected")
	}
	// But it can't be observed and then un-observed.
	if ok([]hop{{'w', "a", 0, inf, true}, {'r', "a", 10, 20, false}, {'r', "", 30, 40, false}}) {
		t.Error("optional write observed then vanished accepted")
	}
	// Read of a value nobody wrote.
	if ok([]hop{{'r', "ghost", 0, 10, false}}) {
		t.Error("read of never-written value accepted")
	}
}
