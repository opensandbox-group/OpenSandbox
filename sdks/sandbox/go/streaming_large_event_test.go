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

package opensandbox

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Execd emits one unbounded stdout line per event, so parser token limits must not truncate it.
func TestStreaming_LargeEventLine(t *testing.T) {
	text := strings.Repeat("a", 5*1024*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"type":"stdout","text":"` + text + `","timestamp":1}` + "\n\n"))
		_, _ = w.Write([]byte(`{"type":"execution_complete","timestamp":2,"execution_time":1}` + "\r\n\r\n"))
	}))
	defer srv.Close()

	client := NewExecdClient(srv.URL, "tok")
	var events []StreamEvent
	err := client.RunCommand(context.Background(), RunCommandRequest{Command: "base64 -w0 big.bin"}, func(e StreamEvent) error {
		events = append(events, e)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.Equal(t, "stdout", events[0].Event)
	require.True(t, strings.Contains(events[0].Data, text), "stdout payload must be delivered intact")
	require.Equal(t, "execution_complete", events[1].Event)
	require.Equal(t, `{"type":"execution_complete","timestamp":2,"execution_time":1}`, events[1].Data)
}

func TestStreamSSE_FragmentedLineAfterCRLF(t *testing.T) {
	text := strings.Repeat("x", 128*1024)
	body := io.MultiReader(
		strings.NewReader("event: stdout\r"),
		strings.NewReader("\ndata: "+text[:1024]),
		strings.NewReader(text[1024:]+"\r\n\r"),
		strings.NewReader("\ndata: done"),
	)
	var events []StreamEvent
	err := streamSSE(context.Background(), &http.Response{Body: io.NopCloser(body)}, func(e StreamEvent) error {
		events = append(events, e)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []StreamEvent{{Event: "stdout", Data: text}, {Data: "done"}}, events)
}

type sseChunkReader struct {
	reader *strings.Reader
}

func (r sseChunkReader) Read(p []byte) (int, error) {
	if len(p) > 4096 {
		p = p[:4096]
	}
	return r.reader.Read(p)
}

func BenchmarkStreamSSEFragmentedLine(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{"64KiB", 64 << 10},
		{"256KiB", 256 << 10},
		{"1MiB", 1 << 20},
	} {
		b.Run(tc.name, func(b *testing.B) {
			payload := "data: " + strings.Repeat("a", tc.size) + "\n\n"
			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				resp := &http.Response{Body: io.NopCloser(sseChunkReader{strings.NewReader(payload)})}
				err := streamSSE(context.Background(), resp, func(e StreamEvent) error {
					if len(e.Data) != tc.size {
						b.Fatalf("got %d bytes, want %d", len(e.Data), tc.size)
					}
					return nil
				})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
