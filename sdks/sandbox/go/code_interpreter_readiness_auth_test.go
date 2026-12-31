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
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestCodeInterpreter_WaitRuntimeReady_FailsFastOnAuthError(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var commands atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/command" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				commands.Add(1)
				w.Header().Set("X-Request-Id", "auth-command-123")
				jsonResponse(w, status, ErrorResponse{Code: "PROBE_ERROR", Message: "command rejected"})
			}))
			t.Cleanup(srv.Close)
			ci := newTestCodeInterpreter(t, srv.URL)

			start := time.Now()
			err := ci.waitRuntimeReady(context.Background(), 2*time.Second, 10*time.Millisecond)

			var apiErr *APIError
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, status, apiErr.StatusCode)
			require.Equal(t, "PROBE_ERROR", apiErr.Response.Code)
			require.Equal(t, "auth-command-123", apiErr.RequestID)
			require.Equal(t, int32(1), commands.Load(), "a rejected credential must not be re-probed")
			require.LessOrEqual(t, time.Since(start), time.Second)
		})
	}
}

func TestCodeInterpreter_WaitRuntimeReady_RetriesNonAuthCommandError(t *testing.T) {
	var commands atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/command" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if commands.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"execution_complete\",\"execution_time\":1}\n\n")
	}))
	t.Cleanup(srv.Close)
	ci := newTestCodeInterpreter(t, srv.URL)

	err := ci.waitRuntimeReady(context.Background(), 2*time.Second, time.Millisecond)

	require.NoError(t, err)
	require.Equal(t, int32(2), commands.Load())
}
