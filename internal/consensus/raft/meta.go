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

package raft

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// metaStore persists currentTerm and votedFor. Raft requires both to survive
// restarts: forgetting a vote could let a node vote twice in one term.
type metaStore struct{ path string }

func (m *metaStore) load() (term int64, votedFor string, err error) {
	b, err := os.ReadFile(m.path)
	if os.IsNotExist(err) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	parts := strings.SplitN(strings.TrimRight(string(b), "\n"), "\n", 2)
	term, err = strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, "", fmt.Errorf("raft meta %s: %w", m.path, err)
	}
	if len(parts) == 2 {
		votedFor = parts[1]
	}
	return term, votedFor, nil
}

// save writes atomically (temp file, fsync, rename, fsync directory).
func (m *metaStore) save(term int64, votedFor string) error {
	tmp := m.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(f, "%d\n%s\n", term, votedFor); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, m.path); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(m.path)); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}
