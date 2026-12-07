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
	"io"
	"strconv"
)

type Writer struct {
	writer io.Writer
}

func NewWriter(w io.Writer) *Writer {
	return &Writer{writer: w}
}

func (w *Writer) Write(v *Value) error {
	_, err := w.writer.Write(v.Marshal())
	return err
}

func (v *Value) Marshal() []byte {
	switch v.Type {
	case "array":
		return v.marshalArray()
	case "bulk":
		return v.marshalBulk()
	case "string":
		return v.marshalString()
	case "integer":
		return append(append([]byte{INTEGER}, strconv.Itoa(v.Number)...), '\r', '\n')
	case "null":
		return []byte("$-1\r\n")
	case "error":
		return v.marshalError()
	default:
		return []byte{}
	}
}

func (v *Value) marshalString() []byte {
	b := make([]byte, 0, len(v.String)+3)
	b = append(b, STRING)
	b = append(b, v.String...)
	return append(b, '\r', '\n')
}

func (v *Value) marshalBulk() []byte {
	b := make([]byte, 0, len(v.Bulk)+16)
	b = append(b, BULK)
	b = strconv.AppendInt(b, int64(len(v.Bulk)), 10)
	b = append(b, '\r', '\n')
	b = append(b, v.Bulk...)
	return append(b, '\r', '\n')
}

func (v *Value) marshalArray() []byte {
	b := []byte{ARRAY}
	b = strconv.AppendInt(b, int64(len(v.Array)), 10)
	b = append(b, '\r', '\n')
	for i := range v.Array {
		b = append(b, v.Array[i].Marshal()...)
	}
	return b
}

func (v *Value) marshalError() []byte {
	msg := v.String
	if msg == "" {
		msg = v.Bulk // tolerate call sites that filled Bulk instead of String
	}
	b := make([]byte, 0, len(msg)+3)
	b = append(b, ERROR)
	b = append(b, msg...)
	return append(b, '\r', '\n')
}
