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
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSandboxRunCommandRequiresTerminalEvent(t *testing.T) {
	for _, tt := range []struct {
		name       string
		background bool
		events     string
		wantID     string
		wantStdout string
		wantErr    error
	}{
		{name: "empty stream", wantErr: ErrIncompleteCommand},
		{
			name:       "incomplete stream",
			events:     `data: {"type":"stdout","text":"partial"}` + "\n\n",
			wantStdout: "partial",
			wantErr:    ErrIncompleteCommand,
		},
		{
			name:   "execution error without exit code",
			events: `data: {"type":"error","error":{"ename":"CommandExecError","evalue":"permission denied"}}` + "\n\n",
		},
		{
			name:       "background EOF after init",
			background: true,
			events:     `data: {"type":"init","text":"exec-bg"}` + "\n\n",
			wantID:     "exec-bg",
			wantErr:    ErrIncompleteCommand,
		},
		{
			name:       "background startup error",
			background: true,
			events:     `data: {"type":"error","error":{"ename":"RuntimeError","evalue":"failed to start"}}` + "\n\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, client := newExecdServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, tt.events)
			})
			sandbox := &Sandbox{execd: client}
			req := RunCommandRequest{Command: "echo example", Background: tt.background}
			result, err := sandbox.RunCommandWithOpts(context.Background(), req, nil)
			require.ErrorIs(t, err, tt.wantErr)
			require.NotNil(t, result)
			require.Equal(t, tt.wantID, result.ID)
			require.Equal(t, tt.wantStdout, result.Text())
			if tt.wantErr == nil {
				require.NotNil(t, result.Error)
			}
		})
	}
}

func TestSandboxRunInSessionSSEFaultMatrix(t *testing.T) {
	intPtr := func(v int) *int { return &v }

	for _, tt := range []struct {
		name           string
		frames         []string
		abortMidChunk  bool
		wantID         string
		wantStdout     string
		wantStreamed   []string
		wantExitCode   *int
		wantComplete   bool
		wantExecError  bool
		wantIncomplete bool
		wantTransErr   bool
	}{
		{
			name:           "empty_200_eof",
			frames:         nil,
			wantIncomplete: true,
		},
		{
			name:           "eof_after_init",
			frames:         []string{`data: {"type":"init","text":"sess-init","timestamp":1}` + "\n\n"},
			wantID:         "sess-init",
			wantIncomplete: true,
		},
		{
			name: "eof_after_partial_stdout",
			frames: []string{
				`data: {"type":"init","text":"sess-part","timestamp":1}` + "\n\n",
				`data: {"type":"stdout","text":"part-1","timestamp":2}` + "\n\n",
				`data: {"type":"stdout","text":"part-2","timestamp":3}` + "\n\n",
			},
			wantID:         "sess-part",
			wantStdout:     "part-1\npart-2",
			wantStreamed:   []string{"part-1", "part-2"},
			wantIncomplete: true,
		},
		{
			name: "complete_after_stdout",
			frames: []string{
				`data: {"type":"init","text":"sess-ok","timestamp":1}` + "\n\n",
				`data: {"type":"stdout","text":"done","timestamp":2}` + "\n\n",
				`data: {"type":"execution_complete","timestamp":3,"execution_time":4}` + "\n\n",
			},
			wantID:       "sess-ok",
			wantStdout:   "done",
			wantStreamed: []string{"done"},
			wantExitCode: intPtr(0),
			wantComplete: true,
		},
		{
			name: "execution_error_terminal",
			frames: []string{
				`data: {"type":"init","text":"sess-err","timestamp":1}` + "\n\n",
				`data: {"type":"error","error":{"ename":"CommandExecError","evalue":"9","exit_code":9},"timestamp":2}` + "\n\n",
			},
			wantID:        "sess-err",
			wantExitCode:  intPtr(9),
			wantExecError: true,
		},
		{
			name: "transport_read_error_mid_stream",
			frames: []string{
				`data: {"type":"init","text":"sess-drop","timestamp":1}` + "\n\n",
				`data: {"type":"stdout","text":"partial","timestamp":2}` + "\n\n",
			},
			abortMidChunk: true,
			wantID:        "sess-drop",
			wantStdout:    "partial",
			wantStreamed:  []string{"partial"},
			wantTransErr:  true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requests int32
			var streamed []string

			_, client := newExecdServer(t, func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&requests, 1)
				require.Equal(t, http.MethodPost, r.Method)
				require.Equal(t, "/session/sess-matrix/run", r.URL.Path)

				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				flusher, ok := w.(http.Flusher)
				require.True(t, ok, "ResponseWriter must support http.Flusher")
				for _, frame := range tt.frames {
					_, _ = fmt.Fprint(w, frame)
					flusher.Flush()
				}
				if tt.abortMidChunk {
					hj, ok := w.(http.Hijacker)
					require.True(t, ok, "ResponseWriter must support http.Hijacker")
					conn, _, err := hj.Hijack()
					require.NoError(t, err)
					_ = conn.Close()
				}
			})

			sandbox := &Sandbox{execd: client}
			handlers := &ExecutionHandlers{
				OnStdout: func(msg OutputMessage) error {
					streamed = append(streamed, msg.Text)
					return nil
				},
			}

			result, err := sandbox.RunInSession(
				context.Background(),
				"sess-matrix",
				RunInSessionRequest{Command: "export X=1"},
				handlers,
			)

			switch {
			case tt.wantIncomplete:
				require.ErrorIs(t, err, ErrIncompleteCommand)
			case tt.wantTransErr:
				require.Error(t, err)
				require.True(t, !errors.Is(err, ErrIncompleteCommand), "transport read error must not be masked as ErrIncompleteCommand")
			default:
				require.NoError(t, err)
			}

			require.NotNil(t, result)
			require.Equal(t, tt.wantID, result.ID)
			require.Equal(t, tt.wantStdout, result.Text())
			require.Equal(t, tt.wantStreamed, streamed)
			require.Equal(t, tt.wantComplete, result.Complete != nil)
			require.Equal(t, tt.wantExecError, result.Error != nil)
			if tt.wantExitCode == nil {
				require.True(t, result.ExitCode == nil, fmt.Sprintf("ExitCode = %v, want nil", result.ExitCode))
			} else {
				require.NotNil(t, result.ExitCode)
				require.Equal(t, *tt.wantExitCode, *result.ExitCode)
			}
			// Session commands mutate shell state and must never be auto-replayed.
			require.Equal(t, int32(1), atomic.LoadInt32(&requests))
		})
	}
}

func TestCreateSandbox_ForwardsLifecycle(t *testing.T) {
	timeout := 300
	var received *SandboxLifecycle
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes":
			var request CreateSandboxRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
			received = request.Lifecycle
			jsonResponse(w, http.StatusCreated, SandboxInfo{
				ID:        "sbx-lifecycle",
				Status:    SandboxStatus{State: StateRunning},
				CreatedAt: time.Now().UTC(),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sbx-lifecycle":
			jsonResponse(w, http.StatusOK, SandboxInfo{
				ID:        "sbx-lifecycle",
				Status:    SandboxStatus{State: StateRunning},
				CreatedAt: time.Now().UTC(),
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/endpoints/"):
			jsonResponse(w, http.StatusOK, Endpoint{Endpoint: srv.URL})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	_, err := CreateSandbox(context.Background(), ConnectionConfig{
		Domain:         srv.URL,
		DisableMetrics: true,
	}, SandboxCreateOptions{
		Image:           "python:3.12",
		SkipHealthCheck: true,
		Lifecycle: &SandboxLifecycle{
			PreStart: &LifecycleHook{
				Command:        []string{"/opt/hooks/restore.sh"},
				TimeoutSeconds: &timeout,
			},
			Periodic: []PeriodicLifecycleHook{{
				Name:     "checkpoint",
				Schedule: "@hourly",
				Command:  []string{"/opt/hooks/checkpoint.sh"},
			}},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, received)
	require.NotNil(t, received.PreStart)
	require.Equal(t, []string{"/opt/hooks/restore.sh"}, received.PreStart.Command)
	require.NotNil(t, received.PreStart.TimeoutSeconds)
	require.Equal(t, 300, *received.PreStart.TimeoutSeconds)
	require.Len(t, received.Periodic, 1)
	require.Equal(t, "checkpoint", received.Periodic[0].Name)
}

func TestCreateSandboxEntrypointOnWire(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts SandboxCreateOptions
		want string
	}{
		{"image default", SandboxCreateOptions{Image: "python:3.12"}, `["tail","-f","/dev/null"]`},
		{"snapshot omitted", SandboxCreateOptions{SnapshotID: "snap"}, ""},
		{"snapshot empty", SandboxCreateOptions{SnapshotID: "snap", Entrypoint: []string{}}, "[]"},
		{"snapshot command", SandboxCreateOptions{SnapshotID: "snap", Entrypoint: []string{"python", "app.py"}}, `["python","app.py"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var payload map[string]json.RawMessage
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes" {
					require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
					jsonResponse(w, http.StatusCreated, SandboxInfo{ID: "sbx", Status: SandboxStatus{State: StateRunning}})
					return
				}
				if r.URL.Path == "/v1/sandboxes/sbx" {
					jsonResponse(w, http.StatusOK, SandboxInfo{ID: "sbx", Status: SandboxStatus{State: StateRunning}})
					return
				}
				jsonResponse(w, http.StatusOK, Endpoint{Endpoint: r.Host})
			}))
			defer srv.Close()
			tc.opts.SkipHealthCheck = true
			_, err := CreateSandbox(context.Background(), ConnectionConfig{Domain: srv.URL, DisableMetrics: true}, tc.opts)
			require.NoError(t, err)
			require.NotNil(t, payload)
			require.Equal(t, tc.want, string(payload["entrypoint"]))
		})
	}
}

func TestCreateSandboxSnapshotResourcesOnWire(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts SandboxCreateOptions
		want string
	}{
		{"snapshot default", SandboxCreateOptions{SnapshotID: "snap"}, `{"cpu":"1","memory":"2Gi"}`},
		{"snapshot inherit", SandboxCreateOptions{SnapshotID: "snap", InheritSnapshotResources: true}, ""},
		{
			"snapshot partial override",
			SandboxCreateOptions{
				SnapshotID:               "snap",
				InheritSnapshotResources: true,
				ResourceLimits:           ResourceLimits{"memory": "4Gi"},
			},
			`{"memory":"4Gi"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var payload map[string]json.RawMessage
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes" {
					require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
					jsonResponse(w, http.StatusCreated, SandboxInfo{ID: "sbx", Status: SandboxStatus{State: StateRunning}})
					return
				}
				if r.URL.Path == "/v1/sandboxes/sbx" {
					jsonResponse(w, http.StatusOK, SandboxInfo{ID: "sbx", Status: SandboxStatus{State: StateRunning}})
					return
				}
				jsonResponse(w, http.StatusOK, Endpoint{Endpoint: r.Host})
			}))
			defer srv.Close()
			tc.opts.SkipHealthCheck = true
			_, err := CreateSandbox(context.Background(), ConnectionConfig{Domain: srv.URL, DisableMetrics: true}, tc.opts)
			require.NoError(t, err)
			require.NotNil(t, payload)
			require.Equal(t, `"snap"`, string(payload["snapshotId"]))
			require.Equal(t, tc.want, string(payload["resourceLimits"]))
		})
	}
}

func TestCreateSandboxPoolRef(t *testing.T) {
	t.Run("valid pool configurations and legacy 202 response", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			opts           SandboxCreateOptions
			wantImage      bool
			wantSnapshot   bool
			wantEntrypoint string
			wantLimits     string
			includeRespCmd bool
		}{
			{
				name:           "pool-only",
				opts:           SandboxCreateOptions{Extensions: map[string]string{"poolRef": "python-pool"}},
				wantEntrypoint: "",
				wantLimits:     "",
			},
			{
				name:           "blank-snapshot",
				opts:           SandboxCreateOptions{SnapshotID: " ", Extensions: map[string]string{"poolRef": "python-pool"}},
				wantEntrypoint: "",
				wantLimits:     "",
			},
			{
				name: "explicit-fields",
				opts: SandboxCreateOptions{
					Extensions:     map[string]string{"poolRef": "*"},
					Entrypoint:     []string{"sleep", "30"},
					ResourceLimits: ResourceLimits{"cpu": "2"},
				},
				wantEntrypoint: `["sleep","30"]`,
				wantLimits:     `{"cpu":"2"}`,
				includeRespCmd: true,
			},
			{
				name: "image-with-pool",
				opts: SandboxCreateOptions{
					Image:      "python:3.11",
					Extensions: map[string]string{"poolRef": "python-pool"},
				},
				wantImage:      true,
				wantEntrypoint: `["tail","-f","/dev/null"]`,
				wantLimits:     `{"cpu":"1","memory":"2Gi"}`,
				includeRespCmd: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var createPayload map[string]json.RawMessage
				var calls []string
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls = append(calls, r.Method+" "+r.URL.Path)
					switch {
					case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes":
						require.NoError(t, json.NewDecoder(r.Body).Decode(&createPayload))
						resp := map[string]any{
							"id":        "allocated-id",
							"status":    map[string]any{"state": "Running"},
							"createdAt": "2026-01-01T00:00:00Z",
						}
						if tc.includeRespCmd {
							resp["entrypoint"] = []string{"sleep", "30"}
						}
						jsonResponse(w, http.StatusAccepted, resp)
					case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/allocated-id":
						jsonResponse(w, http.StatusOK, SandboxInfo{ID: "allocated-id", Status: SandboxStatus{State: StateRunning}})
					case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/endpoints/"):
						jsonResponse(w, http.StatusOK, Endpoint{Endpoint: r.Host})
					case r.Method == http.MethodDelete && r.URL.Path == "/v1/sandboxes/allocated-id":
						w.WriteHeader(http.StatusNoContent)
					default:
						t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
					}
				}))
				defer srv.Close()

				opts := tc.opts
				opts.SkipHealthCheck = true
				sb, err := CreateSandbox(context.Background(), ConnectionConfig{Domain: srv.URL, DisableMetrics: true}, opts)
				require.NoError(t, err)
				require.Equal(t, "allocated-id", sb.ID())
				require.NoError(t, sb.Kill(context.Background()))

				_, hasImage := createPayload["image"]
				_, hasSnapshot := createPayload["snapshotId"]
				require.Equal(t, tc.wantImage, hasImage)
				require.Equal(t, tc.wantSnapshot, hasSnapshot)
				require.Equal(t, tc.wantEntrypoint, string(createPayload["entrypoint"]))
				require.Equal(t, tc.wantLimits, string(createPayload["resourceLimits"]))
				require.True(t, strings.Contains(strings.Join(calls, ","), "DELETE /v1/sandboxes/allocated-id"), "expected DELETE /v1/sandboxes/allocated-id in %v", calls)
			})
		}
	})

	t.Run("invalid startup sources fail before HTTP", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Fatalf("unexpected HTTP request for invalid options: %s %s", r.Method, r.URL.Path)
		}))
		defer srv.Close()

		for _, tc := range []struct {
			name string
			opts SandboxCreateOptions
		}{
			{"empty", SandboxCreateOptions{}},
			{"blank-pool", SandboxCreateOptions{Extensions: map[string]string{"poolRef": " "}}},
			{"snapshot-with-pool", SandboxCreateOptions{SnapshotID: "snap", Extensions: map[string]string{"poolRef": "python-pool"}}},
			{"image-and-snapshot", SandboxCreateOptions{Image: "python:3.11", SnapshotID: "snap"}},
			{"inherit-resources-with-pool", SandboxCreateOptions{InheritSnapshotResources: true, Extensions: map[string]string{"poolRef": "python-pool"}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := CreateSandbox(context.Background(), ConnectionConfig{Domain: srv.URL, DisableMetrics: true}, tc.opts)
				require.Error(t, err)
				var invalidErr *InvalidArgumentError
				require.ErrorAs(t, err, &invalidErr)
			})
		}
	})

	t.Run("missing sandbox id in create response fails", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes" {
				jsonResponse(w, http.StatusAccepted, map[string]any{
					"status":    map[string]any{"state": "Running"},
					"createdAt": "2026-01-01T00:00:00Z",
				})
				return
			}
			t.Fatalf("unexpected request after missing ID: %s %s", r.Method, r.URL.Path)
		}))
		defer srv.Close()

		_, err := CreateSandbox(context.Background(), ConnectionConfig{Domain: srv.URL, DisableMetrics: true}, SandboxCreateOptions{
			Extensions:      map[string]string{"poolRef": "python-pool"},
			SkipHealthCheck: true,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing sandbox ID")
	})
}

func TestSandbox_Kill(t *testing.T) {
	var (
		gotMethod string
		gotPath   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	sb := &Sandbox{
		id:        "sbx-kill-test",
		lifecycle: NewLifecycleClient(srv.URL, "test-key"),
	}

	require.NoError(t, sb.Kill(context.Background()))
	if gotMethod != http.MethodDelete {
		assert.Fail(t, fmt.Sprintf("method = %q, want DELETE", gotMethod))
	}
	if gotPath != "/sandboxes/sbx-kill-test" {
		assert.Fail(t, fmt.Sprintf("path = %q, want /sandboxes/sbx-kill-test", gotPath))
	}
}

func TestSandbox_GetInfo(t *testing.T) {
	want := SandboxInfo{
		ID:     "sbx-info",
		Status: SandboxStatus{State: StateRunning},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jsonResponse(w, http.StatusOK, want)
	}))
	defer srv.Close()

	sb := &Sandbox{
		id:        "sbx-info",
		lifecycle: NewLifecycleClient(srv.URL, "test-key"),
	}

	got, err := sb.GetInfo(context.Background())
	require.NoErrorf(t, err, "GetInfo")
	if got.ID != want.ID {
		assert.Fail(t, fmt.Sprintf("ID = %q, want %q", got.ID, want.ID))
	}
	if got.Status.State != StateRunning {
		assert.Fail(t, fmt.Sprintf("State = %q, want %q", got.Status.State, StateRunning))
	}
}

func TestSandbox_Ping_ExecdNil(t *testing.T) {
	sb := &Sandbox{id: "sbx-no-execd"}
	err := sb.Ping(context.Background())
	require.Error(t, err)
	if !strings.Contains(err.Error(), "execd client not initialized") {
		assert.Fail(t, fmt.Sprintf("error = %q, want contains 'execd client not initialized'", err.Error()))
	}
}

func TestSandbox_Ping_OK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	sb := &Sandbox{
		id:    "sbx-ping-ok",
		execd: NewExecdClient(srv.URL, "tok"),
	}

	require.NoError(t, sb.Ping(context.Background()))
}

func TestSandbox_IsHealthy_ExecdNil(t *testing.T) {
	sb := &Sandbox{id: "sbx-no-execd"}
	if sb.IsHealthy(context.Background()) {
		assert.Fail(t, "IsHealthy should return false when execd is nil")
	}
}

func TestSandbox_IsHealthy_True(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	sb := &Sandbox{
		id:    "sbx-healthy",
		execd: NewExecdClient(srv.URL, "tok"),
	}

	if !sb.IsHealthy(context.Background()) {
		assert.Fail(t, "IsHealthy should return true when execd /ping succeeds")
	}
}

func TestSandbox_Renew(t *testing.T) {
	expiresAt := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	want := RenewExpirationResponse{
		ExpiresAt: expiresAt,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			assert.Fail(t, fmt.Sprintf("expected POST, got %s", r.Method))
		}
		if !strings.HasSuffix(r.URL.Path, "/renew-expiration") {
			assert.Fail(t, fmt.Sprintf("expected /renew-expiration suffix in path %s", r.URL.Path))
		}
		jsonResponse(w, http.StatusOK, want)
	}))
	defer srv.Close()

	sb := &Sandbox{
		id:        "sbx-renew",
		lifecycle: NewLifecycleClient(srv.URL, "test-key"),
	}

	got, err := sb.Renew(context.Background(), time.Hour)
	require.NoErrorf(t, err, "Renew")
	if got.ExpiresAt.Truncate(time.Second).Equal(expiresAt) {
		return
	}
	assert.Fail(t, fmt.Sprintf("ExpiresAt = %v, want ~%v", got.ExpiresAt, expiresAt))
}

func TestSandbox_Pause(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			assert.Fail(t, fmt.Sprintf("expected POST, got %s", r.Method))
		}
		if r.URL.Path != "/sandboxes/sbx-pause/pause" {
			assert.Fail(t, fmt.Sprintf("path = %q, want /sandboxes/sbx-pause/pause", r.URL.Path))
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	sb := &Sandbox{
		id:        "sbx-pause",
		lifecycle: NewLifecycleClient(srv.URL, "test-key"),
	}

	require.NoError(t, sb.Pause(context.Background()))
}

func TestSandbox_CreateSnapshot(t *testing.T) {
	want := SnapshotInfo{
		ID:        "snap-1",
		SandboxID: "sbx-snap",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			assert.Fail(t, fmt.Sprintf("expected POST, got %s", r.Method))
		}
		if r.URL.Path != "/sandboxes/sbx-snap/snapshots" {
			assert.Fail(t, fmt.Sprintf("path = %q, want /sandboxes/sbx-snap/snapshots", r.URL.Path))
		}
		jsonResponse(w, http.StatusCreated, want)
	}))
	defer srv.Close()

	sb := &Sandbox{
		id:        "sbx-snap",
		lifecycle: NewLifecycleClient(srv.URL, "test-key"),
	}

	got, err := sb.CreateSnapshot(context.Background(), CreateSnapshotRequest{})
	require.NoErrorf(t, err, "CreateSnapshot")
	if got.ID != "snap-1" {
		assert.Fail(t, fmt.Sprintf("ID = %q, want snap-1", got.ID))
	}
}

func TestSandbox_GetEndpoint(t *testing.T) {
	want := Endpoint{
		Endpoint: "https://sbx-test.example.com:8080",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/sandboxes/sbx-endpoint/endpoints/8080") {
			assert.Fail(t, fmt.Sprintf("expected path containing /sandboxes/sbx-endpoint/endpoints/8080, got %s", r.URL.Path))
		}
		jsonResponse(w, http.StatusOK, want)
	}))
	defer srv.Close()

	sb := &Sandbox{
		id:        "sbx-endpoint",
		lifecycle: NewLifecycleClient(srv.URL, "test-key"),
		config:    &ConnectionConfig{},
	}

	got, err := sb.GetEndpoint(context.Background(), 8080)
	require.NoErrorf(t, err, "GetEndpoint")
	if got.Endpoint != want.Endpoint {
		assert.Fail(t, fmt.Sprintf("Endpoint = %q, want %q", got.Endpoint, want.Endpoint))
	}
}

func TestSandboxEntryPointsRejectMultipleReadyOptions(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	config := ConnectionConfig{
		Domain: "unused.invalid",
		HTTPClient: &http.Client{Transport: readinessRoundTripper(func(r *http.Request) (*http.Response, error) {
			return nil, r.Context().Err()
		})},
	}
	sb := &Sandbox{id: "example", config: &config}
	for _, tt := range []struct {
		name string
		call func(...ReadyOptions) (*Sandbox, error)
	}{
		{"resume", func(opts ...ReadyOptions) (*Sandbox, error) {
			return ResumeSandbox(ctx, config, sb.id, opts...)
		}},
		{"resume with timeout", func(opts ...ReadyOptions) (*Sandbox, error) {
			return ResumeSandboxWithTimeout(ctx, config, sb.id, 60, opts...)
		}},
		{"instance resume", func(opts ...ReadyOptions) (*Sandbox, error) {
			return sb.Resume(ctx, opts...)
		}},
		{"instance resume with timeout", func(opts ...ReadyOptions) (*Sandbox, error) {
			return sb.ResumeWithTimeout(ctx, 60, opts...)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result, err := tt.call(ReadyOptions{}, ReadyOptions{})
			var invalid *InvalidArgumentError
			if result != nil || !errors.As(err, &invalid) || invalid.Field != "opts" {
				t.Fatalf("got sandbox %v and error %v; want no sandbox and InvalidArgumentError for opts", result, err)
			}
		})
	}
}

func TestSandboxEntryPointsRejectNegativeReadyTimeoutBeforeAnyRequest(t *testing.T) {
	var requests atomic.Int32
	config := ConnectionConfig{
		Domain: "unused.invalid",
		HTTPClient: &http.Client{Transport: readinessRoundTripper(func(r *http.Request) (*http.Response, error) {
			requests.Add(1)
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
		})},
	}
	sb := &Sandbox{id: "example", config: &config}
	for _, tt := range []struct {
		name string
		call func(...ReadyOptions) (*Sandbox, error)
	}{
		{"resume", func(opts ...ReadyOptions) (*Sandbox, error) {
			return ResumeSandbox(context.Background(), config, sb.id, opts...)
		}},
		{"resume with timeout", func(opts ...ReadyOptions) (*Sandbox, error) {
			return ResumeSandboxWithTimeout(context.Background(), config, sb.id, 60, opts...)
		}},
		{"instance resume", func(opts ...ReadyOptions) (*Sandbox, error) {
			return sb.Resume(context.Background(), opts...)
		}},
		{"instance resume with timeout", func(opts ...ReadyOptions) (*Sandbox, error) {
			return sb.ResumeWithTimeout(context.Background(), 60, opts...)
		}},
		{"connect", func(opts ...ReadyOptions) (*Sandbox, error) {
			return ConnectSandbox(context.Background(), config, sb.id, opts...)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result, err := tt.call(ReadyOptions{Timeout: -time.Second})
			var invalid *InvalidArgumentError
			if result != nil || !errors.As(err, &invalid) || invalid.Field != "Timeout" {
				t.Fatalf("got sandbox %v and error %v; want no sandbox and InvalidArgumentError for Timeout", result, err)
			}
		})
	}
	// A negative budget expires at once. Rejected any later, a resume would fail
	// only after its request had changed the sandbox state.
	if got := requests.Load(); got != 0 {
		t.Errorf("requests = %d, want 0", got)
	}
	// The counterpart: with a valid timeout the same entry point does reach the
	// transport, so the zero above is the rejection and not an unwired client.
	before := requests.Load()
	_, _ = ResumeSandbox(context.Background(), config, sb.id, ReadyOptions{Timeout: time.Millisecond})
	if got := requests.Load() - before; got == 0 {
		t.Error("a valid timeout sent no request; the entry points do not reach the transport")
	}
}
