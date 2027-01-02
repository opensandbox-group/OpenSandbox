// Copyright 2025 The OpenSandbox Authors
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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	execdflag "github.com/alibaba/opensandbox/execd/pkg/flag"
)

func createTestServer(t *testing.T, handleFunc func(conn *websocket.Conn)) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/kernels/") {
			t.Errorf("expected path to start with '/api/kernels/', got '%s'", r.URL.Path)
		}
		if !strings.HasSuffix(r.URL.Path, "/channels") {
			t.Errorf("expected path to end with '/channels', got '%s'", r.URL.Path)
		}

		upgrader := websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool { return true },
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Fatalf("failed to upgrade to WebSocket: %v", err)
		}
		defer conn.Close()

		handleFunc(conn)
	}))

	return server
}

func TestExecuteCodeStream(t *testing.T) {
	server := createTestServer(t, func(conn *websocket.Conn) {
		var executeRequest Message
		err := conn.ReadJSON(&executeRequest)
		if err != nil {
			t.Fatalf("failed to read execution request: %v", err)
		}

		for i := 0; i < 3; i++ {
			streamContent, _ := json.Marshal(StreamOutput{
				Name: StreamStdout,
				Text: "Line " + string(rune('0'+i)) + "\n",
			})

			streamMsg := Message{
				Header: Header{
					MessageID:   "stream-msg-id-" + string(rune('0'+i)),
					Session:     executeRequest.Header.Session,
					MessageType: string(MsgStream),
				},
				ParentHeader: executeRequest.Header,
				Content:      json.RawMessage(streamContent),
			}
			conn.WriteJSON(streamMsg)
			time.Sleep(100 * time.Millisecond)
		}

		resultContent, _ := json.Marshal(ExecuteResult{
			ExecutionCount: 1,
			Data: map[string]interface{}{
				"text/plain": "Completed",
			},
			Metadata: map[string]interface{}{},
		})

		executeResultMsg := Message{
			Header: Header{
				MessageID:   "result-msg-id",
				Session:     executeRequest.Header.Session,
				MessageType: string(MsgExecuteResult),
			},
			ParentHeader: executeRequest.Header,
			Content:      json.RawMessage(resultContent),
		}
		conn.WriteJSON(executeResultMsg)
		sendExecuteReply(conn, 1, executeRequest.Header)

		statusContent, _ := json.Marshal(StatusUpdate{
			ExecutionState: StateIdle,
		})

		statusMsg := Message{
			Header: Header{
				MessageID:   "status-msg-id",
				Session:     executeRequest.Header.Session,
				MessageType: string(MsgStatus),
			},
			ParentHeader: executeRequest.Header,
			Content:      json.RawMessage(statusContent),
		}
		conn.WriteJSON(statusMsg)
	})
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/kernels/test-kernel-id/channels"

	client := NewClient("", nil)

	err := client.Connect(wsURL)
	if err != nil {
		t.Fatalf("failed to connect to WebSocket: %v", err)
	}
	defer client.Disconnect()

	resultChan := make(chan *ExecutionResult, 10)
	err = client.ExecuteCodeStream("for i in range(3):\n    print(f'Line {i}')", resultChan)
	if err != nil {
		t.Fatalf("failed to start streaming execution: %v", err)
	}

	resultCount := 0
	for result := range resultChan {
		if result == nil {
			break
		}
		resultCount++
	}

	if resultCount < 4 {
		t.Errorf("expected at least 4 results, got %d", resultCount)
	}
}

func TestExecuteCodeStreamWaitsForLateExecuteResultUsingConfiguredPollInterval(t *testing.T) {
	previousPollInterval := execdflag.JupyterIdlePollInterval
	execdflag.JupyterIdlePollInterval = time.Millisecond
	t.Cleanup(func() {
		execdflag.JupyterIdlePollInterval = previousPollInterval
	})

	server := createTestServer(t, func(conn *websocket.Conn) {
		var executeRequest Message
		err := conn.ReadJSON(&executeRequest)
		if err != nil {
			t.Fatalf("failed to read execution request: %v", err)
		}

		statusContent, _ := json.Marshal(StatusUpdate{ExecutionState: StateIdle})
		statusMsg := Message{
			Header: Header{
				MessageID:   "status-msg-id",
				Session:     executeRequest.Header.Session,
				MessageType: string(MsgStatus),
			},
			ParentHeader: executeRequest.Header,
			Content:      json.RawMessage(statusContent),
		}
		require.NoError(t, conn.WriteJSON(statusMsg))

		time.Sleep(15 * time.Millisecond)

		resultContent, _ := json.Marshal(ExecuteResult{
			ExecutionCount: 1,
			Data: map[string]interface{}{
				"text/plain": "Completed late",
			},
			Metadata: map[string]interface{}{},
		})
		executeResultMsg := Message{
			Header: Header{
				MessageID:   "result-msg-id",
				Session:     executeRequest.Header.Session,
				MessageType: string(MsgExecuteResult),
			},
			ParentHeader: executeRequest.Header,
			Content:      json.RawMessage(resultContent),
		}
		require.NoError(t, conn.WriteJSON(executeResultMsg))
		sendExecuteReply(conn, 1, executeRequest.Header)
	})
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/kernels/test-kernel-id/channels"
	client := NewClient("", nil)
	require.NoError(t, client.Connect(wsURL))
	defer client.Disconnect()

	resultChan := make(chan *ExecutionResult, 10)
	require.NoError(t, client.ExecuteCodeStream("print('late result')", resultChan))

	start := time.Now()
	var gotLateResult bool
	for result := range resultChan {
		if result != nil && result.ExecutionCount == 1 {
			gotLateResult = true
		}
	}
	elapsed := time.Since(start)

	require.True(t, gotLateResult, "expected late execute_result to be delivered before stream close")
	require.Less(t, elapsed, 100*time.Millisecond, "expected stream to close promptly after late execute_result")
}

func TestExecuteCodeStreamFallsBackWhenPollIntervalIsNonPositive(t *testing.T) {
	previousPollInterval := execdflag.JupyterIdlePollInterval
	execdflag.JupyterIdlePollInterval = 0
	t.Cleanup(func() {
		execdflag.JupyterIdlePollInterval = previousPollInterval
	})

	server := createTestServer(t, func(conn *websocket.Conn) {
		var executeRequest Message
		err := conn.ReadJSON(&executeRequest)
		if err != nil {
			t.Fatalf("failed to read execution request: %v", err)
		}

		statusContent, _ := json.Marshal(StatusUpdate{ExecutionState: StateIdle})
		statusMsg := Message{
			Header: Header{
				MessageID:   "status-msg-id",
				Session:     executeRequest.Header.Session,
				MessageType: string(MsgStatus),
			},
			ParentHeader: executeRequest.Header,
			Content:      json.RawMessage(statusContent),
		}
		require.NoError(t, conn.WriteJSON(statusMsg))

		time.Sleep(15 * time.Millisecond)

		resultContent, _ := json.Marshal(ExecuteResult{
			ExecutionCount: 1,
			Data: map[string]interface{}{
				"text/plain": "Completed with fallback",
			},
			Metadata: map[string]interface{}{},
		})
		executeResultMsg := Message{
			Header: Header{
				MessageID:   "result-msg-id",
				Session:     executeRequest.Header.Session,
				MessageType: string(MsgExecuteResult),
			},
			ParentHeader: executeRequest.Header,
			Content:      json.RawMessage(resultContent),
		}
		require.NoError(t, conn.WriteJSON(executeResultMsg))
		sendExecuteReply(conn, 1, executeRequest.Header)
	})
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/kernels/test-kernel-id/channels"
	client := NewClient("", nil)
	require.NoError(t, client.Connect(wsURL))
	defer client.Disconnect()

	resultChan := make(chan *ExecutionResult, 10)
	require.NoError(t, client.ExecuteCodeStream("print('fallback')", resultChan))

	start := time.Now()
	var gotLateResult bool
	for result := range resultChan {
		if result != nil && result.ExecutionCount == 1 {
			gotLateResult = true
		}
	}
	elapsed := time.Since(start)

	require.True(t, gotLateResult, "expected late execute_result to be delivered before stream close")
	require.GreaterOrEqual(t, elapsed, 90*time.Millisecond, "expected non-positive poll interval to fall back to runtime default (100ms)")
	require.Less(t, elapsed, 300*time.Millisecond, "expected fallback poll interval to still close stream promptly")
}

// collectUntilClosed drains resultChan and fails the test if it is not closed
// within the timeout.
func collectUntilClosed(t *testing.T, resultChan chan *ExecutionResult, timeout time.Duration) []*ExecutionResult {
	t.Helper()
	var results []*ExecutionResult
	deadline := time.After(timeout)
	for {
		select {
		case result, ok := <-resultChan:
			if !ok {
				return results
			}
			results = append(results, result)
		case <-deadline:
			t.Fatalf("resultChan was not closed within %s; got %d results", timeout, len(results))
		}
	}
}

func sendStatus(conn *websocket.Conn, state ExecutionState, parent Header) {
	content, _ := json.Marshal(StatusUpdate{ExecutionState: state})
	_ = conn.WriteJSON(Message{
		Header:       Header{MessageID: "status-" + string(state), MessageType: string(MsgStatus)},
		ParentHeader: parent,
		Content:      json.RawMessage(content),
	})
}

func TestExecuteCodeStreamFailsWhenConnectionDrops(t *testing.T) {
	server := createTestServer(t, func(conn *websocket.Conn) {
		var executeRequest Message
		if err := conn.ReadJSON(&executeRequest); err != nil {
			return
		}
		streamContent, _ := json.Marshal(StreamOutput{Name: StreamStdout, Text: "before drop\n"})
		_ = conn.WriteJSON(Message{
			Header:       Header{MessageID: "stream-msg-id", MessageType: string(MsgStream)},
			ParentHeader: executeRequest.Header,
			Content:      json.RawMessage(streamContent),
		})
		// Returning closes the connection without an execute_reply.
	})
	defer server.Close()

	client := NewClient("", nil)
	if err := client.Connect("ws" + strings.TrimPrefix(server.URL, "http") + "/api/kernels/k/channels"); err != nil {
		t.Fatalf("failed to connect: %v", err)
	}
	defer client.Disconnect()

	resultChan := make(chan *ExecutionResult, 10)
	if err := client.ExecuteCodeStream("print('before drop')", resultChan); err != nil {
		t.Fatalf("ExecuteCodeStream: %v", err)
	}

	results := collectUntilClosed(t, resultChan, 3*time.Second)
	last := results[len(results)-1]
	if last.Error == nil {
		t.Fatalf("last result = %+v, want an error", last)
	}
}

func TestExecuteCodeStreamFailsWhenKernelRestarts(t *testing.T) {
	serverDone := make(chan struct{})
	defer close(serverDone)
	server := createTestServer(t, func(conn *websocket.Conn) {
		var executeRequest Message
		if err := conn.ReadJSON(&executeRequest); err != nil {
			return
		}
		sendStatus(conn, StateBusy, executeRequest.Header)
		// The kernel died; the server restarts it, and the new kernel reports
		// idle with no parent. The execute_request never gets a reply.
		sendStatus(conn, StateRestarting, Header{})
		sendStatus(conn, StateStarting, Header{})
		sendStatus(conn, StateIdle, Header{})
		<-serverDone
	})
	defer server.Close()

	client := NewClient("", nil)
	if err := client.Connect("ws" + strings.TrimPrefix(server.URL, "http") + "/api/kernels/k/channels"); err != nil {
		t.Fatalf("failed to connect: %v", err)
	}
	defer client.Disconnect()

	resultChan := make(chan *ExecutionResult, 10)
	if err := client.ExecuteCodeStream("import os; os._exit(1)", resultChan); err != nil {
		t.Fatalf("ExecuteCodeStream: %v", err)
	}

	results := collectUntilClosed(t, resultChan, 3*time.Second)
	if len(results) == 0 || results[len(results)-1].Error == nil {
		t.Fatalf("results = %+v, want the last one to be an error", results)
	}
	for _, result := range results {
		if result.ExecutionTime > 0 {
			t.Fatalf("got a completion result %+v for an execution that never finished", result)
		}
	}
}

func TestExecuteCodeStreamDisconnectIsNotReportedAsLostConnection(t *testing.T) {
	serverDone := make(chan struct{})
	defer close(serverDone)
	requestRead := make(chan struct{})
	server := createTestServer(t, func(conn *websocket.Conn) {
		var executeRequest Message
		if err := conn.ReadJSON(&executeRequest); err != nil {
			return
		}
		close(requestRead)
		<-serverDone
	})
	defer server.Close()

	client := NewClient("", nil)
	if err := client.Connect("ws" + strings.TrimPrefix(server.URL, "http") + "/api/kernels/k/channels"); err != nil {
		t.Fatalf("failed to connect: %v", err)
	}

	resultChan := make(chan *ExecutionResult, 10)
	if err := client.ExecuteCodeStream("import time; time.sleep(60)", resultChan); err != nil {
		t.Fatalf("ExecuteCodeStream: %v", err)
	}
	<-requestRead

	// The caller stopped waiting (e.g. its request was cancelled) and closes
	// the connection itself.
	client.Disconnect()
	time.Sleep(200 * time.Millisecond)
	select {
	case result := <-resultChan:
		t.Fatalf("got %+v after Disconnect, want nothing", result)
	default:
	}
}

func TestExecuteCodeStreamDisconnectAfterIdleStopsFinalizer(t *testing.T) {
	for _, tc := range []struct {
		name          string
		blockedOutput bool
		replyReceived bool
	}{
		{name: "waiting for reply"},
		{name: "blocked output", blockedOutput: true},
		{name: "blocked terminal", replyReceived: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient("", nil)
			state := newStreamExecutionState(time.Now())
			state.requestID = "request"
			parent := Header{MessageID: state.requestID}
			results := make(chan *ExecutionResult)
			client.registerExecuteCodeStreamHandlers(state, results)

			dispatchTestKernelMessage(t, client, MsgError, ErrorOutput{EName: "ValueError", EValue: "failed cell"}, parent)
			if tc.replyReceived {
				dispatchTestKernelMessage(t, client, MsgExecuteReply, ExecuteReply{Status: "error"}, parent)
			}
			dispatchTestKernelMessage(t, client, MsgStatus, StatusUpdate{ExecutionState: StateIdle}, parent)
			state.executeMutex.Lock()
			finalizing := state.executeDone
			state.executeMutex.Unlock()
			require.True(t, finalizing, "matching idle must launch the finalizer")

			var outputDone chan struct{}
			if tc.blockedOutput {
				outputDone = make(chan struct{})
				go func() {
					state.trySend(results, &ExecutionResult{Stream: []*StreamOutput{{Name: StreamStdout, Text: "pending\n"}}})
					close(outputDone)
				}()
			}
			if tc.blockedOutput || tc.replyReceived {
				require.Eventually(t, func() bool {
					if state.chanMutex.TryLock() {
						state.chanMutex.Unlock()
						return false
					}
					return true
				}, time.Second, time.Millisecond, "sender must be blocked on the undrained channel")
			}

			disconnected := make(chan struct{})
			go func() {
				client.Disconnect()
				close(disconnected)
			}()
			select {
			case <-disconnected:
			case <-time.After(time.Second):
				t.Fatal("Disconnect blocked on an undrained channel")
			}
			client.Disconnect()
			require.Empty(t, collectUntilClosed(t, results, time.Second), "disconnect must not emit a terminal result or pending output")
			if outputDone != nil {
				select {
				case <-outputDone:
				case <-time.After(time.Second):
					t.Fatal("output sender did not stop after Disconnect")
				}
			}
			dispatchTestKernelMessage(t, client, MsgStream, StreamOutput{Name: StreamStdout, Text: "late\n"}, parent)
			dispatchTestKernelMessage(t, client, MsgStatus, StatusUpdate{ExecutionState: StateIdle}, parent)
		})
	}
}

func sendExecuteReply(conn *websocket.Conn, executionCount int, parent Header) {
	content, _ := json.Marshal(ExecuteReply{ExecutionCount: executionCount, Status: "ok"})
	_ = conn.WriteJSON(Message{
		Header:       Header{MessageID: "reply-msg-id", MessageType: string(MsgExecuteReply)},
		ParentHeader: parent,
		Content:      json.RawMessage(content),
	})
}

// A connection that closes after the kernel has replied does not turn the
// completed execution into a failure, whether or not idle arrived first.
func TestExecuteCodeStreamConnectionClosedAfterReplyIsNotAnError(t *testing.T) {
	previousPollInterval := execdflag.JupyterIdlePollInterval
	execdflag.JupyterIdlePollInterval = 200 * time.Millisecond
	t.Cleanup(func() { execdflag.JupyterIdlePollInterval = previousPollInterval })

	for name, idleFirst := range map[string]bool{"idle then reply": true, "reply without idle": false} {
		t.Run(name, func(t *testing.T) {
			server := createTestServer(t, func(conn *websocket.Conn) {
				var executeRequest Message
				if err := conn.ReadJSON(&executeRequest); err != nil {
					return
				}
				if idleFirst {
					sendStatus(conn, StateIdle, executeRequest.Header)
					// Let finalizeExecution start waiting for the reply.
					time.Sleep(50 * time.Millisecond)
				}
				sendExecuteReply(conn, 1, executeRequest.Header)
				// Returning closes the connection right after the reply.
			})
			defer server.Close()

			client := NewClient("", nil)
			if err := client.Connect("ws" + strings.TrimPrefix(server.URL, "http") + "/api/kernels/k/channels"); err != nil {
				t.Fatalf("failed to connect: %v", err)
			}
			defer client.Disconnect()

			resultChan := make(chan *ExecutionResult, 10)
			if err := client.ExecuteCodeStream("1", resultChan); err != nil {
				t.Fatalf("ExecuteCodeStream: %v", err)
			}

			results := collectUntilClosed(t, resultChan, 3*time.Second)
			completed := false
			for _, result := range results {
				if result.Error != nil {
					t.Fatalf("got error result %+v for an execution the kernel completed", result.Error)
				}
				if result.ExecutionTime > 0 {
					completed = true
				}
			}
			if !completed {
				t.Fatalf("results = %+v, want a completion", results)
			}
		})
	}
}

func dispatchTestKernelMessage(t *testing.T, client *Client, msgType MessageType, content interface{}, parent Header) {
	t.Helper()
	data, err := json.Marshal(content)
	require.NoError(t, err)
	client.handleMessage(nil, &Message{
		Header:       Header{MessageType: string(msgType)},
		ParentHeader: parent,
		Content:      data,
	})
}

func TestExecuteCodeStreamCompletionWaitsForReplyAndIdle(t *testing.T) {
	previousPollInterval := execdflag.JupyterIdlePollInterval
	execdflag.JupyterIdlePollInterval = time.Millisecond
	t.Cleanup(func() { execdflag.JupyterIdlePollInterval = previousPollInterval })

	for _, replyFirst := range []bool{true, false} {
		name := "idle before reply"
		if replyFirst {
			name = "reply before idle"
		}
		t.Run(name, func(t *testing.T) {
			client := NewClient("", nil)
			state := newStreamExecutionState(time.Now())
			results := make(chan *ExecutionResult, 10)
			client.registerExecuteCodeStreamHandlers(state, results)

			// These synthetic messages use the state's default empty request ID.
			// A different parent's idle must not finish this execution.
			dispatchTestKernelMessage(t, client, MsgStatus, StatusUpdate{ExecutionState: StateIdle}, Header{MessageID: "other-request"})
			assertWaiting := func() {
				t.Helper()
				select {
				case result, ok := <-results:
					t.Errorf("execution finished before both reply and matching idle: result=%+v, open=%v", result, ok)
				case <-time.After(100 * time.Millisecond):
				}
			}
			assertWaiting()

			reply := ExecuteReply{Status: "ok", ExecutionCount: 1}
			if replyFirst {
				dispatchTestKernelMessage(t, client, MsgExecuteReply, reply, Header{})
				assertWaiting()
			}
			dispatchTestKernelMessage(t, client, MsgStream, StreamOutput{Name: StreamStdout, Text: "before result\n"}, Header{})
			dispatchTestKernelMessage(t, client, MsgExecuteResult, ExecuteResult{
				ExecutionCount: 1,
				Data:           map[string]interface{}{"text/plain": "4"},
			}, Header{})

			output := <-results
			require.NotNil(t, output)
			require.Len(t, output.Stream, 1)
			require.Equal(t, "before result\n", output.Stream[0].Text)
			result := <-results
			require.NotNil(t, result)
			require.Equal(t, "4", result.ExecutionData["text/plain"])

			dispatchTestKernelMessage(t, client, MsgStatus, StatusUpdate{ExecutionState: StateIdle}, Header{})
			if !replyFirst {
				// execute_result's count is not a substitute for execute_reply.
				assertWaiting()
				dispatchTestKernelMessage(t, client, MsgExecuteReply, reply, Header{})
			}
			terminal := collectUntilClosed(t, results, 3*time.Second)
			require.Len(t, terminal, 1)
			require.Nil(t, terminal[0].Error)
			require.Positive(t, terminal[0].ExecutionTime)
			require.Empty(t, terminal[0].Stream)
			require.Empty(t, terminal[0].ExecutionData)
		})
	}
}

func TestExecuteCodeStreamFailedExecutionDoesNotComplete(t *testing.T) {
	errOutput := ErrorOutput{EName: "ValueError", EValue: "failed cell", Traceback: []string{"trace"}}
	for _, tc := range []struct {
		name       string
		reply      ExecuteReply
		iopubError bool
		errorName  string
	}{
		{"IOPub error", ExecuteReply{Status: "error", ExecutionCount: 1, ErrorOutput: errOutput}, true, "ValueError"},
		{"reply error only", ExecuteReply{Status: "error", ExecutionCount: 1, ErrorOutput: errOutput}, false, "ValueError"},
		{"aborted reply", ExecuteReply{Status: "aborted"}, false, "ExecutionError"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient("", nil)
			state := newStreamExecutionState(time.Now())
			results := make(chan *ExecutionResult, 10)
			client.registerExecuteCodeStreamHandlers(state, results)

			dispatchTestKernelMessage(t, client, MsgStream, StreamOutput{Name: StreamStdout, Text: "before error\n"}, Header{})
			if tc.iopubError {
				dispatchTestKernelMessage(t, client, MsgError, errOutput, Header{})
				dispatchTestKernelMessage(t, client, MsgStream, StreamOutput{Name: StreamStdout, Text: "after error\n"}, Header{})
			}
			dispatchTestKernelMessage(t, client, MsgStatus, StatusUpdate{ExecutionState: StateIdle}, Header{})
			dispatchTestKernelMessage(t, client, MsgExecuteReply, tc.reply, Header{})

			got := collectUntilClosed(t, results, 3*time.Second)
			wantResults := 2
			if tc.iopubError {
				wantResults++
			}
			require.Len(t, got, wantResults, "output must be followed by exactly one error")
			require.Len(t, got[0].Stream, 1)
			require.Equal(t, "before error\n", got[0].Stream[0].Text)
			if tc.iopubError {
				require.Len(t, got[1].Stream, 1)
				require.Equal(t, "after error\n", got[1].Stream[0].Text)
			}
			terminal := got[len(got)-1]
			require.NotNil(t, terminal.Error)
			require.Equal(t, tc.errorName, terminal.Error.EName)
			for _, result := range got {
				require.Zero(t, result.ExecutionTime, "failed executions must not report successful completion")
			}
		})
	}
}

func TestExecuteCodeStreamIOPubErrorSurvivesConnectionLoss(t *testing.T) {
	for _, idleFirst := range []bool{false, true} {
		name := "loss without idle"
		if idleFirst {
			name = "idle before loss"
		}
		t.Run(name, func(t *testing.T) {
			client := NewClient("", nil)
			state := newStreamExecutionState(time.Now())
			results := make(chan *ExecutionResult, 10)
			client.registerExecuteCodeStreamHandlers(state, results)

			errOutput := ErrorOutput{EName: "ValueError", EValue: "failed cell", Traceback: []string{"trace"}}
			dispatchTestKernelMessage(t, client, MsgError, errOutput, Header{})
			dispatchTestKernelMessage(t, client, MsgStream, StreamOutput{Name: StreamStderr, Text: "after error\n"}, Header{})
			if idleFirst {
				dispatchTestKernelMessage(t, client, MsgStatus, StatusUpdate{ExecutionState: StateIdle}, Header{})
			}
			client.onConnectionLost(&websocket.CloseError{Code: websocket.CloseAbnormalClosure})

			got := collectUntilClosed(t, results, 3*time.Second)
			require.Len(t, got, 2)
			require.Len(t, got[0].Stream, 1)
			require.Equal(t, "after error\n", got[0].Stream[0].Text)
			require.Equal(t, &errOutput, got[1].Error)
			for _, result := range got {
				require.Zero(t, result.ExecutionTime, "failed executions must not report successful completion")
			}
		})
	}
}

func TestExecuteCodeStreamReusesConnectionAndClearsStateOnIdleDisconnect(t *testing.T) {
	dropIdle := make(chan struct{})
	var sessionsMu sync.Mutex
	var sessions []string
	server := createTestServer(t, func(conn *websocket.Conn) {
		for i := 1; i <= 2; i++ {
			var req Message
			if err := conn.ReadJSON(&req); err != nil {
				t.Errorf("read request %d: %v", i, err)
				return
			}
			sessionsMu.Lock()
			sessions = append(sessions, req.Header.Session)
			sessionsMu.Unlock()
			sendStatus(conn, StateBusy, req.Header)
			streamContent, _ := json.Marshal(StreamOutput{Name: StreamStdout, Text: "ok\n"})
			_ = conn.WriteJSON(Message{
				Header:       Header{MessageID: "stream-msg", MessageType: string(MsgStream)},
				ParentHeader: req.Header,
				Content:      json.RawMessage(streamContent),
			})
			sendExecuteReply(conn, i, req.Header)
			sendStatus(conn, StateIdle, req.Header)
		}
		<-dropIdle
		// Returning closes the websocket while the client is idle.
	})
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/kernels/test-kernel-id/channels"
	client := NewClient("", nil)
	require.NotEmpty(t, client.SessionID())
	require.NoError(t, client.Connect(wsURL))
	defer client.Disconnect()

	for i := 0; i < 2; i++ {
		results := make(chan *ExecutionResult, 10)
		require.NoError(t, client.ExecuteCodeStream("print('ok')", results))
		got := collectUntilClosed(t, results, 3*time.Second)
		require.NotEmpty(t, got)
		require.Positive(t, got[len(got)-1].ExecutionTime)
		require.True(t, client.IsConnected(), "connection must stay open after normal completion")
		client.mu.Lock()
		activeAfterClose := client.activeState
		client.mu.Unlock()
		require.Nil(t, activeAfterClose, "activeState must be detached before resultChan closes")
	}
	sessionsMu.Lock()
	gotSessions := append([]string(nil), sessions...)
	sessionsMu.Unlock()
	require.Equal(t, []string{client.SessionID(), client.SessionID()}, gotSessions)

	close(dropIdle)
	require.Eventually(t, func() bool {
		return !client.IsConnected()
	}, 2*time.Second, 10*time.Millisecond, "idle server disconnect must clear connection state")

	err := client.ExecuteCodeStream("print('after drop')", make(chan *ExecutionResult, 1))
	require.ErrorIs(t, err, ErrNotConnected)
}

func TestExecuteCodeStreamClosesConnectionOnKernelDied(t *testing.T) {
	serverDone := make(chan struct{})
	defer close(serverDone)
	server := createTestServer(t, func(conn *websocket.Conn) {
		var req Message
		if err := conn.ReadJSON(&req); err != nil {
			return
		}
		sendStatus(conn, StateBusy, req.Header)
		sendStatus(conn, StateDead, Header{})
		<-serverDone
	})
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/kernels/k/channels"
	client := NewClient("", nil)
	require.NoError(t, client.Connect(wsURL))
	defer client.Disconnect()

	results := make(chan *ExecutionResult, 10)
	require.NoError(t, client.ExecuteCodeStream("import os; os._exit(1)", results))
	got := collectUntilClosed(t, results, 3*time.Second)
	require.NotEmpty(t, got)
	require.NotNil(t, got[len(got)-1].Error)
	require.Equal(t, "KernelDied", got[len(got)-1].Error.EName)
	require.False(t, client.IsConnected(), "kernel death must close the stale websocket")
}

func TestExecuteCodeStreamDelayedConnectionLossDoesNotCloseReplacementConn(t *testing.T) {
	var connCount atomic.Int32
	server := createTestServer(t, func(conn *websocket.Conn) {
		connNum := connCount.Add(1)
		if connNum == 1 {
			_, _, _ = conn.ReadMessage()
			return
		}
		var req Message
		if err := conn.ReadJSON(&req); err != nil {
			return
		}
		sendStatus(conn, StateBusy, req.Header)
		streamContent, _ := json.Marshal(StreamOutput{Name: StreamStdout, Text: "fresh-ok\n"})
		_ = conn.WriteJSON(Message{
			Header:       Header{MessageID: "stream-msg", MessageType: string(MsgStream)},
			ParentHeader: req.Header,
			Content:      json.RawMessage(streamContent),
		})
		sendExecuteReply(conn, 1, req.Header)
		sendStatus(conn, StateIdle, req.Header)
		_, _, _ = conn.ReadMessage()
	})
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/kernels/k/channels"
	client := NewClient("", nil)
	require.NoError(t, client.Connect(wsURL))
	defer client.Disconnect()
	// Connect can return before the server handler runs. Wait for it, or the
	// replacement connection may be counted first.
	require.Eventually(t, func() bool { return connCount.Load() == 1 }, 3*time.Second, time.Millisecond)

	state1 := newStreamExecutionState(time.Now())
	state1.requestID = "req-1"
	results1 := make(chan *ExecutionResult, 10)
	client.registerExecuteCodeStreamHandlers(state1, results1)

	// Simulate receiveMessages(conn1) clearing c.conn and capturing onConnectionLost,
	// then pausing before invoking onConnectionLost while the next cell dials conn2.
	client.mu.Lock()
	oldConn := client.conn
	staleOnLost := client.onConnectionLost
	client.conn = nil
	client.onConnectionLost = nil
	client.mu.Unlock()
	require.NotNil(t, oldConn)
	require.NotNil(t, staleOnLost)
	_ = oldConn.Close()

	require.NoError(t, client.Connect(wsURL))
	client.mu.Lock()
	replacementConn := client.conn
	client.mu.Unlock()
	require.NotNil(t, replacementConn)
	require.NotSame(t, oldConn, replacementConn)

	// Run the delayed callback from conn1 while activeState is still state1.
	staleOnLost(&websocket.CloseError{Code: websocket.CloseAbnormalClosure})

	got1 := collectUntilClosed(t, results1, 3*time.Second)
	require.Len(t, got1, 1)
	require.NotNil(t, got1[0].Error)
	require.Equal(t, "KernelConnectionLost", got1[0].Error.EName)

	require.True(t, client.IsConnected(), "delayed loss callback from old socket must not close replacement socket")
	client.mu.Lock()
	currentConn := client.conn
	client.mu.Unlock()
	require.Same(t, replacementConn, currentConn)

	results2 := make(chan *ExecutionResult, 10)
	require.NoError(t, client.ExecuteCodeStream("print('fresh-ok')", results2))
	got2 := collectUntilClosed(t, results2, 3*time.Second)
	require.Len(t, got2, 2)
	require.Equal(t, "fresh-ok\n", got2[0].Stream[0].Text)
	require.Positive(t, got2[1].ExecutionTime)
	require.Equal(t, int32(2), connCount.Load(), "next execution must use the replacement socket directly")
}

func TestExecuteCodeStreamWriteErrorClearsConnection(t *testing.T) {
	serverDone := make(chan struct{})
	defer close(serverDone)
	server := createTestServer(t, func(conn *websocket.Conn) {
		<-serverDone
	})
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/kernels/k/channels"
	client := NewClient("", nil)
	require.NoError(t, client.Connect(wsURL))
	defer client.Disconnect()

	// Force WriteJSON to fail deterministically while receiveMessages stays idle.
	client.mu.Lock()
	require.NoError(t, client.conn.SetWriteDeadline(time.Now().Add(-time.Second)))
	client.mu.Unlock()

	err := client.ExecuteCodeStream("print('boom')", make(chan *ExecutionResult, 1))
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNotConnected)
	require.False(t, client.IsConnected(), "write failure must clear broken websocket")
	client.mu.Lock()
	active := client.activeState
	client.mu.Unlock()
	require.Nil(t, active)
}

func TestExecuteCodeStreamInterleavedOrderAndSingleTerminal(t *testing.T) {
	const count = 200
	client := NewClient("", nil)
	state := newStreamExecutionState(time.Now())
	state.requestID = "req-order"
	parent := Header{MessageID: state.requestID}
	results := make(chan *ExecutionResult, 16)
	client.registerExecuteCodeStreamHandlers(state, results)

	var got []*ExecutionResult
	done := make(chan struct{})
	go func() {
		defer close(done)
		for res := range results {
			got = append(got, res)
		}
	}()

	for i := 0; i < count; i++ {
		streamName := StreamStdout
		if i%2 == 1 {
			streamName = StreamStderr
		}
		dispatchTestKernelMessage(t, client, MsgStream, StreamOutput{
			Name: streamName,
			Text: fmt.Sprintf("chunk-%d\n", i),
		}, parent)
	}

	state.resultMutex.Lock()
	retained := len(state.result.Stream)
	state.resultMutex.Unlock()
	require.Zero(t, retained, "stream chunks must not accumulate in state.result.Stream")

	dispatchTestKernelMessage(t, client, MsgExecuteReply, ExecuteReply{Status: "ok", ExecutionCount: 1}, parent)
	dispatchTestKernelMessage(t, client, MsgStatus, StatusUpdate{ExecutionState: StateIdle}, parent)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for resultChan to close")
	}

	require.Len(t, got, count+1)
	for i := 0; i < count; i++ {
		wantName := StreamStdout
		if i%2 == 1 {
			wantName = StreamStderr
		}
		require.Len(t, got[i].Stream, 1)
		require.Equal(t, wantName, got[i].Stream[0].Name)
		require.Equal(t, fmt.Sprintf("chunk-%d\n", i), got[i].Stream[0].Text)
		require.Zero(t, got[i].ExecutionTime)
		require.Nil(t, got[i].Error)
	}
	terminal := got[count]
	require.Positive(t, terminal.ExecutionTime)
	require.Nil(t, terminal.Error)
	require.Empty(t, terminal.Stream)
}

func TestExecuteCodeStreamHighVolumeErrorAndCancel(t *testing.T) {
	t.Run("error after high-volume stream", func(t *testing.T) {
		const count = 200
		client := NewClient("", nil)
		state := newStreamExecutionState(time.Now())
		state.requestID = "req-err"
		parent := Header{MessageID: state.requestID}
		results := make(chan *ExecutionResult, 16)
		client.registerExecuteCodeStreamHandlers(state, results)

		var got []*ExecutionResult
		done := make(chan struct{})
		go func() {
			defer close(done)
			for res := range results {
				got = append(got, res)
			}
		}()

		for i := 0; i < count; i++ {
			dispatchTestKernelMessage(t, client, MsgStream, StreamOutput{
				Name: StreamStdout,
				Text: fmt.Sprintf("line-%d\n", i),
			}, parent)
		}
		errOut := ErrorOutput{EName: "RuntimeError", EValue: "boom", Traceback: []string{"tb"}}
		dispatchTestKernelMessage(t, client, MsgError, errOut, parent)
		dispatchTestKernelMessage(t, client, MsgExecuteReply, ExecuteReply{Status: "error", ExecutionCount: 1, ErrorOutput: errOut}, parent)
		dispatchTestKernelMessage(t, client, MsgStatus, StatusUpdate{ExecutionState: StateIdle}, parent)

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for error terminal")
		}

		require.Len(t, got, count+1)
		for i := 0; i < count; i++ {
			require.Len(t, got[i].Stream, 1)
			require.Equal(t, fmt.Sprintf("line-%d\n", i), got[i].Stream[0].Text)
			require.Zero(t, got[i].ExecutionTime)
		}
		terminal := got[count]
		require.NotNil(t, terminal.Error)
		require.Equal(t, "RuntimeError", terminal.Error.EName)
		require.Zero(t, terminal.ExecutionTime)
		require.Empty(t, terminal.Stream)
	})

	t.Run("cancel mid high-volume stream", func(t *testing.T) {
		const count = 200
		client := NewClient("", nil)
		state := newStreamExecutionState(time.Now())
		state.requestID = "req-cancel"
		parent := Header{MessageID: state.requestID}
		results := make(chan *ExecutionResult, 16)
		client.registerExecuteCodeStreamHandlers(state, results)

		allReceived := make(chan struct{})
		var completionCount atomic.Int32
		go func() {
			seen := 0
			for res := range results {
				if res != nil && res.ExecutionTime > 0 {
					completionCount.Add(1)
				}
				if res != nil && len(res.Stream) > 0 {
					seen += len(res.Stream)
					if seen == count {
						close(allReceived)
					}
				}
			}
		}()

		for i := 0; i < count; i++ {
			dispatchTestKernelMessage(t, client, MsgStream, StreamOutput{
				Name: StreamStderr,
				Text: fmt.Sprintf("err-%d\n", i),
			}, parent)
		}
		<-allReceived

		state.resultMutex.Lock()
		retained := len(state.result.Stream)
		state.resultMutex.Unlock()
		require.Zero(t, retained)

		client.Disconnect()
		dispatchTestKernelMessage(t, client, MsgStatus, StatusUpdate{ExecutionState: StateIdle}, parent)
		require.Zero(t, completionCount.Load(), "cancelled execution must not emit completion")
	})
}

func TestExecuteCodeStreamBoundedLiveHeap(t *testing.T) {
	const messageCount = 100_000
	payloadText := strings.Repeat("a", 99) + "\n"
	streamContent, err := json.Marshal(StreamOutput{
		Name: StreamStdout,
		Text: payloadText,
	})
	require.NoError(t, err)

	client := NewClient("", nil)
	state := newStreamExecutionState(time.Now())
	state.requestID = "req-heap"
	parent := Header{MessageID: state.requestID}
	results := make(chan *ExecutionResult, 10)
	client.registerExecuteCodeStreamHandlers(state, results)

	allStreamDrained := make(chan struct{})
	doneDrain := make(chan []*ExecutionResult, 1)
	go func() {
		var terminals []*ExecutionResult
		seen := 0
		for res := range results {
			if res == nil {
				continue
			}
			if len(res.Stream) > 0 {
				seen += len(res.Stream)
				if seen == messageCount {
					close(allStreamDrained)
				}
				continue
			}
			terminals = append(terminals, res)
		}
		doneDrain <- terminals
	}()

	runtime.GC()
	runtime.GC()
	var beforeMem runtime.MemStats
	runtime.ReadMemStats(&beforeMem)

	streamMsg := &Message{
		Header:       Header{MessageType: string(MsgStream)},
		ParentHeader: parent,
		Content:      json.RawMessage(streamContent),
	}
	for i := 0; i < messageCount; i++ {
		client.handleMessage(nil, streamMsg)
	}
	<-allStreamDrained

	runtime.GC()
	runtime.GC()
	var midMem runtime.MemStats
	runtime.ReadMemStats(&midMem)
	runtime.KeepAlive(state)

	var liveDelta int64
	if midMem.HeapAlloc > beforeMem.HeapAlloc {
		liveDelta = int64(midMem.HeapAlloc - beforeMem.HeapAlloc)
	}
	// 100,000 retained 100-byte StreamOutput chunks would pin >14 MiB of live heap;
	// without accumulation, mid-execution live heap delta stays well under 2 MiB.
	require.Less(t, liveDelta, int64(2*1024*1024),
		"expected bounded live heap mid-execution (before=%d, mid=%d, delta=%d)",
		beforeMem.HeapAlloc, midMem.HeapAlloc, liveDelta)
	require.Empty(t, state.result.Stream)

	dispatchTestKernelMessage(t, client, MsgExecuteReply, ExecuteReply{Status: "ok", ExecutionCount: 1}, parent)
	dispatchTestKernelMessage(t, client, MsgStatus, StatusUpdate{ExecutionState: StateIdle}, parent)

	select {
	case terminals := <-doneDrain:
		require.Len(t, terminals, 1)
		require.Positive(t, terminals[0].ExecutionTime)
		require.Nil(t, terminals[0].Error)
		require.Empty(t, terminals[0].Stream)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for execution finalization")
	}
}

func (c *Client) registerExecuteCodeStreamHandlers(state *streamExecutionState, resultChan chan *ExecutionResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.registerExecuteCodeStreamHandlersLocked(state, c.conn, resultChan)
}

func BenchmarkExecuteCodeStreamHighVolume(b *testing.B) {
	payloadText := strings.Repeat("x", 99) + "\n"
	streamContent, err := json.Marshal(StreamOutput{
		Name: StreamStdout,
		Text: payloadText,
	})
	require.NoError(b, err)

	replyContent, err := json.Marshal(ExecuteReply{ExecutionCount: 1, Status: "ok"})
	require.NoError(b, err)
	idleContent, err := json.Marshal(StatusUpdate{ExecutionState: StateIdle})
	require.NoError(b, err)

	for _, messageCount := range []int{10_000, 100_000, 500_000} {
		b.Run(fmt.Sprintf("messages=%d", messageCount), func(b *testing.B) {
			const reqID = "bench-req"
			parent := Header{MessageID: reqID}
			streamMsg := &Message{
				Header:       Header{MessageType: string(MsgStream)},
				ParentHeader: parent,
				Content:      json.RawMessage(streamContent),
			}
			replyMsg := &Message{
				Header:       Header{MessageType: string(MsgExecuteReply)},
				ParentHeader: parent,
				Content:      json.RawMessage(replyContent),
			}
			idleMsg := &Message{
				Header:       Header{MessageType: string(MsgStatus)},
				ParentHeader: parent,
				Content:      json.RawMessage(idleContent),
			}

			b.SetBytes(int64(messageCount * len(payloadText)))
			runtime.GC()
			runtime.GC()
			var baseMem runtime.MemStats
			runtime.ReadMemStats(&baseMem)

			var midHeapAlloc, midHeapInuse uint64
			var midHeapAllocDelta, midHeapInuseDelta int64

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				client := NewClient("", nil)
				state := newStreamExecutionState(time.Now())
				state.requestID = reqID
				results := make(chan *ExecutionResult, 10)
				client.registerExecuteCodeStreamHandlers(state, results)

				allStreamDrained := make(chan struct{})
				doneDrain := make(chan struct{})
				go func() {
					defer close(doneDrain)
					seenStream := 0
					for res := range results {
						if res != nil && len(res.Stream) > 0 {
							seenStream += len(res.Stream)
							if seenStream == messageCount {
								close(allStreamDrained)
							}
						}
					}
				}()

				for m := 0; m < messageCount; m++ {
					client.handleMessage(nil, streamMsg)
				}
				<-allStreamDrained

				if i == b.N-1 {
					b.StopTimer()
					runtime.GC()
					runtime.GC()
					var midMem runtime.MemStats
					runtime.ReadMemStats(&midMem)
					midHeapAlloc = midMem.HeapAlloc
					midHeapInuse = midMem.HeapInuse
					midHeapAllocDelta = max(0, int64(midMem.HeapAlloc)-int64(baseMem.HeapAlloc))
					midHeapInuseDelta = max(0, int64(midMem.HeapInuse)-int64(baseMem.HeapInuse))
					runtime.KeepAlive(state)
					b.StartTimer()
				}

				client.handleMessage(nil, replyMsg)
				client.handleMessage(nil, idleMsg)
				<-doneDrain
			}
			b.StopTimer()
			b.ReportMetric(float64(midHeapAlloc), "live-HeapAlloc-B")
			b.ReportMetric(float64(midHeapInuse), "live-HeapInuse-B")
			b.ReportMetric(float64(midHeapAllocDelta), "delta-HeapAlloc-B")
			b.ReportMetric(float64(midHeapInuseDelta), "delta-HeapInuse-B")
		})
	}
}

func TestExecuteCodeStreamPreservesJSONIntegers(t *testing.T) {
	for _, kind := range []MessageType{MsgDisplayData, MsgExecuteResult} {
		t.Run(string(kind), func(t *testing.T) {
			client := NewClient("", nil)
			state := newStreamExecutionState(time.Now())
			state.requestID = "req-json"
			results := make(chan *ExecutionResult, 1)
			client.registerExecuteCodeStreamHandlers(state, results)

			const payload = `{"ids":[9007199254740992,9007199254740993]}`
			data := map[string]any{"application/json": json.RawMessage(payload)}
			dispatchTestKernelMessage(t, client, kind, map[string]any{"data": data}, Header{MessageID: state.requestID})

			require.Len(t, results, 1)
			got, err := json.Marshal((<-results).ExecutionData["application/json"])
			require.NoError(t, err)
			// JSONEq would round both IDs to the same float64.
			require.Equal(t, payload, string(got))
		})
	}
}

func TestExecuteCodeStreamDisplayData(t *testing.T) {
	previousPollInterval := execdflag.JupyterIdlePollInterval
	execdflag.JupyterIdlePollInterval = time.Millisecond
	t.Cleanup(func() { execdflag.JupyterIdlePollInterval = previousPollInterval })

	t.Run("forwards matching display_data in order and ignores unrelated or empty payloads", func(t *testing.T) {
		client := NewClient("", nil)
		state := newStreamExecutionState(time.Now())
		state.requestID = "req-display"
		parent := Header{MessageID: state.requestID}
		results := make(chan *ExecutionResult, 10)
		client.registerExecuteCodeStreamHandlers(state, results)

		dispatchTestKernelMessage(t, client, MsgDisplayData, DisplayData{
			Data: map[string]interface{}{"text/plain": "'stale'"},
		}, Header{MessageID: "other-request"})
		dispatchTestKernelMessage(t, client, MsgDisplayData, DisplayData{
			Data: map[string]interface{}{},
		}, parent)
		dispatchTestKernelMessage(t, client, MsgDisplayData, DisplayData{
			Data: map[string]interface{}{"text/plain": "'first'"},
		}, parent)
		dispatchTestKernelMessage(t, client, MsgDisplayData, DisplayData{
			Data: map[string]interface{}{
				"text/plain": "<IPython.core.display.Image object>",
				"image/png":  "iVBORw0KGgo=",
			},
		}, parent)
		dispatchTestKernelMessage(t, client, MsgExecuteResult, ExecuteResult{
			ExecutionCount: 3,
			Data:           map[string]interface{}{"text/plain": "'tail'"},
		}, parent)
		dispatchTestKernelMessage(t, client, MsgExecuteReply, ExecuteReply{Status: "ok", ExecutionCount: 3}, parent)
		dispatchTestKernelMessage(t, client, MsgStatus, StatusUpdate{ExecutionState: StateIdle}, parent)

		got := collectUntilClosed(t, results, 3*time.Second)
		require.Len(t, got, 4)

		require.Zero(t, got[0].ExecutionCount)
		require.Equal(t, map[string]interface{}{"text/plain": "'first'"}, got[0].ExecutionData)

		require.Zero(t, got[1].ExecutionCount)
		require.Equal(t, map[string]interface{}{
			"text/plain": "<IPython.core.display.Image object>",
			"image/png":  "iVBORw0KGgo=",
		}, got[1].ExecutionData)

		require.Equal(t, 3, got[2].ExecutionCount)
		require.Equal(t, map[string]interface{}{"text/plain": "'tail'"}, got[2].ExecutionData)

		require.Positive(t, got[3].ExecutionTime)
		require.Nil(t, got[3].Error)
		require.Empty(t, got[3].ExecutionData)

		state.resultMutex.Lock()
		finalCount := state.result.ExecutionCount
		state.resultMutex.Unlock()
		require.Equal(t, 3, finalCount)
	})

	t.Run("acknowledges execution on display_data without emitting execution count", func(t *testing.T) {
		client := NewClient("", nil)
		state := newStreamExecutionState(time.Now())
		state.requestID = "req-display-only"
		parent := Header{MessageID: state.requestID}
		results := make(chan *ExecutionResult, 10)
		client.registerExecuteCodeStreamHandlers(state, results)

		dispatchTestKernelMessage(t, client, MsgDisplayData, DisplayData{
			Data: map[string]interface{}{"text/plain": "'weekly report'"},
		}, parent)

		select {
		case <-state.acknowledged:
		default:
			t.Fatal("expected matching display_data to acknowledge execution")
		}

		dispatchTestKernelMessage(t, client, MsgExecuteReply, ExecuteReply{Status: "ok", ExecutionCount: 0}, parent)
		dispatchTestKernelMessage(t, client, MsgStatus, StatusUpdate{ExecutionState: StateIdle}, parent)

		got := collectUntilClosed(t, results, 3*time.Second)
		require.Len(t, got, 2)
		require.Zero(t, got[0].ExecutionCount)
		require.Equal(t, map[string]interface{}{"text/plain": "'weekly report'"}, got[0].ExecutionData)
		require.Positive(t, got[1].ExecutionTime)
		require.Nil(t, got[1].Error)
	})
}
