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

// Package execute provides functionality for executing Jupyter kernel code via WebSocket
package execute

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alibaba/opensandbox/internal/safego"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	execdflag "github.com/alibaba/opensandbox/execd/pkg/flag"
)

// defaultExecuteAcknowledgmentTimeout is the fallback first-message deadline
// used when the flag package defaults have not been applied (only execd main
// calls flag.InitFlags).
const defaultExecuteAcknowledgmentTimeout = 5 * time.Second

// ErrNotConnected indicates that no kernel websocket is currently open, so no
// execution request was sent.
var ErrNotConnected = errors.New("not connected to kernel, please call Connect method")

// acknowledgmentTimeout returns the configured deadline for the kernel's first
// message matching an execute_request.
func acknowledgmentTimeout() time.Duration {
	if execdflag.JupyterExecuteAcknowledgmentTimeout > 0 {
		return execdflag.JupyterExecuteAcknowledgmentTimeout
	}
	return defaultExecuteAcknowledgmentTimeout
}

type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

type Client struct {
	httpClient HTTPClient

	conn *websocket.Conn

	handlers map[MessageType]func(*Message)

	// onConnectionLost is called when the kernel connection fails while it is
	// still in use, i.e. not after Disconnect.
	onConnectionLost func(error)
	onDisconnect     func()
	activeState      *streamExecutionState

	session string

	msgCounter int

	mu sync.Mutex

	wsURL string
}

func NewClient(baseURL string, httpClient HTTPClient) *Client {
	return &Client{
		httpClient: httpClient,
		handlers:   make(map[MessageType]func(*Message)),
		session:    uuid.New().String(),
		msgCounter: 0,
	}
}

// SessionID returns the stable Jupyter session identifier shared by this
// client's websocket URL and message headers.
func (c *Client) SessionID() string {
	return c.session
}

func (c *Client) Connect(wsURL string) error {
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if resp != nil && err != nil {
		resp.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("failed to connect to kernel: %w", err)
	}

	c.mu.Lock()
	oldConn := c.conn
	c.wsURL = wsURL
	c.conn = conn
	c.registerDefaultHandlers()
	c.mu.Unlock()

	if oldConn != nil {
		_ = oldConn.Close()
	}

	safego.Go(func() { c.receiveMessages(conn) })

	return nil
}

func (c *Client) Disconnect() {
	c.mu.Lock()
	onDisconnect := c.onDisconnect
	conn := c.conn
	c.activeState = nil
	c.handlers = make(map[MessageType]func(*Message))
	c.onConnectionLost = nil
	c.onDisconnect = nil
	c.conn = nil
	c.registerDefaultHandlers()
	c.mu.Unlock()

	if onDisconnect != nil {
		onDisconnect()
	}
	if conn != nil {
		_ = conn.Close()
	}
}

func (c *Client) IsConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn != nil
}

type streamExecutionState struct {
	startTime    time.Time
	requestID    string
	result       *ExecutionResult
	executeDone  bool
	executeMutex sync.Mutex
	resultMutex  sync.Mutex
	cancelOnce   sync.Once
	cancelled    chan struct{}

	acknowledgmentOnce sync.Once
	acknowledged       chan struct{}

	// Protected by resultMutex. An execute_result is output, not an execute_reply.
	replyReceived bool
	terminated    bool

	// chanMutex guards resultChan's close-vs-send race. The finalizer can close resultChan
	// independently of a straggling send (e.g. output from a background thread after idle).
	// Output senders take RLock for their send so the closer's Lock() cannot proceed
	// until any in-flight send completes; once closed is true, later senders skip the send
	// instead of racing a closed channel.
	chanMutex sync.RWMutex
	closed    bool

	// outputActivity counts delivered output results (stream and execute_result).
	// The reply deadline uses it to expire on output silence instead of on
	// absolute wall-clock time, so a slow relay cannot be cut off mid-delivery.
	outputActivity atomic.Int64
	// outputInFlight counts output sends that have not returned yet. A send
	// blocked on a full resultChan is output waiting on a slow consumer, not
	// silence, so the reply deadline does not expire while one is pending.
	outputInFlight atomic.Int64
}

func newStreamExecutionState(startTime time.Time) *streamExecutionState {
	return &streamExecutionState{
		startTime:    startTime,
		cancelled:    make(chan struct{}),
		acknowledged: make(chan struct{}),
		result: &ExecutionResult{
			Status:        "ok",
			ExecutionTime: 0,
		},
	}
}

func (state *streamExecutionState) cancel() {
	state.cancelOnce.Do(func() { close(state.cancelled) })
}

// acknowledge reports whether the first-message deadline still permits processing.
func (state *streamExecutionState) acknowledge() bool {
	state.acknowledgmentOnce.Do(func() { close(state.acknowledged) })
	select {
	case <-state.acknowledged:
		return true
	default:
		return false
	}
}

// trySend delivers notify on resultChan unless cancelled or already closed. Nonterminal
// sends use this guard; closeResultChan holds the exclusive lock for the terminal send and close.
func (state *streamExecutionState) trySend(resultChan chan *ExecutionResult, notify *ExecutionResult) {
	state.chanMutex.RLock()
	defer state.chanMutex.RUnlock()
	if state.closed {
		return
	}
	select {
	case <-state.cancelled:
		return
	default:
	}
	select {
	case resultChan <- notify:
	case <-state.cancelled:
	}
}

// sendOutput forwards one output result and records it for the reply deadline.
func (state *streamExecutionState) sendOutput(resultChan chan *ExecutionResult, notify *ExecutionResult) {
	state.outputInFlight.Add(1)
	state.trySend(resultChan, notify)
	// Count the delivery before clearing the in-flight mark; see the matching
	// read order in finalizeOnReplyDeadline.
	state.outputActivity.Add(1)
	state.outputInFlight.Add(-1)
}

// closeResultChan waits for in-flight sends, sends an optional terminal result last, runs
// beforeClose (if any) before closing resultChan, and marks the execution cancelled.
// The exclusive lock prevents a straggling sender from following the terminal result.
func (state *streamExecutionState) closeResultChan(resultChan chan *ExecutionResult, terminal *ExecutionResult, beforeClose func()) {
	state.chanMutex.Lock()
	defer state.chanMutex.Unlock()
	state.closed = true
	select {
	case <-state.cancelled:
		terminal = nil
	default:
	}
	if terminal != nil {
		select {
		case resultChan <- terminal:
		case <-state.cancelled:
		}
	}
	if beforeClose != nil {
		beforeClose()
	}
	close(resultChan)
	state.cancel()
}

func (c *Client) ExecuteCodeStream(code string, resultChan chan *ExecutionResult) error {
	msg, err := c.buildExecuteMessage(code)
	if err != nil {
		return err
	}

	state := newStreamExecutionState(time.Now())
	state.requestID = msg.Header.MessageID

	// Register handlers and write atomically under c.mu so an idle socket drop
	// observed by receiveMessages cannot close resultChan before WriteJSON fails.
	c.mu.Lock()
	conn := c.conn
	if conn == nil {
		c.mu.Unlock()
		return ErrNotConnected
	}
	c.registerExecuteCodeStreamHandlersLocked(state, conn, resultChan)
	err = conn.WriteJSON(msg)
	if err != nil {
		c.clearExecutionLocked(state)
		c.conn = nil
		c.mu.Unlock()
		_ = conn.Close()
		return fmt.Errorf("failed to send execution request: %w", err)
	}
	c.mu.Unlock()

	timer := time.NewTimer(acknowledgmentTimeout())
	safego.Go(func() {
		defer timer.Stop()
		select {
		case <-state.cancelled:
		case <-state.acknowledged:
		case <-timer.C:
			expired := false
			state.acknowledgmentOnce.Do(func() { expired = true })
			if expired {
				c.failExecution(state, conn, resultChan, ErrorOutput{
					EName:  "KernelAcknowledgmentTimeout",
					EValue: "the kernel did not acknowledge the execution request within " + acknowledgmentTimeout().String(),
				})
			}
		}
	})

	return nil
}

func (c *Client) buildExecuteMessage(code string) (*Message, error) {
	msgID := c.nextMessageID()
	request := &ExecuteRequest{
		Code:            code,
		Silent:          false,
		StoreHistory:    true,
		UserExpressions: make(map[string]string),
		AllowStdin:      false,
		StopOnError:     true,
	}

	content, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize request: %w", err)
	}

	msg := &Message{
		Header: Header{
			MessageID:   msgID,
			Username:    "go-client",
			Session:     c.session,
			Date:        time.Now().Format(time.RFC3339),
			MessageType: string(MsgExecuteRequest),
			Version:     "5.3",
		},
		ParentHeader: Header{},
		Metadata:     make(map[string]interface{}),
		Content:      content,
		Channel:      "shell",
	}

	return msg, nil
}

func (c *Client) registerExecuteCodeStreamHandlersLocked(state *streamExecutionState, conn *websocket.Conn, resultChan chan *ExecutionResult) {
	c.handlers = make(map[MessageType]func(*Message))
	c.registerDefaultHandlers()
	c.activeState = state

	register := func(kind MessageType, handler func(*Message)) {
		c.handlers[kind] = func(msg *Message) {
			if msg.ParentHeader.MessageID == state.requestID && !state.acknowledge() {
				return
			}
			handler(msg)
		}
	}
	register(MsgExecuteInput, func(*Message) {})
	register(MsgDisplayData, func(msg *Message) {
		c.handleDisplayData(msg, state, resultChan)
	})
	register(MsgExecuteReply, func(msg *Message) {
		c.handleExecuteReply(msg, state, resultChan)
	})
	register(MsgExecuteResult, func(msg *Message) {
		c.handleExecuteResult(msg, state, resultChan)
	})
	register(MsgStream, func(msg *Message) {
		c.handleStreamOutput(msg, state, resultChan)
	})
	register(MsgError, func(msg *Message) {
		c.handleExecutionError(msg, state)
	})
	register(MsgStatus, func(msg *Message) {
		c.handleExecutionStatus(msg, state, conn, resultChan)
	})
	c.onConnectionLost = func(err error) {
		c.failExecution(state, conn, resultChan, ErrorOutput{
			EName:  "KernelConnectionLost",
			EValue: err.Error(),
		})
	}
	c.onDisconnect = func() {
		state.cancel()
		// Let in-flight sends stop before Disconnect returns. Only the finalizer
		// closes resultChan, so cancellation cannot cause a second close.
		state.chanMutex.Lock()
		state.chanMutex.Unlock()
	}
}

func (c *Client) handleExecuteReply(msg *Message, state *streamExecutionState, resultChan chan *ExecutionResult) {
	if msg.ParentHeader.MessageID != state.requestID {
		return
	}

	var execReply ExecuteReply
	if err := json.Unmarshal(msg.Content, &execReply); err != nil {
		return
	}

	state.resultMutex.Lock()
	state.replyReceived = true
	state.result.ExecutionCount = execReply.ExecutionCount
	if execReply.Status != "ok" || execReply.EName != "" {
		errOutput := execReply.ErrorOutput
		if errOutput.EName == "" {
			errOutput.EName = "ExecutionError"
			errOutput.EValue = "kernel execution returned status: " + execReply.Status
		}
		if state.result.Error == nil {
			state.result.Error = &errOutput
		}
	}
	state.resultMutex.Unlock()

	// A lost matching idle must not keep a finished cell's stream and session lock open indefinitely.
	replyDeadline := execdflag.JupyterReplyFinalizeTimeout
	safego.Go(func() { c.finalizeOnReplyDeadline(state, resultChan, replyDeadline) })
}

// Expire on output silence, not absolute time, so a slow active relay is not truncated; executeDone arbitrates with idle finalization.
func (c *Client) finalizeOnReplyDeadline(state *streamExecutionState, resultChan chan *ExecutionResult, timeout time.Duration) {
	if timeout <= 0 {
		return
	}

	delivered := state.outputActivity.Load()
	for {
		timer := time.NewTimer(timeout)
		select {
		case <-state.cancelled:
			timer.Stop()
			return
		case <-timer.C:
		}
		// Load the in-flight count before the delivery count: a send that
		// finishes between the two loads has already bumped outputActivity.
		inFlight := state.outputInFlight.Load()
		latest := state.outputActivity.Load()
		if inFlight == 0 && latest == delivered {
			break
		}
		delivered = latest
	}

	state.executeMutex.Lock()
	alreadyFinalizing := state.executeDone
	state.executeDone = true
	state.executeMutex.Unlock()
	if alreadyFinalizing {
		return
	}
	c.finalizeExecution(state, resultChan)
}

// Keep numbers in MIME bundles exact until the stream is serialized for SSE.
// Decoding into interface values as float64 can silently round large IDs.
func decodeStreamResult(content json.RawMessage, dst any) error {
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.UseNumber()
	return decoder.Decode(dst)
}

func (c *Client) handleExecuteResult(msg *Message, state *streamExecutionState, resultChan chan *ExecutionResult) {
	if msg.ParentHeader.MessageID != state.requestID {
		return
	}

	var execResult ExecuteResult
	if err := decodeStreamResult(msg.Content, &execResult); err != nil {
		return
	}

	// A blocked send must not hold resultMutex needed by finalization; trySend guards against concurrent close.
	notify := &ExecutionResult{
		ExecutionCount: execResult.ExecutionCount,
		ExecutionData:  execResult.Data,
	}
	state.sendOutput(resultChan, notify)

	state.resultMutex.Lock()
	state.result.ExecutionCount = execResult.ExecutionCount
	state.resultMutex.Unlock()
}

func (c *Client) handleDisplayData(msg *Message, state *streamExecutionState, resultChan chan *ExecutionResult) {
	if msg.ParentHeader.MessageID != state.requestID {
		return
	}

	var display DisplayData
	if err := decodeStreamResult(msg.Content, &display); err != nil {
		return
	}
	if len(display.Data) == 0 {
		return
	}

	state.sendOutput(resultChan, &ExecutionResult{
		ExecutionData: display.Data,
	})
}

func (c *Client) handleStreamOutput(msg *Message, state *streamExecutionState, resultChan chan *ExecutionResult) {
	if msg.ParentHeader.MessageID != state.requestID {
		return
	}

	var stream StreamOutput
	if err := json.Unmarshal(msg.Content, &stream); err != nil {
		return
	}

	// Deliver each stream chunk directly without retaining it on state.result:
	// finalizeExecution never emits accumulated Stream history, and keeping
	// every chunk in memory causes unbounded heap growth on chatty cells.
	notify := &ExecutionResult{
		Stream: []*StreamOutput{&stream},
	}
	state.sendOutput(resultChan, notify)
}

func (c *Client) handleExecutionError(msg *Message, state *streamExecutionState) {
	if msg.ParentHeader.MessageID != state.requestID {
		return
	}

	var errOutput ErrorOutput
	if err := json.Unmarshal(msg.Content, &errOutput); err != nil {
		return
	}

	// Keep the error until finalization so output before idle precedes the terminal event.
	state.resultMutex.Lock()
	state.result.Error = &errOutput
	state.resultMutex.Unlock()
}

func (c *Client) handleExecutionStatus(msg *Message, state *streamExecutionState, conn *websocket.Conn, resultChan chan *ExecutionResult) {
	var status StatusUpdate
	if err := json.Unmarshal(msg.Content, &status); err != nil {
		return
	}
	switch status.ExecutionState {
	case StateIdle:
		// Startup and other requests can also emit idle. Only this request's idle
		// marks the end of its IOPub output, handled synchronously by receiveMessages.
		if msg.ParentHeader.MessageID != state.requestID {
			return
		}
	case StateRestarting, StateDead:
		// The kernel died, so this execution will never get a reply.
		c.failExecution(state, conn, resultChan, ErrorOutput{
			EName:  "KernelDied",
			EValue: "the kernel died while executing the code (kernel state: " + string(status.ExecutionState) + ")",
		})
		return
	default:
		return
	}

	state.executeMutex.Lock()
	defer state.executeMutex.Unlock()
	if state.executeDone {
		return
	}
	state.executeDone = true
	safego.Go(func() { c.finalizeExecution(state, resultChan) })
}

// failExecution preserves an outcome already received and releases finalization
// without waiting for missing protocol messages. It also closes the originating
// websocket (if still active) so the next execution dials a fresh connection
// instead of reusing a wedged or broken channel.
func (c *Client) failExecution(state *streamExecutionState, conn *websocket.Conn, resultChan chan *ExecutionResult, errOutput ErrorOutput) {
	state.resultMutex.Lock()
	if !state.replyReceived && state.result.Error == nil {
		state.result.Error = &errOutput
	}
	state.terminated = true
	state.resultMutex.Unlock()
	state.acknowledge()
	c.closeConnectionForState(state, conn)

	state.executeMutex.Lock()
	finalizing := state.executeDone
	state.executeDone = true
	state.executeMutex.Unlock()

	if !finalizing {
		c.finalizeExecution(state, resultChan)
	}
}

func (c *Client) finalizeExecution(state *streamExecutionState, resultChan chan *ExecutionResult) {
	pollInterval := execdflag.JupyterIdlePollInterval
	if pollInterval <= 0 {
		pollInterval = 100 * time.Millisecond
	}

	for {
		state.resultMutex.Lock()
		done := state.replyReceived || state.terminated
		state.resultMutex.Unlock()
		if done {
			break
		}
		select {
		case <-state.cancelled:
			state.closeResultChan(resultChan, nil, func() { c.detachExecution(state) })
			return
		case <-time.After(pollInterval):
		}
	}

	// Normal completion requires both the matching IOPub idle and execute_reply,
	// in either order. Kernel death/disconnect can also release this wait, preserving
	// an outcome already received. Never send while holding resultMutex.
	state.resultMutex.Lock()
	state.result.ExecutionTime = time.Since(state.startTime)
	executionTime := state.result.ExecutionTime
	errOutput := state.result.Error
	state.resultMutex.Unlock()

	var terminal *ExecutionResult
	if errOutput == nil {
		terminal = &ExecutionResult{ExecutionTime: executionTime}
	} else {
		terminal = &ExecutionResult{Error: errOutput, Status: "error"}
	}

	// closeResultChan waits for in-flight output, delivers the terminal result,
	// and detaches activeState before closing resultChan so a fast next
	// execution cannot observe stale state.
	state.closeResultChan(resultChan, terminal, func() { c.detachExecution(state) })
}

func (c *Client) ExecuteCodeWithCallback(code string, handler CallbackHandler) error {
	if !c.IsConnected() {
		return ErrNotConnected
	}

	msgID := c.nextMessageID()
	request := &ExecuteRequest{
		Code:            code,
		Silent:          false,
		StoreHistory:    true,
		UserExpressions: make(map[string]string),
		AllowStdin:      false,
		StopOnError:     true,
	}

	content, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("failed to serialize request: %w", err)
	}

	msg := &Message{
		Header: Header{
			MessageID:   msgID,
			Username:    "go-client",
			Session:     c.session,
			Date:        time.Now().Format(time.RFC3339),
			MessageType: string(MsgExecuteRequest),
			Version:     "5.3",
		},
		ParentHeader: Header{},
		Metadata:     make(map[string]interface{}),
		Content:      content,
		Channel:      "shell",
	}

	if handler.OnExecuteResult != nil {
		c.registerHandler(MsgExecuteResult, func(msg *Message) {
			var execResult ExecuteResult
			if err := json.Unmarshal(msg.Content, &execResult); err != nil {
				return
			}
			handler.OnExecuteResult(&execResult)
		})
	}

	if handler.OnStream != nil {
		c.registerHandler(MsgStream, func(msg *Message) {
			var stream StreamOutput
			if err := json.Unmarshal(msg.Content, &stream); err != nil {
				return
			}
			handler.OnStream(&stream)
		})
	}

	if handler.OnDisplayData != nil {
		c.registerHandler(MsgDisplayData, func(msg *Message) {
			var display DisplayData
			if err := json.Unmarshal(msg.Content, &display); err != nil {
				return
			}
			handler.OnDisplayData(&display)
		})
	}

	if handler.OnError != nil {
		c.registerHandler(MsgError, func(msg *Message) {
			var errOutput ErrorOutput
			if err := json.Unmarshal(msg.Content, &errOutput); err != nil {
				return
			}
			handler.OnError(&errOutput)
		})
	}

	if handler.OnStatus != nil {
		c.registerHandler(MsgStatus, func(msg *Message) {
			var status StatusUpdate
			if err := json.Unmarshal(msg.Content, &status); err != nil {
				return
			}
			handler.OnStatus(&status)
		})
	}

	c.mu.Lock()
	if c.conn == nil {
		c.mu.Unlock()
		return ErrNotConnected
	}
	err = c.conn.WriteJSON(msg)
	c.mu.Unlock()
	if err != nil {
		return fmt.Errorf("failed to send execution request: %w", err)
	}

	return nil
}

func (c *Client) registerDefaultHandlers() {}

func (c *Client) registerHandler(msgType MessageType, handler func(*Message)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handlers[msgType] = handler
}

func (c *Client) clearExecutionLocked(state *streamExecutionState) {
	if c.activeState != state {
		return
	}
	c.activeState = nil
	c.handlers = make(map[MessageType]func(*Message))
	c.onConnectionLost = nil
	c.onDisconnect = nil
	c.registerDefaultHandlers()
}

func (c *Client) detachExecution(state *streamExecutionState) {
	c.mu.Lock()
	c.clearExecutionLocked(state)
	c.mu.Unlock()
}

func (c *Client) closeConnectionForState(state *streamExecutionState, conn *websocket.Conn) {
	if conn == nil {
		return
	}
	c.mu.Lock()
	if c.activeState != state || c.conn != conn {
		c.mu.Unlock()
		return
	}
	c.conn = nil
	c.onConnectionLost = nil
	c.mu.Unlock()
	_ = conn.Close()
}

func (c *Client) receiveMessages(conn *websocket.Conn) {
	for {
		var msg Message
		err := conn.ReadJSON(&msg)
		if err != nil {
			// After Disconnect, or a new Connect, the connection was closed on
			// purpose; otherwise clear the dead connection so the next execution
			// reconnects and notify any execution waiting on it.
			c.mu.Lock()
			var onConnectionLost func(error)
			if c.conn == conn {
				c.conn = nil
				onConnectionLost = c.onConnectionLost
				c.onConnectionLost = nil
			}
			c.mu.Unlock()
			_ = conn.Close()
			if onConnectionLost != nil {
				onConnectionLost(err)
			}
			break
		}

		c.handleMessage(conn, &msg)
	}
}

func (c *Client) handleMessage(conn *websocket.Conn, msg *Message) {
	msgType := MessageType(msg.Header.MessageType)

	c.mu.Lock()
	if c.conn != conn {
		c.mu.Unlock()
		return
	}
	handler, ok := c.handlers[msgType]
	c.mu.Unlock()

	if ok && handler != nil {
		handler(msg)
	}
}

func (c *Client) nextMessageID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.msgCounter++
	return fmt.Sprintf("%s-%d", c.session, c.msgCounter)
}
