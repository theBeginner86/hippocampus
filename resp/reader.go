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
	"errors"
	"fmt"
	"io"
	"strconv"
)

const (
	maxBulkLen  = 512 << 20 // 512 MiB, same cap Redis uses
	maxArrayLen = 1 << 20
)

// ErrProtocol is returned (wrapped) for malformed input. After a protocol
// error the stream position is undefined and the connection should be closed.
var ErrProtocol = errors.New("resp: protocol error")

func protoErr(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrProtocol, fmt.Sprintf(format, a...))
}

// readLine returns the next CRLF-terminated line without the terminator.
func (r *Resp) readLine() ([]byte, error) {
	line, err := r.reader.ReadBytes('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 2 || line[len(line)-2] != '\r' {
		return nil, protoErr("line not terminated by CRLF")
	}
	return line[:len(line)-2], nil
}

func (r *Resp) readInteger() (int, error) {
	line, err := r.readLine()
	if err != nil {
		return 0, err
	}
	i64, err := strconv.ParseInt(string(line), 10, 64)
	if err != nil {
		return 0, protoErr("bad integer %q", line)
	}
	return int(i64), nil
}

func (r *Resp) readBulk() (*Value, error) {
	n, err := r.readInteger()
	if err != nil {
		return nil, err
	}
	if n < 0 {
		return &Value{Type: "null"}, nil
	}
	if n > maxBulkLen {
		return nil, protoErr("bulk length %d exceeds limit", n)
	}
	buf := make([]byte, n+2) // payload + CRLF
	// io.ReadFull matters: a single Read may legally return fewer bytes than
	// requested (large values, fragmented TCP segments).
	if _, err := io.ReadFull(r.reader, buf); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	if buf[n] != '\r' || buf[n+1] != '\n' {
		return nil, protoErr("bulk not terminated by CRLF")
	}
	return &Value{Type: "bulk", Bulk: string(buf[:n])}, nil
}

func (r *Resp) readArray() (*Value, error) {
	n, err := r.readInteger()
	if err != nil {
		return nil, err
	}
	if n < 0 {
		return &Value{Type: "null"}, nil
	}
	if n > maxArrayLen {
		return nil, protoErr("array length %d exceeds limit", n)
	}
	arr := make([]Value, 0, n)
	for i := 0; i < n; i++ {
		v, err := r.Read()
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		arr = append(arr, *v)
	}
	return &Value{Type: "array", Array: arr}, nil
}

// Read decodes the next RESP value. It returns io.EOF only when the stream
// ends cleanly between values.
func (r *Resp) Read() (*Value, error) {
	typ, err := r.reader.ReadByte()
	if err != nil {
		return nil, err
	}
	switch typ {
	case ARRAY:
		return r.readArray()
	case BULK:
		return r.readBulk()
	case STRING:
		line, err := r.readLine()
		if err != nil {
			return nil, err
		}
		return &Value{Type: "string", String: string(line)}, nil
	case ERROR:
		line, err := r.readLine()
		if err != nil {
			return nil, err
		}
		return &Value{Type: "error", String: string(line)}, nil
	case INTEGER:
		n, err := r.readInteger()
		if err != nil {
			return nil, err
		}
		return &Value{Type: "integer", Number: n}, nil
	default:
		return nil, protoErr("unknown type byte %q", typ)
	}
}
