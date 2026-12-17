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

//go:build linux

package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
	"github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/web/controller"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func setIdentityWatchLimits(t *testing.T, streams, dirs int) {
	t.Helper()
	t.Cleanup(controller.InitFileWatches)
	for setting, value := range map[*int]int{
		&flag.WatchMaxStreams:          streams,
		&flag.WatchMaxDirectories:      dirs,
		&flag.WatchMaxTotalDirectories: 4 * dirs,
		&flag.WatchQueueSize:           64,
	} {
		saved := *setting
		*setting = value
		t.Cleanup(func() { *setting = saved })
	}
	controller.InitFileWatches()
}

// panicLog fails the test when gin recovers a panic, as the production
// router would log it.
type panicLog struct{ t *testing.T }

func (l panicLog) Write(p []byte) (int, error) {
	l.t.Errorf("handler panicked: %s", p)
	return len(p), nil
}

func newIdentityWatchServer(t *testing.T) *httptest.Server {
	t.Helper()
	router := identityTestRouter()
	router.Use(gin.RecoveryWithWriter(panicLog{t}))
	router.GET(identityWatchPath, func(c *gin.Context) {
		// As the access-token middleware does.
		c.Set(admittedRevisionKey, binding.CurrentSnapshot())
		serveIdentityWatch(c)
	})
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return server
}

func identityWatchURL(server *httptest.Server, uid int, query url.Values) string {
	return fmt.Sprintf("%s/v1/filesystem/%d/41000/files/watch?%s", server.URL, uid, query.Encode())
}

// openIdentityWatch starts a stream and returns the types of its events other
// than pings. The channel is closed when the stream ends.
func openIdentityWatch(t *testing.T, server *httptest.Server, uid int, query url.Values) <-chan string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, identityWatchURL(server, uid, query), nil)
	require.NoError(t, err)
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)

	events := make(chan string, 16)
	go func() {
		defer close(events)
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			var e model.FilesystemWatchEvent
			if json.Unmarshal(scanner.Bytes(), &e) != nil || e.Type == "ping" {
				continue
			}
			select {
			case events <- e.Type:
			case <-ctx.Done():
				return
			}
		}
	}()
	return events
}

func nextIdentityWatchEvent(t *testing.T, events <-chan string) string {
	t.Helper()
	select {
	case e, ok := <-events:
		require.True(t, ok, "the stream ended")
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
		return ""
	}
}

func requireIdentityWatchEnded(t *testing.T, events <-chan string) {
	t.Helper()
	select {
	case e, ok := <-events:
		require.False(t, ok, "unexpected event %s", e)
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not end")
	}
}

func identityWatchStatus(t *testing.T, server *httptest.Server, uid int, query url.Values) int {
	t.Helper()
	resp, err := server.Client().Get(identityWatchURL(server, uid, query))
	require.NoError(t, err)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestFilesystemIdentityWatch(t *testing.T) {
	_, a, b := identityFixture(t)
	setIdentityWatchLimits(t, 4, 16)
	server := newIdentityWatchServer(t)

	// The worker runs as the caller, so a directory it cannot read is refused
	// before the stream starts.
	require.NoError(t, os.Chmod(b, 0o700))
	require.NotEqual(t, http.StatusOK, identityWatchStatus(t, server, 41001, url.Values{"path": {b}}))

	events := openIdentityWatch(t, server, 41001, url.Values{"path": {a}})
	require.Equal(t, "init", nextIdentityWatchEvent(t, events))
	require.NoError(t, os.WriteFile(filepath.Join(a, "new.txt"), nil, 0o640))
	require.Equal(t, "create", nextIdentityWatchEvent(t, events))

	// Once the caller can no longer read the root, the stream ends with an
	// error, after the change itself is reported.
	require.NoError(t, os.Chmod(a, 0o000))
	for nextIdentityWatchEvent(t, events) != "error" {
	}
	requireIdentityWatchEnded(t, events)
}

func TestFilesystemIdentityWatchPassesLimitsToWorker(t *testing.T) {
	_, a, _ := identityFixture(t)
	require.NoError(t, os.Mkdir(filepath.Join(a, "sub"), 0o750))
	require.NoError(t, os.Chown(filepath.Join(a, "sub"), 41001, 41000))
	setIdentityWatchLimits(t, 4, 1)
	server := newIdentityWatchServer(t)

	// A recursive watch gets the per-stream limit, too small for a and sub.
	require.Equal(t, http.StatusServiceUnavailable,
		identityWatchStatus(t, server, 41001, url.Values{"path": {a}, "recursive": {"true"}}))
	// A watch of the root alone needs only the one directory.
	events := openIdentityWatch(t, server, 41001, url.Values{"path": {a}})
	require.Equal(t, "init", nextIdentityWatchEvent(t, events))
}

func TestFilesystemIdentityWatchCountsAgainstStreamLimit(t *testing.T) {
	_, a, _ := identityFixture(t)
	setIdentityWatchLimits(t, 1, 16)
	server := newIdentityWatchServer(t)

	events := openIdentityWatch(t, server, 41001, url.Values{"path": {a}})
	require.Equal(t, "init", nextIdentityWatchEvent(t, events))
	require.Equal(t, http.StatusTooManyRequests, identityWatchStatus(t, server, 41001, url.Values{"path": {a}}))
}

func TestFilesystemIdentityWatchEndsWhenAccessChanges(t *testing.T) {
	_, a, _ := identityFixture(t)
	setIdentityWatchLimits(t, 4, 16)
	previous := binding.Apply(&binding.RuntimeBinding{SandboxID: "sandbox", Generation: 1})
	t.Cleanup(func() { binding.Apply(previous) })
	server := newIdentityWatchServer(t)

	events := openIdentityWatch(t, server, 41001, url.Values{"path": {a}})
	require.Equal(t, "init", nextIdentityWatchEvent(t, events))
	binding.Apply(&binding.RuntimeBinding{SandboxID: "other", Generation: 1})
	requireIdentityWatchEnded(t, events)
}

// killFilesystemWorkers kills the filesystem workers this test process
// started.
func killFilesystemWorkers(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	require.NoError(t, err)
	killed := 0
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err != nil || !bytes.Contains(cmdline, []byte(FilesystemWorkerArg)) {
			continue
		}
		require.NoError(t, syscall.Kill(pid, syscall.SIGKILL))
		killed++
	}
	require.Positive(t, killed, "no filesystem worker found")
}

func TestFilesystemIdentityWatchReportsWorkerFailure(t *testing.T) {
	_, a, _ := identityFixture(t)
	setIdentityWatchLimits(t, 4, 16)
	server := newIdentityWatchServer(t)

	events := openIdentityWatch(t, server, 41001, url.Values{"path": {a}})
	require.Equal(t, "init", nextIdentityWatchEvent(t, events))
	killFilesystemWorkers(t)
	require.Equal(t, "error", nextIdentityWatchEvent(t, events))
	requireIdentityWatchEnded(t, events)
}
