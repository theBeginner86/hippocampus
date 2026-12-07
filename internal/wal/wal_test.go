package wal

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func mk(i, term int64, s string) Entry { return Entry{Index: i, Term: term, Data: []byte(s)} }

func TestAppendReopen(t *testing.T) {
	p := filepath.Join(t.TempDir(), "log")
	l, err := Open(p, Always)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(mk(1, 1, "a"), mk(2, 1, "b"), mk(3, 2, "c")); err != nil {
		t.Fatal(err)
	}
	if err := l.AwaitDurable(3); err != nil {
		t.Fatal(err)
	}
	l.Close()

	l, err = Open(p, Always)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if l.LastIndex() != 3 || l.LastTerm() != 2 || l.Term(2) != 1 {
		t.Fatalf("recovered idx=%d term=%d", l.LastIndex(), l.LastTerm())
	}
	if got := l.Slice(2, 4); len(got) != 2 || string(got[1].Data) != "c" {
		t.Fatalf("slice: %+v", got)
	}
	if err := l.Append(mk(9, 1, "gap")); err == nil {
		t.Fatal("gap must be rejected")
	}
}

func TestTornTailIsTruncated(t *testing.T) {
	p := filepath.Join(t.TempDir(), "log")
	l, _ := Open(p, No)
	for i := int64(1); i <= 5; i++ {
		l.Append(mk(i, 1, fmt.Sprintf("entry-%d", i)))
	}
	l.Close()
	st, _ := os.Stat(p)
	// Chop into the middle of the last frame, as a crash mid-write would.
	if err := os.Truncate(p, st.Size()-5); err != nil {
		t.Fatal(err)
	}
	l, err := Open(p, No)
	if err != nil {
		t.Fatal(err)
	}
	if l.LastIndex() != 4 {
		t.Fatalf("want 4 intact entries, got %d", l.LastIndex())
	}
	// And the log must accept new appends at the right position afterwards.
	if err := l.Append(mk(5, 2, "again")); err != nil {
		t.Fatal(err)
	}
	l.Close()
	l, _ = Open(p, No)
	defer l.Close()
	if l.LastIndex() != 5 || !bytes.Equal(l.Slice(5, 6)[0].Data, []byte("again")) {
		t.Fatal("append after torn-tail recovery lost")
	}
}

func TestCorruptionDetected(t *testing.T) {
	p := filepath.Join(t.TempDir(), "log")
	l, _ := Open(p, No)
	l.Append(mk(1, 1, "good"), mk(2, 1, "will-be-corrupted"), mk(3, 1, "after"))
	l.Close()
	b, _ := os.ReadFile(p)
	b[len(b)-12] ^= 0xff // flip a byte inside entry 3's payload region
	os.WriteFile(p, b, 0o644)
	l, _ = Open(p, No)
	defer l.Close()
	if l.LastIndex() != 2 {
		t.Fatalf("corrupt entry must cut the log there, have %d", l.LastIndex())
	}
}

func TestTruncate(t *testing.T) {
	p := filepath.Join(t.TempDir(), "log")
	l, _ := Open(p, Always)
	l.Append(mk(1, 1, "a"), mk(2, 1, "b"), mk(3, 1, "c"), mk(4, 1, "d"))
	l.AwaitDurable(4)
	if err := l.Truncate(3); err != nil {
		t.Fatal(err)
	}
	if l.LastIndex() != 2 || l.DurableIndex() != 2 {
		t.Fatalf("after truncate last=%d durable=%d", l.LastIndex(), l.DurableIndex())
	}
	l.Append(mk(3, 2, "new-c"))
	l.AwaitDurable(3)
	l.Close()
	l, _ = Open(p, Always)
	defer l.Close()
	if l.LastIndex() != 3 || l.Term(3) != 2 || string(l.Slice(3, 4)[0].Data) != "new-c" {
		t.Fatal("truncate+append did not persist")
	}
}

// Group commit: many concurrent appenders must share fsyncs, and every entry
// they wrote must be durable when AwaitDurable returns.
func TestGroupCommit(t *testing.T) {
	l, _ := Open(filepath.Join(t.TempDir(), "log"), Always)
	defer l.Close()
	const writers, per = 16, 40
	var mu sync.Mutex
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < per; i++ {
				mu.Lock()
				idx := l.LastIndex() + 1
				err := l.Append(mk(idx, 1, "x"))
				mu.Unlock()
				if err != nil {
					t.Error(err)
					return
				}
				if err := l.AwaitDurable(idx); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	st := l.Stats()
	if st.Entries != writers*per {
		t.Fatalf("entries=%d", st.Entries)
	}
	if l.DurableIndex() != writers*per {
		t.Fatalf("durable=%d", l.DurableIndex())
	}
	t.Logf("entries=%d fsyncs=%d (%.1f entries/fsync)", st.Entries, st.Fsyncs, float64(st.Entries)/float64(st.Fsyncs))
	if st.Fsyncs >= st.Entries {
		t.Fatalf("no batching happened: %d fsyncs for %d entries", st.Fsyncs, st.Entries)
	}
}

func TestPolicyParse(t *testing.T) {
	for in, want := range map[string]Policy{"always": Always, "everysec": EverySec, "": EverySec, "no": No} {
		if got, err := ParsePolicy(in); err != nil || got != want {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	if _, err := ParsePolicy("sometimes"); err == nil {
		t.Error("bad policy must error")
	}
}

// Regression: under EverySec the background sync used to see "nothing dirty"
// forever, so the log was never fsynced at all.
func TestEverySecActuallySyncs(t *testing.T) {
	l, _ := Open(filepath.Join(t.TempDir(), "log"), EverySec)
	defer l.Close()
	l.Append(mk(1, 1, "a"), mk(2, 1, "b"))
	if l.DurableIndex() != 2 {
		t.Fatal("EverySec counts OS-written entries as durable immediately")
	}
	deadline := time.Now().Add(3 * time.Second)
	for l.Stats().Fsyncs == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if l.Stats().Fsyncs == 0 {
		t.Fatal("EverySec never called fsync")
	}
	// ...and an idle log must not keep syncing.
	n := l.Stats().Fsyncs
	time.Sleep(1300 * time.Millisecond)
	if l.Stats().Fsyncs != n {
		t.Fatal("EverySec synced although nothing was written")
	}
}

func TestNoPolicyNeverSyncsUntilClose(t *testing.T) {
	l, _ := Open(filepath.Join(t.TempDir(), "log"), No)
	l.Append(mk(1, 1, "a"))
	time.Sleep(50 * time.Millisecond)
	if l.Stats().Fsyncs != 0 {
		t.Fatal("policy No must not fsync on its own")
	}
	l.Close()
}
