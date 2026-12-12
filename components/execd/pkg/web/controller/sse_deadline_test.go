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

package controller

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

type trackedConn struct {
	net.Conn
	closeOnce sync.Once
	onClose   func()
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.closeOnce.Do(func() {
		if c.onClose != nil {
			c.onClose()
		}
	})
	return err
}

type smallBufListener struct {
	net.Listener
	writeBuf   int
	activeConn atomic.Int32
}

func (l *smallBufListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if tcpConn, ok := conn.(*net.TCPConn); ok && l.writeBuf > 0 {
		_ = tcpConn.SetWriteBuffer(l.writeBuf)
	}
	l.activeConn.Add(1)
	return &trackedConn{
		Conn: conn,
		onClose: func() {
			l.activeConn.Add(-1)
		},
	}, nil
}

func configureSSEDeadlinesForTest(t testing.TB, writeTimeout, pingInterval time.Duration) {
	t.Helper()
	prevWrite := sseWriteTimeout
	prevPing := ssePingInterval
	prevGrace := flag.ApiGracefulShutdownTimeout
	sseWriteTimeout = writeTimeout
	ssePingInterval = pingInterval
	flag.ApiGracefulShutdownTimeout = 50 * time.Millisecond
	t.Cleanup(func() {
		sseWriteTimeout = prevWrite
		ssePingInterval = prevPing
		flag.ApiGracefulShutdownTimeout = prevGrace
	})
}

func TestSSEStalledStreamHelperProcess(t *testing.T) {
	mode := os.Getenv("EXECD_SSE_STALLED_HELPER_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "burst", "burst-then-sleep":
		line := strings.Repeat("x", 32*1024) + "\n"
		for i := 0; i < 128; i++ {
			_, _ = os.Stdout.WriteString(line)
			if i%16 == 0 {
				_, _ = os.Stderr.WriteString("stderr-chunk\n")
			}
		}
		_ = os.Stdout.Sync()
		_ = os.Stderr.Sync()
		if mode == "burst-then-sleep" {
			time.Sleep(10 * time.Second)
		}
		os.Exit(0)
	case "silent-then-output":
		time.Sleep(320 * time.Millisecond)
		fmt.Fprintln(os.Stdout, "awake-after-silence")
		os.Exit(0)
	}
}

func startCommandTestServer(t testing.TB, writeBuf int, onHandlerReturn func(time.Duration)) (*httptest.Server, *smallBufListener, *runtime.Controller) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	runner := runtime.NewController("", "")
	prevRunner := codeRunner
	codeRunner = runner
	t.Cleanup(func() { codeRunner = prevRunner })

	engine := gin.New()
	engine.POST("/command", func(gctx *gin.Context) {
		start := time.Now()
		defer func() {
			if onHandlerReturn != nil {
				onHandlerReturn(time.Since(start))
			}
		}()
		NewCodeInterpretingController(gctx).RunCommand()
	})

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ln := &smallBufListener{Listener: rawLn, writeBuf: writeBuf}
	srv := httptest.NewUnstartedServer(engine)
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, ln, runner
}

// readUntilInitEvent reads HTTP response headers and the first SSE event (init)
// from conn, returning the allocated command ID while leaving conn open and
// unread from that point onward to simulate a stalled TCP peer.
func readUntilInitEvent(t testing.TB, conn net.Conn) string {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()

	br := bufio.NewReaderSize(conn, 512)
	statusLine, err := br.ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, statusLine, "200")

	for {
		line, err := br.ReadString('\n')
		require.NoError(t, err)
		if line == "\r\n" || line == "\n" {
			break
		}
	}

	for {
		line, err := br.ReadString('\n')
		require.NoError(t, err)
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var evt model.ServerStreamEvent
		require.NoError(t, json.Unmarshal([]byte(trimmed), &evt))
		if evt.Type == model.StreamEventTypeInit {
			return evt.Text
		}
	}
}

func TestSSEStalledTCPClientUnblocksCommandPingAndHandler(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)

	for _, tc := range []struct {
		name      string
		mode      string
		timeoutMs int64
		wantTimed bool
	}{
		{
			name: "completed command with stalled TCP reader",
			mode: "burst",
		},
		{
			name:      "timed out command with stalled TCP reader",
			mode:      "burst-then-sleep",
			timeoutMs: 80,
			wantTimed: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configureSSEDeadlinesForTest(t, 100*time.Millisecond, 25*time.Millisecond)

			handlerDone := make(chan time.Duration, 1)
			srv, ln, runner := startCommandTestServer(t, 4096, func(d time.Duration) {
				handlerDone <- d
			})

			var runReq model.RunCommandRequest
			if goruntime.GOOS == "windows" {
				runReq = model.RunCommandRequest{
					Argv:      []string{executable, "-test.run=^TestSSEStalledStreamHelperProcess$"},
					Envs:      map[string]string{"EXECD_SSE_STALLED_HELPER_MODE": tc.mode},
					TimeoutMs: tc.timeoutMs,
				}
			} else {
				script := `awk 'BEGIN { s = sprintf("%16384s", ""); gsub(/ /, "x", s); for (i = 0; i < 64; i++) print s }'`
				if tc.mode == "burst-then-sleep" {
					script += `; sleep 10`
				}
				runReq = model.RunCommandRequest{
					Argv:      []string{"/bin/sh", "-c", script},
					TimeoutMs: tc.timeoutMs,
				}
			}
			reqPayload, err := json.Marshal(runReq)
			require.NoError(t, err)

			addr := srv.Listener.Addr().String()
			rawReq := fmt.Sprintf(
				"POST /command HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
				addr, len(reqPayload), reqPayload,
			)

			runOneStalledRequest := func() (string, time.Duration, time.Duration) {
				clientConn, dialErr := net.Dial("tcp", addr)
				require.NoError(t, dialErr)
				t.Cleanup(func() { _ = clientConn.Close() })
				if tcpConn, ok := clientConn.(*net.TCPConn); ok {
					_ = tcpConn.SetReadBuffer(4096)
				}

				_, writeErr := clientConn.Write([]byte(rawReq))
				require.NoError(t, writeErr)

				cmdID := readUntilInitEvent(t, clientConn)
				require.NotEmpty(t, cmdID)

				// Client stops reading completely while keeping clientConn open.
				stalledAt := time.Now()
				var elapsed time.Duration
				select {
				case elapsed = <-handlerDone:
				case <-time.After(2 * time.Second):
					t.Fatal("HTTP handler hung on stalled TCP client")
				}
				sinceStall := time.Since(stalledAt)
				require.Eventually(t, func() bool {
					return ln.activeConn.Load() == 0
				}, 300*time.Millisecond, 5*time.Millisecond, "server TCP connection must close promptly without blocking in finishRequest")
				_ = clientConn.Close()
				return cmdID, elapsed, sinceStall
			}

			// Warm up one request so Go's process-wide singleton goroutines
			// (e.g. os/signal loop) are already initialized before baseline.
			_, _, _ = runOneStalledRequest()
			goruntime.GC()
			time.Sleep(20 * time.Millisecond)
			baseGoroutines := goruntime.NumGoroutine()

			for iter := 0; iter < 3; iter++ {
				commandID, handlerElapsed, sinceStall := runOneStalledRequest()
				t.Logf("%s [iter=%d]: handler returned in %v (since stall=%v)", tc.name, iter, handlerElapsed, sinceStall)
				require.Less(t, sinceStall, 500*time.Millisecond,
					"stalled SSE write deadline (100ms) must unblock tailers, ping, and handler within <500ms")

				status, statusErr := runner.GetCommandStatus(commandID)
				require.NoError(t, statusErr)
				require.False(t, status.Running, "command status must be marked finished once handler unblocks")
				if tc.wantTimed {
					require.Contains(t, status.Error, "command timed out")
				} else {
					require.NotNil(t, status.ExitCode)
					require.Equal(t, 0, *status.ExitCode)
				}
			}

			deadline := time.Now().Add(500 * time.Millisecond)
			for goruntime.NumGoroutine() > baseGoroutines && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			require.LessOrEqual(t, goruntime.NumGoroutine(), baseGoroutines,
				"no SSE ping, tailer, or HTTP server goroutines may leak across stalled requests (base=%d, current=%d)",
				baseGoroutines, goruntime.NumGoroutine())

			stackBuf := make([]byte, 256*1024)
			stackBytes := goruntime.Stack(stackBuf, true)
			stacks := string(stackBuf[:stackBytes])
			require.NotContains(t, stacks, "writeSingleEvent")
			require.NotContains(t, stacks, "(*basicController).ping")
			require.NotContains(t, stacks, "tailStdPipe")
			require.NotContains(t, stacks, "(*CodeInterpretingController).RunCommand")
		})
	}
}

func TestSSEStalledKeepalivePingExitsPromptly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	configureSSEDeadlinesForTest(t, 100*time.Millisecond, 25*time.Millisecond)

	pingExited := make(chan time.Duration, 1)
	engine := gin.New()
	engine.POST("/stream", func(gctx *gin.Context) {
		c := NewCodeInterpretingController(gctx)
		ctx, cancel := context.WithCancel(gctx.Request.Context())
		defer cancel()

		hooks, stopSSE := c.setServerEventsHandler(ctx)
		hooks.OnCommandAllocated("ping-stall")
		hooks.OnExecuteInit("ping-stall")

		// Fill the TCP send/recv buffers until SSE write deadline trips, then
		// verify stopSSE() returns immediately even BEFORE ctx is cancelled.
		chunk := strings.Repeat("p", 32*1024) + "\n"
		for i := 0; i < 128 && !c.sseBroken(); i++ {
			hooks.OnExecuteStdout(chunk)
		}
		waitStart := time.Now()
		stopSSE()
		pingExited <- time.Since(waitStart)
	})

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ln := &smallBufListener{Listener: rawLn, writeBuf: 4096}
	srv := httptest.NewUnstartedServer(engine)
	srv.Listener = ln
	srv.Start()
	defer srv.Close()

	addr := srv.Listener.Addr().String()
	clientConn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer clientConn.Close()
	if tcpConn, ok := clientConn.(*net.TCPConn); ok {
		_ = tcpConn.SetReadBuffer(4096)
	}

	rawReq := fmt.Sprintf("POST /stream HTTP/1.1\r\nHost: %s\r\nContent-Length: 0\r\n\r\n", addr)
	_, err = clientConn.Write([]byte(rawReq))
	require.NoError(t, err)
	_ = readUntilInitEvent(t, clientConn)

	select {
	case stopWait := <-pingExited:
		require.Less(t, stopWait, 50*time.Millisecond, "ping goroutine must exit immediately once sseWriteBroken is set")
	case <-time.After(2 * time.Second):
		t.Fatal("ping goroutine did not exit after stalled SSE write")
	}
}

func TestSSESilentLongRunningStreamStaysHealthyWithPings(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)

	// Idle duration in helper is 320ms = 4 x sseWriteTimeout (80ms), with pings every 25ms.
	configureSSEDeadlinesForTest(t, 80*time.Millisecond, 25*time.Millisecond)
	srv, _, _ := startCommandTestServer(t, 0, nil)

	reqPayload, err := json.Marshal(model.RunCommandRequest{
		Argv: []string{executable, "-test.run=^TestSSEStalledStreamHelperProcess$"},
		Envs: map[string]string{"EXECD_SSE_STALLED_HELPER_MODE": "silent-then-output"},
	})
	require.NoError(t, err)

	resp, err := srv.Client().Post(srv.URL+"/command", "application/json", bytes.NewReader(reqPayload))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	rawBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var (
		sawInit     bool
		pingCount   int
		stdoutTexts []string
		sawComplete bool
		exitCode    *int
	)
	for _, line := range strings.Split(string(rawBody), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		var evt model.ServerStreamEvent
		require.NoError(t, json.Unmarshal([]byte(trimmed), &evt))
		switch evt.Type {
		case model.StreamEventTypeInit:
			sawInit = true
		case model.StreamEventTypePing:
			pingCount++
		case model.StreamEventTypeStdout:
			stdoutTexts = append(stdoutTexts, evt.Text)
		case model.StreamEventTypeComplete:
			sawComplete = true
			exitCode = evt.ExitCode
		}
	}

	require.True(t, sawInit, "expected init event")
	require.GreaterOrEqual(t, pingCount, 5, "expected periodic keepalive pings across >3x sseWriteTimeout silence")
	require.Equal(t, "awake-after-silence\n", strings.Join(stdoutTexts, ""))
	require.True(t, sawComplete, "expected silent command to finish with execution_complete")
	require.NotNil(t, exitCode)
	require.Equal(t, 0, *exitCode)
}

type noDeadlineResponseWriter struct {
	gin.ResponseWriter
}

func TestSSECustomResponseWriterUnsupportedWriteDeadlineIsIgnored(t *testing.T) {
	ctx, recorder := newTestContext(http.MethodPost, "/command", nil)
	ctx.Writer = &noDeadlineResponseWriter{ResponseWriter: ctx.Writer}

	c := NewCodeInterpretingController(ctx)
	pingCtx, cancel := context.WithCancel(context.Background())
	hooks, stopSSE := c.setServerEventsHandler(pingCtx)
	hooks.OnCommandAllocated("custom-writer-cmd")
	hooks.OnExecuteInit("custom-writer-cmd")
	hooks.OnExecuteStdout("hello\n")
	hooks.OnExecuteComplete(5 * time.Millisecond)
	cancel()
	stopSSE()

	require.False(t, c.sseBroken(), "http.ErrNotSupported from custom test ResponseWriter must not mark stream broken")
	events := correlationEvents(t, recorder)
	var sawInit, sawStdout, sawComplete bool
	for _, evt := range events {
		switch evt.Type {
		case model.StreamEventTypeInit:
			sawInit = true
		case model.StreamEventTypeStdout:
			sawStdout = evt.Text == "hello\n"
		case model.StreamEventTypeComplete:
			sawComplete = true
		}
	}
	require.True(t, sawInit)
	require.True(t, sawStdout)
	require.True(t, sawComplete)
}

type failingWriteResponseWriter struct {
	gin.ResponseWriter
	writes int
}

func (w *failingWriteResponseWriter) Write([]byte) (int, error) {
	w.writes++
	return 0, errors.New("synthetic write failure")
}

func TestSSEAnyWriteErrorMarksStreamBrokenAndSkipsFurtherWrites(t *testing.T) {
	ctx, _ := newTestContext(http.MethodPost, "/command", nil)
	fw := &failingWriteResponseWriter{ResponseWriter: ctx.Writer}
	ctx.Writer = fw

	c := NewCodeInterpretingController(ctx)
	pingCtx, cancel := context.WithCancel(context.Background())
	hooks, stopSSE := c.setServerEventsHandler(pingCtx)
	hooks.OnExecuteInit("write-err-cmd")
	hooks.OnExecuteStdout("dropped\n")
	hooks.OnExecuteComplete(time.Millisecond)
	cancel()
	stopSSE()

	require.True(t, c.sseBroken(), "any write error must mark the SSE stream broken")
	require.Equal(t, 1, fw.writes, "subsequent events must short-circuit once the stream is broken")
}

func TestSSEBrokenChannelConcurrentMarkNeverDoubleCloses(t *testing.T) {
	for i := 0; i < 1000; i++ {
		c := newBasicController(nil)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(6)
		for m := 0; m < 3; m++ {
			go func() {
				defer wg.Done()
				<-start
				c.markSSEWriteBroken()
			}()
		}
		for w := 0; w < 3; w++ {
			go func() {
				defer wg.Done()
				<-start
				_ = c.sseBroken()
			}()
		}
		close(start)
		wg.Wait()
		require.True(t, c.sseBroken())
	}
}

func BenchmarkSSEStalledClientTeardown(b *testing.B) {
	gin.SetMode(gin.TestMode)
	configureSSEDeadlinesForTest(b, 100*time.Millisecond, 25*time.Millisecond)

	handlerDone := make(chan time.Duration, 1)
	engine := gin.New()
	engine.POST("/command", func(gctx *gin.Context) {
		start := time.Now()
		defer func() { handlerDone <- time.Since(start) }()

		c := NewCodeInterpretingController(gctx)
		ctx, cancel := context.WithCancel(gctx.Request.Context())
		defer cancel()
		hooks, stopSSE := c.setServerEventsHandler(ctx)
		defer stopSSE()

		hooks.OnCommandAllocated("bench-stalled")
		hooks.OnExecuteInit("bench-stalled")
		chunk := strings.Repeat("x", 32*1024) + "\n"
		for i := 0; i < 128; i++ {
			hooks.OnExecuteStdout(chunk)
		}
		hooks.OnExecuteComplete(time.Millisecond)
	})

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(b, err)
	ln := &smallBufListener{Listener: rawLn, writeBuf: 4096}
	srv := httptest.NewUnstartedServer(engine)
	srv.Listener = ln
	srv.Start()
	defer srv.Close()

	addr := srv.Listener.Addr().String()
	rawReq := fmt.Sprintf("POST /command HTTP/1.1\r\nHost: %s\r\nContent-Length: 0\r\n\r\n", addr)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		conn, dialErr := net.Dial("tcp", addr)
		require.NoError(b, dialErr)
		if tcpConn, ok := conn.(*net.TCPConn); ok {
			_ = tcpConn.SetReadBuffer(4096)
		}
		_, writeErr := conn.Write([]byte(rawReq))
		require.NoError(b, writeErr)
		_ = readUntilInitEvent(b, conn)

		<-handlerDone
		_ = conn.Close()
	}
}
