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
	"sync/atomic"
	"testing"
)

func TestCodeExecutionStreamRequiresOutcome(t *testing.T) {
	methods := []struct {
		name string
		run  func(*CodeInterpreter) (*Execution, error)
	}{
		{"Sandbox.ExecuteCode", func(ci *CodeInterpreter) (*Execution, error) {
			return ci.Sandbox.ExecuteCode(context.Background(), RunCodeRequest{
				Code: "print('partial')", Context: &CodeContext{Language: "python"},
			}, nil)
		}},
		{"CodeInterpreter.Execute", func(ci *CodeInterpreter) (*Execution, error) {
			return ci.Execute(context.Background(), "python", "print('partial')", nil)
		}},
		{"CodeInterpreter.ExecuteInContext", func(ci *CodeInterpreter) (*Execution, error) {
			return ci.ExecuteInContext(context.Background(), "kernel", "python", "print('partial')", nil)
		}},
		{"shell", func(ci *CodeInterpreter) (*Execution, error) {
			return ci.Execute(context.Background(), "", "echo partial", nil)
		}},
		{"background shell", func(ci *CodeInterpreter) (*Execution, error) {
			return ci.Execute(context.Background(), "background-command", "sleep 1", nil)
		}},
	}
	for _, method := range methods {
		for _, tc := range []struct {
			name     string
			frames   []string
			wantID   string
			wantText string
			result   bool
		}{
			{name: "empty"},
			{name: "init", frames: []string{`{"type":"init","text":"kernel"}`}, wantID: "kernel"},
			{name: "stdout", frames: []string{`{"type":"stdout","text":"partial"}`}, wantText: "partial"},
			{name: "result", frames: []string{`{"type":"result","results":{"text":"4"}}`}, result: true},
			{name: "ping", frames: []string{`{"type":"ping"}`}},
		} {
			t.Run(method.name+"/"+tc.name, func(t *testing.T) {
				var requests int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					atomic.AddInt32(&requests, 1)
					if r.URL.Path != "/code" {
						t.Errorf("unexpected path: %s", r.URL.Path)
					}
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					for _, frame := range tc.frames {
						_, _ = fmt.Fprint(w, "data: "+frame+"\n\n")
					}
				}))
				defer srv.Close()

				exec, err := method.run(newTestCodeInterpreter(t, srv.URL))
				require.ErrorIs(t, err, ErrIncompleteCode)
				require.NotNil(t, exec)
				require.Equal(t, tc.wantID, exec.ID)
				require.Equal(t, tc.wantText, exec.Text())
				if tc.result {
					require.Len(t, exec.Results, 1)
					require.Equal(t, "4", exec.Results[0].Text())
				}
				require.Equal(t, int32(1), atomic.LoadInt32(&requests), "code must be submitted once")
			})
		}
	}
}

func TestCodeExecutionStreamPreservesOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		terminal string
		language string
		wantErr  bool
	}{
		{name: "complete", language: "python", terminal: `{"type":"execution_complete","execution_time":1}`},
		{name: "background startup", language: "background-command", terminal: `{"type":"execution_complete","execution_time":1}`},
		{name: "nested error", language: "python", terminal: `{"type":"error","error":{"ename":"NameError","evalue":"missing"}}`, wantErr: true},
		{name: "legacy error", language: "python", terminal: `{"type":"error","ename":"NameError","evalue":"missing"}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				for _, frame := range []string{
					`{"type":"stdout","text":"before"}`,
					tc.terminal,
					`{"type":"stdout","text":"after"}`,
					`{"type":"result","results":{"text":"4"}}`,
				} {
					_, _ = fmt.Fprint(w, "data: "+frame+"\n\n")
				}
			}))
			defer srv.Close()

			exec, err := newTestCodeInterpreter(t, srv.URL).Execute(context.Background(), tc.language, "code", nil)
			require.NoError(t, err)
			require.Equal(t, []string{"before", "after"}, outputTexts(exec.Stdout))
			require.Len(t, exec.Results, 1)
			require.Equal(t, "4", exec.Results[0].Text())
			if tc.wantErr {
				require.NotNil(t, exec.Error)
				require.Equal(t, "NameError", exec.Error.Name)
				require.Equal(t, "missing", exec.Error.Value)
			} else {
				require.NotNil(t, exec.Complete)
			}
		})
	}
}

func TestCodeExecutionStreamPreservesErrors(t *testing.T) {
	callbackErr := errors.New("stdout handler failed")
	for _, tc := range []struct {
		name string
		want error
	}{
		{name: "read", want: io.ErrUnexpectedEOF},
		{name: "read after complete", want: io.ErrUnexpectedEOF},
		{name: "handler", want: callbackErr},
		{name: "cancel", want: context.Canceled},
		{name: "cancel at EOF", want: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				body := `data: {"type":"stdout","text":"kept"}`
				if tc.name != "cancel at EOF" {
					body += "\n\n"
					if tc.name == "read after complete" {
						body += "data: {\"type\":\"execution_complete\"}\n\n"
					}
					w.Header().Set("Content-Length", fmt.Sprint(len(body)+10))
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, body)
			}))
			defer srv.Close()

			handlers := &ExecutionHandlers{OnStdout: func(OutputMessage) error {
				switch tc.name {
				case "handler":
					return callbackErr
				case "cancel", "cancel at EOF":
					cancel()
				}
				return nil
			}}
			exec, err := newTestCodeInterpreter(t, srv.URL).Execute(ctx, "python", "code", handlers)
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, "kept", exec.Text())
		})
	}
}
