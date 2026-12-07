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

package engine

import (
	"hash/fnv"
	"sort"
	"sync"
)

const numShards = 64

type shard struct {
	mu     sync.RWMutex
	strs   map[string]string
	hashes map[string]map[string]string
}

// Store is the in-memory state: a string namespace and a hash namespace,
// partitioned into shards by key so readers rarely contend with the applier.
// Values are ciphertext; decryption happens above this layer.
type Store struct {
	shards [numShards]shard
}

func NewStore() *Store {
	s := &Store{}
	for i := range s.shards {
		s.shards[i].strs = map[string]string{}
		s.shards[i].hashes = map[string]map[string]string{}
	}
	return s
}

func (s *Store) shardFor(key string) *shard {
	h := fnv.New32a()
	h.Write([]byte(key))
	return &s.shards[h.Sum32()%numShards]
}

func (s *Store) apply(o Op) {
	sh := s.shardFor(o.Key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	switch o.Kind {
	case KSet:
		sh.strs[o.Key] = o.Value
	case KDel:
		delete(sh.strs, o.Key)
	case KHSet:
		m := sh.hashes[o.Key]
		if m == nil {
			m = map[string]string{}
			sh.hashes[o.Key] = m
		}
		m[o.Field] = o.Value
	case KHDel:
		if m := sh.hashes[o.Key]; m != nil {
			delete(m, o.Field)
			if len(m) == 0 {
				delete(sh.hashes, o.Key) // an empty hash does not exist
			}
		}
	}
}

func (s *Store) get(key string) (string, bool) {
	sh := s.shardFor(key)
	sh.mu.RLock()
	v, ok := sh.strs[key]
	sh.mu.RUnlock()
	return v, ok
}

func (s *Store) hget(key, field string) (string, bool) {
	sh := s.shardFor(key)
	sh.mu.RLock()
	v, ok := sh.hashes[key][field]
	sh.mu.RUnlock()
	return v, ok
}

// hgetall copies the hash while holding the lock. (The original code released
// the lock and then iterated the live map, a data race that can crash the
// process with "concurrent map iteration and map write".)
func (s *Store) hgetall(key string) ([][2]string, bool) {
	sh := s.shardFor(key)
	sh.mu.RLock()
	m, ok := sh.hashes[key]
	if !ok {
		sh.mu.RUnlock()
		return nil, false
	}
	out := make([][2]string, 0, len(m))
	for f, v := range m {
		out = append(out, [2]string{f, v})
	}
	sh.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out, true
}

// getall returns every string key/value pair, sorted by key.
func (s *Store) getall() [][2]string {
	var out [][2]string
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.RLock()
		for k, v := range sh.strs {
			out = append(out, [2]string{k, v})
		}
		sh.mu.RUnlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}
