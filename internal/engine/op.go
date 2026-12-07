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

// Package engine is the database core: the state machine, the write path
// (batching, coalescing, proposal through Raft) and the read paths (leader
// reads and scope-aware linearizable follower reads).
//
// Conflict model. Every operation touches a *scope*:
//
//	string namespace:  (key)
//	hash namespace:    (key, field)  for HSET/HDEL/HGET
//	                   (key)         for HGETALL (the whole hash)
//
// Two operations conflict only if their scopes overlap. All write commands
// (SET, DEL, HSET, HDEL) are blind overwrites: the resulting state depends
// only on the last write to a scope, never on its previous value. That makes
// writes to different scopes commute, and makes all but the last of a run of
// writes to one scope redundant. Both facts are used below.
package engine

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
)

type Kind uint8

const (
	KSet Kind = iota + 1
	KDel
	KHSet
	KHDel
	KGet
	KHGet
	KHGetAll
	KGetAll
)

func (k Kind) IsWrite() bool { return k >= KSet && k <= KHDel }

func (k Kind) String() string {
	return [...]string{"?", "SET", "DEL", "HSET", "HDEL", "GET", "HGET", "HGETALL", "GETALL"}[k]
}

// Op is one command. For writes, Value is plaintext when handed to the engine
// and ciphertext once it is in a log entry.
type Op struct {
	Kind  Kind
	Key   string
	Field string
	Value string
}

const (
	nsStr  = 's'
	nsHash = 'h'
)

func (o Op) ns() byte {
	switch o.Kind {
	case KSet, KDel, KGet, KGetAll:
		return nsStr
	default:
		return nsHash
	}
}

// aad binds a ciphertext to its slot.
func (o Op) aad() string { return string(rune(o.ns())) + "\x00" + o.Key + "\x00" + o.Field }

// coalesceID identifies the exact scope a write overwrites. Distinct fields of
// one hash get distinct IDs: that is the field-level granularity that makes
// coalescing correct for hashes (a key-level ID would wrongly merge HSETs to
// different fields).
func (o Op) coalesceID() string {
	if o.ns() == nsStr {
		return "s\x00" + o.Key
	}
	return "h\x00" + o.Key + "\x00" + o.Field
}

// ---- batch codec ------------------------------------------------------

func appendBytes(dst []byte, s string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

func encodeBatch(ops []Op) []byte {
	size := 8
	for _, o := range ops {
		size += 4 + len(o.Key) + len(o.Field) + len(o.Value)
	}
	b := make([]byte, 0, size)
	b = binary.AppendUvarint(b, uint64(len(ops)))
	for _, o := range ops {
		b = append(b, byte(o.Kind))
		b = appendBytes(b, o.Key)
		b = appendBytes(b, o.Field)
		b = appendBytes(b, o.Value)
	}
	return b
}

var errCorrupt = errors.New("engine: corrupt log entry")

func decodeBatch(b []byte) ([]Op, error) {
	n, k := binary.Uvarint(b)
	if k <= 0 || n > uint64(len(b)) {
		return nil, errCorrupt
	}
	b = b[k:]
	ops := make([]Op, 0, n)
	str := func() (string, bool) {
		l, k := binary.Uvarint(b)
		if k <= 0 || uint64(len(b)-k) < l {
			return "", false
		}
		s := string(b[k : k+int(l)])
		b = b[k+int(l):]
		return s, true
	}
	for i := uint64(0); i < n; i++ {
		if len(b) < 1 {
			return nil, errCorrupt
		}
		o := Op{Kind: Kind(b[0])}
		b = b[1:]
		var ok1, ok2, ok3 bool
		o.Key, ok1 = str()
		o.Field, ok2 = str()
		o.Value, ok3 = str()
		if !ok1 || !ok2 || !ok3 || !o.Kind.IsWrite() {
			return nil, errCorrupt
		}
		ops = append(ops, o)
	}
	return ops, nil
}

// ---- coalescing -------------------------------------------------------

// coalesce drops every write that a later write in the same batch overwrites
// in the same scope, preserving the relative order of the survivors.
//
// Correctness: all writes are blind overwrites, so the state after applying
// the full sequence equals the state after applying only the last write to
// each scope. Operations in one batch are concurrent (their clients have not
// yet been acknowledged), so linearising each dropped write immediately before
// the write that supersedes it is a legal order in which it is never
// observable.
func coalesce(ops []Op) []Op {
	last := make(map[string]int, len(ops))
	for i, o := range ops {
		last[o.coalesceID()] = i
	}
	if len(last) == len(ops) {
		return ops
	}
	out := make([]Op, 0, len(last))
	for i, o := range ops {
		if last[o.coalesceID()] == i {
			out = append(out, o)
		}
	}
	return out
}

// ---- scope table ------------------------------------------------------

// ScopeMode selects the granularity at which a follower asks the leader how
// fresh it must be before answering a read.
type ScopeMode int

const (
	// ScopeGlobal: wait for everything the leader has committed (classic
	// ReadIndex). Any recent write, anywhere, can delay the read.
	ScopeGlobal ScopeMode = iota
	// ScopeKey: wait only for writes to the same key (a whole hash for HGET).
	ScopeKey
	// ScopeField: wait only for writes to the same key+field.
	ScopeField
)

func ParseScopeMode(s string) (ScopeMode, error) {
	switch s {
	case "global":
		return ScopeGlobal, nil
	case "key":
		return ScopeKey, nil
	case "", "field":
		return ScopeField, nil
	}
	return 0, fmt.Errorf("unknown read scope %q (want global|key|field)", s)
}

func (m ScopeMode) String() string { return [...]string{"global", "key", "field"}[m] }

const tableBits = 18 // 262144 slots; hash collisions only ever cause extra waiting

type scopeTable struct {
	slots []int64 // written only by the single apply goroutine; read atomically
}

func newScopeTable() *scopeTable { return &scopeTable{slots: make([]int64, 1<<tableBits)} }

func slotOf(ns byte, key, field string, whole bool) uint32 {
	h := fnv.New64a()
	h.Write([]byte{ns, 0})
	h.Write([]byte(key))
	if !whole {
		h.Write([]byte{0})
		h.Write([]byte(field))
	}
	return uint32(h.Sum64() & (1<<tableBits - 1))
}

// opSlots lists the slots a committed write at `idx` must advance.
func opSlots(o Op) []uint32 {
	if o.ns() == nsStr {
		return []uint32{slotOf(nsStr, o.Key, "", true)}
	}
	// A hash write advances its field slot AND the whole-key slot, so HGETALL
	// (whole-key) sees every field write while HGET (field) ignores writes to
	// other fields.
	return []uint32{slotOf(nsHash, o.Key, o.Field, false), slotOf(nsHash, o.Key, "", true)}
}
