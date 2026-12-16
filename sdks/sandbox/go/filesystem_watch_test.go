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
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// serveWatchEvents answers a watch the way execd does: one JSON object per
// event, each followed by a blank line.
func serveWatchEvents(t *testing.T, gotQuery *url.Values, events ...string) *ExecdClient {
	t.Helper()
	_, client := newExecdServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/files/watch" {
			t.Errorf("request %s %s, want GET /files/watch", r.Method, r.URL.Path)
		}
		if gotQuery != nil {
			*gotQuery = r.URL.Query()
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, event := range events {
			_, _ = w.Write([]byte(event + "\n\n"))
		}
	})
	return client
}

func collectWatch(t *testing.T, client *ExecdClient, opts WatchOptions) ([]FilesystemEvent, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var got []FilesystemEvent
	err := client.WatchFiles(ctx, "/workspace", opts, func(event FilesystemEvent) error {
		got = append(got, event)
		return nil
	})
	return got, err
}

func TestWatchFiles_DeliversEvents(t *testing.T) {
	client := serveWatchEvents(t, nil,
		`{"type":"init","path":"/workspace","recursive":true,"timestamp":1}`,
		`{"type":"create","path":"/workspace/a","is_dir":true,"timestamp":2}`,
		`{"type":"ping","text":"pong","timestamp":3}`,
		`{"type":"write","path":"/workspace/a/b.txt","is_dir":false,"timestamp":4}`,
		`{"type":"rename","path":"/workspace/a/b.txt","new_path":"/workspace/c.txt","is_dir":false,"timestamp":5}`,
		`{"type":"rename","path":"/workspace/c.txt","is_dir":false,"timestamp":6}`,
		`{"type":"chmod","path":"/workspace/a","is_dir":true,"timestamp":7}`,
		`{"type":"overflow","timestamp":8}`,
		`{"type":"remove","path":"/workspace/a","is_dir":true,"timestamp":9}`,
		`{"type":"future","path":"/workspace/x","timestamp":10}`,
		`{"type":"remove","path":"/workspace","is_dir":true,"timestamp":11}`,
	)

	got, err := collectWatch(t, client, WatchOptions{})
	require.NoError(t, err)
	require.Equal(t, []FilesystemEvent{
		{Type: FilesystemEventInit, Path: "/workspace", Recursive: true, Timestamp: 1},
		{Type: FilesystemEventCreate, Path: "/workspace/a", IsDir: true, Timestamp: 2},
		{Type: FilesystemEventWrite, Path: "/workspace/a/b.txt", Timestamp: 4},
		{Type: FilesystemEventRename, Path: "/workspace/a/b.txt", NewPath: "/workspace/c.txt", Timestamp: 5},
		{Type: FilesystemEventRename, Path: "/workspace/c.txt", Timestamp: 6},
		{Type: FilesystemEventChmod, Path: "/workspace/a", IsDir: true, Timestamp: 7},
		{Type: FilesystemEventOverflow, Timestamp: 8},
		{Type: FilesystemEventRemove, Path: "/workspace/a", IsDir: true, Timestamp: 9},
		{Type: "future", Path: "/workspace/x", Timestamp: 10},
		{Type: FilesystemEventRemove, Path: "/workspace", IsDir: true, Timestamp: 11},
	}, got)
}

func TestWatchFiles_SendsOptions(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts WatchOptions
		want url.Values
	}{
		{name: "defaults", want: url.Values{"path": {"/workspace"}}},
		{
			name: "recursive with events",
			opts: WatchOptions{Recursive: true, Events: []FilesystemEventType{FilesystemEventCreate, FilesystemEventRename}},
			want: url.Values{"path": {"/workspace"}, "recursive": {"true"}, "events": {"create,rename"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var query url.Values
			client := serveWatchEvents(t, &query, `{"type":"init","path":"/workspace","timestamp":1}`)
			_, err := collectWatch(t, client, tc.opts)
			require.ErrorIs(t, err, ErrWatchInterrupted)
			require.Equal(t, tc.want, query)
		})
	}
}

func TestWatchFiles_ReturnsTheErrorThatEndedTheStream(t *testing.T) {
	client := serveWatchEvents(t, nil,
		`{"type":"init","path":"/workspace","timestamp":1}`,
		`{"type":"error","error":"watch: watched directory is no longer available","timestamp":2}`,
	)

	got, err := collectWatch(t, client, WatchOptions{})
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "watched directory is no longer available"), err.Error())
	require.Equal(t, []FilesystemEvent{
		{Type: FilesystemEventInit, Path: "/workspace", Timestamp: 1},
		{Type: FilesystemEventError, Error: "watch: watched directory is no longer available", Timestamp: 2},
	}, got)
}

func TestWatchFiles_StopsWhenTheHandlerFails(t *testing.T) {
	client := serveWatchEvents(t, nil,
		`{"type":"init","path":"/workspace","timestamp":1}`,
		`{"type":"create","path":"/workspace/a","timestamp":2}`,
	)
	stop := errors.New("stop")
	calls := 0
	err := client.WatchFiles(context.Background(), "/workspace", WatchOptions{}, func(FilesystemEvent) error {
		calls++
		return stop
	})
	require.ErrorIs(t, err, stop)
	require.Equal(t, 1, calls)
}

func TestWatchFiles_ReturnsTheRefusal(t *testing.T) {
	_, client := newExecdServer(t, func(w http.ResponseWriter, _ *http.Request) {
		jsonResponse(w, http.StatusNotFound, ErrorResponse{Code: "FILE_NOT_FOUND", Message: "no such directory"})
	})
	_, err := collectWatch(t, client, WatchOptions{})
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, http.StatusNotFound, apiErr.StatusCode)
}

func TestWatchFiles_EndsWithTheContext(t *testing.T) {
	released := make(chan struct{})
	_, client := newExecdServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"type":"init","path":"/workspace","timestamp":1}` + "\n\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(released)
	})

	ctx, cancel := context.WithCancel(context.Background())
	err := client.WatchFiles(ctx, "/workspace", WatchOptions{}, func(event FilesystemEvent) error {
		if event.Type == FilesystemEventInit {
			// Cancel while the next read is waiting on the connection.
			time.AfterFunc(50*time.Millisecond, cancel)
		}
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, !errors.Is(err, ErrWatchInterrupted), err.Error())
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection was not released")
	}
}

func TestWatchFiles_ReturnsNilWhenTheWatchedDirectoryGoes(t *testing.T) {
	for _, end := range []string{
		`{"type":"remove","path":"/workspace","is_dir":true,"timestamp":2}`,
		`{"type":"rename","path":"/workspace","is_dir":true,"timestamp":2}`,
	} {
		client := serveWatchEvents(t, nil, `{"type":"init","path":"/workspace","timestamp":1}`, end)
		_, err := collectWatch(t, client, WatchOptions{})
		require.NoError(t, err)
	}
}

// Only execd ends a watch on its own with nothing to say: a stream that
// stops otherwise was cut off, and the directory may still be changing.
func TestWatchFiles_ReportsAStreamThatWasCutOff(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []string
	}{
		{name: "before init"},
		{name: "after init", events: []string{`{"type":"init","path":"/workspace","timestamp":1}`}},
		{name: "after a child was removed", events: []string{
			`{"type":"init","path":"/workspace","timestamp":1}`,
			`{"type":"remove","path":"/workspace/a","timestamp":2}`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := serveWatchEvents(t, nil, tc.events...)
			_, err := collectWatch(t, client, WatchOptions{})
			require.ErrorIs(t, err, ErrWatchInterrupted)
		})
	}
}

func TestWatchFiles_ReportsABrokenStreamAsInterrupted(t *testing.T) {
	_, client := newExecdServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"type":"init","path":"/workspace","timestamp":1}` + "\n\n"))
		w.(http.Flusher).Flush()
		// Drop the connection mid-body, before the chunked response ends.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	})

	got, err := collectWatch(t, client, WatchOptions{})
	require.ErrorIs(t, err, ErrWatchInterrupted)
	require.True(t, strings.Contains(err.Error(), "sse read"), err.Error())
	require.Len(t, got, 1)
}

func TestWatchFiles_ReportsATruncatedEventAsInterrupted(t *testing.T) {
	client := serveWatchEvents(t, nil,
		`{"type":"init","path":"/workspace","timestamp":1}`,
		`{"type":"create","path":"/work`,
	)
	_, err := collectWatch(t, client, WatchOptions{})
	require.ErrorIs(t, err, ErrWatchInterrupted)
}

func TestWatchFiles_RemembersThatTheWatchedDirectoryWent(t *testing.T) {
	client := serveWatchEvents(t, nil,
		`{"type":"init","path":"/workspace","timestamp":1}`,
		`{"type":"remove","path":"/workspace","is_dir":true,"timestamp":2}`,
		`{"type":"remove","path":"/workspace/a","timestamp":3}`,
	)
	_, err := collectWatch(t, client, WatchOptions{})
	require.NoError(t, err)
}

func TestWatchFiles_DoesNotTakeARemovalWithoutAPathForTheWatchedDirectory(t *testing.T) {
	client := serveWatchEvents(t, nil,
		`{"type":"init","timestamp":1}`,
		`{"type":"remove","timestamp":2}`,
	)
	_, err := collectWatch(t, client, WatchOptions{})
	require.ErrorIs(t, err, ErrWatchInterrupted)
}

func TestWatchFiles_EndsNormallyWhenTheStreamBreaksAfterTheWatchedDirectoryWent(t *testing.T) {
	const initEvent = `{"type":"init","path":"/workspace","timestamp":1}`
	const rootRemoved = `{"type":"remove","path":"/workspace","is_dir":true,"timestamp":2}`
	t.Run("connection dropped", func(t *testing.T) {
		_, client := newExecdServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(initEvent + "\n\n" + rootRemoved + "\n\n"))
			w.(http.Flusher).Flush()
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
		})

		got, err := collectWatch(t, client, WatchOptions{})
		require.NoError(t, err)
		require.Len(t, got, 2)
	})
	t.Run("event cut short", func(t *testing.T) {
		client := serveWatchEvents(t, nil, initEvent, rootRemoved, `{"type":"create","path":"/work`)

		got, err := collectWatch(t, client, WatchOptions{})
		require.NoError(t, err)
		require.Len(t, got, 2)
	})
}
