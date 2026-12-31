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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
)

func TestStreamSSEReadErrorDiscardsPendingEvent(t *testing.T) {
	for _, ending := range []struct{ name, value string }{{"LF", "\n"}, {"CRLF", "\r\n"}, {"CR", "\r"}} {
		for _, background := range []bool{false, true} {
			for _, terminated := range []bool{false, true} {
				name := ending.name
				if background {
					name += "/background"
				} else {
					name += "/foreground"
				}
				if terminated {
					name += "/terminated-line"
				} else {
					name += "/unterminated-line"
				}
				t.Run(name, func(t *testing.T) {
					payload := strings.Join([]string{
						"event: stdout", "data: kept", "",
						"event: execution_complete", `data: {"type":"execution_complete"}`,
					}, ending.value)
					if terminated {
						payload += ending.value
					}
					body := &sseLineEndingBody{Reader: io.MultiReader(strings.NewReader(payload),
						sseLineEndingReadFunc(func([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }))}
					client := NewExecdClient("https://example.com", "tok", WithHTTPClient(&http.Client{
						Transport: sseLineEndingTransport{body: body},
					}))
					var events []StreamEvent
					err := client.RunCommand(context.Background(), RunCommandRequest{Command: "echo hello", Background: background}, func(event StreamEvent) error {
						events = append(events, event)
						return nil
					})
					if !errors.Is(err, io.ErrUnexpectedEOF) {
						t.Errorf("error = %v, want original read error", err)
					}
					want := []StreamEvent{{Event: "stdout", Data: "kept"}}
					if !reflect.DeepEqual(events, want) {
						t.Errorf("events = %#v, want %#v", events, want)
					}
					if !body.closed {
						t.Error("response body was not closed")
					}
				})
			}
		}
	}
}

func TestStreamSSEKeepsDelimitedRawEventsFromReadWithError(t *testing.T) {
	const rawStdout = `{"type":"stdout","text":"kept"}`
	const rawComplete = `{"type":"execution_complete"}`

	for _, ending := range []struct{ name, value string }{{"LF", "\n"}, {"CRLF", "\r\n"}, {"CR", "\r"}} {
		t.Run(ending.name, func(t *testing.T) {
			payload := rawStdout + ending.value + rawComplete
			body := &sseLineEndingBody{Reader: sseLineEndingReadFunc(func(buf []byte) (int, error) {
				if len(buf) < len(payload) {
					t.Fatal("expected the entire payload to fit in a single read")
				}
				return copy(buf, payload), io.ErrUnexpectedEOF
			})}

			var events []StreamEvent
			err := streamSSE(context.Background(), &http.Response{Body: body}, func(event StreamEvent) error {
				events = append(events, event)
				return nil
			})
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("error = %v, want original read error", err)
			}
			want := []StreamEvent{{Event: "stdout", Data: rawStdout}}
			if !reflect.DeepEqual(events, want) {
				t.Errorf("events = %#v, want %#v", events, want)
			}
		})
	}
}

func TestRunCommandForegroundExitBeforeEOF(t *testing.T) {
	const success = `{"type":"execution_complete","exit_code":0}`
	const failure = `{"type":"error","error":{"ename":"CommandExecError","exit_code":7}}`
	callbackErr := errors.New("callback failed")

	for _, tc := range []struct {
		name        string
		prefix      string
		data        string
		callbackErr error
		wantErr     error
	}{
		{"success", "data: ", success, nil, nil},
		{"failure", "data: ", failure, nil, nil},
		{"raw JSON", "", success, nil, nil},
		{"named event", "event: error\ndata: ", `{"error":{"exit_code":-1}}`, nil, nil},
		{"callback error", "data: ", success, callbackErr, callbackErr},
		{"null exit", "data: ", `{"type":"execution_complete","exit_code":null}`, nil, context.DeadlineExceeded},
		{"null error exit", "data: ", `{"type":"error","error":{"exit_code":null}}`, nil, context.DeadlineExceeded},
		{"misplaced error exit", "data: ", `{"type":"error","exit_code":7}`, nil, context.DeadlineExceeded},
		{"invalid exit", "data: ", `{"type":"execution_complete","exit_code":"0"}`, nil, context.DeadlineExceeded},
		{"unrelated event", "data: ", `{"type":"stdout","exit_code":0}`, nil, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A second read hits the deadline while execd keeps the response open.
			body := &sseLineEndingBody{Reader: io.MultiReader(
				strings.NewReader(tc.prefix+tc.data+"\n\n"),
				iotest.ErrReader(context.DeadlineExceeded),
			)}
			client := NewExecdClient("http://unused.invalid", "", WithHTTPClient(&http.Client{
				Transport: sseLineEndingTransport{body: body},
			}))
			var got []string
			err := client.RunCommand(context.Background(), RunCommandRequest{Command: "test"}, func(event StreamEvent) error {
				got = append(got, event.Data)
				return tc.callbackErr
			})
			require.Equal(t, []string{tc.data}, got)
			require.True(t, body.closed, "response body was not closed")
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

func TestRunCommandForegroundTrailingOutput(t *testing.T) {
	const legacy = `{"type":"execution_complete"}`
	const success = `{"type":"execution_complete","exit_code":0}`
	const failure = `{"type":"error","error":{"exit_code":7}}`
	const tail = `{"type":"stdout","text":"tail"}`

	for _, tc := range []struct {
		name     string
		terminal string
		want     []string
	}{
		{"legacy", legacy, []string{legacy, tail}},
		{"success", success, []string{success}},
		{"failure", failure, []string{failure}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Leave the last frame pending until clean EOF.
			body := &sseLineEndingBody{Reader: strings.NewReader("data: " + tc.terminal + "\n\ndata: " + tail)}
			client := NewExecdClient("http://unused.invalid", "", WithHTTPClient(&http.Client{
				Transport: sseLineEndingTransport{body: body},
			}))
			var got []string
			err := client.RunCommand(context.Background(), RunCommandRequest{Command: "test"}, func(event StreamEvent) error {
				got = append(got, event.Data)
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.True(t, body.closed, "response body was not closed")
		})
	}
}

func TestRunCommandTruncatedHTTPBodyPreservesReadError(t *testing.T) {
	const rawStdout = `{"type":"stdout","text":"kept"}`
	const rawComplete = `{"type":"execution_complete","exit_code":0}`

	for _, tc := range []struct {
		name      string
		payload   string
		truncated bool
		want      []StreamEvent
	}{
		{
			name:      "standard SSE block",
			payload:   "event: stdout\ndata: kept\n\nevent: execution_complete\ndata: " + rawComplete + "\n",
			truncated: true,
			want:      []StreamEvent{{Event: "stdout", Data: "kept"}},
		},
		{
			name:      "raw JSON tail on read error",
			payload:   rawStdout + "\n\n" + rawComplete,
			truncated: true,
			want:      []StreamEvent{{Event: "stdout", Data: rawStdout}},
		},
		{
			name:    "raw JSON tail on clean EOF",
			payload: rawStdout + "\n\n" + rawComplete,
			want:    []StreamEvent{{Event: "stdout", Data: rawStdout}, {Event: "execution_complete", Data: rawComplete}},
		},
	} {
		for _, background := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/background=%t", tc.name, background), func(t *testing.T) {
				contentLength := len(tc.payload)
				var wantErr error
				if tc.truncated {
					contentLength += 10
					wantErr = io.ErrUnexpectedEOF
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("Content-Length", fmt.Sprint(contentLength))
					_, _ = io.WriteString(w, tc.payload)
				}))
				defer server.Close()
				client := NewExecdClient(server.URL, "tok")
				var events []StreamEvent
				err := client.RunCommand(context.Background(), RunCommandRequest{Command: "echo hello", Background: background}, func(event StreamEvent) error {
					events = append(events, event)
					return nil
				})
				if !errors.Is(err, wantErr) {
					t.Errorf("error = %v, want %v", err, wantErr)
				}
				if !reflect.DeepEqual(events, tc.want) {
					t.Errorf("events = %#v, want %#v", events, tc.want)
				}
			})
		}
	}
}
