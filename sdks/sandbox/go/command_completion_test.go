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
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRunCommandForegroundStopsAtAuthoritativeExit(t *testing.T) {
	for _, terminal := range []string{
		`{"type":"execution_complete","exit_code":0}`,
		`{"type":"error","error":{"ename":"CommandExecError","evalue":"7","exit_code":7}}`,
	} {
		for _, callbackFails := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/callbackFails=%v", terminal, callbackFails), func(t *testing.T) {
				release := make(chan struct{})
				defer close(release)
				closed := make(chan struct{})
				_, client := newExecdServer(t, func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					_, _ = fmt.Fprint(w, "data: {\"type\":\"stdout\",\"text\":\"tail\"}\n\ndata: "+terminal+"\n\n")
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
						close(closed)
					case <-release:
					}
				})
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				callbackErr := fmt.Errorf("terminal callback failed")
				var got []string
				err := client.RunCommand(ctx, RunCommandRequest{Command: "echo tail"}, func(event StreamEvent) error {
					got = append(got, event.Data)
					if event.Data == terminal && callbackFails {
						return callbackErr
					}
					return nil
				})
				if callbackFails {
					require.ErrorIs(t, err, callbackErr)
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, []string{`{"type":"stdout","text":"tail"}`, terminal}, got)
				select {
				case <-closed:
				case <-time.After(time.Second):
					t.Fatal("response was not closed")
				}
			})
		}
	}
}

func TestRunCommandForegroundNullExitCodeDrainsTrailingOutput(t *testing.T) {
	for _, terminal := range []string{
		`{"type":"execution_complete","exit_code":null}`,
		`{"type":"error","error":{"ename":"CommandExecError","evalue":"7","exit_code":null}}`,
	} {
		t.Run(terminal, func(t *testing.T) {
			frames := []string{terminal, `{"type":"stdout","text":"late output"}`}
			_, client := newExecdServer(t, func(w http.ResponseWriter, r *http.Request) {
				for _, frame := range frames {
					_, _ = fmt.Fprint(w, "data: "+frame+"\n\n")
				}
			})
			var got []string
			err := client.RunCommand(context.Background(), RunCommandRequest{Command: "echo test"}, func(event StreamEvent) error {
				got = append(got, event.Data)
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, frames, got)
		})
	}
}

func TestRunCommandForegroundTruncatedTerminalPreservesReadError(t *testing.T) {
	const stdoutFrame = `{"type":"stdout","text":"kept"}`
	terminals := []struct {
		name  string
		event string
		data  string
	}{
		{
			name:  "execution_complete",
			event: "execution_complete",
			data:  `{"type":"execution_complete","exit_code":0}`,
		},
		{
			name:  "error",
			event: "error",
			data:  `{"type":"error","error":{"ename":"CommandExecError","evalue":"7","exit_code":7}}`,
		},
	}

	for _, terminal := range terminals {
		for _, ending := range []struct{ name, value string }{{"LF", "\n"}, {"CRLF", "\r\n"}, {"CR", "\r"}} {
			for _, terminatedLine := range []bool{false, true} {
				lineState := "unterminated-line"
				if terminatedLine {
					lineState = "terminated-line"
				}
				t.Run(terminal.name+"/"+ending.name+"/"+lineState, func(t *testing.T) {
					payload := strings.Join([]string{
						"event: stdout",
						"data: " + stdoutFrame,
						"",
						"event: " + terminal.event,
						"data: " + terminal.data,
					}, ending.value)
					if terminatedLine {
						payload += ending.value
					}
					body := &sseLineEndingBody{Reader: io.MultiReader(
						strings.NewReader(payload),
						sseLineEndingReadFunc(func([]byte) (int, error) {
							return 0, io.ErrUnexpectedEOF
						}),
					)}
					client := NewExecdClient("https://example.com", "tok", WithHTTPClient(&http.Client{
						Transport: sseLineEndingTransport{body: body},
					}))

					var got []string
					err := client.RunCommand(context.Background(), RunCommandRequest{Command: "echo kept"}, func(event StreamEvent) error {
						got = append(got, event.Data)
						return nil
					})
					require.ErrorIs(t, err, io.ErrUnexpectedEOF)
					require.Equal(t, []string{stdoutFrame}, got)
					require.True(t, body.closed, "stream response must be closed")
				})
			}
		}

		t.Run(terminal.name+"/truncated-http-sse", func(t *testing.T) {
			payload := "data: " + stdoutFrame + "\n\ndata: " + terminal.data + "\n"
			_, client := newExecdServer(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Content-Length", fmt.Sprint(len(payload)+10))
				_, _ = io.WriteString(w, payload)
			})
			var got []string
			err := client.RunCommand(context.Background(), RunCommandRequest{Command: "echo kept"}, func(event StreamEvent) error {
				got = append(got, event.Data)
				return nil
			})
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			require.Equal(t, []string{stdoutFrame}, got)
		})

		t.Run(terminal.name+"/truncated-http-raw-json", func(t *testing.T) {
			payload := stdoutFrame + "\n\n" + terminal.data
			_, client := newExecdServer(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Content-Length", fmt.Sprint(len(payload)+10))
				_, _ = io.WriteString(w, payload)
			})
			var got []string
			err := client.RunCommand(context.Background(), RunCommandRequest{Command: "echo kept"}, func(event StreamEvent) error {
				got = append(got, event.Data)
				return nil
			})
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			require.Equal(t, []string{stdoutFrame}, got)
		})
	}
}
