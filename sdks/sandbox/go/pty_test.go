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
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestPTYRESTLifecycleAndErrors(t *testing.T) {
	var createdReq CreatePTYSessionRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/pty":
			if err := json.NewDecoder(r.Body).Decode(&createdReq); err != nil {
				t.Errorf("decode create body: %v", err)
			}
			jsonResponse(w, http.StatusCreated, CreatePTYSessionResponse{SessionID: "pty-123"})

		case r.Method == http.MethodGet && r.URL.Path == "/pty/pty-123":
			jsonResponse(w, http.StatusOK, PTYSessionStatusResponse{
				SessionID:    "pty-123",
				Running:      true,
				OutputOffset: 256,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/pty/missing":
			jsonResponse(w, http.StatusNotFound, ErrorResponse{
				Code:    "CONTEXT_NOT_FOUND",
				Message: "pty session missing not found",
			})

		case r.Method == http.MethodDelete && r.URL.Path == "/pty/pty-123":
			w.WriteHeader(http.StatusOK) // Empty 200 body matching pty_controller.go

		case r.Method == http.MethodDelete && r.URL.Path == "/pty/missing":
			jsonResponse(w, http.StatusNotFound, ErrorResponse{
				Code:    "CONTEXT_NOT_FOUND",
				Message: "pty session missing not found",
			})

		case r.Method == http.MethodDelete && r.URL.Path == "/pty/windows":
			jsonResponse(w, http.StatusNotImplemented, ErrorResponse{
				Code:    "NOT_SUPPORTED",
				Message: "pty sessions are not supported on this platform",
			})

		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	sb := serverProxyFixture(t, srv.URL, map[string]string{
		"X-EXECD-ACCESS-TOKEN": "execd-tok",
	}, true)
	require.NoErrorf(t, sb.resolveExecd(context.Background()), "resolveExecd")

	ctx := context.Background()
	created, err := sb.CreatePTYSession(ctx, CreatePTYSessionRequest{
		Cwd:     "/workspace",
		Command: "bash -i",
	})
	require.NoErrorf(t, err, "CreatePTYSession")
	require.Equal(t, "pty-123", created.SessionID)
	require.Equal(t, "/workspace", createdReq.Cwd)
	require.Equal(t, "bash -i", createdReq.Command)

	status, err := sb.GetPTYSessionStatus(ctx, "pty-123")
	require.NoErrorf(t, err, "GetPTYSessionStatus")
	require.Equal(t, "pty-123", status.SessionID)
	require.True(t, status.Running)
	require.Equal(t, int64(256), status.OutputOffset)

	_, err = sb.GetPTYSessionStatus(ctx, "missing")
	var apiErr *APIError
	require.True(t, errors.As(err, &apiErr), "expected *APIError on 404")
	require.Equal(t, http.StatusNotFound, apiErr.StatusCode)
	require.Equal(t, "CONTEXT_NOT_FOUND", apiErr.Response.Code)

	require.NoErrorf(t, sb.DeletePTYSession(ctx, "pty-123"), "DeletePTYSession empty 200")

	err = sb.DeletePTYSession(ctx, "missing")
	require.True(t, errors.As(err, &apiErr), "expected *APIError on delete 404")
	require.Equal(t, http.StatusNotFound, apiErr.StatusCode)
	require.Equal(t, "CONTEXT_NOT_FOUND", apiErr.Response.Code)

	err = sb.DeletePTYSession(ctx, "windows")
	require.True(t, errors.As(err, &apiErr), "expected *APIError on delete 501")
	require.Equal(t, http.StatusNotImplemented, apiErr.StatusCode)
	require.Equal(t, "NOT_SUPPORTED", apiErr.Response.Code)
}

func TestPTYWebSocketProtocolFramesAndProxyAuth(t *testing.T) {
	upgrader := websocket.Upgrader{
		Subprotocols: []string{PTYWebSocketProtocol},
		CheckOrigin:  func(r *http.Request) bool { return true },
	}

	var mu sync.Mutex
	var handshakeHeaders []http.Header
	var handshakeQueries []string
	var receivedClientFrames []string
	var receivedStdin [][]byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pty/conflict/ws":
			jsonResponse(w, http.StatusConflict, ErrorResponse{
				Code:    "ALREADY_CONNECTED",
				Message: "another client is already connected",
			})
			return

		case "/pty/s1/ws":
			mu.Lock()
			handshakeHeaders = append(handshakeHeaders, r.Header.Clone())
			handshakeQueries = append(handshakeQueries, r.URL.RawQuery)
			mu.Unlock()

			// Verify client requested opensandbox-pty subprotocol.
			if !strings.Contains(r.Header.Get("Sec-WebSocket-Protocol"), PTYWebSocketProtocol) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}

			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer ws.Close()

			// 1. Send initial replay frame (0x03 + 8-byte BE offset=128 + "replayed\n").
			replayPayload := []byte("replayed\n")
			replayFrame := make([]byte, 1+8+len(replayPayload))
			replayFrame[0] = 0x03
			binary.BigEndian.PutUint64(replayFrame[1:9], 128)
			copy(replayFrame[9:], replayPayload)
			_ = ws.WriteMessage(websocket.BinaryMessage, replayFrame)

			// 2. Send connected JSON frame.
			role := "holder"
			if r.URL.Query().Get("mode") == "viewer" {
				role = "viewer"
			}
			mode := "pty"
			if r.URL.Query().Get("pty") == "0" {
				mode = "pipe"
			}
			_ = ws.WriteJSON(map[string]any{
				"type":       "connected",
				"session_id": "s1",
				"mode":       mode,
				"role":       role,
			})

			// 3. Read client frames and echo responses.
			for {
				mt, data, readErr := ws.ReadMessage()
				if readErr != nil {
					return
				}
				if mt == websocket.BinaryMessage && len(data) > 0 && data[0] == 0x00 {
					stdinCopy := append([]byte(nil), data[1:]...)
					mu.Lock()
					receivedStdin = append(receivedStdin, stdinCopy)
					mu.Unlock()

					stdoutFrame := append([]byte{0x01}, stdinCopy...)
					_ = ws.WriteMessage(websocket.BinaryMessage, stdoutFrame)
					stderrFrame := append([]byte{0x02}, []byte("warn\n")...)
					_ = ws.WriteMessage(websocket.BinaryMessage, stderrFrame)
					continue
				}
				if mt == websocket.TextMessage {
					mu.Lock()
					receivedClientFrames = append(receivedClientFrames, string(data))
					mu.Unlock()

					var ctrl map[string]any
					_ = json.Unmarshal(data, &ctrl)
					switch ctrl["type"] {
					case "ping":
						_ = ws.WriteJSON(map[string]any{"type": "pong", "timestamp": 1700000000})
					case "signal":
						if ctrl["signal"] == "SIGTERM" {
							_ = ws.WriteJSON(map[string]any{"type": "exit", "exit_code": 0})
							_ = ws.WriteControl(
								websocket.CloseMessage,
								websocket.FormatCloseMessage(websocket.CloseNormalClosure, "process exited"),
								time.Now().Add(time.Second),
							)
							return
						}
						if ctrl["signal"] == "SIGHUP" {
							// Simulate takeover eviction with close code 4001 TAKEN_OVER.
							_ = ws.WriteControl(
								websocket.CloseMessage,
								websocket.FormatCloseMessage(WSCloseTakenOver, "TAKEN_OVER"),
								time.Now().Add(time.Second),
							)
							return
						}
					}
				}
			}
		}
	}))
	defer srv.Close()

	t.Run("proxy mode forwards OPEN-SANDBOX-API-KEY and X-EXECD-ACCESS-TOKEN and exchanges frames", func(t *testing.T) {
		sb := serverProxyFixture(t, srv.URL, map[string]string{
			"X-EXECD-ACCESS-TOKEN": "execd-secret",
		}, true)
		require.NoErrorf(t, sb.resolveExecd(context.Background()), "resolveExecd")

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		since := int64(128)
		conn, err := sb.ConnectPTYSession(ctx, "s1", &PTYConnectOptions{
			PipeMode: true,
			Since:    &since,
			Takeover: true,
			Mode:     PTYRoleViewer,
		})
		require.NoErrorf(t, err, "ConnectPTYSession")
		defer conn.Close()

		// Replay frame
		f1, err := conn.ReadFrame(ctx)
		require.NoErrorf(t, err, "ReadFrame replay")
		require.Equal(t, PTYFrameReplay, f1.Type)
		require.Equal(t, int64(128), f1.Offset)
		require.Equal(t, "replayed\n", string(f1.Data))

		// Connected frame
		f2, err := conn.ReadFrame(ctx)
		require.NoErrorf(t, err, "ReadFrame connected")
		require.Equal(t, PTYFrameConnected, f2.Type)
		require.Equal(t, "s1", f2.SessionID)
		require.Equal(t, "pipe", f2.Mode)
		require.Equal(t, "viewer", f2.Role)

		// Concurrent client writes (stdin, resize, ping)
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			require.NoErrorf(t, conn.SendStdinString(ctx, "echo ok\n"), "SendStdinString")
		}()
		go func() {
			defer wg.Done()
			require.NoErrorf(t, conn.Resize(ctx, 120, 40), "Resize")
		}()
		go func() {
			defer wg.Done()
			require.NoErrorf(t, conn.Ping(ctx), "Ping")
		}()
		wg.Wait()

		var gotStdout, gotStderr, gotPong bool
		for i := 0; i < 3; i++ {
			f, readErr := conn.ReadFrame(ctx)
			require.NoErrorf(t, readErr, "ReadFrame loop")
			switch f.Type {
			case PTYFrameStdout:
				gotStdout = string(f.Data) == "echo ok\n"
			case PTYFrameStderr:
				gotStderr = string(f.Data) == "warn\n"
			case PTYFramePong:
				gotPong = f.Timestamp == 1700000000
			}
		}
		require.True(t, gotStdout, "expected stdout frame")
		require.True(t, gotStderr, "expected stderr frame")
		require.True(t, gotPong, "expected pong frame")

		// Trigger exit + clean close
		require.NoErrorf(t, conn.SendSignal(ctx, "SIGTERM"), "SendSignal SIGTERM")
		exitFrame, err := conn.ReadFrame(ctx)
		require.NoErrorf(t, err, "ReadFrame exit")
		require.Equal(t, PTYFrameExit, exitFrame.Type)
		require.NotNil(t, exitFrame.ExitCode)
		require.Equal(t, 0, *exitFrame.ExitCode)

		_, err = conn.ReadFrame(ctx)
		require.True(t, errors.Is(err, io.EOF), "expected io.EOF after normal 1000 close")
		require.True(t, !conn.TakenOver(), "expected TakenOver() to be false")

		mu.Lock()
		hdr := handshakeHeaders[0]
		rawQuery := handshakeQueries[0]
		mu.Unlock()
		require.Equal(t, "tenant-key-1", hdr.Get("OPEN-SANDBOX-API-KEY"))
		require.Equal(t, "execd-secret", hdr.Get("X-EXECD-ACCESS-TOKEN"))
		require.True(t, strings.Contains(rawQuery, "pty=0"))
		require.True(t, strings.Contains(rawQuery, "since=128"))
		require.True(t, strings.Contains(rawQuery, "takeover=1"))
		require.True(t, strings.Contains(rawQuery, "mode=viewer"))
	})

	t.Run("direct mode omits OPEN-SANDBOX-API-KEY and surfaces 4001 TAKEN_OVER", func(t *testing.T) {
		sb := serverProxyFixture(t, srv.URL, map[string]string{
			"X-EXECD-ACCESS-TOKEN": "execd-secret",
			"Open-Sandbox-Api-Key": "should-be-stripped",
		}, false)
		sb.config.Headers = map[string]string{
			"open-sandbox-api-key": "config-key-stripped",
		}
		require.NoErrorf(t, sb.resolveExecd(context.Background()), "resolveExecd")

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		conn, err := sb.ConnectPTYSession(ctx, "s1", nil)
		require.NoErrorf(t, err, "ConnectPTYSession direct")
		defer conn.Close()

		// Drain replay + connected
		_, err = conn.ReadFrame(ctx)
		require.NoErrorf(t, err, "ReadFrame replay")
		_, err = conn.ReadFrame(ctx)
		require.NoErrorf(t, err, "ReadFrame connected")

		// Trigger 4001 TAKEN_OVER eviction
		require.NoErrorf(t, conn.SendSignal(ctx, "SIGHUP"), "SendSignal SIGHUP")
		_, err = conn.ReadFrame(ctx)
		var closeErr *PTYCloseError
		require.True(t, errors.As(err, &closeErr), "expected *PTYCloseError on 4001")
		require.Equal(t, WSCloseTakenOver, closeErr.Code)
		require.Equal(t, "TAKEN_OVER", closeErr.Reason)
		require.True(t, closeErr.IsTakenOver())
		require.True(t, conn.TakenOver())
		require.Equal(t, WSCloseTakenOver, conn.CloseCode())

		mu.Lock()
		hdr := handshakeHeaders[len(handshakeHeaders)-1]
		mu.Unlock()
		require.Equal(t, "", hdr.Get("OPEN-SANDBOX-API-KEY"))
		require.Equal(t, "execd-secret", hdr.Get("X-EXECD-ACCESS-TOKEN"))
	})

	t.Run("pre-upgrade 409 returns structured APIError", func(t *testing.T) {
		sb := serverProxyFixture(t, srv.URL, nil, false)
		require.NoErrorf(t, sb.resolveExecd(context.Background()), "resolveExecd")

		_, err := sb.ConnectPTYSession(context.Background(), "conflict", nil)
		var apiErr *APIError
		require.True(t, errors.As(err, &apiErr), "expected *APIError on 409")
		require.Equal(t, http.StatusConflict, apiErr.StatusCode)
		require.Equal(t, "ALREADY_CONNECTED", apiErr.Response.Code)
	})
}

func TestPTYErrorFrameCancelAndValidation(t *testing.T) {
	upgrader := websocket.Upgrader{
		Subprotocols: []string{PTYWebSocketProtocol},
		CheckOrigin:  func(r *http.Request) bool { return true },
	}
	var redirectedOriginCalled bool
	evilTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectedOriginCalled = true
		w.WriteHeader(http.StatusOK)
	}))
	defer evilTarget.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pty/redirect/ws" {
			http.Redirect(w, r, evilTarget.URL+"/steal", http.StatusFound)
			return
		}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		_ = ws.WriteJSON(map[string]any{
			"type":  "error",
			"code":  "READ_ONLY",
			"error": "viewer connections are read-only",
		})
		// Block until client cancels and closes.
		for {
			if _, _, readErr := ws.ReadMessage(); readErr != nil {
				return
			}
		}
	}))
	defer srv.Close()

	sb := serverProxyFixture(t, srv.URL, map[string]string{
		"X-EXECD-ACCESS-TOKEN": "execd-secret",
	}, true)
	require.NoErrorf(t, sb.resolveExecd(context.Background()), "resolveExecd")

	// Validation checks
	neg := int64(-1)
	_, err := sb.ConnectPTYSession(context.Background(), "", nil)
	var invErr *InvalidArgumentError
	require.True(t, errors.As(err, &invErr), "expected InvalidArgumentError on empty sessionID")

	_, err = sb.ConnectPTYSession(context.Background(), "s1", &PTYConnectOptions{Since: &neg})
	require.True(t, errors.As(err, &invErr), "expected InvalidArgumentError on negative Since")

	_, err = sb.ConnectPTYSession(context.Background(), "s1", &PTYConnectOptions{Mode: "bogus"})
	require.True(t, errors.As(err, &invErr), "expected InvalidArgumentError on invalid Mode")

	// Cross-origin redirect on WS upgrade is never followed (no header leak).
	_, err = sb.ConnectPTYSession(context.Background(), "redirect", nil)
	require.True(t, err != nil, "expected error on WS redirect")
	require.True(t, !redirectedOriginCalled, "WS dialer must never follow cross-origin redirect")

	conn, err := sb.ConnectPTYSession(context.Background(), "viewer1", &PTYConnectOptions{Mode: PTYRoleViewer})
	require.NoErrorf(t, err, "ConnectPTYSession viewer")
	defer conn.Close()

	require.True(t, errors.As(conn.Resize(context.Background(), 0, 24), &invErr), "expected InvalidArgumentError on cols=0")
	require.True(t, errors.As(conn.SendSignal(context.Background(), " "), &invErr), "expected InvalidArgumentError on blank signal")

	errFrame, err := conn.ReadFrame(context.Background())
	require.NoErrorf(t, err, "ReadFrame error frame")
	require.Equal(t, PTYFrameError, errFrame.Type)
	require.Equal(t, "READ_ONLY", errFrame.Code)
	require.Equal(t, "viewer connections are read-only", errFrame.Error)

	readCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, err = conn.ReadFrame(readCtx)
	require.True(t, errors.Is(err, context.DeadlineExceeded), "expected DeadlineExceeded on ReadFrame cancel")
}
