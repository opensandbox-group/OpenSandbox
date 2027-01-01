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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCreateEndpointReadiness(t *testing.T) {
	for _, tc := range []struct {
		name     string
		template bool
		skip     bool
		state    SandboxState
	}{
		{name: "pending image", state: StatePending},
		{name: "pending template", state: StatePending, template: true, skip: true},
		{name: "unknown state", skip: true},
		{name: "running image", state: StateRunning},
		{name: "running image without health check", state: StateRunning, skip: true},
		{name: "running template", state: StateRunning, template: true},
		{name: "running template without health check", state: StateRunning, template: true, skip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const endpoint = "GET /v1/sandboxes/sb/endpoints/44772"
			running := SandboxInfo{ID: "sb", Status: SandboxStatus{State: StateRunning}}
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				request := r.Method + " " + r.URL.Path
				switch request {
				case "POST /v1/sandboxes":
					jsonResponse(w, http.StatusAccepted, SandboxInfo{ID: "sb", Status: SandboxStatus{State: tc.state}})
				case "GET /v1/sandboxes/sb":
					jsonResponse(w, http.StatusOK, running)
				case endpoint:
					if attempts.Add(1) == 1 {
						jsonResponse(w, http.StatusNotFound, ErrorResponse{Code: "KUBERNETES::POD_IP_NOT_AVAILABLE", Message: "starting"})
						return
					}
					jsonResponse(w, http.StatusOK, Endpoint{Endpoint: "http://" + r.Host})
				case "GET /ping":
					w.WriteHeader(http.StatusOK)
				case "DELETE /v1/sandboxes/sb":
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s", request)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()

			// Inspect deadlines on the client side, before the HTTP boundary.
			var requests []string
			var runningDeadline, readyDeadline time.Time
			client := &http.Client{Transport: readinessRoundTripper(func(r *http.Request) (*http.Response, error) {
				request := r.Method + " " + r.URL.Path
				requests = append(requests, request)
				deadline, _ := r.Context().Deadline()
				switch request {
				case "GET /v1/sandboxes/sb":
					runningDeadline = deadline
				case endpoint, "GET /ping":
					if readyDeadline.IsZero() {
						readyDeadline = deadline
					}
					require.True(t, deadline.Equal(readyDeadline), "readiness deadline changed", request)
				}
				return srv.Client().Transport.RoundTrip(r)
			})}
			cfg := ConnectionConfig{Domain: srv.URL, HTTPClient: client, DisableMetrics: true}
			var sb *Sandbox
			var err error
			if tc.template {
				sb, err = CreateSandboxFromTemplate(context.Background(), cfg, "tpl", SandboxFromTemplateOptions{
					TimeoutSeconds:      120,
					ReadyTimeout:        time.Second,
					HealthCheckInterval: time.Millisecond,
					SkipHealthCheck:     tc.skip,
				})
			} else {
				sb, err = CreateSandbox(context.Background(), cfg, SandboxCreateOptions{
					Image:               "python:3.12",
					ReadyTimeout:        time.Second,
					HealthCheckInterval: time.Millisecond,
					SkipHealthCheck:     tc.skip,
				})
			}
			want := []string{"POST /v1/sandboxes"}
			if tc.state != StateRunning {
				want = append(want, "GET /v1/sandboxes/sb")
			}
			want = append(want, endpoint, endpoint)
			if !tc.skip {
				want = append(want, "GET /ping")
			}
			require.NoErrorf(t, err, "requests: %v", requests)
			require.Equal(t, want, requests)
			require.True(t, !readyDeadline.IsZero())
			if tc.state == StateRunning {
				require.True(t, runningDeadline.IsZero())
			} else {
				require.True(t, readyDeadline.After(runningDeadline))
			}
			require.NotNil(t, sb.execd)
			if tc.template {
				require.Equal(t, SandboxOriginTemplate, sb.Origin())
			}
		})
	}
}

func TestCreateEndpointFailures(t *testing.T) {
	const starting = "KUBERNETES::POD_IP_NOT_AVAILABLE"
	for _, tc := range []struct {
		name    string
		status  int
		code    string
		timeout bool
		cancel  bool
	}{
		{name: "missing", status: http.StatusNotFound, code: "SANDBOX_NOT_FOUND"},
		{name: "wrong status", status: http.StatusForbidden, code: starting},
		{name: "timeout during retry", status: http.StatusNotFound, code: starting, timeout: true},
		{name: "cancel during retry", status: http.StatusNotFound, code: starting, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			attempts, deletes := 0, 0
			client := &http.Client{Transport: readinessRoundTripper(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch r.Method + " " + r.URL.Path {
				case "POST /v1/sandboxes", "GET /v1/sandboxes/sb":
					jsonResponse(w, http.StatusOK, SandboxInfo{ID: "sb", Status: SandboxStatus{State: StateRunning}})
				case "GET /v1/sandboxes/sb/endpoints/44772":
					attempts++
					if attempts == 2 {
						if tc.cancel {
							cancel()
						}
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					jsonResponse(w, tc.status, ErrorResponse{Code: tc.code, Message: "lookup failed"})
				case "DELETE /v1/sandboxes/sb":
					require.NoError(t, r.Context().Err())
					deletes++
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				return w.Result(), nil
			})}
			cfg := ConnectionConfig{Domain: "sandbox.test", HTTPClient: client, DisableMetrics: true}
			_, err := CreateSandbox(ctx, cfg, SandboxCreateOptions{
				Image:               "python:3.12",
				ReadyTimeout:        100 * time.Millisecond,
				HealthCheckInterval: time.Millisecond,
			})
			require.Equal(t, 1, deletes)
			var timeout *SandboxReadyTimeoutError
			require.Equal(t, tc.timeout, errors.As(err, &timeout))
			if tc.cancel {
				require.ErrorIs(t, err, context.Canceled)
				require.Equal(t, 2, attempts)
				return
			}
			if tc.timeout {
				require.Equal(t, 2, attempts)
				require.Equal(t, "sb", timeout.SandboxID)
				err = timeout.LastErr
			} else {
				require.Equal(t, 1, attempts)
			}
			var apiErr *APIError
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, tc.status, apiErr.StatusCode)
			require.Equal(t, tc.code, apiErr.Response.Code)
		})
	}
}

func TestConnectEndpointReadiness(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprint("resume=", resume), func(t *testing.T) {
			var attempts atomic.Int32
			var url string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					w.WriteHeader(204)
					return
				}
				if r.URL.Path == "/ping" {
					w.WriteHeader(200)
					return
				}
				if attempts.Add(1) < 3 {
					w.WriteHeader(404)
					fmt.Fprint(w, `{"code":"KUBERNETES::POD_IP_NOT_AVAILABLE","message":"starting"}`)
					return
				}
				fmt.Fprintf(w, `{"endpoint":%q,"headers":{"X-Test":"new"}}`, url)
			}))
			defer srv.Close()
			url = srv.URL
			connect := ConnectSandbox
			if resume {
				connect = ResumeSandbox
			}
			sb, err := connect(context.Background(), ConnectionConfig{Domain: srv.URL}, "sb", ReadyOptions{Timeout: time.Second, PollingInterval: time.Millisecond})
			require.NoError(t, err)
			require.Equal(t, int32(3), attempts.Load())
			require.NoError(t, sb.Close())
		})
	}
}

func TestConnectEndpointFailures(t *testing.T) {
	for _, code := range []string{"SANDBOX_NOT_FOUND", "KUBERNETES::POD_IP_NOT_AVAILABLE"} {
		t.Run(code, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(404)
				fmt.Fprintf(w, `{"code":%q,"message":"starting"}`, code)
			}))
			defer srv.Close()
			_, err := ConnectSandbox(context.Background(), ConnectionConfig{Domain: srv.URL}, "sb", ReadyOptions{Timeout: 30 * time.Millisecond, PollingInterval: time.Millisecond})
			var apiErr *APIError
			require.True(t, errors.As(err, &apiErr))
			require.Equal(t, code, apiErr.Response.Code)
			var timeout *SandboxReadyTimeoutError
			require.Equal(t, code != "SANDBOX_NOT_FOUND", errors.As(err, &timeout))
			if code == "SANDBOX_NOT_FOUND" {
				require.Equal(t, int32(1), attempts.Load())
			}
		})
	}
}

func TestConnectEndpointCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	stopped := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(stopped)
		cancel()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)
	_, err := ConnectSandbox(ctx, ConnectionConfig{Domain: srv.URL}, "sb", ReadyOptions{Timeout: time.Second})
	require.True(t, errors.Is(err, context.Canceled))
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("caller cancellation did not stop the endpoint request")
	}
}

type readinessRoundTripper func(*http.Request) (*http.Response, error)

func (f readinessRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestReadinessRejectsLateCustomResults(t *testing.T) {
	for _, phase := range []string{"health", "transport"} {
		t.Run(phase, func(t *testing.T) {
			calls := 0
			finished := false
			block := func(ctx context.Context) {
				calls++
				select {
				case <-ctx.Done():
				case <-time.After(time.Second):
					t.Fatal("readiness context was not cancelled")
				}
				finished = true
			}
			client := &http.Client{Transport: readinessRoundTripper(func(r *http.Request) (*http.Response, error) {
				if phase == "transport" {
					block(r.Context())
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"endpoint":"localhost:44772","headers":{}}`)),
				}, nil
			})}
			_, err := ConnectSandbox(context.Background(), ConnectionConfig{Domain: "localhost:8080", HTTPClient: client}, "sb", ReadyOptions{
				Timeout: 50 * time.Millisecond,
				HealthCheck: func(ctx context.Context, _ *Sandbox) (bool, error) {
					block(ctx)
					return true, nil
				},
			})
			var timeout *SandboxReadyTimeoutError
			require.ErrorAs(t, err, &timeout)
			require.True(t, finished)
			require.Equal(t, 1, calls)
		})
	}
}

func TestConnectEndpointSharesHealthDeadline(t *testing.T) {
	var endpointDeadline time.Time
	client := &http.Client{Transport: readinessRoundTripper(func(r *http.Request) (*http.Response, error) {
		endpointDeadline, _ = r.Context().Deadline()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"endpoint":"localhost:44772","headers":{}}`)),
		}, nil
	})}
	checked := false
	sb, err := ConnectSandbox(context.Background(), ConnectionConfig{Domain: "localhost:8080", HTTPClient: client}, "sb", ReadyOptions{
		Timeout: time.Second,
		HealthCheck: func(ctx context.Context, _ *Sandbox) (bool, error) {
			checked = true
			healthDeadline, ok := ctx.Deadline()
			require.True(t, ok)
			require.True(t, !endpointDeadline.IsZero())
			require.True(t, healthDeadline.Equal(endpointDeadline))
			return true, nil
		},
	})
	require.NoError(t, err)
	require.True(t, checked)
	require.NoError(t, sb.Close())
}
