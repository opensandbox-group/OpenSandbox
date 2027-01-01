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

//go:build !windows
// +build !windows

package controller

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/runtime"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// buildPTYRouter assembles a minimal Gin router with only the /pty routes,
// avoiding any import cycle with pkg/web.
func buildPTYRouter() *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())

	pty := r.Group("/pty")
	{
		pty.POST("", func(ctx *gin.Context) {
			NewPTYController(ctx).CreatePTYSession()
		})
		pty.GET("/:sessionId", func(ctx *gin.Context) {
			NewPTYController(ctx).GetPTYSessionStatus()
		})
		pty.DELETE("/:sessionId", func(ctx *gin.Context) {
			NewPTYController(ctx).DeletePTYSession()
		})
		pty.GET("/:sessionId/ws", PTYSessionWebSocket)
	}
	return r
}

// newPTYTestServer creates a test HTTP server with fresh codeRunner and PTY routes only.
func newPTYTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	prev := codeRunner
	codeRunner = runtime.NewController("", "")
	t.Cleanup(func() { codeRunner = prev })
	return httptest.NewServer(buildPTYRouter())
}

func wsDialPTY(t *testing.T, baseURL, path, query string) *websocket.Conn {
	t.Helper()
	u := "ws" + strings.TrimPrefix(baseURL+path, "http")
	if query != "" {
		u += "?" + query
	}
	conn, resp, err := websocket.DefaultDialer.Dial(u, nil)
	if err != nil {
		if resp != nil {
			t.Fatalf("WS dial %s: %v (HTTP %d)", u, err, resp.StatusCode)
		}
		t.Fatalf("WS dial %s: %v", u, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// wsDialExpectHTTP dials and returns the HTTP status without upgrading (for 4xx cases).
func wsDialExpectHTTP(t *testing.T, baseURL, path, query string) int {
	t.Helper()
	u := "ws" + strings.TrimPrefix(baseURL+path, "http")
	if query != "" {
		u += "?" + query
	}
	_, resp, err := websocket.DefaultDialer.Dial(u, nil)
	require.Error(t, err, "expected dial to fail with HTTP error")
	require.NotNil(t, resp)
	return resp.StatusCode
}

func ptyCreateSession(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	resp, err := http.Post(srv.URL+"/pty", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var r model.CreatePTYSessionResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&r))
	require.NotEmpty(t, r.SessionID)
	return r.SessionID
}

// ptyReadFrame reads the next frame, handling both binary data frames and JSON control frames.
func ptyReadFrame(conn *websocket.Conn, timeout time.Duration) (model.ServerFrame, error) {
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	msgType, raw, err := conn.ReadMessage()
	if err != nil {
		return model.ServerFrame{}, err
	}
	if msgType == websocket.TextMessage {
		var f model.ServerFrame
		return f, json.Unmarshal(raw, &f)
	}
	// Binary data frame: decode type byte into ServerFrame.
	if len(raw) == 0 {
		return model.ServerFrame{}, errors.New("empty binary frame")
	}
	switch raw[0] {
	case model.BinStdout:
		return model.ServerFrame{Type: "stdout", Data: string(raw[1:])}, nil
	case model.BinStderr:
		return model.ServerFrame{Type: "stderr", Data: string(raw[1:])}, nil
	case model.BinReplay:
		if len(raw) < 9 {
			return model.ServerFrame{}, fmt.Errorf("replay frame too short: %d bytes", len(raw))
		}
		offset := int64(binary.BigEndian.Uint64(raw[1:9]))
		return model.ServerFrame{Type: "replay", Data: string(raw[9:]), Offset: offset}, nil
	}
	return model.ServerFrame{}, fmt.Errorf("unknown binary frame type 0x%02x", raw[0])
}

func ptyWaitFrame(t *testing.T, conn *websocket.Conn, wantType string, timeout time.Duration) model.ServerFrame {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		f, err := ptyReadFrame(conn, time.Until(deadline))
		if err != nil {
			t.Fatalf("ptyWaitFrame(%q): %v", wantType, err)
		}
		if f.Type == wantType {
			return f
		}
	}
	t.Fatalf("ptyWaitFrame(%q): timed out after %s", wantType, timeout)
	return model.ServerFrame{}
}

func ptyOutputContains(t *testing.T, conn *websocket.Conn, substr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		f, err := ptyReadFrame(conn, time.Until(deadline))
		if err != nil {
			t.Fatalf("ptyOutputContains(%q): read error: %v", substr, err)
		}
		if f.Type == "stdout" || f.Type == "stderr" || f.Type == "replay" {
			if strings.Contains(f.Data, substr) {
				return
			}
		}
	}
	t.Fatalf("ptyOutputContains(%q): timed out", substr)
}

// ptyWriteStdin sends a binary stdin frame (production path).
func ptyWriteStdin(t *testing.T, conn *websocket.Conn, text string) {
	t.Helper()
	frame := make([]byte, 1+len(text))
	frame[0] = model.BinStdin
	copy(frame[1:], text)
	require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, frame))
}

type errorPTYCreateRunner struct {
	codeExecutionRunner
	attemptedSessionID string
}

func (r *errorPTYCreateRunner) CreatePTYSession(id, _, _ string) (runtime.PTYSession, error) {
	r.attemptedSessionID = id
	return nil, errors.New("forced PTY creation failure")
}

func TestCreatePTYSessionReturnsOnlyErrorWhenCreationFails(t *testing.T) {
	underlying := runtime.NewController("", "")
	runner := &errorPTYCreateRunner{codeExecutionRunner: underlying}
	previous := codeRunner
	codeRunner = runner
	t.Cleanup(func() { codeRunner = previous })

	req := httptest.NewRequest(http.MethodPost, "/pty", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	buildPTYRouter().ServeHTTP(rec, req)

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.True(t, json.Valid(rec.Body.Bytes()), "response must contain exactly one JSON value: %q", rec.Body.String())

	var response model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	require.Equal(t, model.ErrorCodeRuntimeError, response.Code)
	require.Equal(t, "error creating pty session: forced PTY creation failure", response.Message)
	require.NotContains(t, rec.Body.String(), "session_id")
	require.NotEmpty(t, runner.attemptedSessionID)
	require.Nil(t, underlying.GetPTYSession(runner.attemptedSessionID))
}

func TestCreatePTYSessionReturns201OnSuccess(t *testing.T) {
	runner := runtime.NewController("", "")
	previous := codeRunner
	codeRunner = runner
	t.Cleanup(func() { codeRunner = previous })

	req := httptest.NewRequest(http.MethodPost, "/pty", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	buildPTYRouter().ServeHTTP(rec, req)

	require.Equal(t, http.StatusCreated, rec.Code)
	require.True(t, json.Valid(rec.Body.Bytes()))

	var response model.CreatePTYSessionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	require.NotEmpty(t, response.SessionID)
	require.NotNil(t, runner.GetPTYSession(response.SessionID))
	require.NoError(t, runner.DeletePTYSession(response.SessionID))
}

func TestPTYWS_UnknownSessionReturns404(t *testing.T) {
	srv := newPTYTestServer(t)
	defer srv.Close()

	code := wsDialExpectHTTP(t, srv.URL, "/pty/nonexistent/ws", "")
	require.Equal(t, http.StatusNotFound, code)
}

func TestPTYWS_AlreadyConnectedReturns409(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	conn1 := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	ptyWaitFrame(t, conn1, "connected", 10*time.Second)

	code := wsDialExpectHTTP(t, srv.URL, "/pty/"+id+"/ws", "")
	require.Equal(t, http.StatusConflict, code)
}

func TestPTYWS_ViewerRequiresRunningSession(t *testing.T) {
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	code := wsDialExpectHTTP(t, srv.URL, "/pty/"+id+"/ws", "mode=viewer")
	require.Equal(t, http.StatusConflict, code)
}

func TestPTYWS_ConcurrentViewersReceiveReplayAndLiveOutput(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	holder := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	ptyWaitFrame(t, holder, "connected", 10*time.Second)
	ptyWriteStdin(t, holder, "echo viewer_replay_marker\n")
	ptyOutputContains(t, holder, "viewer_replay_marker", 8*time.Second)

	viewer1 := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "mode=viewer&since=0")
	viewer2 := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "mode=viewer&since=0")
	for _, viewer := range []*websocket.Conn{viewer1, viewer2} {
		ptyOutputContains(t, viewer, "viewer_replay_marker", 8*time.Second)
		f := ptyWaitFrame(t, viewer, "connected", 8*time.Second)
		require.Equal(t, "viewer", f.Role)
	}

	// Viewers do not release or replace the exclusive read/write holder.
	code := wsDialExpectHTTP(t, srv.URL, "/pty/"+id+"/ws", "")
	require.Equal(t, http.StatusConflict, code)

	ptyWriteStdin(t, holder, "echo viewer_live_marker\n")
	ptyOutputContains(t, viewer1, "viewer_live_marker", 8*time.Second)
	ptyOutputContains(t, viewer2, "viewer_live_marker", 8*time.Second)
}

func TestPTYWS_ViewerRejectsMutatingFrames(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	holder := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	ptyWaitFrame(t, holder, "connected", 10*time.Second)
	viewer := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "mode=viewer")
	ptyWaitFrame(t, viewer, "connected", 8*time.Second)

	markerPath := "/tmp/opensandbox-viewer-read-only-" + id
	ptyWriteStdin(t, viewer, "touch "+markerPath+"\n")
	f := ptyWaitFrame(t, viewer, "error", 5*time.Second)
	require.Equal(t, model.WSErrCodeReadOnly, f.Code)

	require.NoError(t, viewer.WriteJSON(model.ClientFrame{
		Type: "stdin",
		Data: "touch " + markerPath + "\n",
	}))
	f = ptyWaitFrame(t, viewer, "error", 5*time.Second)
	require.Equal(t, model.WSErrCodeReadOnly, f.Code)

	require.NoError(t, viewer.WriteJSON(model.ClientFrame{Type: "signal", Signal: "SIGTERM"}))
	f = ptyWaitFrame(t, viewer, "error", 5*time.Second)
	require.Equal(t, model.WSErrCodeReadOnly, f.Code)

	require.NoError(t, viewer.WriteJSON(model.ClientFrame{Type: "resize", Cols: 120, Rows: 40}))
	f = ptyWaitFrame(t, viewer, "error", 5*time.Second)
	require.Equal(t, model.WSErrCodeReadOnly, f.Code)

	require.NoError(t, viewer.WriteJSON(model.ClientFrame{Type: "ping"}))
	f = ptyWaitFrame(t, viewer, "pong", 5*time.Second)
	require.Equal(t, "pong", f.Type)

	// The blocked stdin and signal did not mutate or terminate the shell.
	ptyWriteStdin(t, holder, "test ! -e "+markerPath+" && echo viewer_read_only_ok\n")
	ptyOutputContains(t, holder, "viewer_read_only_ok", 8*time.Second)

	// The blocked resize did not change the initial PTY size.
	ptyWriteStdin(t, holder, "stty size\n")
	ptyOutputContains(t, holder, "24 80", 8*time.Second)
}

func TestPTYWS_ViewerClosesAfterReadOnlyViolationLimit(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	holder := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	ptyWaitFrame(t, holder, "connected", 10*time.Second)
	viewer := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "mode=viewer")
	ptyWaitFrame(t, viewer, "connected", 8*time.Second)

	for range ptyViewerReadOnlyViolationLimit {
		ptyWriteStdin(t, viewer, "ignored\n")
		f := ptyWaitFrame(t, viewer, "error", 5*time.Second)
		require.Equal(t, model.WSErrCodeReadOnly, f.Code)
	}

	// The output pump can send replay after the final READ_ONLY error but
	// before cancellation closes the socket. Drain it within one deadline;
	// a timeout or malformed frame must not be mistaken for peer closure.
	deadline := time.Now().Add(5 * time.Second)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		frame, err := ptyReadFrame(viewer, remaining)
		if err != nil {
			var closeErr *websocket.CloseError
			require.ErrorAs(t, err, &closeErr, "viewer should close after repeated read-only violations")
			return
		}
		require.Equal(t, "replay", frame.Type, "unexpected frame while waiting for viewer closure")
	}
	t.Fatal("viewer did not close after repeated read-only violations")
}

func TestPTYWS_ViewerFlushesOutputBeforeExit(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	holder := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "pty=0")
	ptyWaitFrame(t, holder, "connected", 10*time.Second)
	viewer := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "mode=viewer")
	ptyWaitFrame(t, viewer, "connected", 8*time.Second)

	ptyWriteStdin(t, holder, "printf viewer_exit_marker; exit\n")
	ptyOutputContains(t, viewer, "viewer_exit_marker", 8*time.Second)
	f := ptyWaitFrame(t, viewer, "exit", 8*time.Second)
	require.Equal(t, "exit", f.Type)
}

func TestPTYWS_ViewerDisconnectDoesNotAffectSessionOrOtherViewers(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	holder := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	ptyWaitFrame(t, holder, "connected", 10*time.Second)

	viewer1 := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "mode=viewer")
	ptyWaitFrame(t, viewer1, "connected", 8*time.Second)
	require.NoError(t, viewer1.Close())

	viewer2 := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "mode=viewer")
	ptyWaitFrame(t, viewer2, "connected", 8*time.Second)
	ptyWriteStdin(t, holder, "echo viewer_disconnect_ok\n")
	ptyOutputContains(t, viewer2, "viewer_disconnect_ok", 8*time.Second)
}

func TestPTYWS_ViewerSurvivesHolderTakeover(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	holder := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	ptyWaitFrame(t, holder, "connected", 10*time.Second)
	viewer := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "mode=viewer")
	ptyWaitFrame(t, viewer, "connected", 8*time.Second)

	successor := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "takeover=1")
	ptyWaitFrame(t, successor, "connected", 8*time.Second)
	ptyWriteStdin(t, successor, "echo viewer_after_takeover\n")
	ptyOutputContains(t, viewer, "viewer_after_takeover", 8*time.Second)
}

func TestPTYWS_ViewerPipeModeReceivesCombinedOutput(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	holder := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "pty=0")
	f := ptyWaitFrame(t, holder, "connected", 10*time.Second)
	require.Equal(t, "pipe", f.Mode)

	viewer := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "mode=viewer")
	f = ptyWaitFrame(t, viewer, "connected", 8*time.Second)
	require.Equal(t, "pipe", f.Mode)
	require.Equal(t, "viewer", f.Role)

	ptyWriteStdin(t, holder, "echo viewer_pipe_output\n")
	ptyOutputContains(t, viewer, "viewer_pipe_output", 8*time.Second)
}

func TestPTYWS_ConnectedFramePTYMode(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	conn := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	f := ptyWaitFrame(t, conn, "connected", 10*time.Second)

	require.Equal(t, "connected", f.Type)
	require.Equal(t, id, f.SessionID)
	require.Equal(t, "pty", f.Mode)
	require.Equal(t, "holder", f.Role)
}

func TestPTYWS_StdinForwarding(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	conn := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	ptyWaitFrame(t, conn, "connected", 10*time.Second)

	ptyWriteStdin(t, conn, "echo hello_ws\n")
	ptyOutputContains(t, conn, "hello_ws", 8*time.Second)
}

func TestPTYWS_PingPong(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	conn := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	ptyWaitFrame(t, conn, "connected", 10*time.Second)

	require.NoError(t, conn.WriteJSON(model.ClientFrame{Type: "ping"}))
	f := ptyWaitFrame(t, conn, "pong", 5*time.Second)
	require.Equal(t, "pong", f.Type)
}

func TestPTYWS_ExitFrame(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	conn := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	ptyWaitFrame(t, conn, "connected", 10*time.Second)

	ptyWriteStdin(t, conn, "exit 0\n")

	f := ptyWaitFrame(t, conn, "exit", 10*time.Second)
	require.Equal(t, "exit", f.Type)
	require.NotNil(t, f.ExitCode)
	require.Equal(t, 0, *f.ExitCode)
}

// exitedPipePTYSession is a running pipe-mode session whose process exit, output
// fanout and output completion are driven by the test, so a test can reproduce
// the runtime closing Done before the broadcasters fan out the final chunk.
type exitedPipePTYSession struct {
	runtime.PTYSession
	doneCh       chan struct{}
	outputDoneCh chan struct{}
	stdoutR      *io.PipeReader
	stdoutW      *io.PipeWriter
	stderrR      *io.PipeReader
	stderrW      *io.PipeWriter
}

func newExitedPipePTYSession() *exitedPipePTYSession {
	s := &exitedPipePTYSession{
		doneCh:       make(chan struct{}),
		outputDoneCh: make(chan struct{}),
	}
	s.stdoutR, s.stdoutW = io.Pipe()
	s.stderrR, s.stderrW = io.Pipe()
	return s
}

func (s *exitedPipePTYSession) LockWS() bool                     { return true }
func (s *exitedPipePTYSession) UnlockWS()                        {}
func (s *exitedPipePTYSession) SetEvictHandler(func()) uint64    { return 1 }
func (s *exitedPipePTYSession) ClearEvictHandler(uint64)         {}
func (s *exitedPipePTYSession) IsRunning() bool                  { return true }
func (s *exitedPipePTYSession) IsPTY() bool                      { return false }
func (s *exitedPipePTYSession) ExitCode() int                    { return 0 }
func (s *exitedPipePTYSession) Done() <-chan struct{}            { return s.doneCh }
func (s *exitedPipePTYSession) OutputDone() <-chan struct{}      { return s.outputDoneCh }
func (s *exitedPipePTYSession) WriteStdin(p []byte) (int, error) { return len(p), nil }
func (s *exitedPipePTYSession) SendSignal(string)                {}

func (s *exitedPipePTYSession) AttachOutputWithSnapshot(int64) (io.Reader, io.Reader, func(), []byte, int64) {
	detach := func() {
		_ = s.stdoutW.Close()
		_ = s.stderrW.Close()
	}
	return s.stdoutR, s.stderrR, detach, nil, 0
}

type fakePTYSessionRunner struct {
	codeExecutionRunner
	session runtime.PTYSession
}

func (r *fakePTYSessionRunner) GetPTYSession(string) runtime.PTYSession { return r.session }

func newFakePTYSessionServer(t *testing.T, session runtime.PTYSession) *httptest.Server {
	t.Helper()
	prev := codeRunner
	codeRunner = &fakePTYSessionRunner{codeExecutionRunner: runtime.NewController("", ""), session: session}
	t.Cleanup(func() { codeRunner = prev })
	srv := httptest.NewServer(buildPTYRouter())
	t.Cleanup(srv.Close)
	return srv
}

// TestPTYWS_HolderPipeModeFlushesOutputBeforeExit reproduces issue #2643: in pipe
// mode Done closes as soon as the process is reaped, possibly before the final
// stdout chunk is fanned out to the holder. The holder must still deliver that
// chunk before the exit frame.
func TestPTYWS_HolderPipeModeFlushesOutputBeforeExit(t *testing.T) {
	session := newExitedPipePTYSession()
	srv := newFakePTYSessionServer(t, session)

	conn := wsDialPTY(t, srv.URL, "/pty/fake/ws", "pty=0")
	f := ptyWaitFrame(t, conn, "connected", 5*time.Second)
	require.Equal(t, "pipe", f.Mode)

	close(session.doneCh)
	// Give an exit watcher that does not wait for output time to send exit first.
	time.Sleep(100 * time.Millisecond)
	fanoutErr := make(chan error, 1)
	go func() {
		_, err := session.stdoutW.Write([]byte("final_chunk\n"))
		fanoutErr <- err
	}()
	require.NoError(t, <-fanoutErr, "pump should consume the final chunk")
	close(session.outputDoneCh)

	f, err := ptyReadFrame(conn, 5*time.Second)
	require.NoError(t, err)
	require.Equal(t, "stdout", f.Type, "final stdout chunk must precede the exit frame")
	require.Equal(t, "final_chunk\n", f.Data)

	f, err = ptyReadFrame(conn, 5*time.Second)
	require.NoError(t, err)
	require.Equal(t, "exit", f.Type)
	require.NotNil(t, f.ExitCode)
	require.Equal(t, 0, *f.ExitCode)
}

// TestPTYWS_HolderExitNotBlockedByUnfinishedOutput verifies that a pipe that never
// reaches EOF after the process exits (for example one held open by a background
// child) delays the exit frame by at most ptyHolderOutputDrainTimeout.
func TestPTYWS_HolderExitNotBlockedByUnfinishedOutput(t *testing.T) {
	session := newExitedPipePTYSession()
	srv := newFakePTYSessionServer(t, session)

	conn := wsDialPTY(t, srv.URL, "/pty/fake/ws", "pty=0")
	ptyWaitFrame(t, conn, "connected", 5*time.Second)

	close(session.doneCh)
	f := ptyWaitFrame(t, conn, "exit", ptyHolderOutputDrainTimeout+5*time.Second)
	require.NotNil(t, f.ExitCode)
	require.Equal(t, 0, *f.ExitCode)
}

// TestPTYWS_HolderPipeModeOutputBeforeExit checks the same ordering end to end
// with a real pipe-mode shell that prints and exits in one command.
func TestPTYWS_HolderPipeModeOutputBeforeExit(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	conn := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "pty=0")
	ptyWaitFrame(t, conn, "connected", 10*time.Second)

	ptyWriteStdin(t, conn, "printf holder_exit_marker; exit\n")
	var output strings.Builder
	deadline := time.Now().Add(10 * time.Second)
	for {
		f, err := ptyReadFrame(conn, time.Until(deadline))
		require.NoError(t, err, "expected exit frame")
		if f.Type == "stdout" {
			output.WriteString(f.Data)
		}
		if f.Type == "exit" {
			break
		}
	}
	require.Equal(t, "holder_exit_marker", output.String())
}

func TestPTYWS_ReplayOnReconnect(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)

	conn1 := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	ptyWaitFrame(t, conn1, "connected", 10*time.Second)
	ptyWriteStdin(t, conn1, "echo replay_test\n")
	ptyOutputContains(t, conn1, "replay_test", 8*time.Second)

	resp, err := http.Get(srv.URL + "/pty/" + id)
	require.NoError(t, err)
	defer resp.Body.Close()
	var status model.PTYSessionStatusResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&status))
	require.True(t, status.OutputOffset > 0)

	_ = conn1.Close()
	time.Sleep(100 * time.Millisecond)

	// Reconnect from offset 0 — should receive a replay frame.
	conn2 := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "since=0")

	deadline := time.Now().Add(8 * time.Second)
	gotReplay := false
	for time.Now().Before(deadline) {
		f, err2 := ptyReadFrame(conn2, time.Until(deadline))
		if err2 != nil {
			break
		}
		if f.Type == "replay" && strings.Contains(f.Data, "replay_test") {
			gotReplay = true
			break
		}
	}
	require.True(t, gotReplay, "expected replay frame containing 'replay_test'")
}

// TestPTYWS_TakeoverEvictsHolder verifies that ?takeover=1 evicts the current
// holder (closing its WS with WSCloseTakenOver) and that the taking-over client
// reattaches to the SAME shell: it replays the prior scrollback and can read a
// shell variable set by the evicted client.
func TestPTYWS_TakeoverEvictsHolder(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)

	conn1 := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	ptyWaitFrame(t, conn1, "connected", 10*time.Second)
	ptyWriteStdin(t, conn1, "TAKEOVER_VAR=alive\n")
	ptyWriteStdin(t, conn1, "echo holder_marker\n")
	ptyOutputContains(t, conn1, "holder_marker", 8*time.Second)

	conn2 := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "takeover=1&since=0")

	var closeErr *websocket.CloseError
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, err := conn1.ReadMessage(); err != nil {
			_ = errors.As(err, &closeErr)
			break
		}
	}
	require.NotNil(t, closeErr, "holder should be closed with a WS CloseError after takeover")
	require.Equal(t, model.WSCloseTakenOver, closeErr.Code)

	ptyOutputContains(t, conn2, "holder_marker", 8*time.Second)
	ptyWaitFrame(t, conn2, "connected", 8*time.Second)

	ptyWriteStdin(t, conn2, "echo SAMESHELL_$TAKEOVER_VAR\n")
	ptyOutputContains(t, conn2, "SAMESHELL_alive", 8*time.Second)
}

// pipeListener hands the server one end of a net.Pipe per dial. With no socket
// buffers in between, a server write blocks until the client reads it.
type pipeListener struct {
	conns     chan net.Conn
	done      chan struct{}
	closeOnce sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "pipe"} }

func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.done:
	case <-ctx.Done():
	}
	_ = client.Close()
	_ = server.Close()
	return nil, net.ErrClosed
}

// TestPTYWS_TakeoverClosesBusyHolderWithCloseCode verifies that a holder whose
// output pump is in the middle of a write still gets the WSCloseTakenOver close
// frame, rather than a bare close (1006). The holder is connected over a pipe and
// stops reading while it floods output, so the pump is blocked writing when the
// takeover evicts it.
func TestPTYWS_TakeoverClosesBusyHolderWithCloseCode(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	pl := newPipeListener()
	pipeSrv := &http.Server{Handler: buildPTYRouter()}
	go func() { _ = pipeSrv.Serve(pl) }()
	defer pipeSrv.Close()

	id := ptyCreateSession(t, srv)
	// Delete the session to stop the flood: the new holder never reads its replay,
	// so a Ctrl-C sent through it would never be handled.
	runner := codeRunner
	t.Cleanup(func() { _ = runner.DeletePTYSession(id) })

	dialer := websocket.Dialer{NetDialContext: pl.DialContext}
	conn1, _, err := dialer.Dial("ws://pipe/pty/"+id+"/ws", nil)
	require.NoError(t, err)
	defer conn1.Close()
	ptyWaitFrame(t, conn1, "connected", 10*time.Second)
	ptyWriteStdin(t, conn1, "yes flood_output\n")
	time.Sleep(100 * time.Millisecond)

	_ = wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "takeover=1")
	// The server evicts the holder right after the upgrade. Read again only once
	// that is under way, well within wsTakeoverCloseTimeout.
	time.Sleep(50 * time.Millisecond)

	var closeErr *websocket.CloseError
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, err := conn1.ReadMessage(); err != nil {
			_ = errors.As(err, &closeErr)
			break
		}
	}
	require.NotNil(t, closeErr, "holder should be closed with a WS CloseError after takeover")
	require.Equal(t, model.WSCloseTakenOver, closeErr.Code)
}

// TestPTYWS_TakeoverDuringInitialReplayClosesHolderWithCloseCode verifies that
// evicting a holder while its initial replay write is blocked sends the
// WSCloseTakenOver (4001) close frame rather than a bare close (1006).
func TestPTYWS_TakeoverDuringInitialReplayClosesHolderWithCloseCode(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	pl := newPipeListener()
	pipeSrv := &http.Server{Handler: buildPTYRouter()}
	go func() { _ = pipeSrv.Serve(pl) }()
	defer pipeSrv.Close()

	id := ptyCreateSession(t, srv)
	runner := codeRunner
	t.Cleanup(func() { _ = runner.DeletePTYSession(id) })

	// Pre-populate output in the session so connecting triggers an initial replay frame.
	initConn := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	ptyWaitFrame(t, initConn, "connected", 10*time.Second)
	ptyWriteStdin(t, initConn, "for i in $(seq 1 2000); do echo pre_replay_line; done\n")
	time.Sleep(150 * time.Millisecond)
	_ = initConn.Close()
	time.Sleep(100 * time.Millisecond)

	// Dial over pipe listener, but do NOT read messages, causing the initial replay write
	// to block on the pipe buffer.
	dialer := websocket.Dialer{NetDialContext: pl.DialContext}
	conn1, _, err := dialer.Dial("ws://pipe/pty/"+id+"/ws", nil)
	require.NoError(t, err)
	defer conn1.Close()

	// Trigger takeover while conn1 is in initial replay write.
	time.Sleep(50 * time.Millisecond)
	_ = wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "takeover=1")
	time.Sleep(50 * time.Millisecond)

	var closeErr *websocket.CloseError
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, err := conn1.ReadMessage(); err != nil {
			_ = errors.As(err, &closeErr)
			break
		}
	}
	require.NotNil(t, closeErr, "holder should be closed with a WS CloseError after takeover")
	require.Equal(t, model.WSCloseTakenOver, closeErr.Code)
}

// TestPTYWS_TakeoverOnFreeSessionConnects verifies ?takeover=1 is a no-op when the
// session is free: it connects normally (there is no holder to evict).
func TestPTYWS_TakeoverOnFreeSessionConnects(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	conn := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "takeover=1")
	f := ptyWaitFrame(t, conn, "connected", 10*time.Second)
	require.Equal(t, id, f.SessionID)
}

// TestPTYWS_TakeoverRequiresWebSocketUpgrade verifies a plain HTTP GET carrying
// takeover=1 does NOT evict the holder: without a WS handshake it would evict and
// then fail to upgrade, orphaning the session. It must return 409 and leave the
// holder attached and functional.
func TestPTYWS_TakeoverRequiresWebSocketUpgrade(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	conn1 := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	ptyWaitFrame(t, conn1, "connected", 10*time.Second)

	// Plain HTTP GET (no Upgrade header) with takeover=1 → must be refused, not evict.
	resp, err := http.Get(srv.URL + "/pty/" + id + "/ws?takeover=1")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusConflict, resp.StatusCode)

	// The holder is untouched: it still drives the shell.
	ptyWriteStdin(t, conn1, "echo still_here\n")
	ptyOutputContains(t, conn1, "still_here", 8*time.Second)
}

// TestPTYWS_ConcurrentTakeovers hammers a session with several simultaneous
// ?takeover=1 reconnects (each with non-empty replay). They must serialize through
// the lock without tripping the race detector — exercising the initial replay/connected
// writes vs. eviction and the cleanup-window paths — and the shell must survive.
func TestPTYWS_ConcurrentTakeovers(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)

	// Holder seeds output so every takeover gets a non-empty replay frame.
	conn0 := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	ptyWaitFrame(t, conn0, "connected", 10*time.Second)
	ptyWriteStdin(t, conn0, "echo seed_output\n")
	ptyOutputContains(t, conn0, "seed_output", 8*time.Second)

	const n = 6
	var wg sync.WaitGroup
	var connectedCount int32
	wsURL := "ws" + strings.TrimPrefix(srv.URL+"/pty/"+id+"/ws", "http") + "?takeover=1&since=0"
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
			deadline := time.Now().Add(6 * time.Second)
			for time.Now().Before(deadline) {
				f, err := ptyReadFrame(c, time.Until(deadline))
				if err != nil {
					return
				}
				if f.Type == "connected" {
					atomic.AddInt32(&connectedCount, 1)
					return
				}
			}
		}()
	}
	wg.Wait()

	// They serialize via the lock; at least one must have attached.
	require.GreaterOrEqual(t, atomic.LoadInt32(&connectedCount), int32(1))

	// The session is still reclaimable and the shell survived the storm.
	winner := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "takeover=1&since=0")
	ptyWaitFrame(t, winner, "connected", 8*time.Second)
	ptyWriteStdin(t, winner, "echo still_alive_after_storm\n")
	ptyOutputContains(t, winner, "still_alive_after_storm", 8*time.Second)
}

func TestPTYWS_ResizeFrame(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	conn := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	ptyWaitFrame(t, conn, "connected", 10*time.Second)

	require.NoError(t, conn.WriteJSON(model.ClientFrame{
		Type: "resize",
		Cols: 120,
		Rows: 40,
	}))
	time.Sleep(100 * time.Millisecond)

	ptyWriteStdin(t, conn, "stty size\n")
	ptyOutputContains(t, conn, "40 120", 8*time.Second)
}

func TestPTYWS_PipeModeConnectedFrame(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	conn := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "pty=0")

	f := ptyWaitFrame(t, conn, "connected", 10*time.Second)
	require.Equal(t, "pipe", f.Mode)
}

func TestPTYWS_RESTGetStatus(t *testing.T) {
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)

	resp, err := http.Get(srv.URL + "/pty/" + id)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var s model.PTYSessionStatusResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&s))
	require.Equal(t, id, s.SessionID)
	require.False(t, s.Running)
}

func TestPTYWS_RESTDeleteSession(t *testing.T) {
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)

	req, err := http.NewRequest(http.MethodDelete, srv.URL+"/pty/"+id, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	req2, _ := http.NewRequest(http.MethodDelete, srv.URL+"/pty/"+id, nil)
	resp2, err := http.DefaultClient.Do(req2)
	require.NoError(t, err)
	_ = resp2.Body.Close()
	require.Equal(t, http.StatusNotFound, resp2.StatusCode)
}

func TestPTYWS_HolderClosesConnWhenClientLeaves(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()

	id := ptyCreateSession(t, srv)
	conn := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "")
	ptyWaitFrame(t, conn, "connected", 10*time.Second)

	// Half-close so the handler sees EOF and returns; the server must then close its end.
	netConn := conn.NetConn()
	require.NoError(t, netConn.(*net.TCPConn).CloseWrite())
	_ = netConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err := io.Copy(io.Discard, netConn)
	require.NoError(t, err, "server did not close the holder connection")
}

func TestPTYWS_ViewerExitSurvivesShellRestart(t *testing.T) {
	requireBash(t)
	srv := newPTYTestServer(t)
	defer srv.Close()
	id := ptyCreateSession(t, srv)
	defer func() { _ = codeRunner.DeletePTYSession(id) }()
	session := codeRunner.GetPTYSession(id)
	require.True(t, session.LockWS())
	defer session.UnlockWS()
	require.NoError(t, session.StartPipe())

	// Leave the holder's pipe unread. The viewer sees replay immediately,
	// but output cannot finish draining until we detach below.
	_, _, detach := session.AttachOutput()
	detach = sync.OnceFunc(detach)
	defer detach()
	var viewers [2]*websocket.Conn
	for i := range viewers {
		viewers[i] = wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "mode=viewer")
		ptyWaitFrame(t, viewers[i], "connected", 5*time.Second)
	}
	run := func(command string) {
		t.Helper()
		done := session.Done()
		_, err := session.WriteStdin([]byte(command + "\n"))
		require.NoError(t, err)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("shell did not exit")
		}
	}
	run("printf first_marker; exit 3")
	for _, viewer := range viewers {
		ptyOutputContains(t, viewer, "first_marker", 5*time.Second)
	}
	require.NoError(t, session.StartPipe())
	// A new viewer can replay the first shell's output but tracks the second shell's exit.
	newViewer := wsDialPTY(t, srv.URL, "/pty/"+id+"/ws", "mode=viewer&since=0")
	replay := ptyWaitFrame(t, newViewer, "replay", 5*time.Second)
	require.Contains(t, replay.Data, "first_marker")
	run("exit 7")
	require.Equal(t, 7, session.ExitCode())
	detach()

	newExit := ptyWaitFrame(t, newViewer, "exit", 5*time.Second)
	require.NotNil(t, newExit.ExitCode)
	require.Equal(t, 7, *newExit.ExitCode)
	for _, viewer := range viewers {
		frame := ptyWaitFrame(t, viewer, "exit", 5*time.Second)
		require.NotNil(t, frame.ExitCode)
		require.Equal(t, 3, *frame.ExitCode)
	}
}

func replayPair(tb testing.TB) (*websocket.Conn, *websocket.Conn) {
	tb.Helper()
	accepted := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsUpgrader.Upgrade(w, r, nil)
		if err == nil {
			accepted <- conn
		}
	}))
	defer srv.Close()
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(tb, err)
	server := <-accepted
	tb.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	return server, client
}

func TestReplayMessageBoundaries(t *testing.T) {
	server, client := replayPair(t)
	const offset = int64(1<<33 + 17)
	// The nine-byte replay header shares the first buffer with the payload.
	fit := wsUpgrader.WriteBufferSize - 9
	payloads := []string{
		"", "x", strings.Repeat("a", fit), strings.Repeat("b", fit+1),
		strings.Repeat("界\x00", 256<<10), "next",
	}
	done := make(chan error, 1)
	go func() {
		pos := offset
		for _, payload := range payloads {
			if err := writeReplayFrame(server, []byte(payload), pos); err != nil {
				done <- err
				return
			}
			pos += int64(len(payload))
		}
		done <- nil
	}()
	wantOffset := offset
	for _, want := range payloads {
		frame, err := ptyReadFrame(client, 5*time.Second)
		require.NoError(t, err)
		require.Equal(t, "replay", frame.Type)
		require.Equal(t, wantOffset, frame.Offset)
		require.Equal(t, want, frame.Data)
		wantOffset += int64(len(want))
	}
	require.NoError(t, <-done)
}

func TestReplayWriteDeadline(t *testing.T) {
	// A buffered message fails on Close, a larger one during Write.
	for _, size := range []int{1, wsUpgrader.WriteBufferSize} {
		server, _ := replayPair(t)
		require.NoError(t, server.SetWriteDeadline(time.Now().Add(-time.Second)))
		require.ErrorIs(t, writeReplayFrame(server, make([]byte, size), 0), os.ErrDeadlineExceeded)
	}
}

func BenchmarkPTYReplay(b *testing.B) {
	for _, size := range []int{64, 32 << 10, 1 << 20} {
		b.Run(fmt.Sprintf("%dB", size), func(b *testing.B) {
			server, client := replayPair(b)
			data := make([]byte, size)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			done := make(chan error, 1)
			go func() {
				for {
					kind, reader, err := client.NextReader()
					if err != nil {
						done <- err
						return
					}
					n, err := io.Copy(io.Discard, reader)
					if err != nil || kind != websocket.BinaryMessage || n != int64(size+9) {
						done <- fmt.Errorf("read type %d, %d bytes: %v", kind, n, err)
						return
					}
					done <- nil
				}
			}()
			for b.Loop() {
				if err := writeReplayFrame(server, data, 123); err != nil {
					b.Fatal(err)
				}
				if err := <-done; err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
