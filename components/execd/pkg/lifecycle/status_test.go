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

package lifecycle

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func shellHook(script string) Hook {
	return Hook{Command: []string{"sh", "-c", script}}
}

func TestStartupTracksPreStart(t *testing.T) {
	succeeding, failing := shellHook("exit 0"), shellHook("exit 3")
	timingOut := Hook{Command: []string{"sleep", "10"}, TimeoutSeconds: 1}
	missing := Hook{Command: []string{filepath.Join(t.TempDir(), "missing")}}

	for _, test := range []struct {
		name         string
		hook         Hook
		wantState    StartupState
		wantExitCode *int
		wantFailures int
	}{
		{name: "success", hook: succeeding, wantState: StartupSucceeded, wantExitCode: intPtr(0)},
		{name: "non-zero exit", hook: failing, wantState: StartupFailed, wantExitCode: intPtr(3), wantFailures: 1},
		{name: "timeout", hook: timingOut, wantState: StartupFailed, wantFailures: 1},
		{name: "cannot start", hook: missing, wantState: StartupFailed, wantFailures: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			startup := NewStartup()
			before := time.Now()

			err := startup.RunPreStart(context.Background(), &Config{PreStart: &test.hook})

			assert.Equal(t, test.wantFailures > 0, err != nil)
			status := startup.Status()
			assert.Equal(t, test.wantState, status.Startup.State)
			require.NotNil(t, status.PreStart)
			assert.Equal(t, test.wantExitCode, status.PreStart.LastExitCode)
			assert.Equal(t, test.wantFailures, status.PreStart.ConsecutiveFailures)
			require.NotNil(t, status.PreStart.LastRunAt)
			assert.WithinRange(t, *status.PreStart.LastRunAt, before, time.Now())
			assert.Equal(t, time.UTC, status.PreStart.LastRunAt.Location())
		})
	}
}

func TestStartupWithoutPreStart(t *testing.T) {
	for name, cfg := range map[string]*Config{"no config": nil, "no preStart": {}} {
		t.Run(name, func(t *testing.T) {
			startup := NewStartup()
			assert.Equal(t, StartupPending, startup.Status().Startup.State)

			require.NoError(t, startup.RunPreStart(context.Background(), cfg))

			assert.Equal(t, Status{Startup: StartupStatus{State: StartupSucceeded}}, startup.Status())
		})
	}
}

func TestStartupResetDiscardsPreviousOutcome(t *testing.T) {
	startup := NewStartup()
	hook := shellHook("exit 3")
	require.Error(t, startup.RunPreStart(context.Background(), &Config{PreStart: &hook}))

	startup.Reset()

	assert.Equal(t, Status{Startup: StartupStatus{State: StartupPending}}, startup.Status())
}

func TestStartupAdoptRuntimeKeepsKnownOutcome(t *testing.T) {
	startup := NewStartup()
	startup.AdoptRuntime()
	assert.Equal(t, StartupSucceeded, startup.Status().Startup.State)

	hook := shellHook("exit 3")
	require.Error(t, startup.RunPreStart(context.Background(), &Config{PreStart: &hook}))
	startup.AdoptRuntime()
	assert.Equal(t, StartupFailed, startup.Status().Startup.State)
}

func TestPeriodicStatus(t *testing.T) {
	recovered := filepath.Join(t.TempDir(), "recovered")
	sync := PeriodicHook{
		Name: "sync", Schedule: "@every 1h",
		Command: []string{"sh", "-c", `test -e "$1" || exit 5`, "_", recovered},
	}
	idle := PeriodicHook{Name: "idle", Schedule: "@every 2h", Command: []string{"true"}}
	manager, err := StartPeriodic(&Config{Periodic: []PeriodicHook{sync, idle}})
	require.NoError(t, err)
	defer manager.Stop()

	manager.run(sync)
	manager.run(sync)

	statuses := manager.Status()
	require.Len(t, statuses, 2)
	assert.Equal(t, "sync", statuses[0].Name)
	assert.NotNil(t, statuses[0].LastRunAt)
	assert.Equal(t, intPtr(5), statuses[0].LastExitCode)
	assert.Equal(t, 2, statuses[0].ConsecutiveFailures)
	require.NotNil(t, statuses[0].NextRunAt)
	assert.WithinDuration(t, time.Now().Add(time.Hour), *statuses[0].NextRunAt, time.Minute)

	assert.Equal(t, "idle", statuses[1].Name)
	assert.Equal(t, HookStatus{}, statuses[1].HookStatus)
	require.NotNil(t, statuses[1].NextRunAt)
	assert.WithinDuration(t, time.Now().Add(2*time.Hour), *statuses[1].NextRunAt, time.Minute)

	require.NoError(t, os.WriteFile(recovered, nil, 0o600))
	manager.run(sync)
	assert.Equal(t, intPtr(0), manager.Status()[0].LastExitCode)
	assert.Zero(t, manager.Status()[0].ConsecutiveFailures)
}

func TestPeriodicStatusIgnoresRunCanceledDuringShutdown(t *testing.T) {
	started := filepath.Join(t.TempDir(), "started")
	hook := PeriodicHook{
		Name: "sync", Schedule: "@every 1h",
		Command: []string{"sh", "-c", `touch "$1"; sleep 10`, "_", started},
	}
	manager, err := StartPeriodic(&Config{Periodic: []PeriodicHook{hook}})
	require.NoError(t, err)

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		manager.run(hook)
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	manager.Stop()
	<-finished

	assert.Equal(t, HookStatus{}, manager.Status()[0].HookStatus)
}

func TestPeriodicStatusOmitsNextRunOfDisabledHook(t *testing.T) {
	manager, err := StartPeriodic(&Config{Periodic: []PeriodicHook{
		{Name: "sync", Schedule: "@every 1h", Command: []string{"true"}},
	}})
	require.NoError(t, err)
	defer manager.Stop()

	manager.cron.Remove(manager.entryIDs["sync"])

	raw, err := json.Marshal(manager.Status())
	require.NoError(t, err)
	assert.JSONEq(t, `[{"name":"sync","consecutiveFailures":0}]`, string(raw))
}

func intPtr(value int) *int { return &value }
