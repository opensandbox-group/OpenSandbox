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
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// encodeBinaryMessage builds the frame Jupyter Server sends for a message
// with buffers.
func encodeBinaryMessage(t *testing.T, msg Message, buffers ...[]byte) []byte {
	t.Helper()
	body, err := json.Marshal(msg)
	require.NoError(t, err)
	parts := append([][]byte{body}, buffers...)

	offset := 4 * (len(parts) + 1)
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(parts)))
	for _, part := range parts {
		frame = binary.BigEndian.AppendUint32(frame, uint32(offset))
		offset += len(part)
	}
	for _, part := range parts {
		frame = append(frame, part...)
	}
	return frame
}

// A widget that sends binary data, such as an image, makes the kernel emit a
// comm message with buffers. It must not end the execution that produced it.
func TestExecuteCodeStreamSurvivesMessageWithBuffers(t *testing.T) {
	server := createTestServer(t, func(conn *websocket.Conn) {
		var executeRequest Message
		if err := conn.ReadJSON(&executeRequest); err != nil {
			return
		}
		comm := Message{
			Header:       Header{MessageID: "comm-msg-id", MessageType: "comm_msg"},
			ParentHeader: executeRequest.Header,
			Content:      json.RawMessage(`{"comm_id":"widget-1","data":{}}`),
		}
		_ = conn.WriteMessage(websocket.BinaryMessage, encodeBinaryMessage(t, comm, []byte{0x89, 'P', 'N', 'G'}))

		streamContent, _ := json.Marshal(StreamOutput{Name: StreamStdout, Text: "after widget\n"})
		_ = conn.WriteJSON(Message{
			Header:       Header{MessageID: "stream-msg-id", MessageType: string(MsgStream)},
			ParentHeader: executeRequest.Header,
			Content:      json.RawMessage(streamContent),
		})
		sendExecuteReply(conn, 1, executeRequest.Header)
		sendStatus(conn, StateIdle, executeRequest.Header)
		// Keep the connection open until the client is done.
		_, _, _ = conn.ReadMessage()
	})
	defer server.Close()

	client := NewClient("", nil)
	require.NoError(t, client.Connect("ws"+strings.TrimPrefix(server.URL, "http")+"/api/kernels/k/channels"))
	defer client.Disconnect()

	resultChan := make(chan *ExecutionResult, 10)
	require.NoError(t, client.ExecuteCodeStream("display(image_widget)", resultChan))

	var output strings.Builder
	for _, result := range collectUntilClosed(t, resultChan, 3*time.Second) {
		require.Nil(t, result.Error)
		for _, stream := range result.Stream {
			output.WriteString(stream.Text)
		}
	}
	require.Equal(t, "after widget\n", output.String())
}

func TestDecodeBinaryMessage(t *testing.T) {
	sent := Message{
		Header:  Header{MessageID: "comm-msg-id", MessageType: "comm_msg"},
		Content: json.RawMessage(`{"comm_id":"widget-1"}`),
		Channel: "iopub",
	}

	t.Run("message and buffers", func(t *testing.T) {
		var got Message
		require.NoError(t, decodeBinaryMessage(encodeBinaryMessage(t, sent, []byte("first"), nil, []byte("third")), &got))

		require.Equal(t, sent.Header, got.Header)
		require.JSONEq(t, string(sent.Content), string(got.Content))
		require.Equal(t, "iopub", got.Channel)
		require.Equal(t, [][]byte{[]byte("first"), {}, []byte("third")}, got.Buffers)
	})

	t.Run("message without buffers", func(t *testing.T) {
		var got Message
		require.NoError(t, decodeBinaryMessage(encodeBinaryMessage(t, sent), &got))

		require.Equal(t, sent.Header, got.Header)
		require.Empty(t, got.Buffers)
	})

	// The first part starts inside the header, on bytes of the last offset
	// that happen to read as an empty JSON object.
	jsonInHeader := make([]byte, 0x7b7d)
	for index, word := range []uint32{3, 14, 16, 0x7b7d} {
		binary.BigEndian.PutUint32(jsonInHeader[4*index:], word)
	}

	frame := encodeBinaryMessage(t, sent, []byte("buffer"))
	withWord := func(index int, value uint32) []byte {
		malformed := append([]byte(nil), frame...)
		binary.BigEndian.PutUint32(malformed[4*index:], value)
		return malformed
	}
	malformed := map[string][]byte{
		"empty":                     {},
		"shorter than the count":    frame[:3],
		"no parts":                  withWord(0, 0),
		"count larger than frame":   withWord(0, 1<<31),
		"offset inside the header":  withWord(1, 8),
		"JSON inside the header":    jsonInHeader,
		"offset past the end":       withWord(2, uint32(len(frame)+1)),
		"offsets out of order":      withWord(1, uint32(len(frame))),
		"message part is not JSON":  withWord(1, binary.BigEndian.Uint32(frame[4:])+1),
		"header cut off":            frame[:8],
		"count of 0xffffffff parts": withWord(0, 1<<32-1),
	}
	for name, input := range malformed {
		t.Run(name, func(t *testing.T) {
			require.Error(t, decodeBinaryMessage(input, &Message{}))
		})
	}
}
