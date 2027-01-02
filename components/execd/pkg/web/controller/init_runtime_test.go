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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
	"github.com/alibaba/opensandbox/execd/pkg/cabundle"
	"github.com/alibaba/opensandbox/execd/pkg/lifecycle"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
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
		{"env key with equals", &model.RuntimeInitRequest{
			SandboxID:  "s",
			Generation: 1,
			Envs:       map[string]string{"PROJECT=REGION": "cn"},
		}},
		{"spoofed opensandbox id env key", &model.RuntimeInitRequest{
			SandboxID:  "s",
			Generation: 1,
			Envs:       map[string]string{"OPENSANDBOX_ID=spoofed": "1"},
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
	require.NotNil(t, manager.periodic.Load(), "template periodic hooks must keep running")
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
	require.Nil(t, manager2.periodic.Load(), "explicit empty lifecycle stops periodic hooks")
}

func TestLifecycleStatusDuringAndAfterApply(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })
	manager := newTestInitManager(t, RuntimeInitConfig{})
	t.Cleanup(manager.StopPeriodic)

	release := filepath.Join(t.TempDir(), "release")
	req := validInitRequest()
	req.Lifecycle = &lifecycle.Config{
		PreStart: &lifecycle.Hook{
			Command:        []string{"sh", "-c", `while [ ! -e "$1" ]; do sleep 0.01; done`, "_", release},
			TimeoutSeconds: 10,
		},
		Periodic: []lifecycle.PeriodicHook{{Name: "sync", Schedule: "@every 1h", Command: []string{"true"}}},
	}
	applied := make(chan error, 1)
	go func() {
		_, _, _, err := manager.Apply(req)
		applied <- err
	}()

	// Apply holds the manager lock here, so this also proves that the status
	// does not wait for it.
	require.Eventually(t, func() bool {
		return manager.LifecycleStatus().Startup.State == lifecycle.StartupRunning
	}, 5*time.Second, 5*time.Millisecond)
	require.False(t, manager.Ready())

	require.NoError(t, os.WriteFile(release, nil, 0o600))
	require.NoError(t, <-applied)
	status := getLifecycleStatus(t)
	require.Equal(t, lifecycle.StartupSucceeded, status.Startup.State)
	require.NotNil(t, status.PreStart)
	require.Len(t, status.Periodic, 1)

	// A binding-only update keeps the runtime and therefore its status.
	req.PreserveRuntimeState = true
	_, _, _, err := manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, status, getLifecycleStatus(t))

	// A new allocation must not see the previous one's hooks.
	req = validInitRequest()
	req.Lifecycle = &lifecycle.Config{}
	_, _, _, err = manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, lifecycle.Status{
		Startup: lifecycle.StartupStatus{State: lifecycle.StartupSucceeded},
	}, getLifecycleStatus(t))
}

func TestLifecycleStatusAfterFailedApply(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })
	manager := newTestInitManager(t, RuntimeInitConfig{})

	req := validInitRequest()
	req.Lifecycle = &lifecycle.Config{
		Periodic: []lifecycle.PeriodicHook{{Name: "sync", Schedule: "@every 1h", Command: []string{"true"}}},
	}
	_, _, _, err := manager.Apply(req)
	require.NoError(t, err)
	require.Len(t, getLifecycleStatus(t).Periodic, 1)

	req.Lifecycle = &lifecycle.Config{PreStart: &lifecycle.Hook{Command: []string{"sh", "-c", "exit 4"}}}
	_, _, _, err = manager.Apply(req)
	require.Error(t, err)

	status := getLifecycleStatus(t)
	require.Empty(t, status.Periodic, "stopped hooks of the previous allocation")
	require.Equal(t, lifecycle.StartupFailed, status.Startup.State)
	require.Equal(t, 4, *status.PreStart.LastExitCode)
}

func TestLifecycleStatusAfterAdoptingRestoredRuntime(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })
	manager := newTestInitManager(t, RuntimeInitConfig{})

	req := validInitRequest()
	req.PreserveRuntimeState = true
	_, _, _, err := manager.Apply(req)
	require.NoError(t, err)

	require.Equal(t, lifecycle.StartupSucceeded, getLifecycleStatus(t).Startup.State)
}

func getLifecycleStatus(t *testing.T) lifecycle.Status {
	t.Helper()
	ctx, w := newTestContext(http.MethodGet, "/v1/lifecycle/status", nil)
	LifecycleStatusHandler(ctx)
	require.Equal(t, http.StatusOK, w.Code)
	var status lifecycle.Status
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
	return status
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

func generateTestCAPEM(t *testing.T, cn string, serial int64) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestApplyCABundleInstallPreserveClearAndEnvOverlay(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	root := t.TempDir()
	sysBundle := filepath.Join(root, "ca-certificates.crt")
	trustDir := filepath.Join(root, "trust")
	require.NoError(t, os.MkdirAll(trustDir, 0o755))
	require.NoError(t, os.WriteFile(sysBundle, []byte(generateTestCAPEM(t, "base-root", 1)), 0o644))

	caMgr := cabundle.NewManager(cabundle.Config{
		StateDir:          filepath.Join(root, "state"),
		SystemBundlePaths: []string{sysBundle},
		TrustAnchorDir:    trustDir,
	})
	manager := newTestInitManager(t, RuntimeInitConfig{CABundleManager: caMgr})

	// 1. Invalid PEM is rejected with 400 without mutating binding.
	bad := "not-valid-pem"
	_, code, status, err := manager.Apply(&model.RuntimeInitRequest{
		SandboxID:  "sb-ca",
		Generation: 1,
		CABundle:   &bad,
	})
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, model.ErrorCodeInvalidRequest, code)
	require.Nil(t, binding.Current())

	// 2. Valid PEM installs bundle, exposes fingerprints on /ready, and wires default CA envs.
	ca1 := generateTestCAPEM(t, "pool-mitm-v1", 2)
	_, _, status, err = manager.Apply(&model.RuntimeInitRequest{
		SandboxID:  "sb-ca",
		Generation: 1,
		CABundle:   &ca1,
		Envs:       map[string]string{"APP": "1"},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)

	b := binding.Current()
	require.NotNil(t, b)
	require.FileExists(t, b.CABundlePath)
	require.FileExists(t, b.CAExtraPath)
	require.Len(t, b.CAFingerprints, 1)

	ctx, w := newTestContext(http.MethodGet, "/ready", nil)
	NewInitController(ctx).Ready()
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), b.CAFingerprints[0])

	overlay := runtime.UserEnvOverlay()
	require.Equal(t, b.CABundlePath, overlay["SSL_CERT_FILE"])
	require.Equal(t, b.CABundlePath, overlay["REQUESTS_CA_BUNDLE"])
	require.Equal(t, b.CABundlePath, overlay["CURL_CA_BUNDLE"])
	require.Equal(t, b.CABundlePath, overlay["PIP_CERT"])
	require.Equal(t, b.CAExtraPath, overlay["NODE_EXTRA_CA_CERTS"])

	// Explicit user env overrides default CA env.
	overridden := runtime.UserEnvOverlay(map[string]string{"SSL_CERT_FILE": "/custom/ca.pem"})
	require.Equal(t, "/custom/ca.pem", overridden["SSL_CERT_FILE"])

	// 3. Omitting caBundle (nil) on re-init preserves installed CA bundle.
	_, _, status, err = manager.Apply(&model.RuntimeInitRequest{
		SandboxID:            "sb-ca",
		Generation:           2,
		PreserveRuntimeState: true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, b.CAFingerprints, binding.Current().CAFingerprints)
	require.Equal(t, b.CABundlePath, binding.Current().CABundlePath)

	// 3b. Simulating execd restart (binding cleared in memory): omitting caBundle
	// restores persisted CA bundle from disk (R5).
	binding.Apply(nil)
	restartedMgr := newTestInitManager(t, RuntimeInitConfig{
		CABundleManager: cabundle.NewManager(cabundle.Config{
			StateDir:          filepath.Join(root, "state"),
			SystemBundlePaths: []string{sysBundle},
			TrustAnchorDir:    trustDir,
		}),
	})
	_, _, status, err = restartedMgr.Apply(&model.RuntimeInitRequest{
		SandboxID:            "sb-ca",
		Generation:           3,
		PreserveRuntimeState: true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, b.CAFingerprints, binding.Current().CAFingerprints)
	require.Equal(t, b.CABundlePath, binding.Current().CABundlePath)

	// 4. Explicit empty caBundle ("") with PreserveRuntimeState clears binding CA envs
	// while keeping bundle.pem on disk (rewritten to base-only) for surviving processes.
	empty := ""
	_, _, status, err = restartedMgr.Apply(&model.RuntimeInitRequest{
		SandboxID:            "sb-ca",
		Generation:           4,
		CABundle:             &empty,
		PreserveRuntimeState: true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, binding.Current().CABundlePath)
	require.Empty(t, binding.Current().CAExtraPath)
	require.Empty(t, binding.Current().CAFingerprints)
	require.FileExists(t, b.CABundlePath)

	clearedOverlay := runtime.UserEnvOverlay()
	require.NotContains(t, clearedOverlay, "SSL_CERT_FILE")
	require.NotContains(t, clearedOverlay, "NODE_EXTRA_CA_CERTS")
}

func TestApplyOmittedCABundleDegradesCorruptStateToWarning(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	stateDir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.MkdirAll(stateDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "state.json"), []byte(`{"version":99}`), 0o644))

	manager := newTestInitManager(t, RuntimeInitConfig{
		CABundleManager: cabundle.NewManager(cabundle.Config{
			StateDir:       stateDir,
			TrustAnchorDir: t.TempDir(),
		}),
	})

	warnings, _, status, err := manager.Apply(&model.RuntimeInitRequest{
		SandboxID:            "sb-corrupt-ca",
		Generation:           1,
		PreserveRuntimeState: true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.NotEmpty(t, warnings)
}

func TestApplyCABundleReconcileErrorReturns500(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	// Point StateDir at a regular file so MkdirAll fails with 500.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o644))

	resetter := &recordingResetter{}
	manager := newTestInitManager(t, RuntimeInitConfig{
		IsolatedResetter: resetter,
		CABundleManager: cabundle.NewManager(cabundle.Config{
			StateDir:       blocker,
			TrustAnchorDir: t.TempDir(),
		}),
	})

	// Seed an active ready generation first (no caBundle).
	_, _, status, err := manager.Apply(&model.RuntimeInitRequest{
		SandboxID:  "sb-gen-1",
		Generation: 1,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.True(t, manager.Ready())
	require.Equal(t, int32(1), resetter.resets.Load())

	// Full-reset re-init that fails CA reconciliation must gate readiness and
	// tear down prior workloads before attempting on-disk CA mutation.
	ca1 := generateTestCAPEM(t, "pool-mitm-v1", 2)
	_, code, status, err := manager.Apply(&model.RuntimeInitRequest{
		SandboxID:  "sb-ca-err",
		Generation: 2,
		CABundle:   &ca1,
	})
	require.Error(t, err)
	require.Equal(t, http.StatusInternalServerError, status)
	require.Equal(t, model.ErrorCodeRuntimeError, code)
	require.False(t, manager.Ready(), "failed full-reset CA reconcile must leave runtime gated")
	require.Equal(t, int32(2), resetter.resets.Load(), "prior generation workloads must be stopped before CA mutation")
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

func TestApplyPreStartFailureKeepsCommittedCAOnRolledBackBinding(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	root := t.TempDir()
	sysBundle := filepath.Join(root, "ca-certificates.crt")
	trustDir := filepath.Join(root, "trust")
	require.NoError(t, os.MkdirAll(trustDir, 0o755))
	require.NoError(t, os.WriteFile(sysBundle, []byte(generateTestCAPEM(t, "base-root", 1)), 0o644))

	manager := newTestInitManager(t, RuntimeInitConfig{
		CABundleManager: cabundle.NewManager(cabundle.Config{
			StateDir:          filepath.Join(root, "state"),
			SystemBundlePaths: []string{sysBundle},
			TrustAnchorDir:    trustDir,
		}),
	})

	ca1 := generateTestCAPEM(t, "ca-gen-1", 2)
	_, _, status, err := manager.Apply(&model.RuntimeInitRequest{
		SandboxID:       "sandbox-1",
		Generation:      1,
		AccessTokenHash: binding.HashAccessToken("token-1"),
		CABundle:        &ca1,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.NotEmpty(t, binding.Current().CABundlePath)

	// Re-init clears caBundle on disk (unlinking bundle.pem), then fails in preStart.
	// Rollback must preserve sandbox-1/token-1 while dropping the deleted CA paths.
	empty := ""
	_, _, status, err = manager.Apply(&model.RuntimeInitRequest{
		SandboxID:       "sandbox-2",
		Generation:      2,
		AccessTokenHash: binding.HashAccessToken("token-2"),
		CABundle:        &empty,
		Lifecycle: &lifecycle.Config{
			Version: 1,
			PreStart: &lifecycle.Hook{
				Command: []string{"/bin/sh", "-c", "exit 1"},
			},
		},
	})
	require.Error(t, err)
	require.Equal(t, http.StatusInternalServerError, status)
	require.Equal(t, "sandbox-1", binding.Current().SandboxID)
	require.True(t, binding.Current().VerifyAccessToken("token-1"))
	require.Empty(t, binding.Current().CABundlePath)
	require.Empty(t, binding.Current().CAFingerprints)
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

func TestApplyTriggersResourceSnapshotWithoutWaiting(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	var calls atomic.Int32
	var observedIDs []string
	manager := newTestInitManager(t, RuntimeInitConfig{
		TriggerResourceSnapshot: func() {
			calls.Add(1)
			if b := binding.Current(); b != nil {
				observedIDs = append(observedIDs, b.SandboxID)
			}
		},
	})

	// Invalid request must not trigger sampling.
	_, _, status, err := manager.Apply(&model.RuntimeInitRequest{Generation: 1})
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, status)
	require.Zero(t, calls.Load())

	// Full apply triggers after applying the binding and marks ready immediately.
	_, _, status, err = manager.Apply(validInitRequest())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.True(t, manager.Ready())
	require.Equal(t, int32(1), calls.Load())

	// Preserving rebind triggers for the new binding and marks ready immediately.
	rebind := &model.RuntimeInitRequest{
		SandboxID:            "sandbox-restored",
		Generation:           8,
		PreserveRuntimeState: true,
	}
	_, _, status, err = manager.Apply(rebind)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.True(t, manager.Ready())
	require.Equal(t, int32(2), calls.Load())
	require.Equal(t, []string{"sandbox-123", "sandbox-restored"}, observedIDs)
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

func TestLifecycleConfigFollowsAllocations(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	template := &lifecycle.Config{PrePause: &lifecycle.Hook{Command: []string{"true"}}}
	manager := newTestInitManager(t, RuntimeInitConfig{TemplateLifecycle: template})
	t.Cleanup(manager.StopPeriodic)
	require.Same(t, template, manager.LifecycleConfig())

	// An allocation that carries a lifecycle replaces the template's.
	allocated := &lifecycle.Config{PostResume: &lifecycle.Hook{Command: []string{"true"}}}
	req := validInitRequest()
	req.Lifecycle = allocated
	_, _, status, err := manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Same(t, allocated, manager.LifecycleConfig())

	// A failed one leaves no hook of the previous allocation to trigger.
	req = validInitRequest()
	req.Lifecycle = &lifecycle.Config{PreStart: &lifecycle.Hook{Command: []string{"sh", "-c", "exit 1"}}}
	_, _, _, err = manager.Apply(req)
	require.Error(t, err)
	require.Nil(t, manager.LifecycleConfig())

	// An omitted one returns to the template's.
	_, _, status, err = manager.Apply(validInitRequest())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Same(t, template, manager.LifecycleConfig())

	// A binding-only update keeps the runtime and therefore its config.
	req = validInitRequest()
	req.PreserveRuntimeState = true
	_, _, status, err = manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Same(t, template, manager.LifecycleConfig())
}

func TestApplyLifecycleConfigBecomesTheAllocationDefault(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })
	binding.Apply(&binding.RuntimeBinding{SandboxID: "sandbox-123", Generation: 7})
	t.Setenv(lifecycle.ConfigPathEnv, filepath.Join(t.TempDir(), "lifecycle.toml"))
	template := &lifecycle.Config{PrePause: &lifecycle.Hook{Command: []string{"true"}}}
	manager := newTestInitManager(t, RuntimeInitConfig{TemplateLifecycle: template})
	t.Cleanup(manager.StopPeriodic)
	updated := &lifecycle.Config{
		Periodic: []lifecycle.PeriodicHook{{Name: "sync", Schedule: "@every 1h", Command: []string{"true"}}},
	}

	code, status, err := manager.ApplyLifecycleConfig(updated, nil)

	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, code)
	require.Same(t, updated, manager.LifecycleConfig())
	require.Len(t, getLifecycleStatus(t).Periodic, 1)

	// A later allocation that omits the lifecycle starts from the updated config.
	_, _, status, err = manager.Apply(validInitRequest())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Same(t, updated, manager.LifecycleConfig())
	require.Len(t, getLifecycleStatus(t).Periodic, 1, "the allocation restarted the updated periodic hooks")
}

// Two overlapping replacements must not leave a file that differs from the
// effective config: persistence belongs to the same critical section as the
// update. Holding the manager lock stands in for the other request.
func TestApplyLifecycleConfigPersistsUnderTheManagerLock(t *testing.T) {
	clearInitManager(t)
	path := filepath.Join(t.TempDir(), "lifecycle.toml")
	t.Setenv(lifecycle.ConfigPathEnv, path)
	manager := newTestInitManager(t, RuntimeInitConfig{})
	t.Cleanup(manager.StopPeriodic)
	updated := &lifecycle.Config{PrePause: &lifecycle.Hook{Command: []string{"true"}}}

	manager.mu.Lock()
	done := make(chan struct{})
	var applyErr error
	go func() {
		defer close(done)
		_, _, applyErr = manager.ApplyLifecycleConfig(updated, nil)
	}()
	var returnedEarly bool
	select {
	case <-done:
		returnedEarly = true
	case <-time.After(200 * time.Millisecond):
	}
	_, statErr := os.Stat(path)
	persistedEarly := !os.IsNotExist(statErr)
	manager.mu.Unlock()

	require.False(t, returnedEarly, "ApplyLifecycleConfig returned while the manager lock was held")
	require.False(t, persistedEarly, "the config was persisted outside the manager lock")
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ApplyLifecycleConfig did not return once the lock was released")
	}
	require.NoError(t, applyErr)
	require.Same(t, updated, manager.LifecycleConfig())
	persisted, err := lifecycle.LoadConfig()
	require.NoError(t, err)
	require.Equal(t, updated, persisted)
}

// A replacement is admitted under one allocation. When /internal/init has
// installed another by the time the request gets the lock, it must not write
// that allocation's hooks. The same allocation, published again, is still fine.
func TestApplyLifecycleConfigIsFencedToTheAdmittedAllocation(t *testing.T) {
	clearInitManager(t)
	path := filepath.Join(t.TempDir(), "lifecycle.toml")
	t.Setenv(lifecycle.ConfigPathEnv, path)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })
	original := &lifecycle.Config{PrePause: &lifecycle.Hook{Command: []string{"true"}}}
	manager := newTestInitManager(t, RuntimeInitConfig{TemplateLifecycle: original})
	t.Cleanup(manager.StopPeriodic)
	binding.Apply(&binding.RuntimeBinding{SandboxID: "sandbox-a", Generation: 1})
	admitted := binding.CurrentSnapshot()
	updated := &lifecycle.Config{PostResume: &lifecycle.Hook{Command: []string{"true"}}}

	binding.ApplyPreservingRuntime(&binding.RuntimeBinding{SandboxID: "sandbox-a", Generation: 2})
	code, status, err := manager.ApplyLifecycleConfig(updated, admitted)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, code)

	binding.Apply(&binding.RuntimeBinding{SandboxID: "sandbox-b", Generation: 1})
	_, status, err = manager.ApplyLifecycleConfig(original, admitted)
	require.Equal(t, http.StatusUnauthorized, status)
	require.Error(t, err)
	require.Same(t, updated, manager.LifecycleConfig())
	persisted, err := lifecycle.LoadConfig()
	require.NoError(t, err)
	require.Equal(t, updated, persisted, "the refused request changed nothing")
}

// A replacement is the default for the sandbox it was made for. Another
// sandbox that /internal/init initializes without a lifecycle starts from the
// template-level config, as it would have without the replacement.
func TestApplyLifecycleConfigIsTheDefaultForItsOwnSandboxOnly(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })
	t.Setenv(lifecycle.ConfigPathEnv, filepath.Join(t.TempDir(), "lifecycle.toml"))
	template := &lifecycle.Config{PreStart: &lifecycle.Hook{Command: []string{"true"}}}
	manager := newTestInitManager(t, RuntimeInitConfig{TemplateLifecycle: template})
	t.Cleanup(manager.StopPeriodic)
	binding.Apply(&binding.RuntimeBinding{SandboxID: "sandbox-a", Generation: 1})
	updated := &lifecycle.Config{PreStart: &lifecycle.Hook{Command: []string{"true"}}}
	code, status, err := manager.ApplyLifecycleConfig(updated, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, code)

	req := validInitRequest()
	req.SandboxID = "sandbox-a"
	_, _, status, err = manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Same(t, updated, manager.LifecycleConfig(), "the same sandbox starts from the replacement")

	req.SandboxID = "sandbox-b"
	_, _, status, err = manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Same(t, template, manager.LifecycleConfig(), "another sandbox does not inherit it")
}

// After a restart the replacement is what execd loaded as its config. It is
// still the default for its own sandbox only: another sandbox starts from what
// the transport delivered.
func TestAfterARestartAnotherSandboxStartsFromTheTransport(t *testing.T) {
	clearInitManager(t)
	// execd clears the environment right after loading the startup config, so
	// what it delivered is only what main kept.
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })
	transport := &lifecycle.Config{Version: 1, PreStart: &lifecycle.Hook{Command: []string{"sh", "-c", "echo transport"}}}
	loaded := &lifecycle.Config{
		Version:     1,
		Replaced:    true,
		ReplacedFor: "sandbox-a",
		PreStart:    &lifecycle.Hook{Command: []string{"sh", "-c", "echo replaced"}},
	}
	manager := newTestInitManager(t, RuntimeInitConfig{TemplateLifecycle: loaded, TransportLifecycle: transport})
	t.Cleanup(manager.StopPeriodic)

	req := validInitRequest()
	req.SandboxID = "sandbox-a"
	_, _, status, err := manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Same(t, loaded, manager.LifecycleConfig())

	req.SandboxID = "sandbox-b"
	_, _, status, err = manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	effective := manager.LifecycleConfig()
	require.NotNil(t, effective)
	assert.Equal(t, []string{"sh", "-c", "echo transport"}, effective.PreStart.Command)
}

// A hook the server triggered belongs to the allocation it was resolved for.
// /internal/init for the next allocation cancels it, as it cancels periodic
// hooks, instead of letting it run on in the new sandbox.
func TestTriggeredHookRunEndsWhenTheAllocationIsReplaced(t *testing.T) {
	clearInitManager(t)
	started := filepath.Join(t.TempDir(), "started")
	manager := newTestInitManager(t, RuntimeInitConfig{TemplateLifecycle: &lifecycle.Config{
		PrePause: &lifecycle.Hook{Command: []string{"sh", "-c", "touch " + started + "; sleep 30"}},
	}})
	t.Cleanup(manager.StopPeriodic)

	done := make(chan lifecycle.RunResult, 1)
	go func() {
		hook, runCtx, ok, err := manager.TriggerHook(lifecycle.EventPrePause, binding.CurrentSnapshot())
		require.NoError(t, err)
		require.True(t, ok)
		done <- lifecycle.RunHookReported(runCtx, hook)
	}()
	waitForFile(t, started)

	req := validInitRequest()
	req.SandboxID = "sandbox-next"
	_, _, status, err := manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)

	select {
	case result := <-done:
		assert.Contains(t, result.Error, "context canceled")
	case <-time.After(10 * time.Second):
		t.Fatal("the hook of the previous allocation kept running")
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		require.True(t, time.Now().Before(deadline), "%s was not created in time", path)
		time.Sleep(10 * time.Millisecond)
	}
}

// Shutdown ends a triggered hook that is still running: in a sandbox whose
// processes execd does not supervise, nothing else would end it.
func TestTriggeredHookRunEndsWhenExecdShutsDown(t *testing.T) {
	clearInitManager(t)
	started := filepath.Join(t.TempDir(), "started")
	manager := newTestInitManager(t, RuntimeInitConfig{TemplateLifecycle: &lifecycle.Config{
		PrePause: &lifecycle.Hook{Command: []string{"sh", "-c", "touch " + started + "; sleep 30"}},
	}})
	t.Cleanup(manager.StopPeriodic)

	done := make(chan lifecycle.RunResult, 1)
	go func() {
		hook, runCtx, ok, err := manager.TriggerHook(lifecycle.EventPrePause, binding.CurrentSnapshot())
		require.NoError(t, err)
		require.True(t, ok)
		done <- lifecycle.RunHookReported(runCtx, hook)
	}()
	waitForFile(t, started)

	manager.StopTriggeredHooks()

	select {
	case result := <-done:
		assert.Contains(t, result.Error, "context canceled")
	case <-time.After(10 * time.Second):
		t.Fatal("the hook kept running after shutdown")
	}
}

// A hook is resolved together with the context of its allocation. When the
// next allocation is installed after that, the hook cannot start under it.
func TestTriggeredHookCannotStartUnderTheNextAllocation(t *testing.T) {
	clearInitManager(t)
	started := filepath.Join(t.TempDir(), "started")
	manager := newTestInitManager(t, RuntimeInitConfig{TemplateLifecycle: &lifecycle.Config{
		PrePause: &lifecycle.Hook{Command: []string{"sh", "-c", "touch " + started}},
	}})
	t.Cleanup(manager.StopPeriodic)
	hook, runCtx, ok, err := manager.TriggerHook(lifecycle.EventPrePause, binding.CurrentSnapshot())
	require.NoError(t, err)
	require.True(t, ok)

	req := validInitRequest()
	req.SandboxID = "sandbox-next"
	_, _, status, err := manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)

	// The request that resolved the hook is served after the rebind.
	result := lifecycle.RunHookReported(runCtx, hook)
	assert.Contains(t, result.Error, "context canceled")
	_, err = os.Stat(started)
	require.True(t, os.IsNotExist(err), "the hook of the previous allocation did not start")
}

// The access a request was admitted under can be that of a previous
// allocation by the time its hook is resolved. A renewal of the same
// allocation is still the same access.
func TestTriggeredHookIsResolvedOnlyForTheAccessInCharge(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })
	marker := filepath.Join(t.TempDir(), "started")
	manager := newTestInitManager(t, RuntimeInitConfig{})
	t.Cleanup(manager.StopPeriodic)

	req := validInitRequest()
	req.AccessTokenHash = binding.HashAccessToken("token-1")
	_, _, status, err := manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	stale := binding.CurrentSnapshot()

	req = validInitRequest()
	req.SandboxID = "sandbox-2"
	req.AccessTokenHash = binding.HashAccessToken("token-2")
	req.Lifecycle = &lifecycle.Config{PrePause: &lifecycle.Hook{Command: []string{"sh", "-c", "touch " + marker}}}
	_, _, status, err = manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)

	_, _, _, err = manager.TriggerHook(lifecycle.EventPrePause, stale)
	require.ErrorIs(t, err, errAccessChanged)

	// A binding-only renewal keeps the access of a request admitted before it.
	admitted := binding.CurrentSnapshot()
	req = validInitRequest()
	req.SandboxID = "sandbox-2"
	req.AccessTokenHash = binding.HashAccessToken("token-2")
	req.PreserveRuntimeState = true
	_, _, status, err = manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	hook, runCtx, ok, err := manager.TriggerHook(lifecycle.EventPrePause, admitted)
	require.NoError(t, err)
	require.True(t, ok)
	lifecycle.RunHookReported(runCtx, hook)
	require.FileExists(t, marker)
}

// A failed entrypoint start rolls the binding back to the previous allocation.
// The hook of the allocation that failed must not be left triggerable for it.
func TestTriggeredHookIsNotLeftBehindByAFailedEntrypointStart(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })

	manager := newTestInitManager(t, RuntimeInitConfig{
		LaunchEntrypoint: func([]string) error { return errFakeEntrypoint },
		EntrypointArgs:   []string{"/bin/entrypoint"},
	})
	t.Cleanup(manager.StopPeriodic)

	_, _, status, err := manager.Apply(&model.RuntimeInitRequest{
		SandboxID:       "sandbox-1",
		Generation:      1,
		AccessTokenHash: binding.HashAccessToken("token-1"),
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)

	_, _, status, err = manager.Apply(&model.RuntimeInitRequest{
		SandboxID:        "sandbox-2",
		Generation:       2,
		AccessTokenHash:  binding.HashAccessToken("token-2"),
		EntrypointPolicy: model.EntrypointPolicyRestart,
		Lifecycle:        &lifecycle.Config{PrePause: &lifecycle.Hook{Command: []string{"true"}}},
	})
	require.ErrorIs(t, err, errFakeEntrypoint)
	require.Equal(t, http.StatusInternalServerError, status)
	require.Equal(t, "sandbox-1", binding.Current().SandboxID)

	_, _, ok, err := manager.TriggerHook(lifecycle.EventPrePause, binding.CurrentSnapshot())
	require.NoError(t, err)
	require.False(t, ok, "the hook of the allocation whose entrypoint failed is still served")
	require.Nil(t, manager.LifecycleConfig())
}

// A legacy sandbox has no runtime binding until its first /internal/init.
// Its replacement is stamped with the sandbox execd started for, so that this
// init finds the replacement for the same sandbox.
func TestLegacyReplacementIsTheDefaultForTheSandboxExecdStartedFor(t *testing.T) {
	clearInitManager(t)
	prev := binding.Apply(nil)
	t.Cleanup(func() { binding.Apply(prev) })
	t.Setenv(lifecycle.ConfigPathEnv, filepath.Join(t.TempDir(), "lifecycle.toml"))
	template := &lifecycle.Config{PreStart: &lifecycle.Hook{Command: []string{"true"}}}
	manager := newTestInitManager(t, RuntimeInitConfig{TemplateLifecycle: template, InitialSandboxID: "sandbox-legacy"})
	t.Cleanup(manager.StopPeriodic)
	updated := &lifecycle.Config{PreStart: &lifecycle.Hook{Command: []string{"true"}}}

	code, status, err := manager.ApplyLifecycleConfig(updated, nil)

	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, code)
	persisted, err := lifecycle.LoadConfig()
	require.NoError(t, err)
	require.Equal(t, "sandbox-legacy", persisted.ReplacedFor)

	req := validInitRequest()
	req.SandboxID = "sandbox-legacy"
	_, _, status, err = manager.Apply(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Same(t, updated, manager.LifecycleConfig())
}
