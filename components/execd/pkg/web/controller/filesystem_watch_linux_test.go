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

//go:build linux

package controller

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
	"github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/watch"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func setWatchLimits(t *testing.T, streams, dirs int) {
	t.Helper()
	// Cleanups run last first, so the limits are rebuilt after the flags are
	// restored.
	t.Cleanup(InitFileWatches)
	for setting, value := range map[*int]int{
		&flag.WatchMaxStreams:          streams,
		&flag.WatchMaxDirectories:      dirs,
		&flag.WatchMaxTotalDirectories: dirs,
		&flag.WatchQueueSize:           64,
	} {
		saved := *setting
		*setting = value
		t.Cleanup(func() { *setting = saved })
	}
	InitFileWatches()
}

func newWatchServer(t *testing.T) *httptest.Server {
	t.Helper()
	router := gin.New()
	router.GET("/files/watch", func(ctx *gin.Context) {
		NewFilesystemController(ctx).WatchFiles(binding.CurrentSnapshot())
	})
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return server
}

// openWatch starts a stream and returns its events other than pings, without
// their timestamps. The channel is closed when the stream ends.
func openWatch(t *testing.T, server *httptest.Server, query url.Values) <-chan model.FilesystemWatchEvent {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/files/watch?"+query.Encode(), nil)
	require.NoError(t, err)
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)

	events := make(chan model.FilesystemWatchEvent, 16)
	go func() {
		defer close(events)
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			if scanner.Text() == "" {
				continue
			}
			var e model.FilesystemWatchEvent
			if json.Unmarshal(scanner.Bytes(), &e) != nil || e.Type == "ping" {
				continue
			}
			e.Timestamp = 0
			select {
			case events <- e:
			case <-ctx.Done():
				return
			}
		}
	}()
	return events
}

func nextWatchEvent(t *testing.T, events <-chan model.FilesystemWatchEvent) model.FilesystemWatchEvent {
	t.Helper()
	select {
	case e, ok := <-events:
		require.True(t, ok, "the stream ended")
		return e
	case <-time.After(2 * time.Second):
		t.Fatal("no event")
		return model.FilesystemWatchEvent{}
	}
}

func requireWatchEnded(t *testing.T, events <-chan model.FilesystemWatchEvent) {
	t.Helper()
	select {
	case e, ok := <-events:
		require.False(t, ok, "unexpected event %+v", e)
	case <-time.After(2 * time.Second):
		t.Fatal("the stream did not end")
	}
}

func TestWatchFilesRejectsBadRequests(t *testing.T) {
	setWatchLimits(t, 4, 16)
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(dir, link))

	for _, tc := range []struct {
		name   string
		query  url.Values
		status int
		code   model.ErrorCode
		// message is part of the error message, if set.
		message string
	}{
		{"no path", url.Values{}, http.StatusBadRequest, model.ErrorCodeMissingQuery, ""},
		{"missing path", url.Values{"path": {filepath.Join(dir, "missing")}}, http.StatusNotFound, model.ErrorCodeFileNotFound, ""},
		{"file", url.Values{"path": {file}}, http.StatusBadRequest, model.ErrorCodeInvalidRequest, ""},
		{"symlink", url.Values{"path": {link}}, http.StatusBadRequest, model.ErrorCodeInvalidRequest, "symbolic link"},
		{"unknown event", url.Values{"path": {dir}, "events": {"create,open"}}, http.StatusBadRequest, model.ErrorCodeInvalidRequest, ""},
		{"bad recursive", url.Values{"path": {dir}, "recursive": {"maybe"}}, http.StatusBadRequest, model.ErrorCodeInvalidRequest, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, rec := newFilesystemController(t, http.MethodGet, "/files/watch?"+tc.query.Encode(), nil)
			ctrl.WatchFiles(binding.CurrentSnapshot())
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			var resp model.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.Equal(t, tc.code, resp.Code)
			require.Contains(t, resp.Message, tc.message)
		})
	}
}

func TestWatchFilesDisabled(t *testing.T) {
	setWatchLimits(t, 0, 16)
	ctrl, rec := newFilesystemController(t, http.MethodGet, "/files/watch?path="+url.QueryEscape(t.TempDir()), nil)
	ctrl.WatchFiles(binding.CurrentSnapshot())
	require.Equal(t, http.StatusNotImplemented, rec.Code)
}

func TestWatchFilesStreamsFilteredChanges(t *testing.T) {
	setWatchLimits(t, 4, 16)
	root := filepath.Join(t.TempDir(), "root")
	require.NoError(t, os.Mkdir(root, 0o755))
	events := openWatch(t, newWatchServer(t), url.Values{"path": {root}, "events": {"create"}})
	require.Equal(t, model.FilesystemWatchEvent{Type: "init", Path: root, Recursive: new(false)}, nextWatchEvent(t, events))

	file := filepath.Join(root, "a")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))
	require.Equal(t, model.FilesystemWatchEvent{Type: "create", Path: file, IsDir: new(false)}, nextWatchEvent(t, events))

	// The write and the removal of the file are filtered out; the removal of
	// the root, which ends the stream, is not.
	require.NoError(t, os.Remove(file))
	require.NoError(t, os.Remove(root))
	require.Equal(t, model.FilesystemWatchEvent{Type: "remove", Path: root, IsDir: new(true)}, nextWatchEvent(t, events))
	requireWatchEnded(t, events)
}

// A stream that ends on its own must be done with the request before the
// handler returns: gin hands the context to the next request on the server.
// Run with -race.
func TestWatchFilesReleasesRequestWhenStreamEnds(t *testing.T) {
	// With one P, the handler usually returns before the goroutines it left
	// behind get to run, which is when they would touch the reused context.
	procs := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(procs) })
	const clients = 8
	setWatchLimits(t, clients, 4*clients)
	server := newWatchServer(t)
	var wg sync.WaitGroup
	for range clients {
		wg.Go(func() {
			for range 10 {
				root := filepath.Join(t.TempDir(), "root")
				if !assert.NoError(t, os.Mkdir(root, 0o755)) {
					return
				}
				resp, err := server.Client().Get(server.URL + "/files/watch?" + url.Values{"path": {root}}.Encode())
				if !assert.NoError(t, err) {
					return
				}
				// The root goes away, so the stream ends on its own.
				assert.NoError(t, os.Remove(root))
				_, err = io.Copy(io.Discard, resp.Body)
				assert.NoError(t, err)
				_ = resp.Body.Close()
			}
		})
	}
	wg.Wait()
}

func TestWatchFilesLimitsStreams(t *testing.T) {
	setWatchLimits(t, 1, 16)
	server := newWatchServer(t)
	query := url.Values{"path": {t.TempDir()}}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/files/watch?"+query.Encode(), nil)
	require.NoError(t, err)
	first, err := server.Client().Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, first.StatusCode)

	second, err := server.Client().Get(server.URL + "/files/watch?" + query.Encode())
	require.NoError(t, err)
	_ = second.Body.Close()
	require.Equal(t, http.StatusTooManyRequests, second.StatusCode)

	// The slot is released once the first client goes away.
	cancel()
	_ = first.Body.Close()
	require.Eventually(t, func() bool {
		return watchStreams.Reserve(1)
	}, 2*time.Second, 10*time.Millisecond)
	watchStreams.Release(1)
}

func TestWatchFilesLimitsDirectories(t *testing.T) {
	setWatchLimits(t, 4, 1)
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o755))
	ctrl, rec := newFilesystemController(t, http.MethodGet, "/files/watch?recursive=true&path="+url.QueryEscape(root), nil)
	ctrl.WatchFiles(binding.CurrentSnapshot())
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestWatchFilesEndsWhenDirectoryLimitIsReached(t *testing.T) {
	setWatchLimits(t, 1, 1)
	root := t.TempDir()
	events := openWatch(t, newWatchServer(t), url.Values{
		"path":      {root},
		"recursive": {"true"},
		"events":    {"write"},
	})
	require.Equal(t, "init", nextWatchEvent(t, events).Type)

	// The root occupies the only slot. The filter excludes the create event
	// but must still let the terminal error through.
	require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o755))
	require.Equal(t, model.FilesystemWatchEvent{Type: "error", Error: watch.ErrLimit.Error()}, nextWatchEvent(t, events))
	requireWatchEnded(t, events)
}

func TestWatchFilesEndsWhenAccessChanges(t *testing.T) {
	setWatchLimits(t, 4, 16)
	initial := binding.RuntimeBinding{SandboxID: "sandbox", Generation: 1}
	previous := binding.Apply(&initial)
	t.Cleanup(func() { binding.Apply(previous) })
	root := t.TempDir()
	events := openWatch(t, newWatchServer(t), url.Values{"path": {root}})
	nextWatchEvent(t, events)

	// A renewal with the same credentials keeps the stream.
	renewed := initial
	renewed.Generation++
	binding.ApplyPreservingRuntime(&renewed)
	file := filepath.Join(root, "a")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	require.Equal(t, "create", nextWatchEvent(t, events).Type)

	binding.Apply(&initial)
	require.Equal(t, model.FilesystemWatchEvent{Type: "error", Error: errAccessChanged.Error()}, nextWatchEvent(t, events))
	requireWatchEnded(t, events)
}

// A request admitted before access changed starts no stream.
func TestWatchFilesRefusesRequestAdmittedBeforeAccessChange(t *testing.T) {
	setWatchLimits(t, 4, 16)
	initial := binding.RuntimeBinding{SandboxID: "sandbox", Generation: 1}
	previous := binding.Apply(&initial)
	t.Cleanup(func() { binding.Apply(previous) })
	admitted := binding.CurrentSnapshot()
	binding.Apply(&binding.RuntimeBinding{SandboxID: "other", Generation: 1})

	ctrl, rec := newFilesystemController(t, http.MethodGet, "/files/watch?path="+url.QueryEscape(t.TempDir()), nil)
	ctrl.WatchFiles(admitted)

	require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
}

// Events already queued when access changes are not delivered.
func TestWatchFilesDropsQueuedEventsWhenAccessChanges(t *testing.T) {
	setWatchLimits(t, 4, 16)
	initial := binding.RuntimeBinding{SandboxID: "sandbox", Generation: 1}
	previous := binding.Apply(&initial)
	t.Cleanup(func() { binding.Apply(previous) })
	root := t.TempDir()
	ctrl, rec := newFilesystemController(t, http.MethodGet, "/files/watch?"+url.Values{"path": {root}}.Encode(), nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctrl.WatchFiles(binding.CurrentSnapshot())
	}()
	body := func() string {
		ctrl.chunkWriter.Lock()
		defer ctrl.chunkWriter.Unlock()
		return rec.Body.String()
	}
	require.Eventually(t, func() bool { return strings.Contains(body(), `"init"`) }, 2*time.Second, 10*time.Millisecond)

	// Hold the writer so the changes below wait in the watcher's queue.
	ctrl.chunkWriter.Lock()
	for i := range 5 {
		require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprint(i)), nil, 0o644))
	}
	time.Sleep(200 * time.Millisecond)
	binding.Apply(&binding.RuntimeBinding{SandboxID: "other", Generation: 2})
	time.Sleep(200 * time.Millisecond)
	ctrl.chunkWriter.Unlock()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the stream did not end")
	}
	// At most the event already waiting for the writer gets out.
	require.LessOrEqual(t, strings.Count(body(), `"create"`), 1, body())
	require.Contains(t, body(), errAccessChanged.Error())
}

// A client that stops reading does not keep its stream, and the stream's
// slot, once access changes.
// openStalledWatch serves handle on a server with a small send buffer and
// requests it from a client that never reads, so the server's writes soon
// block.
func openStalledWatch(t *testing.T, handle gin.HandlerFunc, query url.Values) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(nil)
	server.Listener = smallSendBufferListener{listener}
	router := gin.New()
	router.GET("/files/watch", handle)
	server.Config.Handler = router
	server.Start()
	t.Cleanup(server.Close)

	dialer := net.Dialer{Control: func(_, _ string, raw syscall.RawConn) error {
		return raw.Control(func(fd uintptr) {
			_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096)
		})
	}}
	conn, err := dialer.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = fmt.Fprintf(conn, "GET /files/watch?%s HTTP/1.1\r\nHost: x\r\n\r\n", query.Encode())
	require.NoError(t, err)
}

func watchStreamFree() bool {
	if !watchStreams.Reserve(1) {
		return false
	}
	watchStreams.Release(1)
	return true
}

func TestWatchFilesEndsForStalledClientWhenAccessChanges(t *testing.T) {
	setWatchLimits(t, 1, 16)
	previous := binding.Apply(&binding.RuntimeBinding{SandboxID: "sandbox", Generation: 1})
	t.Cleanup(func() { binding.Apply(previous) })
	root := t.TempDir()
	openStalledWatch(t, func(ctx *gin.Context) {
		NewFilesystemController(ctx).WatchFiles(binding.CurrentSnapshot())
	}, url.Values{"path": {root}})

	// Never read, and change files until the server's writes block.
	require.Eventually(t, func() bool { return !watchStreamFree() }, 2*time.Second, 10*time.Millisecond)
	stop := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.WriteFile(filepath.Join(root, fmt.Sprintf("file-with-a-long-name-%d", i%2000)), nil, 0o644)
		}
	}()
	time.Sleep(time.Second)
	close(stop)
	<-writerDone

	binding.Apply(&binding.RuntimeBinding{SandboxID: "other", Generation: 2})
	require.Eventually(t, watchStreamFree, 3*time.Second, 20*time.Millisecond, "the stalled stream kept its slot")
}

// A worker's stream is relayed by a reverse proxy that keeps writing to the
// client; the stream must still end when access changes.
func TestWatchFilesInWorkerEndsForStalledClientWhenAccessChanges(t *testing.T) {
	setWatchLimits(t, 1, 16)
	previous := binding.Apply(&binding.RuntimeBinding{SandboxID: "sandbox", Generation: 1})
	t.Cleanup(func() { binding.Apply(previous) })
	openStalledWatch(t, func(ctx *gin.Context) {
		NewFilesystemController(ctx).WatchFilesInWorker(binding.CurrentSnapshot(), func(context.Context, WatchLimits) error {
			chunk := make([]byte, 4096)
			for {
				if _, err := ctx.Writer.Write(chunk); err != nil {
					return err
				}
				ctx.Writer.Flush()
			}
		})
	}, url.Values{"path": {"/x"}})

	require.Eventually(t, func() bool { return !watchStreamFree() }, 2*time.Second, 10*time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	binding.Apply(&binding.RuntimeBinding{SandboxID: "other", Generation: 2})
	require.Eventually(t, watchStreamFree, 3*time.Second, 20*time.Millisecond, "the stalled stream kept its slot")
}

type smallSendBufferListener struct{ net.Listener }

func (l smallSendBufferListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetWriteBuffer(4096)
	}
	return conn, err
}

func TestWatchFilesEndsOnShutdown(t *testing.T) {
	setWatchLimits(t, 4, 16)
	savedShutdown, savedStop := watchShutdown, stopWatches
	watchShutdown, stopWatches = context.WithCancel(context.Background())
	t.Cleanup(func() { watchShutdown, stopWatches = savedShutdown, savedStop })
	events := openWatch(t, newWatchServer(t), url.Values{"path": {t.TempDir()}})
	nextWatchEvent(t, events)

	StopFileWatches()
	require.Equal(t, model.FilesystemWatchEvent{Type: "error", Error: errShuttingDown.Error()}, nextWatchEvent(t, events))
	requireWatchEnded(t, events)
}

func TestWatchFilesInWorkerReservesTheWorkersLimits(t *testing.T) {
	setWatchLimits(t, 4, 8)
	flag.WatchMaxTotalDirectories = 9
	InitFileWatches()

	for _, tc := range []struct {
		query     string
		perStream int
		reserved  int
	}{
		{query: "", perStream: 8, reserved: 1},
		{query: "&recursive=true", perStream: 8, reserved: 8},
		// Never more than all streams may watch together.
		{query: "&recursive=true", perStream: 20, reserved: 9},
	} {
		flag.WatchMaxDirectories = tc.perStream
		ctrl, rec := newFilesystemController(t, http.MethodGet, "/files/watch?path=/x"+tc.query, nil)
		served := false
		ctrl.WatchFilesInWorker(binding.CurrentSnapshot(), func(_ context.Context, limits WatchLimits) error {
			served = true
			require.Equal(t, WatchLimits{MaxDirectories: tc.reserved, QueueSize: 64}, limits)
			require.True(t, watchDirs.Reserve(9-tc.reserved))
			require.False(t, watchDirs.Reserve(1))
			watchDirs.Release(9 - tc.reserved)
			return nil
		})
		require.True(t, served, rec.Body.String())
	}
	// Everything is released once the stream ends.
	require.True(t, watchStreams.Reserve(4))
	require.True(t, watchDirs.Reserve(9))
}

func TestWatchFilesInWorkerRefusesBeforeStarting(t *testing.T) {
	initial := binding.RuntimeBinding{SandboxID: "sandbox", Generation: 1}
	previous := binding.Apply(&initial)
	t.Cleanup(func() { binding.Apply(previous) })
	admitted := binding.CurrentSnapshot()

	for _, tc := range []struct {
		name     string
		query    string
		prepare  func()
		wantCode int
	}{
		{name: "disabled", query: "path=/x", prepare: func() { flag.WatchMaxStreams = 0 }, wantCode: http.StatusNotImplemented},
		{name: "missing path", query: "recursive=true", wantCode: http.StatusBadRequest},
		{name: "invalid recursive", query: "path=/x&recursive=maybe", wantCode: http.StatusBadRequest},
		{name: "invalid events", query: "path=/x&events=bogus", wantCode: http.StatusBadRequest},
		{name: "no stream slot", query: "path=/x", prepare: func() { watchStreams.Reserve(4) }, wantCode: http.StatusTooManyRequests},
		{name: "no directories", query: "path=/x&recursive=true", prepare: func() { watchDirs.Reserve(1) }, wantCode: http.StatusServiceUnavailable},
		{name: "access changed", query: "path=/x", prepare: func() {
			binding.Apply(&binding.RuntimeBinding{SandboxID: "other", Generation: 1})
		}, wantCode: http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setWatchLimits(t, 4, 8)
			binding.Apply(&initial)
			if tc.prepare != nil {
				tc.prepare()
			}
			ctrl, rec := newFilesystemController(t, http.MethodGet, "/files/watch?"+tc.query, nil)
			ctrl.WatchFilesInWorker(admitted, func(context.Context, WatchLimits) error {
				t.Fatal("the worker was started")
				return nil
			})
			require.Equal(t, tc.wantCode, rec.Code, rec.Body.String())
		})
	}
}

func TestWatchFilesInWorkerEndsTheStream(t *testing.T) {
	setWatchLimits(t, 4, 8)
	initial := binding.RuntimeBinding{SandboxID: "sandbox", Generation: 1}
	previous := binding.Apply(&initial)
	t.Cleanup(func() { binding.Apply(previous) })
	savedShutdown, savedStop := watchShutdown, stopWatches
	t.Cleanup(func() { watchShutdown, stopWatches = savedShutdown, savedStop })

	for _, tc := range []struct {
		name  string
		end   func()
		cause error
	}{
		{name: "access changed", end: func() {
			binding.Apply(&binding.RuntimeBinding{SandboxID: "other", Generation: 1})
		}, cause: errAccessChanged},
		{name: "shutdown", end: StopFileWatches, cause: errShuttingDown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding.Apply(&initial)
			watchShutdown, stopWatches = context.WithCancel(context.Background())
			ctrl, _ := newFilesystemController(t, http.MethodGet, "/files/watch?path=/x", nil)
			ctrl.WatchFilesInWorker(binding.CurrentSnapshot(), func(ctx context.Context, _ WatchLimits) error {
				tc.end()
				select {
				case <-ctx.Done():
					require.ErrorIs(t, context.Cause(ctx), tc.cause)
				case <-time.After(2 * time.Second):
					t.Fatal("the stream was not canceled")
				}
				return nil
			})
		})
	}
}

func TestWatchFilesInWorkerReportsABrokenStream(t *testing.T) {
	setWatchLimits(t, 4, 8)
	broken := errors.New("the worker's stream broke off")

	ctrl, rec := newFilesystemController(t, http.MethodGet, "/files/watch?path=/x", nil)
	ctrl.WatchFilesInWorker(binding.CurrentSnapshot(), func(context.Context, WatchLimits) error {
		return broken
	})
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), broken.Error())

	// A stream that was ended on purpose is not reported.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ctrl, rec = newFilesystemController(t, http.MethodGet, "/files/watch?path=/x", nil)
	ctrl.ctx.Request = ctrl.ctx.Request.WithContext(ctx)
	ctrl.WatchFilesInWorker(binding.CurrentSnapshot(), func(context.Context, WatchLimits) error {
		return broken
	})
	require.NotContains(t, rec.Body.String(), `"type":"error"`)
}
