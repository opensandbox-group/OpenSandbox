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

package controller

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
	"github.com/alibaba/opensandbox/execd/pkg/lifecycle"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

type recordingResetter struct{ resets atomic.Int32 }

func (r *recordingResetter) Reset() error {
	r.resets.Add(1)
	return nil
}

func newTestInitManager(t *testing.T, cfg RuntimeInitConfig) *RuntimeInitManager {
	t.Helper()
	return InitRuntimeInitManager(&cfg)
}

func clearInitManager(t *testing.T) {
	t.Helper()
	runtimeInitManager.Store(nil)
}

func validInitRequest() *model.RuntimeInitRequest {
	return &model.RuntimeInitRequest{
		SandboxID:  "sandbox-123",
		Generation: 7,
		Envs:       map[string]string{"APP_ENV": "production"},
	}
}

func TestApplyDefaultKeepsEntrypoint(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	var launchCalls int
	closer := &recordingResetter{}
	manager := newTestInitManager(t, RuntimeInitConfig{
		IsolatedResetter: closer,
		LaunchEntrypoint: func([]string) error {
			launchCalls++
			return nil
		},
		EntrypointArgs: []string{"/bin/entrypoint"},
	})

	// Default policy is keep: the template entrypoint is NOT started
	// (API-only sandbox), and a warning reports the suppression.
	warnings, _, status, err := manager.Apply(validInitRequest())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Zero(t, launchCalls)
	require.Equal(t, int32(1), closer.resets.Load(), "previous generation sessions torn down")
	require.Contains(t, warnings, "entrypointPolicy=keep: template entrypoint was not started")
	require.True(t, manager.ready.Load(), "ready even without an entrypoint")
}

func TestApplyRestartPolicyLaunchesEntrypoint(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	var launchCalls [][]string
	manager := newTestInitManager(t, RuntimeInitConfig{
		LaunchEntrypoint: func(args []string) error {
			cp := append([]string(nil), args...)
			launchCalls = append(launchCalls, cp)
			return nil
		},
		EntrypointArgs: []string{"/bin/entrypoint"},
	})

	req := validInitRequest()
	req.EntrypointPolicy = model.EntrypointPolicyRestart
	warnings, _, status, err := manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, warnings)
	require.Equal(t, [][]string{{"/bin/entrypoint"}}, launchCalls)

	current := binding.Current()
	require.NotNil(t, current)
	require.Equal(t, "sandbox-123", current.SandboxID)
	require.EqualValues(t, 7, current.Generation)
	require.Equal(t, "production", current.Envs["APP_ENV"])
	require.True(t, manager.ready.Load(), "manager must be ready after successful apply")
}

func TestApplyRestartPolicyIgnoredInClassicMode(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	manager := newTestInitManager(t, RuntimeInitConfig{
		// No LaunchEntrypoint: classic mode, execd does not own the
		// entrypoint.
		EntrypointArgs: []string{"/bin/entrypoint"},
	})

	req := validInitRequest()
	req.EntrypointPolicy = model.EntrypointPolicyRestart
	warnings, _, status, err := manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Contains(t, warnings, "entrypointPolicy=restart ignored: execd does not own the entrypoint in this mode")
}

func TestApplyEntrypointPolicyValidation(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	manager := newTestInitManager(t, RuntimeInitConfig{})

	req := validInitRequest()
	req.EntrypointPolicy = "bogus"
	_, _, status, err := manager.Apply(req)
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, status)
}

func TestApplyDefaultsToCompleteInitializationOnEveryCall(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	resetter := &recordingResetter{}
	manager := newTestInitManager(t, RuntimeInitConfig{IsolatedResetter: resetter})

	_, _, status, err := manager.Apply(validInitRequest())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, int32(1), resetter.resets.Load())

	reinitialize := &model.RuntimeInitRequest{
		SandboxID:       "sandbox-restored",
		Generation:      8,
		AccessTokenHash: binding.HashAccessToken("restored-token"),
		Envs:            map[string]string{"RESTORED_ENV": "visible-to-new-processes"},
	}
	_, _, status, err = manager.Apply(reinitialize)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, int32(2), resetter.resets.Load(), "default init must reset existing sessions")
	require.Equal(t, "sandbox-restored", binding.Current().SandboxID)
}

func TestApplyPreservesRuntimeStateWhenExplicitlyRequested(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	resetter := &recordingResetter{}
	manager := newTestInitManager(t, RuntimeInitConfig{IsolatedResetter: resetter})
	rebind := &model.RuntimeInitRequest{
		SandboxID:            "sandbox-restored",
		Generation:           8,
		AccessTokenHash:      binding.HashAccessToken("restored-token"),
		Envs:                 map[string]string{"RESTORED_ENV": "visible-to-new-processes"},
		Telemetry:            &model.RuntimeInitTelemetry{Attributes: map[string]string{"tenant": "restored"}},
		PreserveRuntimeState: true,
	}

	_, _, status, err := manager.Apply(rebind)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Zero(t, resetter.resets.Load(), "explicit preserve must not reset restored sessions")
	require.Equal(t, "sandbox-restored", binding.Current().SandboxID)
	require.EqualValues(t, 8, binding.Current().Generation)
	require.Equal(t, "visible-to-new-processes", binding.Current().Envs["RESTORED_ENV"])
	require.True(t, binding.Current().VerifyAccessToken("restored-token"))

	before := binding.CurrentSnapshot()
	retry := *rebind
	retry.Telemetry = &model.RuntimeInitTelemetry{Attributes: map[string]string{"tenant": "restored"}}
	_, _, status, err = manager.Apply(&retry)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	retried := binding.CurrentSnapshot()
	require.NotSame(t, before.Binding(), retried.Binding())
	require.Equal(t, before.TelemetryRevision(), retried.TelemetryRevision())

	retry.Telemetry = &model.RuntimeInitTelemetry{Attributes: map[string]string{"tenant": "changed"}}
	_, _, status, err = manager.Apply(&retry)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.NotEqual(t, retried.TelemetryRevision(), binding.CurrentSnapshot().TelemetryRevision())
}

func TestApplyInvalidRequestDoesNotConsumeSlot(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	manager := newTestInitManager(t, RuntimeInitConfig{})

	// A malformed call is rejected without changing the binding.
	_, _, status, err := manager.Apply(&model.RuntimeInitRequest{Generation: 1})
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, status)
	require.Nil(t, binding.Current())

	// The next valid call initializes normally.
	_, _, status, err = manager.Apply(validInitRequest())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.True(t, manager.ready.Load())
}

func TestApplyFailedInitialApplyCanBeRetried(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	manager := newTestInitManager(t, RuntimeInitConfig{
		LaunchEntrypoint: func([]string) error { return errFakeEntrypoint },
		EntrypointArgs:   []string{"/bin/entrypoint"},
	})

	req := validInitRequest()
	req.EntrypointPolicy = model.EntrypointPolicyRestart

	// The initial apply fails and the runtime remains uninitialized.
	_, _, status, err := manager.Apply(req)
	require.ErrorIs(t, err, errFakeEntrypoint)
	require.Equal(t, http.StatusInternalServerError, status)
	require.False(t, manager.ready.Load())

	// A valid retry runs the initial sequence again and can succeed.
	_, _, status, err = manager.Apply(validInitRequest())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
}

func TestApplyValidationFailures(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	manager := newTestInitManager(t, RuntimeInitConfig{})

	tests := []struct {
		name    string
		request *model.RuntimeInitRequest
	}{
		{"blank sandbox id", &model.RuntimeInitRequest{Generation: 1}},
		{"zero generation", &model.RuntimeInitRequest{SandboxID: "s", Generation: 0}},
		{"reserved env key", &model.RuntimeInitRequest{
			SandboxID:  "s",
			Generation: 1,
			Envs:       map[string]string{"EXECD_ACCESS_TOKEN": "smuggled"},
		}},
		{"bad token hash", &model.RuntimeInitRequest{
			SandboxID:       "s",
			Generation:      1,
			AccessTokenHash: "not-a-hash",
		}},
		{"invalid lifecycle", &model.RuntimeInitRequest{
			SandboxID:  "s",
			Generation: 1,
			Lifecycle:  &lifecycle.Config{Version: 99},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, status, err := manager.Apply(tt.request)
			require.Error(t, err)
			require.Equal(t, http.StatusBadRequest, status)
			require.Nil(t, binding.Current(), "failed validation must not apply a binding")
			require.False(t, manager.ready.Load())
		})
	}
}

func TestApplyWithTokenHash(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	manager := newTestInitManager(t, RuntimeInitConfig{})
	req := validInitRequest()
	req.AccessTokenHash = binding.HashAccessToken("rotated-token")

	_, _, status, err := manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)

	current := binding.Current()
	require.True(t, current.HasAccessToken)
	require.True(t, current.VerifyAccessToken("rotated-token"))
	require.False(t, current.VerifyAccessToken("legacy-token"))
}

func TestApplyWithTelemetryAttrs(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	manager := newTestInitManager(t, RuntimeInitConfig{})
	req := validInitRequest()
	req.Telemetry = &model.RuntimeInitTelemetry{
		Attributes: map[string]string{"tenant_id": "tenant-a", "sandbox_id": "spoof"},
	}

	warnings, _, status, err := manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Len(t, warnings, 1, "reserved attribute dropped with a warning")

	current := binding.Current()
	require.Equal(t, "tenant-a", current.TelemetryAttrs["tenant_id"])
	require.NotContains(t, current.TelemetryAttrs, "sandbox_id")
}

func TestApplyLifecycleOverrideAndTemplateFallback(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	template := &lifecycle.Config{Version: 1, Periodic: []lifecycle.PeriodicHook{{
		Name: "template-hook", Schedule: "@every 60s", Command: []string{"/bin/true"},
	}}}
	var statuses []string
	statusRecorder := func(status string) error {
		statuses = append(statuses, status)
		return nil
	}

	// Omitted lifecycle keeps the template periodic hooks running.
	manager := newTestInitManager(t, RuntimeInitConfig{
		TemplateLifecycle:   template,
		AppendStartupStatus: statusRecorder,
	})
	_, _, status, err := manager.Apply(validInitRequest())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.NotNil(t, manager.periodic, "template periodic hooks must keep running")
	manager.StopPeriodic()

	// A fresh execd (new manager) with an explicit (empty) lifecycle
	// replaces the template-level one.
	manager2 := newTestInitManager(t, RuntimeInitConfig{
		TemplateLifecycle:   template,
		AppendStartupStatus: statusRecorder,
	})
	_, _, status, err = manager2.Apply(&model.RuntimeInitRequest{
		SandboxID:  "sandbox-123",
		Generation: 8,
		Lifecycle:  &lifecycle.Config{},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Nil(t, manager2.periodic, "explicit empty lifecycle stops periodic hooks")
}

func TestReadyHandlerStates(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	manager := newTestInitManager(t, RuntimeInitConfig{})
	binding.Apply(&binding.RuntimeBinding{SandboxID: "sandbox-1", Generation: 3})

	// Uninitialized: 503.
	ctx, w := newTestContext(http.MethodGet, "/ready", nil)
	NewInitController(ctx).Ready()
	require.Equal(t, http.StatusServiceUnavailable, w.Code)

	// After apply: 200 with binding echo.
	manager.MarkReady()
	ctx, w = newTestContext(http.MethodGet, "/ready", nil)
	NewInitController(ctx).Ready()
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"initialized":true`)
	require.Contains(t, w.Body.String(), `"sandboxId":"sandbox-1"`)
}

func TestApplyTokenRotationSameSandboxInheritanceAndCrossSandboxClear(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	manager := newTestInitManager(t, RuntimeInitConfig{})
	hashA := binding.HashAccessToken("token-a")
	hashB := binding.HashAccessToken("token-b")

	// Initial apply binds token-a to sandbox-1.
	_, _, status, err := manager.Apply(&model.RuntimeInitRequest{
		SandboxID:       "sandbox-1",
		Generation:      1,
		AccessTokenHash: hashA,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.True(t, binding.Current().VerifyAccessToken("token-a"))

	// Same sandbox omitting accessTokenHash preserves token-a.
	_, _, status, err = manager.Apply(&model.RuntimeInitRequest{
		SandboxID:            "sandbox-1",
		Generation:           2,
		Envs:                 map[string]string{"RESUMED": "1"},
		PreserveRuntimeState: true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.True(t, binding.Current().HasAccessToken)
	require.True(t, binding.Current().VerifyAccessToken("token-a"))
	require.Equal(t, "1", binding.Current().Envs["RESUMED"])

	// Rotating to token-b on snapshot restore / rebind succeeds.
	_, _, status, err = manager.Apply(&model.RuntimeInitRequest{
		SandboxID:            "sandbox-2",
		Generation:           3,
		AccessTokenHash:      hashB,
		PreserveRuntimeState: true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.True(t, binding.Current().VerifyAccessToken("token-b"))
	require.False(t, binding.Current().VerifyAccessToken("token-a"))

	// Rebinding to a different sandboxId without accessTokenHash clears HasAccessToken
	// instead of leaking sandbox-2's token onto sandbox-3.
	_, _, status, err = manager.Apply(&model.RuntimeInitRequest{
		SandboxID:            "sandbox-3",
		Generation:           4,
		PreserveRuntimeState: true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.False(t, binding.Current().HasAccessToken)
	require.False(t, binding.Current().VerifyAccessToken("token-b"))
}

func TestApplyRollsBackBindingOnStartupFailure(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	manager := newTestInitManager(t, RuntimeInitConfig{
		LaunchEntrypoint: func([]string) error { return errFakeEntrypoint },
		EntrypointArgs:   []string{"/bin/entrypoint"},
	})

	req := &model.RuntimeInitRequest{
		SandboxID:        "sandbox-fail",
		Generation:       1,
		EntrypointPolicy: model.EntrypointPolicyRestart,
		AccessTokenHash:  binding.HashAccessToken("new-token"),
	}
	_, _, status, err := manager.Apply(req)
	require.ErrorIs(t, err, errFakeEntrypoint)
	require.Equal(t, http.StatusInternalServerError, status)
	require.False(t, manager.Ready())
	require.Nil(t, binding.Current(), "failed apply must restore previous binding")
}

func TestApplyPreStartFailureRestoresPreviousBinding(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	manager := newTestInitManager(t, RuntimeInitConfig{})

	// Establish an initial valid binding first.
	_, _, status, err := manager.Apply(&model.RuntimeInitRequest{
		SandboxID:       "sandbox-1",
		Generation:      1,
		AccessTokenHash: binding.HashAccessToken("token-1"),
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)

	// Re-init with a failing preStart must restore the previous non-nil binding.
	_, _, status, err = manager.Apply(&model.RuntimeInitRequest{
		SandboxID:       "sandbox-2",
		Generation:      2,
		AccessTokenHash: binding.HashAccessToken("token-2"),
		Lifecycle: &lifecycle.Config{
			Version: 1,
			PreStart: &lifecycle.Hook{
				Command: []string{"/bin/sh", "-c", "exit 1"},
			},
		},
	})
	require.Error(t, err)
	require.Equal(t, http.StatusInternalServerError, status)
	require.False(t, manager.Ready())
	require.NotNil(t, binding.Current())
	require.Equal(t, "sandbox-1", binding.Current().SandboxID)
	require.True(t, binding.Current().VerifyAccessToken("token-1"))
	require.False(t, binding.Current().VerifyAccessToken("token-2"))
}

func TestApplyLegacyUnauthenticatedInitRemainsOpen(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	manager := newTestInitManager(t, RuntimeInitConfig{})

	// First init omits accessTokenHash (legacy unauthenticated behavior).
	_, _, status, err := manager.Apply(&model.RuntimeInitRequest{
		SandboxID:  "sandbox-legacy",
		Generation: 1,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.False(t, binding.Current().HasAccessToken)

	// A later init can still bind an accessTokenHash.
	_, _, status, err = manager.Apply(&model.RuntimeInitRequest{
		SandboxID:            "sandbox-legacy",
		Generation:           2,
		AccessTokenHash:      binding.HashAccessToken("late-token"),
		PreserveRuntimeState: true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.True(t, binding.Current().HasAccessToken)
	require.True(t, binding.Current().VerifyAccessToken("late-token"))
}

func TestApplyWithFenceRejectsConcurrentRotation(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	manager := newTestInitManager(t, RuntimeInitConfig{})
	_, _, status, err := manager.Apply(&model.RuntimeInitRequest{
		SandboxID:       "sb-1",
		Generation:      1,
		AccessTokenHash: binding.HashAccessToken("token-a"),
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	authenticatedBinding := binding.Current()

	// Simulate a concurrent request rotating to token-b before this request enters ApplyWithFence.
	_, _, status, err = manager.Apply(&model.RuntimeInitRequest{
		SandboxID:            "sb-2",
		Generation:           2,
		AccessTokenHash:      binding.HashAccessToken("token-b"),
		PreserveRuntimeState: true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)

	// The stale request authenticated against authenticatedBinding must be rejected with 401.
	_, _, status, err = manager.ApplyWithFence(&model.RuntimeInitRequest{
		SandboxID:            "sb-stale",
		Generation:           3,
		AccessTokenHash:      binding.HashAccessToken("token-stale"),
		PreserveRuntimeState: true,
	}, authenticatedBinding, true)
	require.Error(t, err)
	require.Equal(t, http.StatusUnauthorized, status)
	require.Equal(t, "sb-2", binding.Current().SandboxID)
	require.True(t, binding.Current().VerifyAccessToken("token-b"))
}

type staticError struct{}

func (staticError) Error() string { return "static error" }

var errFakeEntrypoint = staticError{}
