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
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestWaitForRunning_TimesOutWithoutContextDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(SandboxInfo{
			ID:     "sbx-timeout",
			Status: SandboxStatus{State: StatePending},
		})
	}))
	defer srv.Close()

	sb := &Sandbox{
		id:        "sbx-timeout",
		lifecycle: NewLifecycleClient(srv.URL, ""),
	}

	err := sb.waitForRunning(context.Background(), 100*time.Millisecond)
	require.Error(t, err)

	var timeoutErr *SandboxRunningTimeoutError
	assert.ErrorAs(t, err, &timeoutErr)
}

func TestWaitForRunning_SucceedsWhenRunning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(SandboxInfo{
			ID:     "sbx-running",
			Status: SandboxStatus{State: StateRunning},
		})
	}))
	defer srv.Close()

	sb := &Sandbox{
		id:        "sbx-running",
		lifecycle: NewLifecycleClient(srv.URL, ""),
	}

	require.NoError(t, sb.waitForRunning(context.Background(), 100*time.Millisecond))
}

func TestCreateSandbox_TerminalStatusBeforeCleanup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status SandboxStatus
		want   string
	}{
		{
			name:   "failed with diagnostics",
			status: SandboxStatus{State: StateFailed, Reason: "ContainerFailed", Message: "container sandbox exited with code 1"},
			want:   "Failed (ContainerFailed): container sandbox exited with code 1",
		},
		{
			name:   "terminated with message only",
			status: SandboxStatus{State: StateTerminated, Message: "startup deadline exceeded"},
			want:   "Terminated: startup deadline exceeded",
		},
		{
			name:   "reason only",
			status: SandboxStatus{State: StateFailed, Reason: "FAILED"},
			want:   "Failed (FAILED)",
		},
		{
			name:   "no optional fields preserves the original format",
			status: SandboxStatus{State: StateFailed},
			want:   "Failed ()",
		},
		{
			name:   "blank message",
			status: SandboxStatus{State: StateTerminated, Reason: "ttl_expiry", Message: "  "},
			want:   "Terminated (ttl_expiry)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deletes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST /v1/sandboxes":
					jsonResponse(w, http.StatusCreated, SandboxInfo{ID: "sbx-1", Status: SandboxStatus{State: StatePending}})
				case "GET /v1/sandboxes/sbx-1":
					jsonResponse(w, http.StatusOK, SandboxInfo{ID: "sbx-1", Status: tc.status})
				case "DELETE /v1/sandboxes/sbx-1":
					deletes.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			config := ConnectionConfig{Domain: srv.URL, Protocol: "http", DisableMetrics: true}
			_, err := CreateSandbox(context.Background(), config, SandboxCreateOptions{Image: "alpine", ReadyTimeout: time.Second})
			require.Error(t, err)
			if want := "opensandbox: sandbox sbx-1 entered terminal state: " + tc.want; err.Error() != want {
				t.Errorf("error = %q, want %q", err, want)
			}
			if got := deletes.Load(); got != 1 {
				t.Errorf("cleanup requests = %d, want 1", got)
			}
		})
	}
}

func TestConnectSandbox_MultipleReadyOptionsReturnsError(t *testing.T) {
	_, err := ConnectSandbox(
		context.Background(),
		ConnectionConfig{},
		"sbx-1",
		ReadyOptions{Timeout: time.Second},
		ReadyOptions{Timeout: 2 * time.Second},
	)
	require.Error(t, err)

	var argErr *InvalidArgumentError
	require.ErrorAs(t, err, &argErr)
	require.Equal(t, "opts", argErr.Field)
}

func TestResumeHelpers_MultipleReadyOptionsReturnError(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	config := ConnectionConfig{Domain: srv.URL}
	sb := &Sandbox{id: "sbx-1", config: &config}
	opts := []ReadyOptions{
		{Timeout: time.Second},
		{Timeout: 2 * time.Second},
	}

	tests := []struct {
		name string
		call func() error
	}{
		{
			name: "ResumeSandbox",
			call: func() error {
				_, err := ResumeSandbox(context.Background(), config, "sbx-1", opts...)
				return err
			},
		},
		{
			name: "ResumeSandboxWithTimeout",
			call: func() error {
				_, err := ResumeSandboxWithTimeout(context.Background(), config, "sbx-1", 30, opts...)
				return err
			},
		},
		{
			name: "Sandbox.Resume",
			call: func() error {
				_, err := sb.Resume(context.Background(), opts...)
				return err
			},
		},
		{
			name: "Sandbox.ResumeWithTimeout",
			call: func() error {
				_, err := sb.ResumeWithTimeout(context.Background(), 30, opts...)
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call()
			require.Error(t, err)

			var argErr *InvalidArgumentError
			require.ErrorAs(t, err, &argErr)
			require.Equal(t, "opts", argErr.Field)
			require.Equal(t, int32(0), calls.Load(), "validation must happen before any request")
		})
	}
}

func TestWaitUntilReady_RespectsContextCancellationDuringBackoff(t *testing.T) {
	sb := &Sandbox{id: "sbx-ready-cancel"}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := sb.WaitUntilReady(ctx, ReadyOptions{
		Timeout:         5 * time.Second,
		PollingInterval: 2 * time.Second,
		HealthCheck: func(context.Context, *Sandbox) (bool, error) {
			return false, nil
		},
	})
	elapsed := time.Since(start)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.LessOrEqual(t, elapsed, 500*time.Millisecond, "WaitUntilReady should stop quickly on ctx cancel")
}

func TestWaitUntilReady_TimeoutDoesNotOvershootByPollingInterval(t *testing.T) {
	sb := &Sandbox{id: "sbx-ready-timeout"}

	start := time.Now()
	err := sb.WaitUntilReady(context.Background(), ReadyOptions{
		Timeout:         20 * time.Millisecond,
		PollingInterval: 2 * time.Second,
		HealthCheck: func(context.Context, *Sandbox) (bool, error) {
			return false, nil
		},
	})
	elapsed := time.Since(start)

	var timeoutErr *SandboxReadyTimeoutError
	require.ErrorAs(t, err, &timeoutErr)
	require.Equal(t, "20ms", timeoutErr.Elapsed)
	require.LessOrEqual(t, elapsed, 500*time.Millisecond, "final sleep must be clamped to the remaining timeout budget")
}
