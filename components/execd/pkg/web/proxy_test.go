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

package web

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestProxyMiddlewareReturnsSidecarForbiddenForActiveVault(t *testing.T) {
	gin.SetMode(gin.TestMode)
	receivedPath := make(chan string, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath <- r.URL.Path
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(backendURL.Host)
	require.NoError(t, err)

	router := gin.New()
	router.Use(ProxyMiddleware())
	proxyServer := httptest.NewServer(router)
	defer proxyServer.Close()

	req, err := http.NewRequest(http.MethodGet, proxyServer.URL+"/proxy/"+port+"/credential-vault/_active", nil)
	require.NoError(t, err)
	resp, err := proxyServer.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	require.Equal(t, "/credential-vault/_active", <-receivedPath)
}

func TestProxyMiddlewareForwardsEscapedPathUnchanged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	receivedURI := make(chan string, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		receivedURI <- r.RequestURI
	}))
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(backendURL.Host)
	require.NoError(t, err)

	router := gin.New()
	router.Use(ProxyMiddleware())
	proxyServer := httptest.NewServer(router)
	defer proxyServer.Close()

	resp, err := proxyServer.Client().Get(proxyServer.URL + "/proxy/" + port + "/api/items/a%2Fb%20c?q=1")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "/api/items/a%2Fb%20c?q=1", <-receivedURI)
}

func TestProxyMiddlewareForwardsClientIP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	received := make(chan []string, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		received <- r.Header.Values("X-Forwarded-For")
	}))
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)

	router := gin.New()
	router.Use(ProxyMiddleware())
	proxyServer := httptest.NewServer(router)
	defer proxyServer.Close()

	for _, tc := range []struct {
		name, header, value, want string
	}{
		{name: "direct request", want: "127.0.0.1"},
		// Only the first hop is kept; the hops between it and execd are dropped.
		{name: "X-Forwarded-For", header: "X-Forwarded-For", value: "203.0.113.7, 10.0.0.1", want: "203.0.113.7, 127.0.0.1"},
		{name: "space before the comma", header: "X-Forwarded-For", value: "203.0.113.7 , 10.0.0.1", want: "203.0.113.7, 127.0.0.1"},
		{name: "empty first hop", header: "X-Forwarded-For", value: ", 10.0.0.1", want: "127.0.0.1"},
		{name: "X-Real-IP", header: "X-Real-IP", value: "203.0.113.7", want: "203.0.113.7, 127.0.0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, proxyServer.URL+"/proxy/"+backendURL.Port()+"/", nil)
			require.NoError(t, err)
			if tc.header != "" {
				req.Header.Set(tc.header, tc.value)
			}
			resp, err := proxyServer.Client().Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())

			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, []string{tc.want}, <-received)
		})
	}
}

// A chunked response has no declared length, so a cut connection is the only
// sign for the client that it did not get all of it.
func TestRouterCutsProxiedResponseThatUpstreamBreaksOff(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "partial")
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)

	proxyServer := httptest.NewServer(NewRouter(""))
	defer proxyServer.Close()

	resp, err := proxyServer.Client().Get(proxyServer.URL + "/proxy/" + backendURL.Port() + "/")
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Equal(t, "partial", string(body))
}

func TestProxyMiddlewareReusesUpstreamConnections(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var newConns atomic.Int32
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	backend.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	backend.Start()
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(backendURL.Host)
	require.NoError(t, err)

	router := gin.New()
	router.Use(ProxyMiddleware())
	proxyServer := httptest.NewServer(router)
	defer proxyServer.Close()

	const requests = 5
	for range requests {
		resp, err := proxyServer.Client().Get(proxyServer.URL + "/proxy/" + port + "/")
		require.NoError(t, err)
		_, err = io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}

	require.Equal(t, int32(1), newConns.Load(),
		"sequential proxied requests should reuse one keep-alive upstream connection")
}

func TestProxyMiddlewareStreamsResponseWhileRequestBodyIsSent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const head, tail, started = "first part,", " second part", "started\n"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Like a process that streams output while still reading its input,
		// answer before the request body ends.
		controller := http.NewResponseController(w)
		if err := controller.EnableFullDuplex(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		received := make([]byte, len(head))
		if _, err := io.ReadFull(r.Body, received); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, started)
		if err := controller.Flush(); err != nil {
			return
		}
		rest, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "received %s%s\n", received, rest)
	}))
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(backendURL.Host)
	require.NoError(t, err)

	router := gin.New()
	router.Use(ProxyMiddleware())
	proxyServer := httptest.NewServer(router)
	defer proxyServer.Close()

	// A chunked body covers the body the server would otherwise consume
	// before the first response write; a body of declared length, as the SDKs
	// send it, covers full duplex itself.
	for _, tc := range []struct {
		name          string
		contentLength int64
	}{
		{name: "chunked"},
		{name: "declared length", contentLength: int64(len(head + tail))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			// The body ends only after the client has read the start of the response.
			responseStarted := make(chan struct{})
			body, bodyWriter := io.Pipe()
			go func() {
				_, _ = io.WriteString(bodyWriter, head)
				select {
				case <-responseStarted:
					_, _ = io.WriteString(bodyWriter, tail)
					_ = bodyWriter.Close()
				case <-ctx.Done():
					_ = bodyWriter.CloseWithError(ctx.Err())
				}
			}()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxyServer.URL+"/proxy/"+port+"/run", body)
			require.NoError(t, err)
			req.ContentLength = tc.contentLength

			resp, err := proxyServer.Client().Do(req)
			require.NoError(t, err, "the response must start while the request body is still being sent")
			defer resp.Body.Close()
			first := make([]byte, len(started))
			_, err = io.ReadFull(resp.Body, first)
			require.NoError(t, err)
			require.Equal(t, started, string(first))
			close(responseStarted)
			rest, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, "received "+head+tail+"\n", string(rest))
		})
	}
}

func TestProxyMiddlewareAnnouncesCloseWhenRequestBodyIsLeftUnread(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(ProxyMiddleware())
	proxyServer := httptest.NewServer(router)
	defer proxyServer.Close()

	// The requests name no port, so the proxy answers 400 without reading
	// their bodies.
	for _, tc := range []struct {
		name   string
		header string // the header that frames the body
		sent   string // the part of the body sent before the response is read
		rest   string // the part sent after it
		closes bool
	}{
		{name: "declared length, 300 KiB unread", header: "Content-Length: 307200", closes: true},
		{name: "declared length, 100 KiB unread", header: "Content-Length: 102400", sent: strings.Repeat("x", 102400)},
		{name: "chunked, unfinished", header: "Transfer-Encoding: chunked", sent: "5\r\nhello\r\n", rest: "0\r\n\r\n", closes: true},
		// The server keeps its own expect-continue reader behind the
		// wrapper, so a small body it never asked for still closes the
		// connection once the client has sent it.
		{name: "100-continue, 10 bytes unread", header: "Expect: 100-continue\r\nContent-Length: 10", rest: "0123456789", closes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.Dial("tcp", proxyServer.Listener.Addr().String())
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
			_, err = io.WriteString(conn, "POST /proxy/ HTTP/1.1\r\nHost: execd\r\n"+tc.header+"\r\n\r\n"+tc.sent)
			require.NoError(t, err)
			reader := bufio.NewReader(conn)
			resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodPost})
			require.NoError(t, err)
			_, err = io.Copy(io.Discard, resp.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			require.Equal(t, tc.closes, resp.Close, "whether the response announces Connection: close")

			_, err = io.WriteString(conn, tc.rest)
			require.NoError(t, err)
			if tc.closes {
				_, err = reader.ReadByte()
				require.ErrorIs(t, err, io.EOF, "the server closes the connection after the response")
				return
			}
			// The server discards the rest of the body and answers the next
			// request on the same connection.
			_, err = io.WriteString(conn, "POST /proxy/ HTTP/1.1\r\nHost: execd\r\nContent-Length: 0\r\n\r\n")
			require.NoError(t, err)
			next, err := http.ReadResponse(reader, &http.Request{Method: http.MethodPost})
			require.NoError(t, err)
			require.NoError(t, next.Body.Close())
			require.Equal(t, http.StatusBadRequest, next.StatusCode)
		})
	}
}

func TestProxyUsesSharedResponseBufferPool(t *testing.T) {
	// sync.Pool may drop entries at any GC, so check wiring rather than reuse.
	proxy := newReverseProxy(&url.URL{Scheme: "http", Host: "127.0.0.1:8080"})
	if proxy.BufferPool != &proxyBuffers {
		t.Fatal("reverse proxy must use the shared response buffer pool")
	}
}

func TestProxyMiddlewareStreamsConcurrentEvents(t *testing.T) {
	gin.SetMode(gin.TestMode)
	finish := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\n", id)
		if err := http.NewResponseController(w).Flush(); err != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-finish:
			_, _ = fmt.Fprintf(w, "data: %s\n\n", strings.Repeat(id, 64<<10))
		}
	}))
	defer backend.Close()

	router := gin.New()
	router.Use(ProxyMiddleware())
	proxy := httptest.NewServer(router)
	defer proxy.Close()
	upstream, err := url.Parse(backend.URL)
	require.NoError(t, err)
	endpoint := proxy.URL + "/proxy/" + upstream.Port() + "/command?id="

	// Both streams must deliver their first event before either can finish.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	streams := make(map[string]io.Reader)
	for _, id := range []string{"a", "b"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+id, nil)
		require.NoError(t, err)
		resp, err := proxy.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		first := make([]byte, len("data: a\n\n"))
		_, err = io.ReadFull(resp.Body, first)
		require.NoError(t, err)
		require.Equal(t, "data: "+id+"\n\n", string(first))
		streams[id] = resp.Body
	}
	close(finish)
	for id, stream := range streams {
		tail, err := io.ReadAll(stream)
		require.NoError(t, err)
		require.Equal(t, "data: "+strings.Repeat(id, 64<<10)+"\n\n", string(tail))
	}
}

func BenchmarkProxyMiddlewareSSE(b *testing.B) {
	const events = "data: start\n\ndata: ok\n\ndata: done\n\n"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/command" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, events)
	}))
	defer backend.Close()
	upstream, err := url.Parse(backend.URL)
	require.NoError(b, err)
	path := "/proxy/" + upstream.Port() + "/command"
	router := gin.New()
	router.Use(ProxyMiddleware())

	b.ReportAllocs()
	for b.Loop() {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"command":"echo ok"}`))
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Body.String() != events {
			b.Fatalf("unexpected response: %d %q", w.Code, w.Body)
		}
	}
}
