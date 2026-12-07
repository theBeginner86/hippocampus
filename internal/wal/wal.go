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

// Package wal is the durable, ordered log that backs both single-node and
// replicated operation. It replaces the old append-only file: the Raft log *is*
// the write-ahead log, so there is exactly one place that defines the order of
// writes, and recovery replays that order.
//
// File format: a sequence of frames
//
//	[4 bytes body length][4 bytes CRC32-C of body][body]
//	body = [8 bytes term][8 bytes index][payload]
//
// On open the file is scanned and truncated at the first frame that is
// incomplete or fails its checksum (a torn write from a crash).
//
// Durability policies:
//
//	Always   – an entry counts as durable only after an fsync that covers it.
//	           A dedicated goroutine performs fsync *without* holding the log
//	           lock, so appends continue while a sync is in flight and one
//	           fsync is shared by every entry appended since the previous one
//	           (group commit).
//	EverySec – entries count as durable once written to the OS; a background
//	           fsync runs once per second. A crash can lose up to ~1s of
//	           acknowledged writes.
//	No       – entries count as durable once written to the OS; fsync only on
//	           Close. The OS decides when data reaches disk.
package wal

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

type Policy int

const (
	Always Policy = iota
	EverySec
	No
)

func (p Policy) String() string {
	switch p {
	case Always:
		return "always"
	case EverySec:
		return "everysec"
	default:
		return "no"
	}
}

func ParsePolicy(s string) (Policy, error) {
	switch s {
	case "always":
		return Always, nil
	case "", "everysec":
		return EverySec, nil
	case "no":
		return No, nil
	}
	return 0, fmt.Errorf("wal: unknown fsync policy %q (want always|everysec|no)", s)
}

// Entry is one log record. Indexes start at 1 and are contiguous.
type Entry struct {
	Index int64
	Term  int64
	Data  []byte
}

var (
	ErrClosed   = errors.New("wal: closed")
	ErrBadIndex = errors.New("wal: non-contiguous index")
	crcTable    = crc32.MakeTable(crc32.Castagnoli)
)

const (
	frameHeader = 8
	bodyHeader  = 16
	maxBody     = 256 << 20
)

type Stats struct {
	Appends      int64 // Append calls
	Entries      int64 // entries written
	BytesWritten int64
	Fsyncs       int64
}

type Log struct {
	policy Policy
	path   string

	mu      sync.Mutex
	cond    *sync.Cond
	f       *os.File
	entries []Entry // entries[i].Index == i+1
	offsets []int64 // offsets[i] = file offset of entries[i]'s frame
	size    int64
	durable int64
	epoch   uint64 // bumped by Truncate so in-flight fsyncs can't over-claim
	dirty   bool
	closed  bool
	err     error // sticky I/O error

	kick   chan struct{}
	notify chan struct{}
	stop   chan struct{}
	wg     sync.WaitGroup

	appends, nEntries, bytes, fsyncs atomic.Int64
}

// Open opens or creates the log at path and recovers its contents.
func Open(path string, policy Policy) (*Log, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	l := &Log{
		policy: policy, path: path, f: f,
		kick:   make(chan struct{}, 1),
		notify: make(chan struct{}, 1),
		stop:   make(chan struct{}),
	}
	l.cond = sync.NewCond(&l.mu)
	if err := l.recover(); err != nil {
		f.Close()
		return nil, err
	}
	l.durable = int64(len(l.entries))
	if policy != No {
		l.wg.Add(1)
		go l.syncLoop()
	}
	return l, nil
}

func (l *Log) recover() error {
	if _, err := l.f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	rd := bufio.NewReaderSize(l.f, 1<<20)
	var off int64
	hdr := make([]byte, frameHeader)
	for {
		if _, err := io.ReadFull(rd, hdr); err != nil {
			break // EOF or torn header
		}
		n := binary.LittleEndian.Uint32(hdr[0:4])
		sum := binary.LittleEndian.Uint32(hdr[4:8])
		if n < bodyHeader || n > maxBody {
			break
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(rd, body); err != nil {
			break
		}
		if crc32.Checksum(body, crcTable) != sum {
			break
		}
		idx := int64(binary.LittleEndian.Uint64(body[8:16]))
		if idx != int64(len(l.entries))+1 {
			break
		}
		l.entries = append(l.entries, Entry{
			Term:  int64(binary.LittleEndian.Uint64(body[0:8])),
			Index: idx,
			Data:  body[bodyHeader:],
		})
		l.offsets = append(l.offsets, off)
		off += int64(frameHeader) + int64(n)
	}
	// Drop any torn tail so future appends start on a frame boundary.
	if st, err := l.f.Stat(); err == nil && st.Size() != off {
		if err := l.f.Truncate(off); err != nil {
			return err
		}
		if err := l.f.Sync(); err != nil {
			return err
		}
	}
	l.size = off
	return nil
}

func encodeFrame(dst []byte, e Entry) []byte {
	n := bodyHeader + len(e.Data)
	start := len(dst)
	dst = append(dst, make([]byte, frameHeader+bodyHeader)...)
	binary.LittleEndian.PutUint32(dst[start:], uint32(n))
	binary.LittleEndian.PutUint64(dst[start+frameHeader:], uint64(e.Term))
	binary.LittleEndian.PutUint64(dst[start+frameHeader+8:], uint64(e.Index))
	dst = append(dst, e.Data...)
	sum := crc32.Checksum(dst[start+frameHeader:], crcTable)
	binary.LittleEndian.PutUint32(dst[start+4:], sum)
	return dst
}

// Append writes entries to the log. Indexes must continue the log with no gap.
// It returns once the bytes are handed to the OS; use DurableIndex /
// AwaitDurable to learn when they count as durable under the log's policy.
func (l *Log) Append(entries ...Entry) error {
	if len(entries) == 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	if l.err != nil {
		return l.err
	}
	next := int64(len(l.entries)) + 1
	var buf []byte
	offs := make([]int64, len(entries))
	cur := l.size
	for i, e := range entries {
		if e.Index != next+int64(i) {
			return fmt.Errorf("%w: have %d, got %d", ErrBadIndex, next+int64(i), e.Index)
		}
		offs[i] = cur + int64(len(buf))
		buf = encodeFrame(buf, e)
	}
	if _, err := l.f.WriteAt(buf, l.size); err != nil {
		l.err = err
		l.cond.Broadcast()
		return err
	}
	l.size += int64(len(buf))
	l.entries = append(l.entries, entries...)
	l.offsets = append(l.offsets, offs...)
	l.appends.Add(1)
	l.nEntries.Add(int64(len(entries)))
	l.bytes.Add(int64(len(buf)))

	if l.policy != No {
		l.dirty = true // EverySec's ticker only syncs when something is dirty
	}
	if l.policy == Always {
		select {
		case l.kick <- struct{}{}:
		default:
		}
	} else {
		l.durable = int64(len(l.entries))
		l.signalDurableLocked()
	}
	return nil
}

func (l *Log) signalDurableLocked() {
	l.cond.Broadcast()
	select {
	case l.notify <- struct{}{}:
	default:
	}
}

func (l *Log) syncLoop() {
	defer l.wg.Done()
	var tick <-chan time.Time
	if l.policy == EverySec {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-l.kick:
		case <-tick:
		case <-l.stop:
			return
		}
		l.syncOnce()
	}
}

// syncOnce performs one fsync WITHOUT holding l.mu, so appends proceed
// concurrently and are swept up by the next sync.
func (l *Log) syncOnce() {
	l.mu.Lock()
	if !l.dirty || l.closed {
		l.mu.Unlock()
		return
	}
	target, epoch := int64(len(l.entries)), l.epoch
	l.dirty = false
	l.mu.Unlock()

	err := l.f.Sync()
	l.fsyncs.Add(1)

	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		l.err = err
	} else if epoch == l.epoch && l.policy == Always && target > l.durable {
		l.durable = target
	}
	l.signalDurableLocked()
}

// Truncate removes entries with index >= from (used by followers to discard a
// conflicting suffix). The truncation is synced before returning.
func (l *Log) Truncate(from int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	if from < 1 || from > int64(len(l.entries)) {
		return nil
	}
	off := l.offsets[from-1]
	if err := l.f.Truncate(off); err != nil {
		l.err = err
		return err
	}
	if err := l.f.Sync(); err != nil {
		l.err = err
		return err
	}
	l.fsyncs.Add(1)
	l.entries = l.entries[:from-1]
	l.offsets = l.offsets[:from-1]
	l.size = off
	l.epoch++
	if l.durable > from-1 {
		l.durable = from - 1
	}
	l.signalDurableLocked()
	return nil
}

// DurableIndex is the highest index that counts as durable under the policy.
func (l *Log) DurableIndex() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.durable
}

// DurableNotify yields (coalesced) whenever the durable index may have
// advanced. Intended for a single consumer.
func (l *Log) DurableNotify() <-chan struct{} { return l.notify }

// AwaitDurable blocks until DurableIndex() >= index, the log closes, or an I/O
// error occurs.
func (l *Log) AwaitDurable(index int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for l.durable < index && !l.closed && l.err == nil {
		l.cond.Wait()
	}
	if l.err != nil {
		return l.err
	}
	if l.durable < index {
		return ErrClosed
	}
	return nil
}

func (l *Log) LastIndex() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return int64(len(l.entries))
}

func (l *Log) LastTerm() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.entries) == 0 {
		return 0
	}
	return l.entries[len(l.entries)-1].Term
}

// Term returns the term of the entry at index (0 for index 0 or out of range).
func (l *Log) Term(index int64) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if index < 1 || index > int64(len(l.entries)) {
		return 0
	}
	return l.entries[index-1].Term
}

// Slice returns entries in [lo, hi). The returned slice is a copy of the
// headers; Data buffers are shared and must be treated as immutable.
func (l *Log) Slice(lo, hi int64) []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	if lo < 1 {
		lo = 1
	}
	if hi > int64(len(l.entries))+1 {
		hi = int64(len(l.entries)) + 1
	}
	if lo >= hi {
		return nil
	}
	out := make([]Entry, hi-lo)
	copy(out, l.entries[lo-1:hi-1])
	return out
}

func (l *Log) Stats() Stats {
	return Stats{
		Appends: l.appends.Load(), Entries: l.nEntries.Load(),
		BytesWritten: l.bytes.Load(), Fsyncs: l.fsyncs.Load(),
	}
}

func (l *Log) Policy() Policy { return l.policy }

// Close flushes and closes the log.
func (l *Log) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	close(l.stop)
	l.cond.Broadcast()
	l.mu.Unlock()
	l.wg.Wait()
	l.mu.Lock()
	defer l.mu.Unlock()
	serr := l.f.Sync()
	cerr := l.f.Close()
	if serr != nil {
		return serr
	}
	return cerr
}
