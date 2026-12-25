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
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// rejectingPingServer answers every /ping with status and counts the probes.
func rejectingPingServer(t *testing.T, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var pings atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pings.Add(1)
		w.Header().Set("X-Request-Id", "auth-probe-123")
		jsonResponse(w, status, ErrorResponse{Code: "PROBE_ERROR", Message: "probe rejected"})
	}))
	t.Cleanup(srv.Close)
	return srv, &pings
}

func TestWaitUntilReady_BuiltinProbeFailsFastOnAuthError(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv, pings := rejectingPingServer(t, status)
			sb := &Sandbox{id: "sbx-auth", execd: NewExecdClient(srv.URL, "tok", WithTimeout(30*time.Second))}

			start := time.Now()
			err := sb.WaitUntilReady(context.Background(), ReadyOptions{
				Timeout:         2 * time.Second,
				PollingInterval: 10 * time.Millisecond,
			})

			var apiErr *APIError
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, status, apiErr.StatusCode)
			require.Equal(t, "PROBE_ERROR", apiErr.Response.Code)
			require.Equal(t, "auth-probe-123", apiErr.RequestID)
			require.Equal(t, int32(1), pings.Load(), "a rejected credential must not be re-probed")
			require.LessOrEqual(t, time.Since(start), time.Second)
		})
	}
}

func TestWaitUntilReady_BuiltinProbeKeepsRetryingOtherStatuses(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var pings atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if pings.Add(1) == 1 {
					w.WriteHeader(status)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			sb := &Sandbox{id: "sbx-starting", execd: NewExecdClient(srv.URL, "tok", WithTimeout(30*time.Second))}

			require.NoError(t, sb.WaitUntilReady(context.Background(), ReadyOptions{
				Timeout:         2 * time.Second,
				PollingInterval: time.Millisecond,
			}))

			require.Equal(t, int32(2), pings.Load())
		})
	}
}

func TestWaitUntilReady_CustomHealthCheckRetriesAuthErrors(t *testing.T) {
	rejected := &APIError{StatusCode: http.StatusUnauthorized, Response: ErrorResponse{Code: "PROBE_ERROR", Message: "probe rejected"}}
	var calls atomic.Int32
	sb := &Sandbox{id: "sbx-custom"}

	err := sb.WaitUntilReady(context.Background(), ReadyOptions{
		Timeout:         100 * time.Millisecond,
		PollingInterval: time.Millisecond,
		HealthCheck: func(context.Context, *Sandbox) (bool, error) {
			calls.Add(1)
			return false, rejected
		},
	})

	var timeout *SandboxReadyTimeoutError
	require.ErrorAs(t, err, &timeout)
	require.ErrorIs(t, timeout.LastErr, rejected)
	require.True(t, calls.Load() > 1, "calls = %d, want a retry until the deadline", calls.Load())
}
