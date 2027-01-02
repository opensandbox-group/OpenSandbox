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

package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
	"github.com/alibaba/opensandbox/execd/pkg/lifecycle"
	"github.com/alibaba/opensandbox/execd/pkg/web/controller"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func TestLifecycleStatusReachableBeforeRuntimeInit(t *testing.T) {
	withRuntimeInit(t, true)
	withTestBinding(t, nil)
	withManager(t, false)

	w := doRequest(t, NewRouter(""), http.MethodGet, lifecycleStatusPath, "")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, `{"startup":{"state":"pending"}}`, w.Body.String())
}

func TestLifecycleStatusRequiresAccessToken(t *testing.T) {
	withRuntimeInit(t, true)
	withTestBinding(t, &binding.RuntimeBinding{
		SandboxID:       "sandbox-1",
		AccessTokenHash: mustHash(t, "token-1"),
		HasAccessToken:  true,
	})
	withManager(t, false)

	w := doRequest(t, NewRouter(""), http.MethodGet, lifecycleStatusPath, "")

	require.Equal(t, http.StatusUnauthorized, w.Code)
}

func withLifecycleConfig(t *testing.T, cfg *lifecycle.Config) *gin.Engine {
	t.Helper()
	manager := controller.InitRuntimeInitManager(&controller.RuntimeInitConfig{TemplateLifecycle: cfg})
	t.Cleanup(manager.StopPeriodic)
	manager.MarkReady()
	return NewRouter("")
}

func runLifecycleEvent(t *testing.T, r *gin.Engine, event string) *httptest.ResponseRecorder {
	t.Helper()
	return doJSONRequest(t, r, http.MethodPost, lifecycleRunPath, "", fmt.Sprintf(`{"event":%q}`, event))
}

func decodeRunResult(t *testing.T, w *httptest.ResponseRecorder) lifecycle.RunResult {
	t.Helper()
	var result lifecycle.RunResult
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result), w.Body.String())
	return result
}

func TestLifecycleRunAndConfigRequireAccessToken(t *testing.T) {
	withTestBinding(t, nil)
	withLifecycleConfig(t, nil)
	r := NewRouter("secret")

	w := doRequest(t, r, http.MethodPost, lifecycleRunPath, "")
	require.Equal(t, http.StatusUnauthorized, w.Code)
	w = doRequest(t, r, http.MethodPost, lifecycleConfigPath, "")
	require.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestLifecycleRunAndConfigGatedBeforeRuntimeInit(t *testing.T) {
	withRuntimeInit(t, true)
	withTestBinding(t, nil)
	withManager(t, false)
	r := NewRouter("")

	w := doJSONRequest(t, r, http.MethodPost, lifecycleRunPath, "", `{"event":"prePause"}`)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	w = doJSONRequest(t, r, http.MethodPost, lifecycleConfigPath, "", `{}`)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestLifecycleRunRejectsEventsItDoesNotServe(t *testing.T) {
	withTestBinding(t, nil)
	r := withLifecycleConfig(t, &lifecycle.Config{
		PreStart:     &lifecycle.Hook{Command: []string{"true"}},
		PreTerminate: &lifecycle.Hook{Command: []string{"true"}},
	})

	for _, event := range []string{"preStart", "preTerminate", "periodic", "", "PrePause"} {
		w := runLifecycleEvent(t, r, event)
		require.Equal(t, http.StatusBadRequest, w.Code, "event %q: %s", event, w.Body.String())
	}
	w := doJSONRequest(t, r, http.MethodPost, lifecycleRunPath, "", `{`)
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestLifecycleRunReportsUnconfiguredHook(t *testing.T) {
	withTestBinding(t, nil)
	r := withLifecycleConfig(t, &lifecycle.Config{
		PrePause: &lifecycle.Hook{Command: []string{"true"}},
	})

	w := runLifecycleEvent(t, r, "postResume")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, `{"executed":false,"reason":"not_configured","durationMs":0}`, w.Body.String())
}

func TestLifecycleRunExecutesConfiguredHook(t *testing.T) {
	withTestBinding(t, nil)
	marker := filepath.Join(t.TempDir(), "flushed")
	r := withLifecycleConfig(t, &lifecycle.Config{
		// The sleep gives the run a duration a whole-milliseconds report can show.
		PrePause: &lifecycle.Hook{Command: []string{"sh", "-c", "sleep 0.02; echo flushed; touch " + marker}},
	})

	w := runLifecycleEvent(t, r, "prePause")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	result := decodeRunResult(t, w)
	require.True(t, result.Executed)
	require.Empty(t, result.Reason)
	require.NotNil(t, result.ExitCode)
	require.Equal(t, 0, *result.ExitCode)
	require.Equal(t, "flushed\n", result.Stdout)
	require.GreaterOrEqual(t, result.DurationMs, int64(20))
	require.FileExists(t, marker)
}

func TestLifecycleRunReportsHookFailureAndTimeout(t *testing.T) {
	withTestBinding(t, nil)
	r := withLifecycleConfig(t, &lifecycle.Config{
		PrePause:   &lifecycle.Hook{Command: []string{"sh", "-c", "echo cannot flush >&2; exit 4"}},
		PostResume: &lifecycle.Hook{Command: []string{"sh", "-c", "sleep 30"}, TimeoutSeconds: 1},
	})

	w := runLifecycleEvent(t, r, "prePause")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	result := decodeRunResult(t, w)
	require.True(t, result.Executed)
	require.Empty(t, result.Reason)
	require.NotNil(t, result.ExitCode)
	require.Equal(t, 4, *result.ExitCode)
	require.Equal(t, "cannot flush\n", result.Stderr)

	w = runLifecycleEvent(t, r, "postResume")
	require.Equal(t, http.StatusGatewayTimeout, w.Code, w.Body.String())
	result = decodeRunResult(t, w)
	require.False(t, result.Executed)
	require.Equal(t, "hook_timeout", result.Reason)
	require.Nil(t, result.ExitCode)
}

// heldBody is a request body that arrives only once release is closed. arrived
// receives a value when the handler first reads the body, which is after the
// middlewares have let the request through.
type heldBody struct {
	arrived chan struct{}
	release chan struct{}
	inner   io.Reader
}

func (b *heldBody) Read(p []byte) (int, error) {
	select {
	case b.arrived <- struct{}{}:
	default:
	}
	<-b.release
	return b.inner.Read(p)
}

// A request is authenticated when it arrives, but its body can arrive after
// the sandbox was rebound. The hook of the new allocation must not run for it.
func TestLifecycleRunRefusesTheAccessOfAPreviousAllocation(t *testing.T) {
	withTestBinding(t, &binding.RuntimeBinding{
		SandboxID:       "sandbox-1",
		AccessTokenHash: mustHash(t, "token-1"),
		HasAccessToken:  true,
	})
	marker := filepath.Join(t.TempDir(), "flushed")
	manager := controller.InitRuntimeInitManager(&controller.RuntimeInitConfig{})
	t.Cleanup(manager.StopPeriodic)
	manager.MarkReady()
	r := NewRouter("")

	body := &heldBody{
		arrived: make(chan struct{}, 1),
		release: make(chan struct{}),
		inner:   strings.NewReader(`{"event":"prePause"}`),
	}
	req := httptest.NewRequest(http.MethodPost, lifecycleRunPath, body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(model.ApiAccessTokenHeader, "token-1")
	w := httptest.NewRecorder()
	served := make(chan struct{})
	go func() {
		r.ServeHTTP(w, req)
		close(served)
	}()
	<-body.arrived

	// The next allocation is installed while the body of the request is on its way.
	_, _, status, err := manager.Apply(&model.RuntimeInitRequest{
		SandboxID:       "sandbox-2",
		Generation:      2,
		AccessTokenHash: binding.HashAccessToken("token-2"),
		Lifecycle:       &lifecycle.Config{PrePause: &lifecycle.Hook{Command: []string{"sh", "-c", "touch " + marker}}},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	close(body.release)

	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatal("the request did not return")
	}
	require.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
	_, err = os.Stat(marker)
	require.True(t, os.IsNotExist(err), "the hook of the next allocation ran for a request of the previous one")
}

func TestLifecycleConfigReplacesHooksAndRestartsPeriodic(t *testing.T) {
	withTestBinding(t, nil)
	t.Setenv(lifecycle.ConfigPathEnv, filepath.Join(t.TempDir(), "lifecycle.toml"))
	t.Setenv(lifecycle.ConfigEnv, "")
	r := withLifecycleConfig(t, &lifecycle.Config{
		PrePause: &lifecycle.Hook{Command: []string{"true"}},
	})
	body := `{
  "version": 1,
  "postResume": {"command": ["sh", "-c", "echo restored"]},
  "periodic": [{"name": "sync", "schedule": "@every 1h", "command": ["true"]}]
}`

	w := doJSONRequest(t, r, http.MethodPost, lifecycleConfigPath, "", body)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	w = runLifecycleEvent(t, r, "prePause")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, `{"executed":false,"reason":"not_configured","durationMs":0}`, w.Body.String())
	result := decodeRunResult(t, runLifecycleEvent(t, r, "postResume"))
	require.True(t, result.Executed)
	require.Equal(t, "restored\n", result.Stdout)

	w = doRequest(t, r, http.MethodGet, lifecycleStatusPath, "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var status lifecycle.Status
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
	require.Equal(t, "sync", status.Periodic[0].Name)

	persisted, err := lifecycle.LoadConfig()
	require.NoError(t, err)
	// What was persisted is the replacement, marked as the one made here.
	require.Equal(t, &lifecycle.Config{
		Version:    1,
		PostResume: &lifecycle.Hook{Command: []string{"sh", "-c", "echo restored"}},
		Periodic:   []lifecycle.PeriodicHook{{Name: "sync", Schedule: "@every 1h", Command: []string{"true"}}},
		Replaced:   true,
	}, persisted)
}

func TestLifecycleConfigRejectionKeepsThePreviousConfig(t *testing.T) {
	withTestBinding(t, nil)
	t.Setenv(lifecycle.ConfigPathEnv, filepath.Join(t.TempDir(), "lifecycle.toml"))
	r := withLifecycleConfig(t, &lifecycle.Config{
		PrePause: &lifecycle.Hook{Command: []string{"sh", "-c", "echo original"}},
	})

	// Invalid first, then valid but impossible to persist.
	w := doJSONRequest(t, r, http.MethodPost, lifecycleConfigPath, "", `{"prePause":{"command":[]}}`)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	notADirectory := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notADirectory, nil, 0o600))
	t.Setenv(lifecycle.ConfigPathEnv, filepath.Join(notADirectory, "lifecycle.toml"))
	w = doJSONRequest(t, r, http.MethodPost, lifecycleConfigPath, "", `{"postResume":{"command":["true"]}}`)
	require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())

	result := decodeRunResult(t, runLifecycleEvent(t, r, "prePause"))
	require.True(t, result.Executed)
	require.Equal(t, "original\n", result.Stdout, "a rejected update leaves the effective config alone")
}

// Without runtime init the HTTP server serves while preStart still runs, and
// the startup installs its periodic hooks when it ends. A replacement that
// landed before that would be overwritten, so it waits for the startup.
func TestLifecycleConfigWaitsForLegacyStartup(t *testing.T) {
	withRuntimeInit(t, false)
	withTestBinding(t, nil)
	path := filepath.Join(t.TempDir(), "lifecycle.toml")
	t.Setenv(lifecycle.ConfigPathEnv, path)
	original := &lifecycle.Config{PrePause: &lifecycle.Hook{Command: []string{"true"}}}
	manager := controller.InitRuntimeInitManager(&controller.RuntimeInitConfig{TemplateLifecycle: original})
	t.Cleanup(manager.StopPeriodic)
	r := NewRouter("")

	w := doJSONRequest(t, r, http.MethodPost, lifecycleConfigPath, "", `{"postResume":{"command":["true"]}}`)

	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	require.Same(t, original, manager.LifecycleConfig(), "a refused replacement leaves the config alone")
	_, err := os.Stat(path)
	require.True(t, os.IsNotExist(err), "nothing was persisted")

	manager.MarkReady()
	w = doJSONRequest(t, r, http.MethodPost, lifecycleConfigPath, "", `{"postResume":{"command":["true"]}}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

// A replacement is authenticated under the allocation that is current when it
// is admitted. If /internal/init installs another one while its body is still
// on the way, the hooks must not land in that one.
func TestLifecycleConfigRefusesARequestThatABindingChangeOutran(t *testing.T) {
	withRuntimeInit(t, true)
	withTestBinding(t, &binding.RuntimeBinding{
		SandboxID:       "sandbox-a",
		Generation:      1,
		AccessTokenHash: mustHash(t, "token-1"),
		HasAccessToken:  true,
	})
	path := filepath.Join(t.TempDir(), "lifecycle.toml")
	t.Setenv(lifecycle.ConfigPathEnv, path)
	original := &lifecycle.Config{PrePause: &lifecycle.Hook{Command: []string{"true"}}}
	manager := controller.InitRuntimeInitManager(&controller.RuntimeInitConfig{TemplateLifecycle: original})
	t.Cleanup(manager.StopPeriodic)
	manager.MarkReady()
	r := NewRouter("")
	body := &heldBody{
		arrived: make(chan struct{}, 1),
		release: make(chan struct{}),
		inner:   strings.NewReader(`{"postResume":{"command":["true"]}}`),
	}
	req := httptest.NewRequest(http.MethodPost, lifecycleConfigPath, body)
	req.Header.Set(model.ApiAccessTokenHeader, "token-1")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	served := make(chan struct{})
	go func() {
		defer close(served)
		r.ServeHTTP(w, req)
	}()

	<-body.arrived
	binding.Apply(&binding.RuntimeBinding{
		SandboxID:       "sandbox-b",
		Generation:      1,
		AccessTokenHash: mustHash(t, "token-1"),
		HasAccessToken:  true,
	})
	close(body.release)
	<-served

	require.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
	require.Same(t, original, manager.LifecycleConfig())
	_, err := os.Stat(path)
	require.True(t, os.IsNotExist(err), "nothing was persisted")
}
