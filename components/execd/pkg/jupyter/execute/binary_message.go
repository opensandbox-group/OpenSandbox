// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package execute

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"

	"github.com/gorilla/websocket"
)

var errMalformedBinaryMessage = errors.New("malformed binary kernel message")

// readMessage reads the next kernel message. Jupyter Server sends a message
// as a text frame, or as a binary frame when it carries buffers.
func readMessage(conn *websocket.Conn, msg *Message) error {
	frameType, reader, err := conn.NextReader()
	if err != nil {
		return err
	}
	if frameType != websocket.BinaryMessage {
		return json.NewDecoder(reader).Decode(msg)
	}
	frame, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	return decodeBinaryMessage(frame, msg)
}

// decodeBinaryMessage decodes a binary frame: a big-endian uint32 count of
// parts, a uint32 offset for each part measured from the start of the frame,
// then the parts. The first part is the message as JSON and the rest are its
// buffers.
func decodeBinaryMessage(frame []byte, msg *Message) error {
	const wordSize = 4
	if len(frame) < wordSize {
		return errMalformedBinaryMessage
	}
	partCount := uint64(binary.BigEndian.Uint32(frame))
	headerSize := wordSize * (partCount + 1)
	if partCount == 0 || headerSize > uint64(len(frame)) {
		return errMalformedBinaryMessage
	}

	parts := make([][]byte, partCount)
	end := uint64(len(frame))
	for i := len(parts) - 1; i >= 0; i-- {
		start := uint64(binary.BigEndian.Uint32(frame[wordSize*(i+1):]))
		if start < headerSize || start > end {
			return errMalformedBinaryMessage
		}
		parts[i] = frame[start:end]
		end = start
	}

	if err := json.Unmarshal(parts[0], msg); err != nil {
		return err
	}
	msg.Buffers = parts[1:]
	return nil
}
