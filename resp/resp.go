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

package resp

import (
	"bufio"
	"io"
)

const (
	STRING  = '+'
	BULK    = '$'
	ARRAY   = '*'
	INTEGER = ':'
	ERROR   = '-'
)

// Value is a decoded or to-be-encoded RESP value.
//
// Type is one of: "string", "bulk", "array", "null", "error", "integer".
// For "error", String carries the message (Bulk is accepted as a fallback so
// that older call sites that populated Bulk still produce a readable error).
type Value struct {
	Type   string
	String string
	Number int
	Bulk   string
	Array  []Value
}

// Resp is a streaming RESP reader. One Resp must be created per connection
// and reused for every request on it: it owns a read-ahead buffer, so creating
// a new one per request silently drops pipelined bytes.
type Resp struct {
	reader *bufio.Reader
}

func NewResp(rd io.Reader) *Resp {
	return &Resp{reader: bufio.NewReaderSize(rd, 64*1024)}
}

// Buffered reports how many bytes are already read ahead. A server uses it to
// defer flushing replies while more pipelined requests are waiting.
func (r *Resp) Buffered() int { return r.reader.Buffered() }
