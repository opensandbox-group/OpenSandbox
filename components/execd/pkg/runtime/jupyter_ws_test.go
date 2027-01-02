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

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	execdflag "github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
)

func newMockJupyterServer(t *testing.T, wsHandler func(conn *websocket.Conn, r *http.Request, connNum int)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var wsConns atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/kernelspecs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kernelspecs":{"opensandbox-python":{"spec":{"language":"python"}}}}`))
	})
	mux.HandleFunc("/api/sessions", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"test-session","kernel":{"id":"test-kernel"}}`))
	})
	mux.HandleFunc("/api/sessions/test-session", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	})
	mux.HandleFunc("/api/kernels", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"test-kernel"}]`))
	})
	mux.HandleFunc("/api/kernels/test-kernel/interrupt", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/kernels/test-kernel/channels", func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{
			CheckOrigin: func(*http.Request) bool { return true },
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("websocket upgrade failed: %v", err)
			return
		}
		defer conn.Close()
		n := int(wsConns.Add(1))
		wsHandler(conn, r, n)
	})
	return httptest.NewServer(mux), &wsConns
}

func writeJupyterMsg(t *testing.T, conn *websocket.Conn, kind execute.MessageType, parent execute.Header, content any) bool {
	t.Helper()
	raw, err := json.Marshal(content)
	if err != nil {
		t.Errorf("marshal %s: %v", kind, err)
		return false
	}
	err = conn.WriteJSON(execute.Message{
		Header:       execute.Header{MessageID: "srv-" + string(kind), MessageType: string(kind)},
		ParentHeader: parent,
		Content:      raw,
	})
	return err == nil
}

func TestRunJupyterReusesPersistentWebSocketWithStableSessionID(t *testing.T) {
	wsClosed := make(chan struct{}, 4)
	var mu sync.Mutex
	var querySessionIDs []string
	var headerSessionIDs []string
	var receivedCodes []string

	server, wsConns := newMockJupyterServer(t, func(conn *websocket.Conn, r *http.Request, _ int) {
		defer func() { wsClosed <- struct{}{} }()
		mu.Lock()
		querySessionIDs = append(querySessionIDs, r.URL.Query().Get("session_id"))
		mu.Unlock()

		for {
			var msg execute.Message
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			var req execute.ExecuteRequest
			if err := json.Unmarshal(msg.Content, &req); err != nil {
				t.Errorf("unmarshal execute_request: %v", err)
				return
			}
			mu.Lock()
			headerSessionIDs = append(headerSessionIDs, msg.Header.Session)
			receivedCodes = append(receivedCodes, req.Code)
			mu.Unlock()

			if !writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateBusy}) {
				return
			}
			if strings.Contains(req.Code, "1/0") {
				errOut := execute.ErrorOutput{EName: "ZeroDivisionError", EValue: "division by zero"}
				if !writeJupyterMsg(t, conn, execute.MsgError, msg.Header, errOut) ||
					!writeJupyterMsg(t, conn, execute.MsgExecuteReply, msg.Header, execute.ExecuteReply{Status: "error", ExecutionCount: 2, ErrorOutput: errOut}) ||
					!writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateIdle}) {
					return
				}
				continue
			}
			if !writeJupyterMsg(t, conn, execute.MsgStream, msg.Header, execute.StreamOutput{Name: execute.StreamStdout, Text: req.Code + "\n"}) ||
				!writeJupyterMsg(t, conn, execute.MsgExecuteReply, msg.Header, execute.ExecuteReply{Status: "ok", ExecutionCount: 1}) ||
				!writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateIdle}) {
				return
			}
		}
	})
	defer server.Close()

	ctrl := NewController(server.URL, "test-token")
	sessionID, err := ctrl.CreateContext(context.Background(), &CreateContextRequest{Language: Python})
	require.NoError(t, err)

	runCell := func(code string) (stdout string, errOut *execute.ErrorOutput, completed bool) {
		execErr := ctrl.Execute(&ExecuteCodeRequest{
			Language: Python,
			Context:  sessionID,
			Code:     code,
			Hooks: ExecuteResultHook{
				OnExecuteStdout:   func(text string) { stdout += text },
				OnExecuteError:    func(e *execute.ErrorOutput) { errOut = e },
				OnExecuteComplete: func(time.Duration) { completed = true },
			},
		})
		require.NoError(t, execErr)
		return stdout, errOut, completed
	}

	out1, err1, ok1 := runCell("print(1)")
	require.Equal(t, "print(1)\n", out1)
	require.Nil(t, err1)
	require.True(t, ok1)

	_, err2, ok2 := runCell("1/0")
	require.NotNil(t, err2)
	require.Equal(t, "ZeroDivisionError", err2.EName)
	require.False(t, ok2)

	out3, err3, ok3 := runCell("print(3)")
	require.Equal(t, "print(3)\n", out3)
	require.Nil(t, err3)
	require.True(t, ok3)

	require.Equal(t, int32(1), wsConns.Load(), "sequential cells in one context must reuse a single persistent websocket")

	mu.Lock()
	require.Len(t, querySessionIDs, 1)
	require.NotEmpty(t, querySessionIDs[0], "channels websocket URL must carry a stable session_id query parameter")
	require.Equal(t, []string{"print(1)", "1/0", "print(3)"}, receivedCodes)
	for _, hdrSession := range headerSessionIDs {
		require.Equal(t, querySessionIDs[0], hdrSession, "execute_request header.session must match websocket session_id")
	}
	mu.Unlock()

	require.NoError(t, ctrl.DeleteContext(sessionID))
	select {
	case <-wsClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("DeleteContext did not close the context's persistent kernel websocket")
	}
}

func TestRunJupyterReconnectsWhenIdleWebSocketDrops(t *testing.T) {
	var mu sync.Mutex
	var querySessionIDs []string
	var firstConn *websocket.Conn
	firstCellDone := make(chan struct{})

	server, wsConns := newMockJupyterServer(t, func(conn *websocket.Conn, r *http.Request, connNum int) {
		mu.Lock()
		querySessionIDs = append(querySessionIDs, r.URL.Query().Get("session_id"))
		if connNum == 1 {
			firstConn = conn
		}
		mu.Unlock()

		for {
			var msg execute.Message
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			var req execute.ExecuteRequest
			if err := json.Unmarshal(msg.Content, &req); err != nil {
				return
			}
			if !writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateBusy}) ||
				!writeJupyterMsg(t, conn, execute.MsgStream, msg.Header, execute.StreamOutput{Name: execute.StreamStdout, Text: req.Code + "\n"}) ||
				!writeJupyterMsg(t, conn, execute.MsgExecuteReply, msg.Header, execute.ExecuteReply{Status: "ok", ExecutionCount: connNum}) ||
				!writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateIdle}) {
				return
			}
			if connNum == 1 {
				select {
				case <-firstCellDone:
				default:
					close(firstCellDone)
				}
			}
		}
	})
	defer server.Close()

	ctrl := NewController(server.URL, "test-token")
	sessionID, err := ctrl.CreateContext(context.Background(), &CreateContextRequest{Language: Python})
	require.NoError(t, err)
	defer func() { _ = ctrl.DeleteContext(sessionID) }()

	var out1 string
	require.NoError(t, ctrl.Execute(&ExecuteCodeRequest{
		Language: Python,
		Context:  sessionID,
		Code:     "first",
		Hooks:    ExecuteResultHook{OnExecuteStdout: func(s string) { out1 += s }},
	}))
	require.Equal(t, "first\n", out1)
	<-firstCellDone

	// Drop the idle persistent websocket from the server side between requests
	// and wait until the client reader observes the idle close.
	mu.Lock()
	c1 := firstConn
	mu.Unlock()
	require.NotNil(t, c1)
	_ = c1.Close()

	kernel := ctrl.getJupyterKernel(sessionID)
	require.NotNil(t, kernel)
	require.Eventually(t, func() bool {
		return !kernel.client.IsConnected()
	}, 2*time.Second, 5*time.Millisecond, "idle websocket close must be detected before next request")

	var out2 string
	require.NoError(t, ctrl.Execute(&ExecuteCodeRequest{
		Language: Python,
		Context:  sessionID,
		Code:     "second",
		Hooks:    ExecuteResultHook{OnExecuteStdout: func(s string) { out2 += s }},
	}))
	require.Equal(t, "second\n", out2)
	require.Equal(t, int32(2), wsConns.Load(), "must dial a fresh websocket after idle connection drop")

	mu.Lock()
	require.Len(t, querySessionIDs, 2)
	require.NotEmpty(t, querySessionIDs[0])
	require.Equal(t, querySessionIDs[0], querySessionIDs[1], "reconnected websocket must preserve the context session_id")
	mu.Unlock()
}

func TestRunJupyterRecyclesWebSocketAfterAcknowledgmentTimeout(t *testing.T) {
	prevAckTimeout := execdflag.JupyterExecuteAcknowledgmentTimeout
	execdflag.JupyterExecuteAcknowledgmentTimeout = 150 * time.Millisecond
	t.Cleanup(func() { execdflag.JupyterExecuteAcknowledgmentTimeout = prevAckTimeout })

	conn1Closed := make(chan struct{}, 1)
	server, wsConns := newMockJupyterServer(t, func(conn *websocket.Conn, _ *http.Request, connNum int) {
		if connNum == 1 {
			defer func() { conn1Closed <- struct{}{} }()
			var msg execute.Message
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			// Silently drop the execute_request (never acknowledge) and hold open.
			_, _, _ = conn.ReadMessage()
			return
		}
		for {
			var msg execute.Message
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			if !writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateBusy}) ||
				!writeJupyterMsg(t, conn, execute.MsgStream, msg.Header, execute.StreamOutput{Name: execute.StreamStdout, Text: "recovered\n"}) ||
				!writeJupyterMsg(t, conn, execute.MsgExecuteReply, msg.Header, execute.ExecuteReply{Status: "ok", ExecutionCount: 1}) ||
				!writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateIdle}) {
				return
			}
		}
	})
	defer server.Close()

	ctrl := NewController(server.URL, "test-token")
	sessionID, err := ctrl.CreateContext(context.Background(), &CreateContextRequest{Language: Python})
	require.NoError(t, err)
	defer func() { _ = ctrl.DeleteContext(sessionID) }()

	var err1 *execute.ErrorOutput
	require.NoError(t, ctrl.Execute(&ExecuteCodeRequest{
		Language: Python,
		Context:  sessionID,
		Code:     "dropped()",
		Hooks:    ExecuteResultHook{OnExecuteError: func(e *execute.ErrorOutput) { err1 = e }},
	}))
	require.NotNil(t, err1)
	require.Equal(t, "KernelAcknowledgmentTimeout", err1.EName)

	select {
	case <-conn1Closed:
	case <-time.After(2 * time.Second):
		t.Fatal("wedged websocket was not closed after KernelAcknowledgmentTimeout")
	}

	var out2 string
	var err2 *execute.ErrorOutput
	require.NoError(t, ctrl.Execute(&ExecuteCodeRequest{
		Language: Python,
		Context:  sessionID,
		Code:     "ok()",
		Hooks: ExecuteResultHook{
			OnExecuteStdout: func(s string) { out2 += s },
			OnExecuteError:  func(e *execute.ErrorOutput) { err2 = e },
		},
	}))
	require.Nil(t, err2)
	require.Equal(t, "recovered\n", out2)
	require.Equal(t, int32(2), wsConns.Load())
}

func TestRunJupyterRecyclesWebSocketAfterContextCancellation(t *testing.T) {
	conn1Closed := make(chan struct{}, 1)
	server, wsConns := newMockJupyterServer(t, func(conn *websocket.Conn, _ *http.Request, connNum int) {
		if connNum == 1 {
			defer func() { conn1Closed <- struct{}{} }()
			var msg execute.Message
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			_ = writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateBusy})
			_, _, _ = conn.ReadMessage()
			return
		}
		for {
			var msg execute.Message
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			if !writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateBusy}) ||
				!writeJupyterMsg(t, conn, execute.MsgStream, msg.Header, execute.StreamOutput{Name: execute.StreamStdout, Text: "after-cancel\n"}) ||
				!writeJupyterMsg(t, conn, execute.MsgExecuteReply, msg.Header, execute.ExecuteReply{Status: "ok", ExecutionCount: 1}) ||
				!writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateIdle}) {
				return
			}
		}
	})
	defer server.Close()

	ctrl := NewController(server.URL, "test-token")
	sessionID, err := ctrl.CreateContext(context.Background(), &CreateContextRequest{Language: Python})
	require.NoError(t, err)
	defer func() { _ = ctrl.DeleteContext(sessionID) }()

	execErr := ctrl.Execute(&ExecuteCodeRequest{
		Language: Python,
		Context:  sessionID,
		Code:     "import time; time.sleep(60)",
		Timeout:  100 * time.Millisecond,
	})
	require.ErrorContains(t, execErr, "context cancelled")

	select {
	case <-conn1Closed:
	case <-time.After(2 * time.Second):
		t.Fatal("websocket was not closed after context cancellation")
	}

	var out2 string
	require.NoError(t, ctrl.Execute(&ExecuteCodeRequest{
		Language: Python,
		Context:  sessionID,
		Code:     "print('after-cancel')",
		Hooks:    ExecuteResultHook{OnExecuteStdout: func(s string) { out2 += s }},
	}))
	require.Equal(t, "after-cancel\n", out2)
	require.Equal(t, int32(2), wsConns.Load())
}

func TestRunJupyterDoesNotSendCodeAfterDisconnectDuringKernelCreation(t *testing.T) {
	var sent atomic.Int32
	closed := make(chan struct{}, 2)
	jupyterServer, _ := newMockJupyterServer(t, func(conn *websocket.Conn, _ *http.Request, _ int) {
		defer func() { closed <- struct{}{} }()
		for {
			var msg execute.Message
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			sent.Add(1)
			if !writeJupyterMsg(t, conn, execute.MsgExecuteReply, msg.Header, execute.ExecuteReply{Status: "ok", ExecutionCount: 1}) ||
				!writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateIdle}) {
				return
			}
		}
	})
	defer jupyterServer.Close()

	requestCtx, disconnect := context.WithCancel(context.Background())
	defer disconnect()
	var sessionsCreated atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/sessions":
			sessionsCreated.Add(1)
		case "/api/kernels":
			// Listing the kernels is the last step of kernel creation.
			disconnect()
		}
		jupyterServer.Config.Handler.ServeHTTP(w, r)
	}))
	defer server.Close()

	ctrl := NewController(server.URL, "test-token")
	defer ctrl.Reset()
	err := ctrl.Execute(&ExecuteCodeRequest{
		Language:           Python,
		Code:               "print(1)",
		CancelOnDisconnect: true,
		RequestContext:     requestCtx,
	})
	require.ErrorIs(t, err, context.Canceled)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the kernel websocket was not closed")
	}
	require.Zero(t, sent.Load(), "the code must not be sent after the client disconnected")

	require.NoError(t, ctrl.Execute(&ExecuteCodeRequest{Language: Python, Code: "print(2)"}))
	require.Equal(t, int32(1), sent.Load())
	require.Equal(t, int32(1), sessionsCreated.Load(), "the next execution must reuse the kernel")
}

func TestRunJupyterDeleteContextDuringExecutionClosesWebSocketWhenDone(t *testing.T) {
	inFlight := make(chan struct{})
	releaseExec := make(chan struct{})
	wsClosed := make(chan struct{}, 1)

	server, _ := newMockJupyterServer(t, func(conn *websocket.Conn, _ *http.Request, _ int) {
		defer func() { wsClosed <- struct{}{} }()
		var msg execute.Message
		if err := conn.ReadJSON(&msg); err != nil {
			return
		}
		if !writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateBusy}) {
			return
		}
		close(inFlight)
		<-releaseExec
		if !writeJupyterMsg(t, conn, execute.MsgStream, msg.Header, execute.StreamOutput{Name: execute.StreamStdout, Text: "done\n"}) ||
			!writeJupyterMsg(t, conn, execute.MsgExecuteReply, msg.Header, execute.ExecuteReply{Status: "ok", ExecutionCount: 1}) ||
			!writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateIdle}) {
			return
		}
		_, _, _ = conn.ReadMessage()
	})
	defer server.Close()

	ctrl := NewController(server.URL, "test-token")
	sessionID, err := ctrl.CreateContext(context.Background(), &CreateContextRequest{Language: Python})
	require.NoError(t, err)

	execDone := make(chan error, 1)
	var out string
	go func() {
		execDone <- ctrl.Execute(&ExecuteCodeRequest{
			Language: Python,
			Context:  sessionID,
			Code:     "long_running()",
			Hooks:    ExecuteResultHook{OnExecuteStdout: func(s string) { out += s }},
		})
	}()

	<-inFlight
	require.NoError(t, ctrl.DeleteContext(sessionID))
	close(releaseExec)

	select {
	case err := <-execDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight execution hung after concurrent DeleteContext")
	}
	require.Equal(t, "done\n", out)

	select {
	case <-wsClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("persistent websocket was not closed after execution completed for deleted context")
	}
}

// Deleting the context shuts its kernel down in Jupyter, so the running
// cell never replies. The execution must end with an error after the grace
// period instead of keeping the POST /code stream open forever.
func TestRunJupyterDeleteContextEndsExecutionWhenKernelNeverReplies(t *testing.T) {
	prev := contextDeletedGrace
	contextDeletedGrace = 200 * time.Millisecond
	t.Cleanup(func() { contextDeletedGrace = prev })

	inFlight := make(chan struct{})
	wsClosed := make(chan struct{}, 1)
	server, _ := newMockJupyterServer(t, func(conn *websocket.Conn, _ *http.Request, _ int) {
		defer func() { wsClosed <- struct{}{} }()
		var msg execute.Message
		if err := conn.ReadJSON(&msg); err != nil {
			return
		}
		if !writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateBusy}) {
			return
		}
		close(inFlight)
		// The kernel is gone: keep the socket open, never reply.
		_, _, _ = conn.ReadMessage()
	})
	defer server.Close()

	ctrl := NewController(server.URL, "test-token")
	sessionID, err := ctrl.CreateContext(context.Background(), &CreateContextRequest{Language: Python})
	require.NoError(t, err)

	execDone := make(chan error, 1)
	var errName string
	go func() {
		execDone <- ctrl.Execute(&ExecuteCodeRequest{
			Language: Python,
			Context:  sessionID,
			Code:     "import time; time.sleep(600)",
			Hooks:    ExecuteResultHook{OnExecuteError: func(e *execute.ErrorOutput) { errName = e.EName }},
		})
	}()

	<-inFlight
	require.NoError(t, ctrl.DeleteContext(sessionID))

	select {
	case err := <-execDone:
		require.ErrorIs(t, err, ErrContextNotFound)
	case <-time.After(5 * time.Second):
		t.Fatal("execution kept waiting for a deleted context's kernel")
	}
	require.Equal(t, "ContextDeleted", errName)

	select {
	case <-wsClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("websocket of the deleted context was not closed")
	}
}

// scriptedJupyterClient hands each execution's results channel to the test,
// which then plays the kernel on it.
type scriptedJupyterClient struct {
	executions  chan chan *execute.ExecutionResult
	interrupts  atomic.Int32
	disconnects atomic.Int32
}

func (c *scriptedJupyterClient) IsConnected() bool            { return true }
func (c *scriptedJupyterClient) ConnectToKernel(string) error { return nil }
func (c *scriptedJupyterClient) DisconnectFromKernel()        { c.disconnects.Add(1) }
func (c *scriptedJupyterClient) DeleteSession(string) error   { return nil }
func (c *scriptedJupyterClient) InterruptKernel(string) error { c.interrupts.Add(1); return nil }
func (c *scriptedJupyterClient) ExecuteCodeStream(_, _ string, resultChan chan *execute.ExecutionResult) error {
	c.executions <- resultChan
	return nil
}

// scriptedJupyterRun is one runJupyterCode call on a scriptedJupyterClient.
// The grace period after a delete runs out only when the test calls
// fireGrace, and a stdout hook whose text starts with "hold" (or the first
// terminal hook, with holdTerminal) blocks until release, so the test
// decides what is ready when the loop next selects. It swaps the package
// var startContextDeletedGrace, so tests using it must not run in parallel.
type scriptedJupyterRun struct {
	t            *testing.T
	client       *scriptedJupyterClient
	kernel       *jupyterKernel
	results      chan *execute.ExecutionResult
	cancel       context.CancelFunc
	graceStarted chan struct{}
	graceCh      chan time.Time
	held         chan struct{}
	releaseCh    chan struct{}
	done         chan error

	mu     sync.Mutex
	events []string
}

func startScriptedJupyterRun(t *testing.T, holdTerminal bool) *scriptedJupyterRun {
	t.Helper()
	r := &scriptedJupyterRun{
		t:            t,
		client:       &scriptedJupyterClient{executions: make(chan chan *execute.ExecutionResult, 1)},
		graceStarted: make(chan struct{}, 1),
		graceCh:      make(chan time.Time),
		held:         make(chan struct{}),
		releaseCh:    make(chan struct{}),
		done:         make(chan error, 1),
	}
	prev := startContextDeletedGrace
	startContextDeletedGrace = func() (<-chan time.Time, func() bool) {
		r.graceStarted <- struct{}{}
		return r.graceCh, func() bool { return true }
	}
	t.Cleanup(func() { startContextDeletedGrace = prev })

	hold := func() {
		r.held <- struct{}{}
		<-r.releaseCh
	}
	var terminalHeld atomic.Bool
	holdFirstTerminal := func() {
		if holdTerminal && terminalHeld.CompareAndSwap(false, true) {
			hold()
		}
	}
	request := &ExecuteCodeRequest{Hooks: ExecuteResultHook{
		OnExecuteStdout: func(text string) {
			r.record("stdout:" + text)
			if strings.HasPrefix(text, "hold") {
				hold()
			}
		},
		OnExecuteStatus: func(status string) { r.record("status:" + status) },
		OnExecuteError: func(e *execute.ErrorOutput) {
			r.record("error:" + e.EName)
			holdFirstTerminal()
		},
		OnExecuteComplete: func(time.Duration) {
			r.record("complete")
			holdFirstTerminal()
		},
	}}
	request.SetDefaultHooks()

	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	t.Cleanup(cancel)
	r.kernel = &jupyterKernel{kernelID: "kernel", client: r.client, language: Python}
	go func() { r.done <- (&Controller{}).runJupyterCode(ctx, r.kernel, request) }()
	select {
	case r.results = <-r.client.executions:
	case <-time.After(5 * time.Second):
		t.Fatal("execution was not started")
	}
	return r
}

func (r *scriptedJupyterRun) record(event string) {
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()
}

func (r *scriptedJupyterRun) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

// deleteContext deletes the context and waits until the execution has
// started its grace period.
func (r *scriptedJupyterRun) deleteContext() {
	r.t.Helper()
	r.kernel.markDeletedAndDisconnect()
	select {
	case <-r.graceStarted:
	case <-time.After(5 * time.Second):
		r.t.Fatal("grace period was not started after the delete")
	}
}

func (r *scriptedJupyterRun) fireGrace() { close(r.graceCh) }

func (r *scriptedJupyterRun) output(text string) {
	r.results <- &execute.ExecutionResult{Stream: []*execute.StreamOutput{{Name: execute.StreamStdout, Text: text}}}
}

// hold delivers a "hold" output and waits until its hook blocks the loop.
func (r *scriptedJupyterRun) hold(text string) {
	r.t.Helper()
	r.output(text)
	r.waitHeld()
}

func (r *scriptedJupyterRun) waitHeld() {
	r.t.Helper()
	select {
	case <-r.held:
	case <-time.After(5 * time.Second):
		r.t.Fatal("execution did not reach the held hook")
	}
}

func (r *scriptedJupyterRun) release() { r.releaseCh <- struct{}{} }

// finish sends the terminal result and closes results, as the kernel client
// does.
func (r *scriptedJupyterRun) finish(terminal *execute.ExecutionResult) {
	r.results <- terminal
	close(r.results)
}

func (r *scriptedJupyterRun) wait() error {
	r.t.Helper()
	select {
	case err := <-r.done:
		return err
	case <-time.After(5 * time.Second):
		r.t.Fatal("execution did not end")
		return nil
	}
}

type jupyterTerminalCase struct {
	name   string
	result func() *execute.ExecutionResult
	events []string
}

func jupyterTerminalCases() []jupyterTerminalCase {
	failure := func(name string) func() *execute.ExecutionResult {
		return func() *execute.ExecutionResult {
			return &execute.ExecutionResult{Status: "error", Error: &execute.ErrorOutput{EName: name, EValue: name}}
		}
	}
	return []jupyterTerminalCase{
		{"complete", func() *execute.ExecutionResult { return &execute.ExecutionResult{ExecutionTime: time.Millisecond} }, []string{"complete"}},
		{"ValueError", failure("ValueError"), []string{"status:error", "error:ValueError"}},
		{"KernelDied", failure("KernelDied"), []string{"status:error", "error:KernelDied"}},
		{"KernelConnectionLost", failure("KernelConnectionLost"), []string{"status:error", "error:KernelConnectionLost"}},
	}
}

// interruptions are the two ways the loop ends an execution without a reply:
// the grace period after a delete runs out, or the request times out.
var jupyterInterruptions = []string{"grace", "timeout"}

func (r *scriptedJupyterRun) interrupt(kind string) {
	if kind == "grace" {
		r.fireGrace()
	} else {
		r.cancel()
	}
}

// The kernel's terminal result was dispatched first; a grace period or
// timeout that fires while its hook is still running must not add a second
// terminal event.
func TestRunJupyterNoSecondTerminalEventAfterResult(t *testing.T) {
	for _, tc := range jupyterTerminalCases() {
		for _, interruption := range jupyterInterruptions {
			t.Run(tc.name+"/"+interruption, func(t *testing.T) {
				for range 20 {
					r := startScriptedJupyterRun(t, true)
					if interruption == "grace" {
						r.deleteContext()
					}
					r.finish(tc.result())
					r.waitHeld()
					r.interrupt(interruption)
					r.release()

					require.NoError(t, r.wait())
					require.Equal(t, tc.events, r.recorded())
					require.Zero(t, r.client.interrupts.Load())
				}
			})
		}
	}
}

// The kernel's terminal result is queued when the grace period or timeout
// fires, so both cases are ready at the next select. Whichever one select
// picks, the kernel's result is the only terminal event.
func TestRunJupyterQueuedTerminalResultWinsOverInterruption(t *testing.T) {
	for _, tc := range jupyterTerminalCases() {
		for _, interruption := range jupyterInterruptions {
			t.Run(tc.name+"/"+interruption, func(t *testing.T) {
				for range 20 {
					r := startScriptedJupyterRun(t, false)
					if interruption == "grace" {
						r.deleteContext()
					}
					r.hold("hold")
					r.interrupt(interruption)
					r.finish(tc.result())
					r.release()

					require.NoError(t, r.wait())
					require.Equal(t, append([]string{"stdout:hold"}, tc.events...), r.recorded())
					require.Zero(t, r.client.interrupts.Load())
				}
			})
		}
	}
}

// When the grace period and the timeout have both run out, the execution
// ends with ContextDeleted: the kernel is gone, so it is not interrupted.
func TestRunJupyterExpiredGraceWinsOverTimeout(t *testing.T) {
	for range 20 {
		r := startScriptedJupyterRun(t, false)
		r.deleteContext()
		r.hold("hold")
		r.fireGrace()
		r.cancel()
		r.release()

		require.ErrorIs(t, r.wait(), ErrContextNotFound)
		require.Equal(t, []string{"stdout:hold", "error:ContextDeleted"}, r.recorded())
		require.Zero(t, r.client.interrupts.Load())
	}
}

// Random scripts checked against a model of the rules. Each round holds the
// loop in a hook, makes some output, a delete, the end of the grace period, a
// timeout and the kernel's terminal result ready together, then releases it.
// Output queued before the loop gives up is delivered, a queued terminal
// result always wins, an expired grace period wins over a timeout, and there
// is exactly one terminal event.
func TestRunJupyterTerminalEventMatchesModel(t *testing.T) {
	seed := time.Now().UnixNano()
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewPCG(uint64(seed), 0))
	terminals := jupyterTerminalCases()

	for range 200 {
		r := startScriptedJupyterRun(t, false)
		var want []string
		outcome := ""
		deleted, armed := false, false
		for round := 0; outcome == ""; round++ {
			hold := fmt.Sprintf("hold-%d", round)
			r.hold(hold)
			want = append(want, "stdout:"+hold)
			for i := range rng.IntN(4) {
				out := fmt.Sprintf("out-%d-%d", round, i)
				r.output(out)
				want = append(want, "stdout:"+out)
			}
			if !deleted && rng.IntN(3) == 0 {
				r.kernel.markDeletedAndDisconnect()
				deleted = true
			}
			lastRound := round == 3
			graceFired := armed && (lastRound || rng.IntN(3) == 0)
			timedOut := rng.IntN(4) == 0 || (lastRound && !graceFired)
			queueTerminal := rng.IntN(3) == 0 || (lastRound && rng.IntN(2) == 0)
			terminal := terminals[rng.IntN(len(terminals))]
			if graceFired {
				r.fireGrace()
			}
			if timedOut {
				r.cancel()
			}
			if queueTerminal {
				r.finish(terminal.result())
			}
			r.release()

			switch {
			case queueTerminal:
				want, outcome = append(want, terminal.events...), "result"
			case graceFired:
				want, outcome = append(want, "error:ContextDeleted"), "deleted"
			case timedOut:
				want, outcome = append(want, "error:ContextCancelled"), "cancelled"
			}
			if deleted && !armed && outcome == "" {
				// The grace period starts when the loop sees the delete,
				// so it can only run out in a later round.
				select {
				case <-r.graceStarted:
				case <-time.After(5 * time.Second):
					t.Fatal("grace period was not started after the delete")
				}
				armed = true
			}
		}

		err := r.wait()
		switch outcome {
		case "result":
			require.NoError(t, err)
		case "deleted":
			require.ErrorIs(t, err, ErrContextNotFound)
		case "cancelled":
			require.ErrorContains(t, err, "context cancelled")
		}
		require.Equal(t, want, r.recorded())
		wantInterrupts := int32(0)
		if outcome == "cancelled" {
			wantInterrupts = 1
		}
		require.Equal(t, wantInterrupts, r.client.interrupts.Load())
	}
}

func TestRunJupyterResetClosesPersistentWebSocket(t *testing.T) {
	wsClosed := make(chan struct{}, 1)
	server, _ := newMockJupyterServer(t, func(conn *websocket.Conn, _ *http.Request, _ int) {
		defer func() { wsClosed <- struct{}{} }()
		for {
			var msg execute.Message
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			if !writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateBusy}) ||
				!writeJupyterMsg(t, conn, execute.MsgExecuteReply, msg.Header, execute.ExecuteReply{Status: "ok", ExecutionCount: 1}) ||
				!writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateIdle}) {
				return
			}
		}
	})
	defer server.Close()

	ctrl := NewController(server.URL, "test-token")
	sessionID, err := ctrl.CreateContext(context.Background(), &CreateContextRequest{Language: Python})
	require.NoError(t, err)

	require.NoError(t, ctrl.Execute(&ExecuteCodeRequest{
		Language: Python,
		Context:  sessionID,
		Code:     "1+1",
	}))

	ctrl.Reset()
	select {
	case <-wsClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("Reset did not close the persistent kernel websocket")
	}
}

type interceptingJupyterClient struct {
	jupyterKernelClient
	onExecute func(kernelID, code string, resultChan chan *execute.ExecutionResult) error
}

func (c *interceptingJupyterClient) ExecuteCodeStream(kernelID, code string, resultChan chan *execute.ExecutionResult) error {
	if c.onExecute != nil {
		return c.onExecute(kernelID, code, resultChan)
	}
	return c.jupyterKernelClient.ExecuteCodeStream(kernelID, code, resultChan)
}

func TestRunJupyterReconnectsOnceOnPreSendDisconnect(t *testing.T) {
	var mu sync.Mutex
	var querySessionIDs []string
	var headerSessionIDs []string
	var receivedCodes []string

	server, wsConns := newMockJupyterServer(t, func(conn *websocket.Conn, r *http.Request, connNum int) {
		mu.Lock()
		querySessionIDs = append(querySessionIDs, r.URL.Query().Get("session_id"))
		mu.Unlock()

		for {
			var msg execute.Message
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			var req execute.ExecuteRequest
			if err := json.Unmarshal(msg.Content, &req); err != nil {
				return
			}
			mu.Lock()
			headerSessionIDs = append(headerSessionIDs, msg.Header.Session)
			receivedCodes = append(receivedCodes, req.Code)
			mu.Unlock()
			if !writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateBusy}) ||
				!writeJupyterMsg(t, conn, execute.MsgStream, msg.Header, execute.StreamOutput{Name: execute.StreamStdout, Text: req.Code + "\n"}) ||
				!writeJupyterMsg(t, conn, execute.MsgExecuteReply, msg.Header, execute.ExecuteReply{Status: "ok", ExecutionCount: connNum}) ||
				!writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateIdle}) {
				return
			}
		}
	})
	defer server.Close()

	ctrl := NewController(server.URL, "test-token")
	sessionID, err := ctrl.CreateContext(context.Background(), &CreateContextRequest{Language: Python})
	require.NoError(t, err)
	defer func() { _ = ctrl.DeleteContext(sessionID) }()

	var out1 string
	require.NoError(t, ctrl.Execute(&ExecuteCodeRequest{
		Language: Python,
		Context:  sessionID,
		Code:     "first",
		Hooks:    ExecuteResultHook{OnExecuteStdout: func(s string) { out1 += s }},
	}))
	require.Equal(t, "first\n", out1)
	require.Equal(t, int32(1), wsConns.Load())

	kernel := ctrl.getJupyterKernel(sessionID)
	require.NotNil(t, kernel)
	require.True(t, kernel.client.IsConnected())

	// Simulate an idle disconnect observed between IsConnected() and WriteJSON so
	// ExecuteCodeStream returns execute.ErrNotConnected without sending anything.
	realClient := kernel.client
	var execAttempts atomic.Int32
	kernel.client = &interceptingJupyterClient{
		jupyterKernelClient: realClient,
		onExecute: func(kernelID, code string, resultChan chan *execute.ExecutionResult) error {
			if execAttempts.Add(1) == 1 {
				realClient.DisconnectFromKernel()
			}
			return realClient.ExecuteCodeStream(kernelID, code, resultChan)
		},
	}

	var out2 string
	var completed bool
	require.NoError(t, ctrl.Execute(&ExecuteCodeRequest{
		Language: Python,
		Context:  sessionID,
		Code:     "second",
		Hooks: ExecuteResultHook{
			OnExecuteStdout:   func(s string) { out2 += s },
			OnExecuteComplete: func(time.Duration) { completed = true },
		},
	}))
	require.Equal(t, "second\n", out2)
	require.True(t, completed)
	require.Equal(t, int32(2), execAttempts.Load(), "pre-send disconnect must retry once")
	require.Equal(t, int32(2), wsConns.Load(), "pre-send disconnect must dial exactly one replacement websocket")

	mu.Lock()
	require.Equal(t, []string{"first", "second"}, receivedCodes)
	require.Len(t, querySessionIDs, 2)
	require.NotEmpty(t, querySessionIDs[0])
	require.Equal(t, querySessionIDs[0], querySessionIDs[1], "reconnected websocket must keep the same session_id")
	for _, hdrSession := range headerSessionIDs {
		require.Equal(t, querySessionIDs[0], hdrSession)
	}
	mu.Unlock()
}

func TestRunJupyterDoesNotResendCodeAfterCancellation(t *testing.T) {
	server, wsConns := newMockJupyterServer(t, func(conn *websocket.Conn, _ *http.Request, _ int) {
		_, _, _ = conn.ReadMessage()
	})
	defer server.Close()

	ctrl := NewController(server.URL, "test-token")
	sessionID, err := ctrl.CreateContext(context.Background(), &CreateContextRequest{Language: Python})
	require.NoError(t, err)
	kernel := ctrl.getJupyterKernel(sessionID)
	require.NoError(t, kernel.client.ConnectToKernel(kernel.kernelID))
	defer kernel.client.DisconnectFromKernel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempts := 0
	kernel.client = &interceptingJupyterClient{
		jupyterKernelClient: kernel.client,
		onExecute: func(string, string, chan *execute.ExecutionResult) error {
			attempts++
			cancel()
			return execute.ErrNotConnected
		},
	}

	err = ctrl.runJupyterCode(ctx, kernel, &ExecuteCodeRequest{Code: "print(1)"})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, attempts)
	require.Eventually(t, func() bool { return wsConns.Load() == 2 }, 2*time.Second, 5*time.Millisecond, "the websocket must be dialed again")
	require.False(t, kernel.client.IsConnected())
}

func TestRunJupyterPropagatesSecondFailureOnPreSendReconnect(t *testing.T) {
	server, wsConns := newMockJupyterServer(t, func(conn *websocket.Conn, _ *http.Request, connNum int) {
		for {
			var msg execute.Message
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			if !writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateBusy}) ||
				!writeJupyterMsg(t, conn, execute.MsgExecuteReply, msg.Header, execute.ExecuteReply{Status: "ok", ExecutionCount: connNum}) ||
				!writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateIdle}) {
				return
			}
		}
	})
	defer server.Close()

	ctrl := NewController(server.URL, "test-token")
	sessionID, err := ctrl.CreateContext(context.Background(), &CreateContextRequest{Language: Python})
	require.NoError(t, err)
	defer func() { _ = ctrl.DeleteContext(sessionID) }()

	require.NoError(t, ctrl.Execute(&ExecuteCodeRequest{
		Language: Python,
		Context:  sessionID,
		Code:     "first",
	}))
	require.Equal(t, int32(1), wsConns.Load())

	kernel := ctrl.getJupyterKernel(sessionID)
	require.NotNil(t, kernel)
	require.True(t, kernel.client.IsConnected())

	realClient := kernel.client
	var execAttempts atomic.Int32
	kernel.client = &interceptingJupyterClient{
		jupyterKernelClient: realClient,
		onExecute: func(kernelID, code string, resultChan chan *execute.ExecutionResult) error {
			execAttempts.Add(1)
			realClient.DisconnectFromKernel()
			return realClient.ExecuteCodeStream(kernelID, code, resultChan)
		},
	}

	err = ctrl.Execute(&ExecuteCodeRequest{
		Language: Python,
		Context:  sessionID,
		Code:     "second",
	})
	require.ErrorIs(t, err, execute.ErrNotConnected)
	require.Equal(t, int32(2), execAttempts.Load(), "must stop after a single reconnect retry")
	require.Equal(t, int32(2), wsConns.Load(), "must not dial more than one replacement websocket")
	require.False(t, kernel.client.IsConnected())
}

func TestRunJupyterDoesNotReplayOnAmbiguousWriteFailureAndRecyclesSocket(t *testing.T) {
	conn1Closed := make(chan struct{}, 1)
	var mu sync.Mutex
	var querySessionIDs []string
	var receivedCodes []string

	server, wsConns := newMockJupyterServer(t, func(conn *websocket.Conn, r *http.Request, connNum int) {
		if connNum == 1 {
			defer func() { conn1Closed <- struct{}{} }()
		}
		mu.Lock()
		querySessionIDs = append(querySessionIDs, r.URL.Query().Get("session_id"))
		mu.Unlock()

		for {
			var msg execute.Message
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			var req execute.ExecuteRequest
			if err := json.Unmarshal(msg.Content, &req); err != nil {
				return
			}
			mu.Lock()
			receivedCodes = append(receivedCodes, req.Code)
			mu.Unlock()
			if !writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateBusy}) ||
				!writeJupyterMsg(t, conn, execute.MsgStream, msg.Header, execute.StreamOutput{Name: execute.StreamStdout, Text: req.Code + "\n"}) ||
				!writeJupyterMsg(t, conn, execute.MsgExecuteReply, msg.Header, execute.ExecuteReply{Status: "ok", ExecutionCount: connNum}) ||
				!writeJupyterMsg(t, conn, execute.MsgStatus, msg.Header, execute.StatusUpdate{ExecutionState: execute.StateIdle}) {
				return
			}
		}
	})
	defer server.Close()

	ctrl := NewController(server.URL, "test-token")
	sessionID, err := ctrl.CreateContext(context.Background(), &CreateContextRequest{Language: Python})
	require.NoError(t, err)
	defer func() { _ = ctrl.DeleteContext(sessionID) }()

	var out1 string
	require.NoError(t, ctrl.Execute(&ExecuteCodeRequest{
		Language: Python,
		Context:  sessionID,
		Code:     "first",
		Hooks:    ExecuteResultHook{OnExecuteStdout: func(s string) { out1 += s }},
	}))
	require.Equal(t, "first\n", out1)
	require.Equal(t, int32(1), wsConns.Load())

	kernel := ctrl.getJupyterKernel(sessionID)
	require.NotNil(t, kernel)
	require.True(t, kernel.client.IsConnected())

	// Simulate an ambiguous WriteJSON transport error while the socket is still
	// reported as connected. The request must not be replayed, and the socket must
	// be recycled so the next execution dials a clean connection.
	realClient := kernel.client
	var writeErrCalls atomic.Int32
	writeErr := fmt.Errorf("failed to send execution request: %w", errors.New("write tcp: broken pipe"))
	kernel.client = &interceptingJupyterClient{
		jupyterKernelClient: realClient,
		onExecute: func(kernelID, code string, resultChan chan *execute.ExecutionResult) error {
			if code == "side_effect()" {
				writeErrCalls.Add(1)
				return writeErr
			}
			return realClient.ExecuteCodeStream(kernelID, code, resultChan)
		},
	}

	err = ctrl.Execute(&ExecuteCodeRequest{
		Language: Python,
		Context:  sessionID,
		Code:     "side_effect()",
	})
	require.ErrorIs(t, err, writeErr)
	require.Equal(t, int32(1), writeErrCalls.Load(), "ambiguous write failure must not replay the request")
	require.Equal(t, int32(1), wsConns.Load(), "ambiguous write failure must not reconnect and replay during the same call")
	require.False(t, kernel.client.IsConnected(), "ambiguous write failure must recycle the broken websocket")

	select {
	case <-conn1Closed:
	case <-time.After(2 * time.Second):
		t.Fatal("broken websocket was not closed after ambiguous write failure")
	}

	var out3 string
	require.NoError(t, ctrl.Execute(&ExecuteCodeRequest{
		Language: Python,
		Context:  sessionID,
		Code:     "third",
		Hooks:    ExecuteResultHook{OnExecuteStdout: func(s string) { out3 += s }},
	}))
	require.Equal(t, "third\n", out3)
	require.Equal(t, int32(2), wsConns.Load(), "subsequent call must dial a fresh websocket")

	mu.Lock()
	require.Equal(t, []string{"first", "third"}, receivedCodes)
	require.Len(t, querySessionIDs, 2)
	require.Equal(t, querySessionIDs[0], querySessionIDs[1], "fresh websocket must preserve the context session_id")
	mu.Unlock()
}
