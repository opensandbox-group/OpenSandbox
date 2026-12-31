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

package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_WebSocketProxy(t *testing.T) {
	t.Run("with header mode", func(t *testing.T) {
		webSocketProxyWithHeaderMode(t)
	})
	t.Run("with uri mode", func(t *testing.T) {
		webSocketProxyWithURIMode(t)
	})
}

func webSocketProxyWithHeaderMode(t *testing.T) {
	provider := &mockProvider{
		endpoints: map[string]string{
			"test-sandbox": "127.0.0.1",
		},
	}

	proxy := NewProxy(provider, ModeHeader, nil, nil, nil)
	proxySrv := httptest.NewServer(proxy)
	t.Cleanup(proxySrv.Close)
	proxyURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http")

	mux2 := http.NewServeMux()
	mux2.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		// Backend must see the original virtual-host header, otherwise
		// vhost routing at the sandbox side breaks.
		assert.True(t, strings.HasPrefix(r.Host, "127.0.0.1"))

		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			log.Println(err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(defaultWebSocketMessageSizeLimit)

		msgType, msg, readErr := conn.Read(context.Background())
		if readErr != nil {
			return
		}
		_ = conn.Write(context.Background(), msgType, msg)
	})
	backendSrv := httptest.NewServer(mux2)
	t.Cleanup(backendSrv.Close)
	_, backendPort, err := net.SplitHostPort(strings.TrimPrefix(backendSrv.URL, "http://"))
	require.NoError(t, err)

	h := http.Header{}
	h.Set(SandboxIngress, "test-sandbox-"+backendPort)
	conn, _, err := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: h})
	require.NoError(t, err)
	defer func() { _ = conn.CloseNow() }()

	msg := "hello kite"
	require.NoError(t, conn.Write(context.Background(), websocket.MessageText, []byte(msg)))

	msgType, got, err := conn.Read(context.Background())
	require.NoError(t, err)
	assert.Equal(t, websocket.MessageText, msgType)
	assert.Equal(t, msg, string(got))
}

func webSocketProxyWithURIMode(t *testing.T) {
	provider := &mockProvider{
		endpoints: map[string]string{
			"test-sandbox": "127.0.0.1",
		},
	}

	proxy := NewProxy(provider, ModeURI, nil, nil, nil)
	proxySrv := httptest.NewServer(proxy)
	t.Cleanup(proxySrv.Close)
	proxyURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http")

	mux2 := http.NewServeMux()
	mux2.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		assert.True(t, strings.HasPrefix(r.Host, "127.0.0.1"))

		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			log.Println(err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(defaultWebSocketMessageSizeLimit)

		msgType, msg, readErr := conn.Read(context.Background())
		if readErr != nil {
			return
		}
		_ = conn.Write(context.Background(), msgType, msg)
	})
	backendSrv := httptest.NewServer(mux2)
	t.Cleanup(backendSrv.Close)
	_, backendPort, err := net.SplitHostPort(strings.TrimPrefix(backendSrv.URL, "http://"))
	require.NoError(t, err)

	h := http.Header{}
	h.Set(SandboxIngress, "test-sandbox-"+backendPort)
	conn, _, err := websocket.Dial(
		context.Background(),
		proxyURL+fmt.Sprintf("/test-sandbox/%s/ws", backendPort),
		&websocket.DialOptions{HTTPHeader: h},
	)
	require.NoError(t, err)
	defer func() { _ = conn.CloseNow() }()

	msg := "hello kite"
	require.NoError(t, conn.Write(context.Background(), websocket.MessageText, []byte(msg)))

	msgType, got, err := conn.Read(context.Background())
	require.NoError(t, err)
	assert.Equal(t, websocket.MessageText, msgType)
	assert.Equal(t, msg, string(got))
}

// startProxyForBehaviorTest wires a proxy in front of an in-process backend
// exposed on a free port. It returns the proxy URL and the backend port so the
// test can shape the sandbox route header.
//
// This helper intentionally does not reset the package-level Logger. Sister
// tests already initialize it; overwriting the pointer here would race with a
// proxy goroutine still reading it as the previous test's servers wind down.
func startProxyForBehaviorTest(t *testing.T, backendMux *http.ServeMux, opts ...Option) (proxyURL string, backendPort int) {
	t.Helper()

	provider := &mockProvider{endpoints: map[string]string{"test-sandbox": "127.0.0.1"}}
	proxy := NewProxy(provider, ModeHeader, nil, nil, nil, opts...)

	backendSrv := httptest.NewServer(backendMux)
	t.Cleanup(backendSrv.Close)
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(backendSrv.URL, "http://"))
	require.NoError(t, err)
	backendPort, err = strconv.Atoi(portStr)
	require.NoError(t, err)

	proxySrv := httptest.NewServer(proxy)
	t.Cleanup(proxySrv.Close)

	return "ws" + strings.TrimPrefix(proxySrv.URL, "http"), backendPort
}

func Test_WebSocketProxy_Subprotocol(t *testing.T) {
	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
			Subprotocols:       []string{"graphql-ws"},
		})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, _, _ = conn.Read(r.Context())
	})

	proxyURL, backendPort := startProxyForBehaviorTest(t, backendMux)

	h := http.Header{}
	h.Set(SandboxIngress, "test-sandbox-"+strconv.Itoa(backendPort))
	conn, _, err := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{
		HTTPHeader:   h,
		Subprotocols: []string{"graphql-ws", "graphql-transport-ws"},
	})
	require.NoError(t, err)
	defer func() { _ = conn.CloseNow() }()

	assert.Equal(t, "graphql-ws", conn.Subprotocol(),
		"backend selected graphql-ws; proxy must echo it to the client")
}

// Backends such as code-server refresh login cookies during the WebSocket handshake.
func Test_WebSocketProxy_SetCookieForwarded(t *testing.T) {
	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "abc123", Path: "/"})
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, _, _ = conn.Read(r.Context())
	})

	proxyURL, backendPort := startProxyForBehaviorTest(t, backendMux)

	h := http.Header{}
	h.Set(SandboxIngress, "test-sandbox-"+strconv.Itoa(backendPort))
	conn, resp, err := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: h})
	require.NoError(t, err)
	defer func() { _ = conn.CloseNow() }()
	require.NotNil(t, resp)

	found := false
	for _, c := range resp.Cookies() {
		if c.Name == "session" && c.Value == "abc123" {
			found = true
			break
		}
	}
	assert.True(t, found, "Set-Cookie from backend handshake must reach the client; got %v", resp.Cookies())
}

func Test_WebSocketProxy_ForwardedProto(t *testing.T) {
	for _, test := range []struct {
		name     string
		incoming http.Header
		want     string
	}{
		{"set by the TLS proxy in front", http.Header{xForwardedProto: {"https"}}, "https"},
		{"not set", http.Header{}, "http"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := make(chan []string, 1)
			backendMux := http.NewServeMux()
			backendMux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
				got <- r.Header.Values(xForwardedProto)
				w.WriteHeader(http.StatusForbidden)
			})
			proxyURL, backendPort := startProxyForBehaviorTest(t, backendMux)

			header := test.incoming.Clone()
			header.Set(SandboxIngress, "test-sandbox-"+strconv.Itoa(backendPort))
			//nolint:bodyclose // Dial closes the response body.
			_, _, err := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: header})
			require.Error(t, err)
			require.Equal(t, []string{test.want}, <-got)
		})
	}
}

func Test_BuildBackendRequestHeader_ForwardedProtoOverTLS(t *testing.T) {
	for _, incoming := range []string{"", "http"} {
		t.Run("incoming "+strconv.Quote(incoming), func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/ws", nil)
			r.TLS = &tls.ConnectionState{}
			if incoming != "" {
				r.Header.Set(xForwardedProto, incoming)
			}
			require.Equal(t, []string{"https"}, buildBackendRequestHeader(r).Values(xForwardedProto))
		})
	}
}

func Test_WebSocketProxy_CloseCodePreserved(t *testing.T) {
	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		_, _, _ = conn.Read(r.Context())
		_ = conn.Close(websocket.StatusPolicyViolation, "policy trip")
	})

	proxyURL, backendPort := startProxyForBehaviorTest(t, backendMux)

	h := http.Header{}
	h.Set(SandboxIngress, "test-sandbox-"+strconv.Itoa(backendPort))
	conn, _, err := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: h})
	require.NoError(t, err)
	defer func() { _ = conn.CloseNow() }()

	require.NoError(t, conn.Write(context.Background(), websocket.MessageText, []byte("ping")))

	_, _, readErr := conn.Read(context.Background())
	require.Error(t, readErr)
	var closeErr websocket.CloseError
	require.ErrorAs(t, readErr, &closeErr)
	assert.Equal(t, websocket.StatusPolicyViolation, closeErr.Code,
		"proxy must forward the backend close code (1008) rather than substituting 1000")
	assert.Equal(t, "policy trip", closeErr.Reason,
		"proxy must forward the backend close reason unchanged")
}

func Test_WebSocketProxy_ClientCloseCodePreserved(t *testing.T) {
	type closeResult struct {
		code   websocket.StatusCode
		reason string
	}
	backendClose := make(chan closeResult, 1)
	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, _, readErr := conn.Read(r.Context())
		var closeErr websocket.CloseError
		if errors.As(readErr, &closeErr) {
			backendClose <- closeResult{code: closeErr.Code, reason: closeErr.Reason}
			return
		}
		backendClose <- closeResult{}
	})

	proxyURL, backendPort := startProxyForBehaviorTest(t, backendMux)
	h := http.Header{SandboxIngress: []string{"test-sandbox-" + strconv.Itoa(backendPort)}}
	conn, _, err := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: h})
	require.NoError(t, err)

	const applicationClose websocket.StatusCode = 4001
	require.NoError(t, conn.Close(applicationClose, "session expired"))

	select {
	case got := <-backendClose:
		assert.Equal(t, applicationClose, got.code)
		assert.Equal(t, "session expired", got.reason)
	case <-time.After(5 * time.Second):
		t.Fatal("backend did not observe the client close")
	}
}

func Test_WebSocketProxy_AbruptClientDisconnectUnblocksBackend(t *testing.T) {
	backendRead := make(chan error, 1)
	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, _, readErr := conn.Read(r.Context())
		backendRead <- readErr
	})

	proxyURL, backendPort := startProxyForBehaviorTest(t, backendMux)
	h := http.Header{SandboxIngress: []string{"test-sandbox-" + strconv.Itoa(backendPort)}}
	conn, _, err := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: h})
	require.NoError(t, err)
	require.NoError(t, conn.CloseNow())

	select {
	case readErr := <-backendRead:
		require.Error(t, readErr)
	case <-time.After(5 * time.Second):
		t.Fatal("backend read remained blocked after abrupt client disconnect")
	}
}

// Terminal and Jupyter frames can exceed the WebSocket library's default 32 KiB limit.
func Test_WebSocketProxy_LargeMessage(t *testing.T) {
	const payloadSize = 128 * 1024

	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(-1)
		msgType, msg, readErr := conn.Read(r.Context())
		if readErr != nil {
			t.Errorf("backend read: %v", readErr)
			return
		}
		_ = conn.Write(r.Context(), msgType, msg)
	})

	proxyURL, backendPort := startProxyForBehaviorTest(t, backendMux)

	h := http.Header{}
	h.Set(SandboxIngress, "test-sandbox-"+strconv.Itoa(backendPort))
	conn, _, err := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: h})
	require.NoError(t, err)
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(-1)

	payload := make([]byte, payloadSize)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	require.NoError(t, conn.Write(context.Background(), websocket.MessageBinary, payload))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	msgType, echoed, err := conn.Read(ctx)
	require.NoError(t, err, "large message must survive the proxy — 32 KiB cap regression will surface as StatusMessageTooBig")
	assert.Equal(t, websocket.MessageBinary, msgType)
	assert.Equal(t, len(payload), len(echoed))
	assert.Equal(t, payload, echoed)
}

func Test_WebSocketProxy_MessageSizeLimit(t *testing.T) {
	const limit = 1024

	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, _, _ = conn.Read(r.Context())
	})

	proxyURL, backendPort := startProxyForBehaviorTest(t, backendMux, WithWebSocketMessageSizeLimit(limit))
	h := http.Header{SandboxIngress: []string{"test-sandbox-" + strconv.Itoa(backendPort)}}
	conn, _, err := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: h})
	require.NoError(t, err)
	defer func() { _ = conn.CloseNow() }()

	require.NoError(t, conn.Write(context.Background(), websocket.MessageBinary, make([]byte, limit+1)))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, readErr := conn.Read(ctx)
	require.Error(t, readErr)
	assert.Equal(t, websocket.StatusMessageTooBig, websocket.CloseStatus(readErr))
}

func Test_WebSocketProxy_BackendMessageSizeLimit(t *testing.T) {
	const limit = 1024

	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_ = conn.Write(r.Context(), websocket.MessageBinary, make([]byte, limit+1))
		_, _, _ = conn.Read(r.Context())
	})

	proxyURL, backendPort := startProxyForBehaviorTest(t, backendMux, WithWebSocketMessageSizeLimit(limit))
	h := http.Header{SandboxIngress: []string{"test-sandbox-" + strconv.Itoa(backendPort)}}
	conn, _, err := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: h})
	require.NoError(t, err)
	defer func() { _ = conn.CloseNow() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, readErr := conn.Read(ctx)
	require.Error(t, readErr)
	assert.Equal(t, websocket.StatusMessageTooBig, websocket.CloseStatus(readErr))
}

// Following a handshake redirect would send traffic and credentials outside the resolved sandbox route.
func Test_WebSocketProxy_BackendHandshakeRedirectNotFollowed(t *testing.T) {
	var loginHits int32
	loginMux := http.NewServeMux()
	loginMux.HandleFunc("/login", func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&loginHits, 1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html>login page</html>"))
	})
	loginBackend := httptest.NewServer(loginMux)
	t.Cleanup(loginBackend.Close)

	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, _ *http.Request) {
		// Simulate a session-expired auth guard that would normally redirect
		// browsers to a login page. A WebSocket client cannot meaningfully
		// follow this — the redirect target is HTML, not WS.
		w.Header().Set("Location", loginBackend.URL+"/login")
		w.WriteHeader(http.StatusFound)
	})

	proxyURL, backendPort := startProxyForBehaviorTest(t, backendMux)

	// The test client must also refuse to follow redirects — otherwise it
	// would follow the 302 that the ingress correctly forwarded, hit the
	// login endpoint from *its own* HTTP stack, and produce false-positive
	// loginHits that has nothing to do with the ingress under test.
	noFollowClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	h := http.Header{}
	h.Set(SandboxIngress, "test-sandbox-"+strconv.Itoa(backendPort))
	conn, resp, err := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{
		HTTPHeader: h,
		HTTPClient: noFollowClient,
	})
	require.Error(t, err)
	if conn != nil {
		_ = conn.CloseNow()
	}
	require.NotNil(t, resp, "backend redirect response must reach the client, not be silently followed")
	assert.Equal(t, http.StatusFound, resp.StatusCode,
		"the original 302 from the backend must be surfaced; a 200 here would mean the proxy followed the redirect")
	assert.Equal(t, int32(0), atomic.LoadInt32(&loginHits),
		"the redirect target must not be contacted by the ingress")
}

func Test_WebSocketProxy_BackendHandshake4xxPassthrough(t *testing.T) {
	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", "Bearer realm=\"test\"")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"missing_token"}`))
	})

	proxyURL, backendPort := startProxyForBehaviorTest(t, backendMux)

	h := http.Header{}
	h.Set(SandboxIngress, "test-sandbox-"+strconv.Itoa(backendPort))
	conn, resp, err := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: h})
	// Dial must fail (handshake never completed), and the error carrier
	// (resp) must reflect what the backend actually sent.
	require.Error(t, err)
	if conn != nil {
		_ = conn.CloseNow()
	}
	require.NotNil(t, resp, "proxy must surface the backend handshake response so callers can diagnose auth failures")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode,
		"backend 401 must reach the client instead of being rewritten as 502/503")
	assert.Equal(t, "Bearer realm=\"test\"", resp.Header.Get("WWW-Authenticate"),
		"auth challenge header from the backend must be forwarded")
}

// coder/websocket keeps only the first 1 KiB of a failed handshake body, so
// the backend's Content-Length must not be relayed with it: a client that
// trusts the header would wait for bytes that never arrive.
func Test_WebSocketProxy_BackendHandshakeLargeBodyIsWellFramed(t *testing.T) {
	body := strings.Repeat("x", 4096)
	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(body))
	})

	proxyURL, backendPort := startProxyForBehaviorTest(t, backendMux)

	req, err := http.NewRequest(http.MethodGet, "http"+strings.TrimPrefix(proxyURL, "ws")+"/ws", nil)
	require.NoError(t, err)
	req.Header.Set(SandboxIngress, "test-sandbox-"+strconv.Itoa(backendPort))
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err, "the relayed handshake response must be framed by the bytes actually sent")
	assert.True(t, strings.HasPrefix(body, string(got)))
}

func Test_WebSocketProxy_BackendHandshakeStripsWakeMarker(t *testing.T) {
	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, _ *http.Request) {
		// A sandbox must not be able to forge gateway-owned wake
		// provenance, not even on a failed handshake.
		w.Header().Set(WakeMarkerHeader, WakeMarkerExpired)
		w.WriteHeader(http.StatusUnauthorized)
	})

	proxyURL, backendPort := startProxyForBehaviorTest(t, backendMux)

	h := http.Header{}
	h.Set(SandboxIngress, "test-sandbox-"+strconv.Itoa(backendPort))
	conn, resp, err := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: h})
	require.Error(t, err)
	if conn != nil {
		_ = conn.CloseNow()
	}
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Empty(t, resp.Header.Get(WakeMarkerHeader), "the gateway-owned wake marker must be stripped")
}

func Test_WebSocketProxy_ShutdownSendsGoingAwayAndDrains(t *testing.T) {
	backendClosed := make(chan websocket.StatusCode, 1)
	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			msgType, data, readErr := conn.Read(r.Context())
			if readErr != nil {
				backendClosed <- websocket.CloseStatus(readErr)
				return
			}
			if writeErr := conn.Write(r.Context(), msgType, data); writeErr != nil {
				backendClosed <- websocket.CloseStatus(writeErr)
				return
			}
		}
	})

	backendSrv := httptest.NewServer(backendMux)
	t.Cleanup(backendSrv.Close)
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(backendSrv.URL, "http://"))
	require.NoError(t, err)

	provider := &mockProvider{endpoints: map[string]string{"test-sandbox": "127.0.0.1"}}
	p := NewProxy(provider, ModeHeader, nil, nil, nil)
	proxySrv := httptest.NewServer(p)
	t.Cleanup(proxySrv.Close)
	proxyURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http")

	h := http.Header{}
	h.Set(SandboxIngress, "test-sandbox-"+portStr)
	clientConn, _, err := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: h})
	require.NoError(t, err)
	defer func() { _ = clientConn.CloseNow() }()

	// Exchange one message so the bidirectional relay is definitely established.
	require.NoError(t, clientConn.Write(context.Background(), websocket.MessageText, []byte("ping")))
	_, echoed, err := clientConn.Read(context.Background())
	require.NoError(t, err)
	require.Equal(t, "ping", string(echoed))

	clientClosed := make(chan websocket.StatusCode, 1)
	go func() {
		_, _, readErr := clientConn.Read(context.Background())
		clientClosed <- websocket.CloseStatus(readErr)
	}()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, p.Shutdown(shutdownCtx))

	select {
	case code := <-clientClosed:
		assert.Equal(t, websocket.StatusGoingAway, code, "client must receive 1001 GoingAway during shutdown")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for client close frame")
	}

	select {
	case code := <-backendClosed:
		assert.Equal(t, websocket.StatusGoingAway, code, "backend must receive 1001 GoingAway during shutdown")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for backend close frame")
	}

	// New WebSocket upgrades after shutdown starts must be rejected with 503.
	rejectedConn, resp, dialErr := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: h})
	require.Error(t, dialErr)
	if rejectedConn != nil {
		_ = rejectedConn.CloseNow()
	}
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.True(t, resp.Close, "503 rejection during shutdown should signal connection close")
}

func Test_WebSocketProxy_ShutdownBoundsUnresponsivePeer(t *testing.T) {
	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			msgType, data, readErr := conn.Read(r.Context())
			if readErr != nil {
				return
			}
			if writeErr := conn.Write(r.Context(), msgType, data); writeErr != nil {
				return
			}
		}
	})

	backendSrv := httptest.NewServer(backendMux)
	t.Cleanup(backendSrv.Close)
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(backendSrv.URL, "http://"))
	require.NoError(t, err)

	provider := &mockProvider{endpoints: map[string]string{"test-sandbox": "127.0.0.1"}}
	p := NewProxy(provider, ModeHeader, nil, nil, nil)
	p.wsSessions.handshakeTimeout = 100 * time.Millisecond
	proxySrv := httptest.NewServer(p)
	t.Cleanup(proxySrv.Close)
	proxyURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http")

	h := http.Header{}
	h.Set(SandboxIngress, "test-sandbox-"+portStr)
	clientConn, _, err := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: h})
	require.NoError(t, err)
	defer func() { _ = clientConn.CloseNow() }()

	// Exchange one message, then deliberately stop reading on clientConn so it
	// never responds to the proxy's 1001 GoingAway close frame.
	require.NoError(t, clientConn.Write(context.Background(), websocket.MessageText, []byte("ping")))
	_, echoed, err := clientConn.Read(context.Background())
	require.NoError(t, err)
	require.Equal(t, "ping", string(echoed))

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	require.NoError(t, p.Shutdown(shutdownCtx))
	assert.Less(t, time.Since(start), 1500*time.Millisecond, "shutdown must bound unresponsive WebSocket peers via handshakeTimeout")
}

func Test_WebSocketProxy_ShutdownUnderActiveTrafficDeliversGoingAway(t *testing.T) {
	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			msgType, data, readErr := conn.Read(r.Context())
			if readErr != nil {
				return
			}
			if writeErr := conn.Write(r.Context(), msgType, data); writeErr != nil {
				return
			}
		}
	})

	backendSrv := httptest.NewServer(backendMux)
	t.Cleanup(backendSrv.Close)
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(backendSrv.URL, "http://"))
	require.NoError(t, err)

	provider := &mockProvider{endpoints: map[string]string{"test-sandbox": "127.0.0.1"}}
	h := http.Header{}
	h.Set(SandboxIngress, "test-sandbox-"+portStr)

	const trials = 30
	for trial := range trials {
		p := NewProxy(provider, ModeHeader, nil, nil, nil)
		proxySrv := httptest.NewServer(p)
		proxyURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http")

		clientConn, _, dialErr := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: h})
		require.NoError(t, dialErr, "trial %d dial", trial)

		// Pump continuous client writes while reading echoed frames so shutdown
		// races against active bidirectional traffic.
		writeStop := make(chan struct{})
		writeDone := make(chan struct{})
		go func() {
			defer close(writeDone)
			payload := []byte(strings.Repeat("x", 1024))
			for {
				select {
				case <-writeStop:
					return
				default:
				}
				writeCtx, cancelWrite := context.WithTimeout(context.Background(), 500*time.Millisecond)
				writeErr := clientConn.Write(writeCtx, websocket.MessageText, payload)
				cancelWrite()
				if writeErr != nil {
					return
				}
			}
		}()

		clientClosed := make(chan error, 1)
		go func() {
			for {
				_, _, readErr := clientConn.Read(context.Background())
				if readErr != nil {
					clientClosed <- readErr
					return
				}
			}
		}()

		time.Sleep(5 * time.Millisecond)

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		shutdownErr := p.Shutdown(shutdownCtx)
		cancel()
		close(writeStop)
		<-writeDone

		var readErr error
		select {
		case readErr = <-clientClosed:
		case <-time.After(2 * time.Second):
			t.Fatalf("trial %d: timed out waiting for client close frame", trial)
		}

		_ = clientConn.CloseNow()
		proxySrv.Close()

		require.NoError(t, shutdownErr, "trial %d shutdown", trial)
		assert.Equal(t, websocket.StatusGoingAway, websocket.CloseStatus(readErr),
			"trial %d: client must receive 1001 GoingAway under active traffic (err=%v)", trial, readErr)
	}
}

func Test_WebSocketProxy_ShutdownDuringDialRejects503WithoutSetCookie(t *testing.T) {
	dialReachedBackend := make(chan struct{})
	releaseBackend := make(chan struct{})

	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		close(dialReachedBackend)
		<-releaseBackend
		w.Header().Add("Set-Cookie", "session=secret-cookie; Path=/")
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, _, _ = conn.Read(r.Context())
	})

	backendSrv := httptest.NewServer(backendMux)
	t.Cleanup(backendSrv.Close)
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(backendSrv.URL, "http://"))
	require.NoError(t, err)

	provider := &mockProvider{endpoints: map[string]string{"test-sandbox": "127.0.0.1"}}
	p := NewProxy(provider, ModeHeader, nil, nil, nil)
	proxySrv := httptest.NewServer(p)
	t.Cleanup(proxySrv.Close)
	proxyURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http")

	h := http.Header{}
	h.Set(SandboxIngress, "test-sandbox-"+portStr)

	type dialResult struct {
		conn *websocket.Conn
		resp *http.Response
		err  error
	}
	resCh := make(chan dialResult, 1)
	go func() {
		conn, resp, dialErr := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: h})
		resCh <- dialResult{conn: conn, resp: resp, err: dialErr}
	}()

	select {
	case <-dialReachedBackend:
	case <-time.After(2 * time.Second):
		close(releaseBackend)
		t.Fatal("timed out waiting for backend dial")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, p.Shutdown(shutdownCtx))
	close(releaseBackend)

	res := <-resCh
	require.Error(t, res.err)
	if res.conn != nil {
		_ = res.conn.CloseNow()
	}
	require.NotNil(t, res.resp)
	assert.Equal(t, http.StatusServiceUnavailable, res.resp.StatusCode)
	assert.True(t, res.resp.Close)
	assert.Empty(t, res.resp.Header.Values("Set-Cookie"), "draining 503 must not leak upstream Set-Cookie headers")
}

func Test_WebSocketProxy_ShutdownRacingWithAcceptDrainsAndSendsGoingAway(t *testing.T) {
	backendClosed := make(chan websocket.StatusCode, 1)
	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, _, readErr := conn.Read(r.Context())
		backendClosed <- websocket.CloseStatus(readErr)
	})

	backendSrv := httptest.NewServer(backendMux)
	t.Cleanup(backendSrv.Close)
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(backendSrv.URL, "http://"))
	require.NoError(t, err)

	provider := &mockProvider{endpoints: map[string]string{"test-sandbox": "127.0.0.1"}}
	p := NewProxy(provider, ModeHeader, nil, nil, nil)

	shutdownErrCh := make(chan error, 1)
	p.wsSessions.onBeforeAccept = func() {
		// Trigger Shutdown strictly after beginAccept() reserved r.wg and before
		// websocket.Accept() + promoteAccepted() run.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			shutdownErrCh <- p.Shutdown(ctx)
		}()
		deadline := time.Now().Add(2 * time.Second)
		for !p.wsSessions.isDraining() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}

	proxySrv := httptest.NewServer(p)
	t.Cleanup(proxySrv.Close)
	proxyURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http")

	h := http.Header{}
	h.Set(SandboxIngress, "test-sandbox-"+portStr)
	clientConn, _, dialErr := websocket.Dial(context.Background(), proxyURL+"/ws", &websocket.DialOptions{HTTPHeader: h})
	require.NoError(t, dialErr)
	defer func() { _ = clientConn.CloseNow() }()

	_, _, clientReadErr := clientConn.Read(context.Background())
	assert.Equal(t, websocket.StatusGoingAway, websocket.CloseStatus(clientReadErr),
		"client must receive 1001 GoingAway when Shutdown races with Accept")

	select {
	case code := <-backendClosed:
		assert.Equal(t, websocket.StatusGoingAway, code,
			"backend must receive 1001 GoingAway when Shutdown races with Accept")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for backend close frame")
	}

	select {
	case shutdownErr := <-shutdownErrCh:
		require.NoError(t, shutdownErr)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Shutdown to drain post-Accept session")
	}
}
