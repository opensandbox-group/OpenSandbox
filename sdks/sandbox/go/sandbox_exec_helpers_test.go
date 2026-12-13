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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSandboxExecHelpers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "DELETE /command":
			if r.URL.Query().Get("id") != "job" {
				t.Error("command ID was not forwarded")
			}
			w.WriteHeader(http.StatusNoContent)
		case "GET /command/status/job":
			fmt.Fprint(w, `{"id":"job","running":true}`)
		case "GET /command/job/logs":
			if r.URL.Query().Get("cursor") != "4" {
				t.Error("cursor was not forwarded")
			}
			w.Header().Set("EXECD-COMMANDS-TAIL-CURSOR", "7")
			fmt.Fprint(w, "log")
		case "GET /metrics/watch":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {}\n\n")
		case "POST /session":
			var req CreateSessionRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			json.NewEncoder(w).Encode(Session{ID: req.Cwd})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	s := &Sandbox{execd: NewExecdClient(srv.URL, "")}
	ctx := context.Background()
	if err := s.InterruptCommand(ctx, "job"); err != nil {
		t.Fatal(err)
	}
	if status, err := s.GetCommandStatus(ctx, "job"); err != nil || status.ID != "job" || !status.Running {
		t.Fatalf("status = %#v, %v", status, err)
	}
	cursor := int64(4)
	if logs, err := s.GetCommandLogs(ctx, "job", &cursor); err != nil || logs.Output != "log" || logs.Cursor != 7 {
		t.Fatalf("logs = %#v, %v", logs, err)
	}
	var events []string
	if err := s.WatchMetrics(ctx, func(e StreamEvent) error { events = append(events, e.Data); return nil }); err != nil || len(events) != 1 || events[0] != "{}" {
		t.Fatalf("metrics events = %v, %v", events, err)
	}
	if session, err := s.CreateSessionWithOpts(ctx, CreateSessionRequest{Cwd: "/workspace"}); err != nil || session.ID != "/workspace" {
		t.Fatalf("session = %#v, %v", session, err)
	}
	var create func(context.Context) (*Session, error) = s.CreateSession
	if session, err := create(ctx); err != nil || session.ID != "" {
		t.Fatalf("default session = %#v, %v", session, err)
	}
}

func TestSandboxWatchMetricsWithoutExecd(t *testing.T) {
	s := &Sandbox{}
	called := false
	err := s.WatchMetrics(context.Background(), func(StreamEvent) error {
		called = true
		return nil
	})
	if err == nil || called {
		t.Fatalf("WatchMetrics without execd: err = %v, callback called = %v", err, called)
	}
}

func TestSandboxWatchMetricsPropagatesHandlerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {}\n\ndata: {}\n\n")
	}))
	defer srv.Close()
	s := &Sandbox{execd: NewExecdClient(srv.URL, "")}
	want := errors.New("stop watching")
	calls := 0
	err := s.WatchMetrics(context.Background(), func(StreamEvent) error {
		calls++
		return want
	})
	if !errors.Is(err, want) || calls != 1 {
		t.Fatalf("WatchMetrics returned %v after %d callbacks; want %v after one callback", err, calls, want)
	}
}
