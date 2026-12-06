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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// PTYWebSocketProtocol is the WebSocket subprotocol negotiated on GET /pty/{sessionId}/ws.
	PTYWebSocketProtocol = "opensandbox-pty"

	// PTYWebSocketTokenPrefix is the browser subprotocol prefix used to carry X-EXECD-ACCESS-TOKEN.
	PTYWebSocketTokenPrefix = "base64url.bearer.execd.opensandbox."

	// WSCloseTakenOver is the RFC 6455 application close code sent when another holder connects with takeover=1.
	WSCloseTakenOver = 4001

	ptyBinStdin  byte = 0x00
	ptyBinStdout byte = 0x01
	ptyBinStderr byte = 0x02
	ptyBinReplay byte = 0x03

	defaultPTYHandshakeTimeout = 30 * time.Second
	defaultPTYWriteTimeout     = 10 * time.Second
)

// PTYFrameType identifies the type of frame received over a PTY WebSocket session.
type PTYFrameType string

const (
	PTYFrameConnected PTYFrameType = "connected"
	PTYFrameStdout    PTYFrameType = "stdout"
	PTYFrameStderr    PTYFrameType = "stderr"
	PTYFrameReplay    PTYFrameType = "replay"
	PTYFrameExit      PTYFrameType = "exit"
	PTYFrameError     PTYFrameType = "error"
	PTYFramePong      PTYFrameType = "pong"
)

// PTYSessionRole identifies whether a PTY WebSocket client is the read/write holder or a read-only viewer.
const (
	PTYRoleHolder = "holder"
	PTYRoleViewer = "viewer"
)

// CreatePTYSessionRequest configures a new interactive PTY or pipe shell session.
type CreatePTYSessionRequest struct {
	Cwd     string `json:"cwd,omitempty"`
	Command string `json:"command,omitempty"`
}

// CreatePTYSessionResponse is returned by POST /pty (HTTP 201).
type CreatePTYSessionResponse struct {
	SessionID string `json:"session_id"`
}

// PTYSessionStatusResponse is returned by GET /pty/{sessionId}.
type PTYSessionStatusResponse struct {
	SessionID    string `json:"session_id"`
	Running      bool   `json:"running"`
	OutputOffset int64  `json:"output_offset"`
}

// PTYConnectOptions configures how ConnectPTYSession attaches to GET /pty/{sessionId}/ws.
type PTYConnectOptions struct {
	// PipeMode selects plain stdin/stdout/stderr pipes (pty=0) instead of a PTY when true.
	PipeMode bool

	// Since replays buffered session output starting at this non-negative byte offset.
	Since *int64

	// Takeover evicts the current read/write holder (closing it with code 4001 TAKEN_OVER) when true.
	Takeover bool

	// Mode selects "holder" (default when empty) or "viewer" (concurrent read-only stream).
	Mode string

	// Dialer optionally overrides the underlying gorilla/websocket Dialer.
	Dialer *websocket.Dialer
}

// PTYFrame represents a decoded binary or JSON control frame from a PTY WebSocket stream.
type PTYFrame struct {
	Type      PTYFrameType `json:"type"`
	SessionID string       `json:"session_id,omitempty"`
	Mode      string       `json:"mode,omitempty"`
	Role      string       `json:"role,omitempty"`
	Data      []byte       `json:"-"`
	Offset    int64        `json:"offset,omitempty"`
	ExitCode  *int         `json:"exit_code,omitempty"`
	Code      string       `json:"code,omitempty"`
	Error     string       `json:"error,omitempty"`
	Timestamp int64        `json:"timestamp,omitempty"`
}

// PTYCloseError is returned when the PTY WebSocket closes with a non-normal close frame (such as 4001 TAKEN_OVER).
type PTYCloseError struct {
	Code   int
	Reason string
	Cause  error
}

func (e *PTYCloseError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("opensandbox: pty websocket closed (code=%d, reason=%s)", e.Code, e.Reason)
	}
	return fmt.Sprintf("opensandbox: pty websocket closed (code=%d)", e.Code)
}

func (e *PTYCloseError) Unwrap() error { return e.Cause }

// IsTakenOver reports whether the close code indicates an intentional session handoff (4001 TAKEN_OVER).
func (e *PTYCloseError) IsTakenOver() bool { return e.Code == WSCloseTakenOver }

type ptyClientControlFrame struct {
	Type   string `json:"type"`
	Cols   int    `json:"cols,omitempty"`
	Rows   int    `json:"rows,omitempty"`
	Signal string `json:"signal,omitempty"`
}

// CreatePTYSession creates a new interactive PTY session.
// At most one option is honored (first wins, matching CreateSession).
func (e *ExecdClient) CreatePTYSession(ctx context.Context, opts ...CreatePTYSessionRequest) (*CreatePTYSessionResponse, error) {
	req := CreatePTYSessionRequest{}
	if len(opts) > 0 {
		req = opts[0]
	}
	var result CreatePTYSessionResponse
	if err := e.client.doRequest(ctx, http.MethodPost, "/pty", req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// GetPTYSessionStatus retrieves the running state and replay byte offset of a PTY session.
func (e *ExecdClient) GetPTYSessionStatus(ctx context.Context, sessionID string) (*PTYSessionStatusResponse, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, &InvalidArgumentError{Field: "sessionID", Message: "must not be empty"}
	}
	var result PTYSessionStatusResponse
	path := "/pty/" + url.PathEscape(sessionID)
	if err := e.client.doRequest(ctx, http.MethodGet, path, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// DeletePTYSession terminates and deletes a PTY session by ID.
func (e *ExecdClient) DeletePTYSession(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return &InvalidArgumentError{Field: "sessionID", Message: "must not be empty"}
	}
	path := "/pty/" + url.PathEscape(sessionID)
	return e.client.doRequest(ctx, http.MethodDelete, path, nil, nil)
}

// ConnectPTYSession opens an interactive WebSocket stream to GET /pty/{sessionId}/ws.
func (e *ExecdClient) ConnectPTYSession(ctx context.Context, sessionID string, opts *PTYConnectOptions) (*PTYConn, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, &InvalidArgumentError{Field: "sessionID", Message: "must not be empty"}
	}
	wsURL, err := buildPTYWebSocketURL(e.client.baseURL, sessionID, opts)
	if err != nil {
		return nil, err
	}

	hdr := e.buildPTYHandshakeHeaders()
	dialer := e.buildPTYDialer(opts)

	conn, resp, err := dialer.DialContext(ctx, wsURL, hdr)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		if resp != nil && resp.StatusCode >= 400 {
			return nil, handleError(resp)
		}
		return nil, fmt.Errorf("opensandbox: connect pty websocket: %w", err)
	}

	ptyConn := &PTYConn{
		conn: conn,
	}
	conn.SetCloseHandler(func(code int, text string) error {
		ptyConn.recordClose(code, text)
		message := websocket.FormatCloseMessage(code, "")
		_ = conn.WriteControl(websocket.CloseMessage, message, time.Now().Add(time.Second))
		return nil
	})
	return ptyConn, nil
}

func buildPTYWebSocketURL(baseURL, sessionID string, opts *PTYConnectOptions) (string, error) {
	parsed, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil {
		return "", &InvalidArgumentError{Field: "baseURL", Message: fmt.Sprintf("invalid base URL: %v", err)}
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http":
		parsed.Scheme = "ws"
	case "https":
		parsed.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", &InvalidArgumentError{Field: "baseURL", Message: fmt.Sprintf("unsupported scheme %q", parsed.Scheme)}
	}

	escapedID := url.PathEscape(sessionID)
	rawBasePath := parsed.EscapedPath()
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/pty/" + sessionID + "/ws"
	parsed.RawPath = strings.TrimRight(rawBasePath, "/") + "/pty/" + escapedID + "/ws"

	query := parsed.Query()
	if opts != nil {
		if opts.Since != nil {
			if *opts.Since < 0 {
				return "", &InvalidArgumentError{Field: "Since", Message: "must not be negative"}
			}
			query.Set("since", strconv.FormatInt(*opts.Since, 10))
		}
		if opts.PipeMode {
			query.Set("pty", "0")
		}
		if opts.Takeover {
			query.Set("takeover", "1")
		}
		switch opts.Mode {
		case "", PTYRoleHolder:
		case PTYRoleViewer:
			query.Set("mode", PTYRoleViewer)
		default:
			return "", &InvalidArgumentError{Field: "Mode", Message: fmt.Sprintf("must be %q or %q", PTYRoleHolder, PTYRoleViewer)}
		}
	}
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

func (e *ExecdClient) buildPTYHandshakeHeaders() http.Header {
	hdr := make(http.Header)
	hdr.Set("User-Agent", "OpenSandbox-Go-SDK/"+Version)
	for k, v := range e.client.headers {
		hdr.Set(k, v)
	}
	if e.client.apiKey != "" && !hasHeaderName(hdr, e.client.authHeader) {
		hdr.Set(e.client.authHeader, e.client.apiKey)
	}
	return hdr
}

func (e *ExecdClient) buildPTYDialer(opts *PTYConnectOptions) *websocket.Dialer {
	var dialer websocket.Dialer
	if opts != nil && opts.Dialer != nil {
		dialer = *opts.Dialer
	} else {
		dialer = *websocket.DefaultDialer
		if e.client.httpClient != nil {
			if e.client.httpClient.Timeout > 0 {
				dialer.HandshakeTimeout = e.client.httpClient.Timeout
			} else {
				dialer.HandshakeTimeout = defaultPTYHandshakeTimeout
			}
			if e.client.httpClient.Jar != nil {
				dialer.Jar = e.client.httpClient.Jar
			}
			if tr, ok := e.client.httpClient.Transport.(*http.Transport); ok && tr != nil {
				dialer.TLSClientConfig = tr.TLSClientConfig
				if tr.Proxy != nil {
					dialer.Proxy = tr.Proxy
				}
				if tr.DialContext != nil {
					dialer.NetDialContext = tr.DialContext
				}
			}
		}
	}

	hasProto := false
	for _, proto := range dialer.Subprotocols {
		if proto == PTYWebSocketProtocol {
			hasProto = true
			break
		}
	}
	if !hasProto {
		subprotos := make([]string, 0, len(dialer.Subprotocols)+1)
		subprotos = append(subprotos, PTYWebSocketProtocol)
		subprotos = append(subprotos, dialer.Subprotocols...)
		dialer.Subprotocols = subprotos
	}
	return &dialer
}

// PTYConn is a thread-safe interactive PTY or pipe WebSocket connection.
type PTYConn struct {
	conn *websocket.Conn

	writeMu   sync.Mutex
	readMu    sync.Mutex
	closeOnce sync.Once

	stateMu     sync.Mutex
	closed      bool
	closeCode   int
	closeReason string
}

func (c *PTYConn) recordClose(code int, reason string) {
	c.stateMu.Lock()
	if c.closeCode == 0 {
		c.closeCode = code
		c.closeReason = reason
	}
	c.stateMu.Unlock()
}

func (c *PTYConn) isClosedLocally() bool {
	c.stateMu.Lock()
	closed := c.closed
	c.stateMu.Unlock()
	return closed
}

// CloseCode returns the WebSocket close code received from the server, or 0 if none was recorded.
func (c *PTYConn) CloseCode() int {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.closeCode
}

// CloseReason returns the WebSocket close reason received from the server.
func (c *PTYConn) CloseReason() string {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.closeReason
}

// TakenOver reports whether the connection was evicted by another holder with close code 4001 (TAKEN_OVER).
func (c *PTYConn) TakenOver() bool {
	return c.CloseCode() == WSCloseTakenOver
}

// SendStdin writes raw stdin bytes (`0x00` + payload) to the PTY session.
func (c *PTYConn) SendStdin(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	frame := make([]byte, 1+len(data))
	frame[0] = ptyBinStdin
	copy(frame[1:], data)
	return c.writeMessage(ctx, websocket.BinaryMessage, frame)
}

// SendStdinString writes UTF-8 text as a binary stdin frame (`0x00` + bytes).
func (c *PTYConn) SendStdinString(ctx context.Context, text string) error {
	return c.SendStdin(ctx, []byte(text))
}

// Resize updates the remote PTY window dimensions.
func (c *PTYConn) Resize(ctx context.Context, cols, rows int) error {
	if cols <= 0 || cols > 65535 {
		return &InvalidArgumentError{Field: "cols", Message: "must be between 1 and 65535"}
	}
	if rows <= 0 || rows > 65535 {
		return &InvalidArgumentError{Field: "rows", Message: "must be between 1 and 65535"}
	}
	return c.writeControlJSON(ctx, ptyClientControlFrame{
		Type: "resize",
		Cols: cols,
		Rows: rows,
	})
}

// SendSignal sends a named signal (such as SIGINT, SIGTERM, SIGKILL, SIGQUIT, SIGHUP) to the session process group.
func (c *PTYConn) SendSignal(ctx context.Context, signal string) error {
	trimmed := strings.TrimSpace(signal)
	if trimmed == "" {
		return &InvalidArgumentError{Field: "signal", Message: "must not be empty"}
	}
	return c.writeControlJSON(ctx, ptyClientControlFrame{
		Type:   "signal",
		Signal: trimmed,
	})
}

// Ping sends an application-level JSON ping frame (`{"type":"ping"}`); the server replies with a `pong` frame.
func (c *PTYConn) Ping(ctx context.Context) error {
	return c.writeControlJSON(ctx, ptyClientControlFrame{Type: "ping"})
}

func (c *PTYConn) writeControlJSON(ctx context.Context, payload ptyClientControlFrame) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("opensandbox: encode pty control frame: %w", err)
	}
	return c.writeMessage(ctx, websocket.TextMessage, encoded)
}

func (c *PTYConn) writeMessage(ctx context.Context, messageType int, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if c.isClosedLocally() {
		return errors.New("opensandbox: pty websocket connection is closed")
	}
	deadline := time.Now().Add(defaultPTYWriteTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = c.conn.SetWriteDeadline(deadline)
	if err := c.conn.WriteMessage(messageType, data); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("opensandbox: write pty websocket frame: %w", err)
	}
	return nil
}

// ReadFrame reads and decodes the next binary or JSON frame from the PTY WebSocket.
// Returns io.EOF when the connection closes cleanly (code 1000/1001 or local Close).
// Returns *PTYCloseError when closed with an application or abnormal close code (such as 4001 TAKEN_OVER).
func (c *PTYConn) ReadFrame(ctx context.Context) (*PTYFrame, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	c.readMu.Lock()
	defer c.readMu.Unlock()

	_ = c.conn.SetReadDeadline(time.Time{})

	var stopCancel chan struct{}
	var cancelDone chan struct{}
	if ctx.Done() != nil {
		stopCancel = make(chan struct{})
		cancelDone = make(chan struct{})
		go func() {
			defer close(cancelDone)
			select {
			case <-ctx.Done():
				_ = c.conn.SetReadDeadline(time.Unix(1, 0))
			case <-stopCancel:
			}
		}()
	}

	msgType, raw, err := c.conn.ReadMessage()
	if stopCancel != nil {
		close(stopCancel)
		<-cancelDone
	}

	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		var closeErr *websocket.CloseError
		if errors.As(err, &closeErr) {
			c.recordClose(closeErr.Code, closeErr.Text)
			if closeErr.Code == websocket.CloseNormalClosure || closeErr.Code == websocket.CloseGoingAway {
				return nil, io.EOF
			}
			return nil, &PTYCloseError{
				Code:   closeErr.Code,
				Reason: closeErr.Text,
				Cause:  closeErr,
			}
		}
		if c.isClosedLocally() {
			return nil, io.EOF
		}
		return nil, fmt.Errorf("opensandbox: read pty websocket frame: %w", err)
	}

	switch msgType {
	case websocket.BinaryMessage:
		return decodePTYBinaryFrame(raw)
	case websocket.TextMessage:
		var frame PTYFrame
		if err := json.Unmarshal(raw, &frame); err != nil {
			return nil, fmt.Errorf("opensandbox: decode pty json frame: %w", err)
		}
		return &frame, nil
	default:
		return nil, fmt.Errorf("opensandbox: unexpected pty websocket message type %d", msgType)
	}
}

func decodePTYBinaryFrame(raw []byte) (*PTYFrame, error) {
	if len(raw) == 0 {
		return nil, errors.New("opensandbox: empty pty binary frame")
	}
	switch raw[0] {
	case ptyBinStdout:
		payload := make([]byte, len(raw)-1)
		copy(payload, raw[1:])
		return &PTYFrame{Type: PTYFrameStdout, Data: payload}, nil
	case ptyBinStderr:
		payload := make([]byte, len(raw)-1)
		copy(payload, raw[1:])
		return &PTYFrame{Type: PTYFrameStderr, Data: payload}, nil
	case ptyBinReplay:
		if len(raw) < 9 {
			return nil, fmt.Errorf("opensandbox: malformed pty replay frame (%d bytes)", len(raw))
		}
		offset := int64(binary.BigEndian.Uint64(raw[1:9]))
		payload := make([]byte, len(raw)-9)
		copy(payload, raw[9:])
		return &PTYFrame{Type: PTYFrameReplay, Offset: offset, Data: payload}, nil
	default:
		return nil, fmt.Errorf("opensandbox: unknown pty binary frame prefix 0x%02x", raw[0])
	}
}

// Close sends a normal close frame (best-effort) and closes the underlying WebSocket connection.
func (c *PTYConn) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		c.stateMu.Lock()
		c.closed = true
		c.stateMu.Unlock()

		c.writeMu.Lock()
		_ = c.conn.SetWriteDeadline(time.Now().Add(time.Second))
		_ = c.conn.WriteMessage(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
		)
		c.writeMu.Unlock()

		closeErr = c.conn.Close()
	})
	return closeErr
}
