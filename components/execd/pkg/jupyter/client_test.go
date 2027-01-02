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

package jupyter

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestClientConnectToKernelPreservesBasePath(t *testing.T) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true },
	}

	var gotSpecPath string
	var gotWSPath string
	var gotWSToken string
	wsDone := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jupyter/api/kernelspecs":
			gotSpecPath = r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"default":"python","kernelspecs":{"python":{"name":"python","spec":{"language":"python"}}}}`))
		case "/jupyter/api/kernels/kernel-1/channels":
			gotWSPath = r.URL.Path
			gotWSToken = r.URL.Query().Get("token")
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() {
				_ = conn.Close()
				close(wsDone)
			}()
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewClient(server.URL+"/jupyter", WithToken("secret-token"))
	specs, err := client.GetKernelSpecs()
	require.NoError(t, err)
	require.Equal(t, "python", specs.Default)
	require.Equal(t, "/jupyter/api/kernelspecs", gotSpecPath)

	require.NoError(t, client.ConnectToKernel("kernel-1"))
	client.DisconnectFromKernel()
	select {
	case <-wsDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for websocket handler to close")
	}

	require.Equal(t, "/jupyter/api/kernels/kernel-1/channels", gotWSPath)
	require.Equal(t, "secret-token", gotWSToken)
}

func TestClientNewClientNormalizesTrailingSlash(t *testing.T) {
	var seenPaths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.URL.Path)
		if strings.HasPrefix(r.URL.Path, "//") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/api/kernels" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client := NewClient(server.URL+"/", WithToken("tok"))
	kernels, err := client.ListKernels()
	require.NoError(t, err)
	require.Empty(t, kernels)
	require.Equal(t, []string{"/api/kernels"}, seenPaths)
}

func TestClientConnectToKernelEscapesKernelIDAndTrimsTrailingSlash(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	type capturedReq struct {
		escapedPath string
		token       string
	}
	gotCh := make(chan capturedReq, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		req, readErr := http.ReadRequest(bufio.NewReader(conn))
		if readErr != nil {
			return
		}
		gotCh <- capturedReq{
			escapedPath: req.URL.EscapedPath(),
			token:       req.URL.Query().Get("token"),
		}
	}()

	client := NewClient("http://"+ln.Addr().String()+"/prefix/", WithToken("my-token"))
	_ = client.ConnectToKernel("k/1?x=2")

	select {
	case got := <-gotCh:
		require.Equal(t, "/prefix/api/kernels/k%2F1%3Fx=2/channels", got.escapedPath)
		require.Equal(t, "my-token", got.token)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for raw TCP WebSocket upgrade request")
	}
}

func TestClientConnectToKernelPreservesPercentEncodedTrailingSlashPrefix(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	gotCh := make(chan string, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		req, readErr := http.ReadRequest(bufio.NewReader(conn))
		if readErr != nil {
			return
		}
		gotCh <- req.URL.EscapedPath()
	}()

	client := NewClient("http://"+ln.Addr().String()+"/prefix%2F", WithToken("my-token"))
	_ = client.ConnectToKernel("k/1")

	select {
	case got := <-gotCh:
		require.Equal(t, "/prefix%2F/api/kernels/k%2F1/channels", got)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for raw TCP WebSocket upgrade request")
	}
}

func TestBuildKernelChannelsURL(t *testing.T) {
	tests := []struct {
		name      string
		baseURL   string
		kernelID  string
		sessionID string
		token     string
		want      string
	}{
		{
			name:     "bare http host without path",
			baseURL:  "http://127.0.0.1:8888",
			kernelID: "kernel-1",
			want:     "ws://127.0.0.1:8888/api/kernels/kernel-1/channels",
		},
		{
			name:     "https upgrades to wss",
			baseURL:  "https://jupyter.example.com",
			kernelID: "kernel-1",
			token:    "tok-1",
			want:     "wss://jupyter.example.com/api/kernels/kernel-1/channels?token=tok-1",
		},
		{
			name:     "https with path prefix and trailing slashes",
			baseURL:  "https://jupyter.example.com/jupyter///",
			kernelID: "k/1",
			token:    "tok-1",
			want:     "wss://jupyter.example.com/jupyter/api/kernels/k%2F1/channels?token=tok-1",
		},
		{
			name:      "wss preserves scheme and encodes kernel ID",
			baseURL:   "wss://jupyter.example.com/proxy%2F/",
			kernelID:  "k/1?x=2",
			sessionID: "sess-1",
			want:      "wss://jupyter.example.com/proxy%2F/api/kernels/k%2F1%3Fx=2/channels?session_id=sess-1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := buildKernelChannelsURL(tc.baseURL, tc.kernelID, tc.sessionID, tc.token)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestClientRESTCallsEscapeKernelAndSessionIDs(t *testing.T) {
	var seenEscapedPaths []string
	var seenMethods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenEscapedPaths = append(seenEscapedPaths, r.URL.EscapedPath())
		seenMethods = append(seenMethods, r.Method)
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(`{"id":"ok"}`))
		case http.MethodPost:
			_, _ = w.Write([]byte(`{"restarted":true}`))
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	client := NewClient(server.URL + "/jupyter")
	_, err := client.GetKernel("k/1?x=2")
	require.NoError(t, err)
	_, err = client.RestartKernel("k/1?x=2")
	require.NoError(t, err)
	require.NoError(t, client.InterruptKernel("k/1?x=2"))
	_, err = client.GetSession("s/1?y=3")
	require.NoError(t, err)
	require.NoError(t, client.DeleteSession("s/1?y=3"))

	require.Equal(t, []string{
		"/jupyter/api/kernels/k%2F1%3Fx=2",
		"/jupyter/api/kernels/k%2F1%3Fx=2/restart",
		"/jupyter/api/kernels/k%2F1%3Fx=2/interrupt",
		"/jupyter/api/sessions/s%2F1%3Fy=3",
		"/jupyter/api/sessions/s%2F1%3Fy=3",
	}, seenEscapedPaths)
	require.Equal(t, []string{
		http.MethodGet,
		http.MethodPost,
		http.MethodPost,
		http.MethodGet,
		http.MethodDelete,
	}, seenMethods)
}
