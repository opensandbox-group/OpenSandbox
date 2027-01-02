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

package web

import (
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/alibaba/opensandbox/execd/pkg/log"
)

// proxyTransport is shared by every proxied request. A Transport owns its
// keep-alive pool, so building one per request opened a new upstream
// connection each time and left it idle in an unreachable pool until
// IdleConnTimeout.
var proxyTransport = &http.Transport{
	DialContext: (&net.Dialer{
		Timeout:   600 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext,
	MaxIdleConns:        100,
	MaxIdleConnsPerHost: 100,
	IdleConnTimeout:     600 * time.Second,
}

// ReverseProxy is built per request, so share its response copy buffers
// across requests. Match the default buffer size in net/http/httputil.
const proxyBufferSize = 32 << 10

var proxyBuffers proxyBufferPool

type proxyBufferPool struct {
	buffers sync.Pool
}

// ReverseProxy writes only buf[:nr] from each read, so the unused tail
// from a previous response is never forwarded.
func (p *proxyBufferPool) Get() []byte {
	if buf := p.buffers.Get(); buf != nil {
		return buf.(*[proxyBufferSize]byte)[:]
	}
	return make([]byte, proxyBufferSize)
}

func (p *proxyBufferPool) Put(buf []byte) {
	// Pool only exact-size buffers; skip resliced or oversized buffers.
	// Store array pointers to avoid boxing a slice header on every Put.
	if len(buf) == proxyBufferSize && cap(buf) == proxyBufferSize {
		p.buffers.Put((*[proxyBufferSize]byte)(buf))
	}
}

func newReverseProxy(target *url.URL) *httputil.ReverseProxy {
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = proxyTransport
	proxy.BufferPool = &proxyBuffers
	// Flush SSE chunks promptly; a small interval avoids buffering breaks chunked streams.
	proxy.FlushInterval = 200 * time.Millisecond
	return proxy
}

func ProxyMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !strings.HasPrefix(c.Request.URL.Path, "/proxy/") {
			c.Next()
			return
		}

		r := c.Request
		// HTTP/1 is half duplex by default: before the first response write,
		// the server consumes and closes any unread request body. The
		// Transport may still be reading that body for the upstream, which
		// can answer before the body ends, and after a body of declared length
		// the Transport reads once more to see EOF. That read then fails and
		// the Transport closes the upstream connection, cutting the response
		// being streamed back. gin's writer unwraps to the server's, and HTTP/2
		// is always full duplex.
		_ = http.NewResponseController(c.Writer).EnableFullDuplex()
		w := &proxyResponseWriter{ResponseWriter: c.Writer}
		// Full duplex also turns off the server's announcement that it will
		// close the connection because the request body is unread, so the
		// response writer makes it from what has been read of the body.
		if r.Body != nil && r.ContentLength != 0 {
			body := &requestBody{ReadCloser: r.Body, size: r.ContentLength}
			r.Body = body
			w.requestBody = body
		}

		rest := strings.TrimPrefix(r.URL.Path, "/proxy/")
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) == 0 || parts[0] == "" {
			http.Error(w, "port is required", http.StatusBadRequest)
			c.Abort()
			return
		}

		port := parts[0]
		path := "/"
		if len(parts) == 2 && parts[1] != "" {
			path += parts[1]
		}
		// Cut the escaped path at the same slashes, so an escaped character
		// such as %2F reaches the upstream as sent instead of decoded.
		rawPath := "/"
		if escaped := strings.SplitN(r.URL.EscapedPath(), "/", 4); len(escaped) == 4 {
			rawPath += escaped[3]
		}

		target := &url.URL{
			Scheme: "http",
			Host:   "127.0.0.1:" + port,
			Path:   path,
		}

		isWebSocket := strings.ToLower(r.Header.Get("Upgrade")) == "websocket"

		proxy := newReverseProxy(target)

		proxy.Director = func(req *http.Request) {
			req.URL.Scheme = "http"
			req.URL.Host = "127.0.0.1:" + port
			req.URL.Path = path
			req.URL.RawQuery = r.URL.RawQuery
			req.URL.RawPath = rawPath
			req.RequestURI = ""

			// ReverseProxy appends the peer's IP to this header itself.
			req.Header.Del("X-Forwarded-For")
			if ip := getClientIP(r); ip != "" {
				req.Header.Set("X-Forwarded-For", ip)
			}
			req.Header.Set("X-Forwarded-Proto", "http")
			req.Header.Del("X-Forwarded-Host")

			if isWebSocket {
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", "websocket")
				req.Header.Set("Sec-WebSocket-Version", "13")
				if key := r.Header.Get("Sec-WebSocket-Key"); key != "" {
					req.Header.Set("Sec-WebSocket-Key", key)
				}
			}
		}

		proxy.ErrorHandler = func(rw http.ResponseWriter, req *http.Request, err error) {
			log.Error("proxy: %v (request: %s %s)", err, req.Method, req.RequestURI)
			http.Error(rw, "Bad Gateway", http.StatusBadGateway)
		}

		log.Info("proxy: %s %s -> %s (websocket=%v)", r.Method, r.RequestURI, target.Host, isWebSocket)

		proxy.ServeHTTP(w, r)
		c.Abort()
	}
}

// getClientIP returns the client IP that an earlier proxy reported, or "" when
// the request came directly from the client.
func getClientIP(r *http.Request) string {
	first, _, _ := strings.Cut(r.Header.Get("X-Forwarded-For"), ",")
	if first = strings.TrimSpace(first); first != "" {
		return first
	}
	if ip := r.Header.Get("X-Real-IP"); ip != "" {
		return ip
	}
	return ""
}

// maxUnreadRequestBody is net/http's maxPostHandlerReadBytes: after the
// handler, the server reads at most this much more of a request body to reach
// its end and reuse the connection, and closes the connection otherwise.
const maxUnreadRequestBody = 256 << 10

// requestBody counts what is read of a request body. The Transport reads it
// while the handler writes the response, so the count is atomic.
type requestBody struct {
	io.ReadCloser
	size  int64 // the declared length, or -1 when the body has none
	read  atomic.Int64
	ended atomic.Bool
}

func (b *requestBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.read.Add(int64(n))
	if err == io.EOF {
		b.ended.Store(true)
	}
	return n, err
}

// closesConnection reports whether the server may close the connection after
// the response because of what is still unread of the body. In half duplex,
// the server decides this when the response starts and announces it with
// Connection: close: when maxUnreadRequestBody or more of a declared length
// is unread, or when reading up to that much of a chunked body does not reach
// its end. The proxy cannot read ahead in a chunked body, so any unread part
// of one counts.
func (b *requestBody) closesConnection() bool {
	if b.size < 0 {
		return !b.ended.Load()
	}
	return b.size-b.read.Load() >= maxUnreadRequestBody
}

// proxyResponseWriter announces Connection: close when the response starts
// and the request body leaves the connection to be closed.
type proxyResponseWriter struct {
	http.ResponseWriter
	written bool
	// requestBody is the body of the request being answered, or nil when it
	// has none.
	requestBody *requestBody
}

// commit records that the response starts with code, and has it announce
// that the connection closes after it when the request body leaves it so.
func (w *proxyResponseWriter) commit(code int) {
	w.written = true
	if code != http.StatusSwitchingProtocols && w.requestBody != nil && w.requestBody.closesConnection() {
		w.Header().Set("Connection", "close")
	}
}

func (w *proxyResponseWriter) WriteHeader(code int) {
	// A 1xx other than 101 is informational: the final status is still to
	// come.
	informational := code >= 100 && code < 200 && code != http.StatusSwitchingProtocols
	if !w.written && !informational {
		w.commit(code)
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *proxyResponseWriter) Write(b []byte) (int, error) {
	if !w.written {
		w.commit(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

// Flush starts a 200 response when nothing was written yet, as a flush of the
// server's writer does.
func (w *proxyResponseWriter) Flush() {
	if !w.written {
		w.commit(http.StatusOK)
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap gives http.ResponseController the writer underneath, for hijacking a
// WebSocket upgrade and for deadlines.
func (w *proxyResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
