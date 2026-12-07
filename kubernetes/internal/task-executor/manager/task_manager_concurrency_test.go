// Copyright 2025 The OpenSandbox Authors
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

package manager

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/klog/v2"

	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/config"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/runtime"
	store "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/storage"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/types"
	api "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"
)

// barrierScriptedExecutor provides deterministic barrier-synchronized hooks
// across preStart, main-process start, post-Start return, and Stop.
type barrierScriptedExecutor struct {
	mu               sync.Mutex
	preStartCalls    int
	mainStartedCalls int
	stopCalls        int
	inspectStates    map[string]*types.Status

	onPreStart   func(ctx context.Context, task *types.Task) error
	onAfterStart func(task *types.Task)
	onStop       func(ctx context.Context, task *types.Task) error
}

func newBarrierScriptedExecutor() *barrierScriptedExecutor {
	return &barrierScriptedExecutor{
		inspectStates: make(map[string]*types.Status),
	}
}

func (e *barrierScriptedExecutor) Start(ctx context.Context, task *types.Task) error {
	if err := ctx.Err(); err != nil {
		return &types.StartError{
			Reason:  types.ReasonProcessStartFailed,
			Message: err.Error(),
		}
	}

	e.mu.Lock()
	e.preStartCalls++
	preStartHook := e.onPreStart
	afterStartHook := e.onAfterStart
	e.mu.Unlock()

	if preStartHook != nil {
		if err := preStartHook(ctx, task); err != nil {
			return &types.StartError{
				Reason:  types.ReasonPreStartHookFailed,
				Message: fmt.Sprintf("preStart hook failed: %v", err),
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return &types.StartError{
			Reason:  types.ReasonPreStartHookFailed,
			Message: fmt.Sprintf("start canceled: %v", err),
		}
	}

	now := time.Now()
	e.mu.Lock()
	e.mainStartedCalls++
	e.inspectStates[task.Name] = &types.Status{
		State: types.TaskStateRunning,
		SubStatuses: []types.SubStatus{{
			Reason:    "Running",
			StartedAt: &now,
		}},
	}
	e.mu.Unlock()

	if afterStartHook != nil {
		afterStartHook(task)
	}
	return nil
}

func (e *barrierScriptedExecutor) Inspect(_ context.Context, task *types.Task) (*types.Status, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if st, ok := e.inspectStates[task.Name]; ok {
		cp := *st
		cp.SubStatuses = append([]types.SubStatus(nil), st.SubStatuses...)
		return &cp, nil
	}
	return &types.Status{
		State:       types.TaskStatePending,
		SubStatuses: []types.SubStatus{{Reason: "Pending"}},
	}, nil
}

func (e *barrierScriptedExecutor) Stop(ctx context.Context, task *types.Task) error {
	e.mu.Lock()
	e.stopCalls++
	stopHook := e.onStop
	e.mu.Unlock()

	if stopHook != nil {
		if err := stopHook(ctx, task); err != nil {
			return err
		}
	}

	now := time.Now()
	e.mu.Lock()
	e.inspectStates[task.Name] = &types.Status{
		State: types.TaskStateFailed,
		SubStatuses: []types.SubStatus{{
			Reason:     "Killed",
			ExitCode:   137,
			FinishedAt: &now,
		}},
	}
	e.mu.Unlock()
	return nil
}

func (e *barrierScriptedExecutor) counts() (preStarts, mainStarts, stops int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.preStartCalls, e.mainStartedCalls, e.stopCalls
}

func setupBarrierTestManager(t *testing.T, exec runtime.Executor) (*taskManager, store.TaskStore) {
	t.Helper()
	cfg := &config.Config{
		DataDir:           t.TempDir(),
		EnableSidecarMode: false,
		ReconcileInterval: time.Hour,
	}
	taskStore, err := store.NewFileStore(cfg.DataDir)
	require.NoError(t, err)
	mgrIface, err := NewTaskManager(cfg, taskStore, exec)
	require.NoError(t, err)
	return mgrIface.(*taskManager), taskStore
}

// assertCompletesBeforeBarrierRelease deterministically proves fn completes
// without blocking on an unclosed barrier channel, using a generous 2s timeout
// purely for deadlock detection rather than fragile wall-clock latency bounds.
func assertCompletesBeforeBarrierRelease(t *testing.T, desc string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s deadlocked/blocked while startup barrier remained held", desc)
	}
}

// Schedule 1: Task T1 blocks inside preStart on an unclosed barrier -> concurrent
// Get(T1) and List() complete deterministically before releasePreStart is closed,
// single-active-task exclusivity is enforced, and releasing preStart transitions T1 to Running.
func TestTaskManager_Schedule1_GetAndListNonBlockingDuringPreStart(t *testing.T) {
	ctx := context.Background()
	exec := newBarrierScriptedExecutor()

	preStartEntered := make(chan struct{})
	releasePreStart := make(chan struct{})
	exec.onPreStart = func(hookCtx context.Context, _ *types.Task) error {
		close(preStartEntered)
		select {
		case <-releasePreStart:
			return nil
		case <-hookCtx.Done():
			return hookCtx.Err()
		}
	}

	mgr, _ := setupBarrierTestManager(t, exec)

	t1 := &types.Task{
		Name:    "task-1",
		Process: &api.Process{Command: []string{"echo", "t1"}},
	}

	type createResult struct {
		task *types.Task
		err  error
	}
	createDone := make(chan createResult, 1)
	go func() {
		created, err := mgr.Create(ctx, t1)
		createDone <- createResult{task: created, err: err}
	}()

	<-preStartEntered

	// Get(T1) must complete while releasePreStart is still unclosed.
	var (
		got *types.Task
		err error
	)
	assertCompletesBeforeBarrierRelease(t, "Get(T1) during blocked preStart", func() {
		got, err = mgr.Get(ctx, "task-1")
	})
	require.NoError(t, err)
	assert.Equal(t, "task-1", got.Name)
	assert.Equal(t, types.TaskStatePending, got.Status.State)

	// List() must complete while releasePreStart is still unclosed.
	var listed []*types.Task
	assertCompletesBeforeBarrierRelease(t, "List() during blocked preStart", func() {
		listed, err = mgr.List(ctx)
	})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, "task-1", listed[0].Name)
	assert.Equal(t, types.TaskStatePending, listed[0].Status.State)

	// Duplicate Create(T1) and second active task Create(T2) must fail immediately
	// while releasePreStart is still unclosed.
	assertCompletesBeforeBarrierRelease(t, "duplicate Create(T1) during blocked preStart", func() {
		_, err = mgr.Create(ctx, t1)
	})
	require.ErrorContains(t, err, "already exists")

	assertCompletesBeforeBarrierRelease(t, "second active Create(T2) during blocked preStart", func() {
		_, err = mgr.Create(ctx, &types.Task{
			Name:    "task-2",
			Process: &api.Process{Command: []string{"echo", "t2"}},
		})
	})
	require.ErrorContains(t, err, "maximum concurrent tasks")

	// Confirm Create(T1) is still blocked until we release the barrier.
	select {
	case res := <-createDone:
		t.Fatalf("Create(T1) returned before barrier release: %+v", res)
	default:
	}

	close(releasePreStart)
	res := <-createDone
	require.NoError(t, res.err)
	require.NotNil(t, res.task)
	assert.Equal(t, types.TaskStateRunning, res.task.Status.State)

	gotAfter, err := mgr.Get(ctx, "task-1")
	require.NoError(t, err)
	assert.Equal(t, types.TaskStateRunning, gotAfter.Status.State)
}

// Schedule 2: Controller calls Sync([T1]) while T1 is mid-preStart -> does NOT
// spawn a second preStart or block on releasePreStart; once preStart releases,
// T1 transitions cleanly to Running.
func TestTaskManager_Schedule2_SyncIdempotentDuringPreStart(t *testing.T) {
	ctx := context.Background()
	exec := newBarrierScriptedExecutor()

	var preStartEnteredOnce sync.Once
	preStartEntered := make(chan struct{})
	releasePreStart := make(chan struct{})
	exec.onPreStart = func(hookCtx context.Context, _ *types.Task) error {
		preStartEnteredOnce.Do(func() { close(preStartEntered) })
		select {
		case <-releasePreStart:
			return nil
		case <-hookCtx.Done():
			return hookCtx.Err()
		}
	}

	mgr, _ := setupBarrierTestManager(t, exec)

	t1 := &types.Task{
		Name:    "sync-task-1",
		Process: &api.Process{Command: []string{"sleep", "10"}},
	}

	type syncResult struct {
		tasks []*types.Task
		err   error
	}
	firstSyncDone := make(chan syncResult, 1)
	go func() {
		tasks, err := mgr.Sync(ctx, []*types.Task{t1})
		firstSyncDone <- syncResult{tasks: tasks, err: err}
	}()

	<-preStartEntered

	// Second controller poll arrives while T1 is still blocked on unclosed releasePreStart.
	var (
		polledTasks []*types.Task
		err         error
	)
	assertCompletesBeforeBarrierRelease(t, "idempotent Sync([T1]) during blocked preStart", func() {
		polledTasks, err = mgr.Sync(ctx, []*types.Task{t1})
	})
	require.NoError(t, err)
	require.Len(t, polledTasks, 1)
	assert.Equal(t, "sync-task-1", polledTasks[0].Name)
	assert.Equal(t, types.TaskStatePending, polledTasks[0].Status.State)

	preStarts, mainStarts, _ := exec.counts()
	assert.Equal(t, 1, preStarts, "Sync([T1]) must not start a duplicate preStart")
	assert.Equal(t, 0, mainStarts, "main process must not start until preStart completes")

	close(releasePreStart)
	firstRes := <-firstSyncDone
	require.NoError(t, firstRes.err)
	require.Len(t, firstRes.tasks, 1)
	assert.Equal(t, types.TaskStateRunning, firstRes.tasks[0].Status.State)

	preStarts, mainStarts, stops := exec.counts()
	assert.Equal(t, 1, preStarts)
	assert.Equal(t, 1, mainStarts)
	assert.Equal(t, 0, stops)
}

// Schedule 3: Delete(T1) arrives while preStart is blocked -> startCtx cancels
// preStart immediately, Delete returns before preStart even exits, main process
// NEVER starts, postStop runs if configured, and subsequent Create(T2) succeeds cleanly.
func TestTaskManager_Schedule3_DeleteInterruptsInFlightPreStart(t *testing.T) {
	t.Run("barrier executor without postStop", func(t *testing.T) {
		ctx := context.Background()
		exec := newBarrierScriptedExecutor()

		preStartEntered := make(chan struct{})
		preStartCanceled := make(chan struct{})
		allowPreStartExit := make(chan struct{})
		exec.onPreStart = func(hookCtx context.Context, task *types.Task) error {
			if task.Name == "task-1" {
				close(preStartEntered)
				<-hookCtx.Done()
				close(preStartCanceled)
				<-allowPreStartExit
				return hookCtx.Err()
			}
			return nil
		}

		mgr, taskStore := setupBarrierTestManager(t, exec)

		createErrCh := make(chan error, 1)
		go func() {
			_, err := mgr.Create(ctx, &types.Task{
				Name:    "task-1",
				Process: &api.Process{Command: []string{"echo", "never-runs"}},
			})
			createErrCh <- err
		}()

		<-preStartEntered

		// Delete(T1) must return while preStart is still held at allowPreStartExit.
		var delErr error
		assertCompletesBeforeBarrierRelease(t, "Delete(T1) during blocked preStart", func() {
			delErr = mgr.Delete(ctx, "task-1")
		})
		require.NoError(t, delErr)

		select {
		case <-preStartCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("Delete(T1) did not cancel startCtx immediately")
		}

		// Slot is released immediately on Delete(T1) even before T1's preStart goroutine exits:
		// Create(T2) succeeds cleanly while allowPreStartExit is still unclosed!
		var (
			createdT2 *types.Task
			err       error
		)
		assertCompletesBeforeBarrierRelease(t, "Create(T2) while canceled T1 preStart has not exited", func() {
			createdT2, err = mgr.Create(ctx, &types.Task{
				Name:    "task-2",
				Process: &api.Process{Command: []string{"echo", "runs"}},
			})
		})
		require.NoError(t, err)
		assert.Equal(t, types.TaskStateRunning, createdT2.Status.State)

		close(allowPreStartExit)
		createT1Err := <-createErrCh
		require.Error(t, createT1Err)

		preStarts, mainStarts, stops := exec.counts()
		assert.Equal(t, 2, preStarts, "both T1 and T2 entered preStart")
		assert.Equal(t, 1, mainStarts, "T1 main process must NEVER start; only T2 started")
		assert.Equal(t, 0, stops, "T1 had no main process and no postStop")

		_, err = mgr.Get(ctx, "task-1")
		require.Error(t, err, "canceled T1 should be cleaned up from manager")
		_, err = taskStore.Get(ctx, "task-1")
		require.Error(t, err, "canceled T1 should be cleaned up from store")
	})

	t.Run("real process executor with postStop hook", func(t *testing.T) {
		skipIfBinaryMissing(t, "sh")

		ctx := context.Background()
		cfg := &config.Config{
			DataDir:           t.TempDir(),
			EnableSidecarMode: false,
			ReconcileInterval: time.Hour,
		}
		taskStore, err := store.NewFileStore(cfg.DataDir)
		require.NoError(t, err)
		procExec, err := runtime.NewProcessExecutor(cfg)
		require.NoError(t, err)
		mgrIface, err := NewTaskManager(cfg, taskStore, procExec)
		require.NoError(t, err)
		mgr := mgrIface.(*taskManager)

		readyMarker := filepath.Join(cfg.DataDir, "t1-prestart-ready")
		mainMarker := filepath.Join(cfg.DataDir, "t1-main-ran")
		postStopMarker := filepath.Join(cfg.DataDir, "t1-poststop-ran")

		createErrCh := make(chan error, 1)
		go func() {
			_, createErr := mgr.Create(ctx, &types.Task{
				Name: "task-1",
				Process: &api.Process{
					Command: []string{"/bin/sh", "-c", "echo ran > " + mainMarker},
					Lifecycle: &api.ProcessLifecycle{
						PreStart: &api.LifecycleHandler{
							Exec: &api.ExecAction{
								Command: []string{"/bin/sh", "-c", ": > " + readyMarker + " && sleep 60"},
							},
						},
						PostStop: &api.LifecycleHandler{
							Exec: &api.ExecAction{
								Command: []string{"/bin/sh", "-c", "echo poststop > " + postStopMarker},
							},
						},
					},
				},
			})
			createErrCh <- createErr
		}()

		require.Eventually(t, func() bool {
			_, statErr := os.Stat(readyMarker)
			return statErr == nil
		}, 5*time.Second, 5*time.Millisecond)

		// Delete via Sync([]) (matching controller release path) while preStart is running.
		_, err = mgr.Sync(ctx, []*types.Task{})
		require.NoError(t, err)

		select {
		case createErr := <-createErrCh:
			require.Error(t, createErr)
		case <-time.After(15 * time.Second):
			t.Fatal("Create(T1) did not abort promptly after Sync([]) cancellation")
		}

		_, mainStatErr := os.Stat(mainMarker)
		assert.True(t, os.IsNotExist(mainStatErr), "T1 main process must NEVER start")

		postStopData, err := os.ReadFile(postStopMarker)
		require.NoError(t, err, "postStop hook must still execute on deletion")
		assert.Contains(t, string(postStopData), "poststop")

		// Subsequent Create(T2) succeeds cleanly.
		createdT2, err := mgr.Create(ctx, &types.Task{
			Name:    "task-2",
			Process: &api.Process{Command: []string{"echo", "t2-ok"}},
		})
		require.NoError(t, err)
		assert.Equal(t, "task-2", createdT2.Name)
		require.Eventually(t, func() bool {
			st, inspectErr := procExec.Inspect(ctx, createdT2)
			return inspectErr == nil && st.State == types.TaskStateSucceeded
		}, 2*time.Second, 10*time.Millisecond)
	})
}

type postStartBarrierExecutor struct {
	inner      runtime.Executor
	onPostStar func(task *types.Task)
}

func (e *postStartBarrierExecutor) Start(ctx context.Context, task *types.Task) error {
	err := e.inner.Start(ctx, task)
	if err == nil && e.onPostStar != nil {
		e.onPostStar(task)
	}
	return err
}

func (e *postStartBarrierExecutor) Inspect(ctx context.Context, task *types.Task) (*types.Status, error) {
	return e.inner.Inspect(ctx, task)
}

func (e *postStartBarrierExecutor) Stop(ctx context.Context, task *types.Task) error {
	return e.inner.Stop(ctx, task)
}

// Schedule 4: Barrier right after runtime.Start succeeds before re-acquiring
// m.mu -> Delete(T1) runs in between -> post-Start check stops and cleans up
// the newly started OS process with zero orphan process or stuck slot.
func TestTaskManager_Schedule4_DeleteRacesRightAfterRuntimeStartSucceeds(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	ctx := context.Background()
	cfg := &config.Config{
		DataDir:           t.TempDir(),
		EnableSidecarMode: false,
		ReconcileInterval: time.Hour,
	}
	taskStore, err := store.NewFileStore(cfg.DataDir)
	require.NoError(t, err)
	procExec, err := runtime.NewProcessExecutor(cfg)
	require.NoError(t, err)

	var postStartOnce sync.Once
	postStartReached := make(chan struct{})
	releasePostStart := make(chan struct{})
	postStopMarker := filepath.Join(cfg.DataDir, "schedule4-poststop")

	wrappedExec := &postStartBarrierExecutor{
		inner: procExec,
		onPostStar: func(task *types.Task) {
			if task.Name == "race-task-1" {
				postStartOnce.Do(func() {
					close(postStartReached)
					<-releasePostStart
				})
			}
		},
	}

	mgrIface, err := NewTaskManager(cfg, taskStore, wrappedExec)
	require.NoError(t, err)
	mgr := mgrIface.(*taskManager)

	createErrCh := make(chan error, 1)
	go func() {
		_, createErr := mgr.Create(ctx, &types.Task{
			Name: "race-task-1",
			Process: &api.Process{
				Command: []string{"sleep", "60"},
				Lifecycle: &api.ProcessLifecycle{
					PostStop: &api.LifecycleHandler{
						Exec: &api.ExecAction{
							Command: []string{"/bin/sh", "-c", "echo cleaned > " + postStopMarker},
						},
					},
				},
			},
		})
		createErrCh <- createErr
	}()

	<-postStartReached

	// Record the real OS PID spawned by runtime.Start before Delete runs.
	pidBytes, err := os.ReadFile(filepath.Join(cfg.DataDir, "race-task-1", "pid"))
	require.NoError(t, err)
	spawnedPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	require.NoError(t, err)
	require.Greater(t, spawnedPID, 0)
	require.NoError(t, syscall.Kill(spawnedPID, 0), "spawned process should be alive at post-Start barrier")

	// Delete(T1) runs while Create(T1) is paused between runtime.Start and m.mu re-acquire
	// (releasePostStart is still unclosed).
	var delErr error
	assertCompletesBeforeBarrierRelease(t, "Delete(race-task-1) at post-Start barrier", func() {
		delErr = mgr.Delete(ctx, "race-task-1")
	})
	require.NoError(t, delErr)

	// Release Create(T1) to run its post-Start commit check and cleanup.
	close(releasePostStart)

	select {
	case createErr := <-createErrCh:
		require.ErrorContains(t, createErr, "deleted during startup")
	case <-time.After(15 * time.Second):
		t.Fatal("Create(T1) did not finish post-Start stop/cleanup")
	}

	// Verify zero orphan process, postStop executed, store & manager clean, and slot free.
	require.Eventually(t, func() bool {
		return syscall.Kill(spawnedPID, 0) != nil
	}, 2*time.Second, 10*time.Millisecond, "newly started process must be terminated")

	postStopData, err := os.ReadFile(postStopMarker)
	require.NoError(t, err, "postStop hook must execute when cleaning up post-Start race")
	assert.Contains(t, string(postStopData), "cleaned")

	_, err = mgr.Get(ctx, "race-task-1")
	require.Error(t, err, "race-task-1 must be removed from manager")
	_, err = taskStore.Get(ctx, "race-task-1")
	require.Error(t, err, "race-task-1 must be removed from store")
	assert.Equal(t, 0, activeTaskCount(mgr))

	// Same-name recreation and new task creation must both succeed cleanly.
	recreated, err := mgr.Create(ctx, &types.Task{
		Name:    "race-task-1",
		Process: &api.Process{Command: []string{"echo", "reborn"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "race-task-1", recreated.Name)
	require.Eventually(t, func() bool {
		st, inspectErr := procExec.Inspect(ctx, recreated)
		return inspectErr == nil && st.State == types.TaskStateSucceeded
	}, 2*time.Second, 10*time.Millisecond)
}

type failingCreateStore struct {
	store.TaskStore
	failTask string
}

func (s *failingCreateStore) Create(ctx context.Context, task *types.Task) error {
	if task != nil && task.Name == s.failTask {
		return fmt.Errorf("simulated disk write failure")
	}
	return s.TaskStore.Create(ctx, task)
}

func TestTaskManager_StoreCreateFailureRollsBackReservation(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{
		DataDir:           t.TempDir(),
		EnableSidecarMode: false,
		ReconcileInterval: time.Hour,
	}
	baseStore, err := store.NewFileStore(cfg.DataDir)
	require.NoError(t, err)
	wrappedStore := &failingCreateStore{TaskStore: baseStore, failTask: "fail-persist"}
	exec := newBarrierScriptedExecutor()

	mgrIface, err := NewTaskManager(cfg, wrappedStore, exec)
	require.NoError(t, err)
	mgr := mgrIface.(*taskManager)

	_, err = mgr.Create(ctx, &types.Task{
		Name:    "fail-persist",
		Process: &api.Process{Command: []string{"echo", "x"}},
	})
	require.ErrorContains(t, err, "failed to persist task")
	assert.Equal(t, 0, activeTaskCount(mgr))

	_, err = mgr.Get(ctx, "fail-persist")
	require.Error(t, err)

	created, err := mgr.Create(ctx, &types.Task{
		Name:    "succeeds-next",
		Process: &api.Process{Command: []string{"echo", "ok"}},
	})
	require.NoError(t, err)
	assert.Equal(t, types.TaskStateRunning, created.Status.State)
}

func TestTaskManager_SyncReplacesInFlightPreStartTask(t *testing.T) {
	ctx := context.Background()
	exec := newBarrierScriptedExecutor()

	t1Entered := make(chan struct{})
	t1Canceled := make(chan struct{})
	allowT1Exit := make(chan struct{})
	exec.onPreStart = func(hookCtx context.Context, task *types.Task) error {
		if task.Name == "task-1" {
			close(t1Entered)
			<-hookCtx.Done()
			close(t1Canceled)
			<-allowT1Exit
			return hookCtx.Err()
		}
		return nil
	}

	mgr, _ := setupBarrierTestManager(t, exec)

	t1Done := make(chan error, 1)
	go func() {
		_, err := mgr.Sync(ctx, []*types.Task{{
			Name:    "task-1",
			Process: &api.Process{Command: []string{"sleep", "30"}},
		}})
		t1Done <- err
	}()

	<-t1Entered

	// Sync([task-2]) cancels task-1's preStart and starts task-2 without waiting
	// for task-1's blocked preStart goroutine (allowT1Exit remains unclosed).
	var (
		tasks []*types.Task
		err   error
	)
	assertCompletesBeforeBarrierRelease(t, "replacement Sync([task-2]) while task-1 preStart held", func() {
		tasks, err = mgr.Sync(ctx, []*types.Task{{
			Name:    "task-2",
			Process: &api.Process{Command: []string{"echo", "t2"}},
		}})
	})
	require.NoError(t, err)

	select {
	case <-t1Canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("Sync([task-2]) did not cancel task-1 startCtx")
	}
	close(allowT1Exit)
	require.Error(t, <-t1Done)

	var foundT2 bool
	for _, item := range tasks {
		if item.Name == "task-2" {
			foundT2 = true
			assert.Equal(t, types.TaskStateRunning, item.Status.State)
		}
	}
	assert.True(t, foundT2, "task-2 must be running after replacement Sync")

	_, mainStarts, _ := exec.counts()
	assert.Equal(t, 1, mainStarts, "only task-2 main process should have started")
}

func TestTaskManager_StopCancelsInFlightPreStart(t *testing.T) {
	ctx := context.Background()
	exec := newBarrierScriptedExecutor()

	entered := make(chan struct{})
	canceled := make(chan struct{})
	exec.onPreStart = func(hookCtx context.Context, _ *types.Task) error {
		close(entered)
		<-hookCtx.Done()
		close(canceled)
		return hookCtx.Err()
	}

	mgr, _ := setupBarrierTestManager(t, exec)
	mgr.Start(ctx)

	errCh := make(chan error, 1)
	go func() {
		_, err := mgr.Create(ctx, &types.Task{
			Name:    "stop-inflight",
			Process: &api.Process{Command: []string{"echo", "never"}},
		})
		errCh <- err
	}()

	<-entered
	mgr.Stop()

	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("Stop() should cancel in-flight preStart")
	}
	require.Error(t, <-errCh)
}

func TestTaskManager_CanceledStartupStopFailureRetainsTaskForReconcile(t *testing.T) {
	t.Run("postStop failure records PostStopHookFailed and retains deleting task", func(t *testing.T) {
		ctx := context.Background()
		exec := newBarrierScriptedExecutor()

		entered := make(chan struct{})
		exec.onPreStart = func(hookCtx context.Context, _ *types.Task) error {
			close(entered)
			<-hookCtx.Done()
			return hookCtx.Err()
		}
		exec.onStop = func(_ context.Context, _ *types.Task) error {
			return &types.StopError{
				Reason:  types.ReasonPostStopHookFailed,
				Message: "postStop hook failed: upload error",
			}
		}

		mgr, taskStore := setupBarrierTestManager(t, exec)

		createErrCh := make(chan error, 1)
		go func() {
			_, err := mgr.Create(ctx, &types.Task{
				Name: "cancel-poststop-fail",
				Process: &api.Process{
					Command: []string{"echo", "never"},
					Lifecycle: &api.ProcessLifecycle{
						PostStop: &api.LifecycleHandler{
							Exec: &api.ExecAction{Command: []string{"false"}},
						},
					},
				},
			})
			createErrCh <- err
		}()

		<-entered
		require.NoError(t, mgr.Delete(ctx, "cancel-poststop-fail"))
		require.Error(t, <-createErrCh)

		// When Stop fails with PostStopHookFailed, the task must NOT be deleted immediately;
		// it must retain DeletionTimestamp and record PostStopHookFailed for reconcileTasks.
		got, err := mgr.Get(ctx, "cancel-poststop-fail")
		require.NoError(t, err)
		require.NotNil(t, got.DeletionTimestamp)
		assert.Equal(t, types.TaskStateFailed, got.Status.State)
		require.NotEmpty(t, got.Status.SubStatuses)
		assert.Equal(t, types.ReasonPostStopHookFailed, got.Status.SubStatuses[0].Reason)

		persisted, err := taskStore.Get(ctx, "cancel-poststop-fail")
		require.NoError(t, err)
		require.NotNil(t, persisted.DeletionTimestamp)
		assert.Equal(t, types.TaskStateFailed, persisted.Status.State)

		// Next reconcile finalizes deletion without rerunning postStop.
		mgr.reconcileTasks(ctx)
		_, err = mgr.Get(ctx, "cancel-poststop-fail")
		require.Error(t, err)
		_, _, stops := exec.counts()
		assert.Equal(t, 1, stops, "failed postStop must not be re-executed")
	})

	t.Run("process stop failure after Start keeps active status so reconcile retries Stop", func(t *testing.T) {
		ctx := context.Background()
		exec := newBarrierScriptedExecutor()

		postStartReached := make(chan struct{})
		releasePostStart := make(chan struct{})
		exec.onAfterStart = func(_ *types.Task) {
			close(postStartReached)
			<-releasePostStart
		}

		var stopAttempts atomic.Int32
		retryStopDone := make(chan struct{})
		exec.onStop = func(_ context.Context, _ *types.Task) error {
			if stopAttempts.Add(1) == 1 {
				return &types.StopError{
					Reason:  types.ReasonProcessStopFailed,
					Message: "failed to stop main process: transient error",
				}
			}
			close(retryStopDone)
			return nil
		}

		mgr, taskStore := setupBarrierTestManager(t, exec)

		createErrCh := make(chan error, 1)
		go func() {
			_, err := mgr.Create(ctx, &types.Task{
				Name:    "cancel-procstop-fail",
				Process: &api.Process{Command: []string{"sleep", "60"}},
			})
			createErrCh <- err
		}()

		<-postStartReached
		require.NoError(t, mgr.Delete(ctx, "cancel-procstop-fail"))
		close(releasePostStart)
		require.Error(t, <-createErrCh)

		// Process is still Running because Stop #1 failed: must NOT be deleted or orphaned!
		got, err := mgr.Get(ctx, "cancel-procstop-fail")
		require.NoError(t, err)
		require.NotNil(t, got.DeletionTimestamp)
		assert.Equal(t, types.TaskStateRunning, got.Status.State)

		persisted, err := taskStore.Get(ctx, "cancel-procstop-fail")
		require.NoError(t, err)
		require.NotNil(t, persisted.DeletionTimestamp)

		// Reconcile observes non-terminal Running + DeletionTimestamp != nil and retries Stop.
		mgr.reconcileTasks(ctx)
		select {
		case <-retryStopDone:
		case <-time.After(time.Second):
			t.Fatal("expected reconcileTasks to retry Stop after initial ProcessStopFailed")
		}

		require.Eventually(t, func() bool {
			mgr.reconcileTasks(ctx)
			_, getErr := mgr.Get(ctx, "cancel-procstop-fail")
			return getErr != nil
		}, time.Second, 10*time.Millisecond)
		assert.Equal(t, int32(2), stopAttempts.Load())
	})
}

type barrierCreateStore struct {
	store.TaskStore
	onCreate func(task *types.Task)
}

func (s *barrierCreateStore) Create(ctx context.Context, task *types.Task) error {
	err := s.TaskStore.Create(ctx, task)
	if err == nil && s.onCreate != nil {
		s.onCreate(task)
	}
	return err
}

func TestTaskManager_DeleteDuringPreStartPersistsDeletionTimestampBeforePostStop(t *testing.T) {
	t.Run("Delete during preStart persists DeletionTimestamp on disk before postStop blocks", func(t *testing.T) {
		ctx := context.Background()
		exec := newBarrierScriptedExecutor()

		preStartEntered := make(chan struct{})
		postStopEntered := make(chan struct{})
		releasePostStop := make(chan struct{})

		exec.onPreStart = func(hookCtx context.Context, _ *types.Task) error {
			close(preStartEntered)
			<-hookCtx.Done()
			return hookCtx.Err()
		}
		exec.onStop = func(_ context.Context, _ *types.Task) error {
			close(postStopEntered)
			<-releasePostStop
			return nil
		}

		cfg := &config.Config{
			DataDir:           t.TempDir(),
			EnableSidecarMode: false,
			ReconcileInterval: time.Hour,
		}
		taskStore, err := store.NewFileStore(cfg.DataDir)
		require.NoError(t, err)
		mgrIface, err := NewTaskManager(cfg, taskStore, exec)
		require.NoError(t, err)
		mgr := mgrIface.(*taskManager)

		createErrCh := make(chan error, 1)
		go func() {
			_, createErr := mgr.Create(ctx, &types.Task{
				Name: "crash-safe-del",
				Process: &api.Process{
					Command: []string{"echo", "never"},
					Lifecycle: &api.ProcessLifecycle{
						PostStop: &api.LifecycleHandler{
							Exec: &api.ExecAction{Command: []string{"true"}},
						},
					},
				},
			})
			createErrCh <- createErr
		}()

		<-preStartEntered
		require.NoError(t, mgr.Delete(ctx, "crash-safe-del"))

		// Wait until cleanup is blocked mid-postStop (crash window).
		<-postStopEntered

		// Verify DeletionTimestamp is ALREADY persisted in task.json on disk!
		onDisk, err := taskStore.Get(ctx, "crash-safe-del")
		require.NoError(t, err)
		require.NotNil(t, onDisk.DeletionTimestamp,
			"DeletionTimestamp must be persisted on disk before postStop finishes")

		// Simulate crash recovery from a snapshot of DataDir while postStop was in flight.
		recoveredDir := t.TempDir()
		rawJSON, err := os.ReadFile(filepath.Join(cfg.DataDir, "crash-safe-del", "task.json"))
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Join(recoveredDir, "crash-safe-del"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(recoveredDir, "crash-safe-del", "task.json"), rawJSON, 0644))

		recStore, err := store.NewFileStore(recoveredDir)
		require.NoError(t, err)
		recExec := newFakeExecutor()
		recMgrIface, err := NewTaskManager(&config.Config{DataDir: recoveredDir, ReconcileInterval: time.Hour}, recStore, recExec)
		require.NoError(t, err)
		recMgr := recMgrIface.(*taskManager)
		require.NoError(t, recMgr.recoverTasks(ctx))
		assert.Equal(t, 0, activeTaskCount(recMgr), "recovered deleted task must not count as active")
		recTask, err := recMgr.Get(ctx, "crash-safe-del")
		require.NoError(t, err)
		require.NotNil(t, recTask.DeletionTimestamp)

		close(releasePostStop)
		require.Error(t, <-createErrCh)

		_, err = taskStore.Get(ctx, "crash-safe-del")
		require.Error(t, err, "task should be deleted from store once postStop completes")
	})

	t.Run("Delete racing during store.Create skips Start and persists DeletionTimestamp before postStop", func(t *testing.T) {
		ctx := context.Background()
		exec := newBarrierScriptedExecutor()

		storeCreated := make(chan struct{})
		releaseStoreCreate := make(chan struct{})
		postStopEntered := make(chan struct{})
		releasePostStop := make(chan struct{})

		exec.onStop = func(_ context.Context, _ *types.Task) error {
			close(postStopEntered)
			<-releasePostStop
			return nil
		}

		cfg := &config.Config{
			DataDir:           t.TempDir(),
			EnableSidecarMode: false,
			ReconcileInterval: time.Hour,
		}
		baseStore, err := store.NewFileStore(cfg.DataDir)
		require.NoError(t, err)
		wrappedStore := &barrierCreateStore{
			TaskStore: baseStore,
			onCreate: func(task *types.Task) {
				if task.Name == "del-during-store-create" {
					close(storeCreated)
					<-releaseStoreCreate
				}
			},
		}
		mgrIface, err := NewTaskManager(cfg, wrappedStore, exec)
		require.NoError(t, err)
		mgr := mgrIface.(*taskManager)

		createErrCh := make(chan error, 1)
		go func() {
			_, createErr := mgr.Create(ctx, &types.Task{
				Name: "del-during-store-create",
				Process: &api.Process{
					Command: []string{"echo", "never"},
					Lifecycle: &api.ProcessLifecycle{
						PostStop: &api.LifecycleHandler{
							Exec: &api.ExecAction{Command: []string{"true"}},
						},
					},
				},
			})
			createErrCh <- createErr
		}()

		<-storeCreated
		// Delete arrives before attempt.persisted is flipped to true!
		require.NoError(t, mgr.Delete(ctx, "del-during-store-create"))
		close(releaseStoreCreate)

		<-postStopEntered
		preStarts, mainStarts, _ := exec.counts()
		assert.Equal(t, 0, preStarts, "executor.Start must be skipped when deleted during store.Create")
		assert.Equal(t, 0, mainStarts)

		onDisk, err := baseStore.Get(ctx, "del-during-store-create")
		require.NoError(t, err)
		require.NotNil(t, onDisk.DeletionTimestamp,
			"DeletionTimestamp must be persisted on disk before postStop runs")

		close(releasePostStop)
		require.Error(t, <-createErrCh)
	})
}

type failOnceDeleteStore struct {
	store.TaskStore
	failOnce atomic.Bool
}

func (s *failOnceDeleteStore) Delete(ctx context.Context, name string) error {
	if s.failOnce.CompareAndSwap(true, false) {
		return fmt.Errorf("injected transient store.Delete failure for %s", name)
	}
	return s.TaskStore.Delete(ctx, name)
}

func TestTaskManager_CanceledStartupStoreDeleteFailurePersistsPostStopCompletedAcrossRecovery(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()

	baseStore, err := store.NewFileStore(dataDir)
	require.NoError(t, err)
	wrappedStore := &failOnceDeleteStore{TaskStore: baseStore}
	wrappedStore.failOnce.Store(true)

	exec := newBarrierScriptedExecutor()
	preStartEntered := make(chan struct{})
	var postStopRuns atomic.Int32
	exec.onPreStart = func(hookCtx context.Context, _ *types.Task) error {
		close(preStartEntered)
		<-hookCtx.Done()
		return hookCtx.Err()
	}
	exec.onStop = func(_ context.Context, _ *types.Task) error {
		postStopRuns.Add(1)
		return nil
	}

	mgrIface, err := NewTaskManager(&config.Config{
		DataDir:           dataDir,
		EnableSidecarMode: false,
		ReconcileInterval: time.Hour,
	}, wrappedStore, exec)
	require.NoError(t, err)
	mgr := mgrIface.(*taskManager)

	createErrCh := make(chan error, 1)
	go func() {
		_, createErr := mgr.Create(ctx, &types.Task{
			Name: "cancel-del-fail-recover",
			Process: &api.Process{
				Command: []string{"echo", "never"},
				Lifecycle: &api.ProcessLifecycle{
					PostStop: &api.LifecycleHandler{
						Exec: &api.ExecAction{Command: []string{"true"}},
					},
				},
			},
		})
		createErrCh <- createErr
	}()

	<-preStartEntered
	require.NoError(t, mgr.Delete(ctx, "cancel-del-fail-recover"))
	require.Error(t, <-createErrCh)
	assert.Equal(t, int32(1), postStopRuns.Load(), "postStop should run once during canceled startup cleanup")

	// Verify PostStopHookCompleted and terminal Failed status were persisted to disk
	// even though store.Delete failed!
	persisted, err := baseStore.Get(ctx, "cancel-del-fail-recover")
	require.NoError(t, err)
	require.NotNil(t, persisted.DeletionTimestamp)
	assert.Equal(t, types.TaskStateFailed, persisted.Status.State)
	assert.True(t, statusHasPostStopFinished(persisted.Status),
		"PostStopHookCompleted must be persisted on disk when store.Delete fails")

	// Simulate executor restart before reconcile could delete the leftover store entry.
	recExec := newBarrierScriptedExecutor()
	recExec.onStop = func(_ context.Context, _ *types.Task) error {
		postStopRuns.Add(1)
		return nil
	}
	recMgrIface, err := NewTaskManager(&config.Config{
		DataDir:           dataDir,
		EnableSidecarMode: false,
		ReconcileInterval: time.Hour,
	}, wrappedStore, recExec)
	require.NoError(t, err)
	recMgr := recMgrIface.(*taskManager)

	require.NoError(t, recMgr.recoverTasks(ctx))
	recMgr.reconcileTasks(ctx)

	assert.Equal(t, int32(1), postStopRuns.Load(),
		"recovered taskManager must observe persisted PostStopHookCompleted and NOT rerun postStop")
	_, err = recMgr.Get(ctx, "cancel-del-fail-recover")
	require.Error(t, err, "reconcile after recovery should finalize deletion from manager")
	_, err = baseStore.Get(ctx, "cancel-del-fail-recover")
	require.Error(t, err, "reconcile after recovery should finalize deletion from store")
}

type beforeDeleteStore struct {
	store.TaskStore
	onBeforeDelete func(name string)
}

func (s *beforeDeleteStore) Delete(ctx context.Context, name string) error {
	if s.onBeforeDelete != nil {
		s.onBeforeDelete(name)
	}
	return s.TaskStore.Delete(ctx, name)
}

func TestTaskManager_CanceledStartupPersistsTerminalBeforeStoreDelete(t *testing.T) {
	for _, withPostStop := range []bool{false, true} {
		nameSuffix := "no-poststop"
		if withPostStop {
			nameSuffix = "with-poststop"
		}
		t.Run(nameSuffix, func(t *testing.T) {
			ctx := context.Background()
			dataDir := t.TempDir()
			baseStore, err := store.NewFileStore(dataDir)
			require.NoError(t, err)

			var snapshotJSON []byte
			wrappedStore := &beforeDeleteStore{
				TaskStore: baseStore,
				onBeforeDelete: func(name string) {
					raw, readErr := os.ReadFile(filepath.Join(dataDir, name, "task.json"))
					require.NoError(t, readErr)
					snapshotJSON = append([]byte(nil), raw...)
				},
			}

			exec := newBarrierScriptedExecutor()
			preStartEntered := make(chan struct{})
			var postStopRuns atomic.Int32
			exec.onPreStart = func(hookCtx context.Context, _ *types.Task) error {
				close(preStartEntered)
				<-hookCtx.Done()
				return hookCtx.Err()
			}
			exec.onStop = func(_ context.Context, _ *types.Task) error {
				postStopRuns.Add(1)
				return nil
			}

			mgrIface, err := NewTaskManager(&config.Config{
				DataDir:           dataDir,
				EnableSidecarMode: false,
				ReconcileInterval: time.Hour,
			}, wrappedStore, exec)
			require.NoError(t, err)
			mgr := mgrIface.(*taskManager)

			taskName := "pre-delete-crash-" + nameSuffix
			var lifecycle *api.ProcessLifecycle
			if withPostStop {
				lifecycle = &api.ProcessLifecycle{
					PostStop: &api.LifecycleHandler{
						Exec: &api.ExecAction{Command: []string{"true"}},
					},
				}
			}

			createErrCh := make(chan error, 1)
			go func() {
				_, createErr := mgr.Create(ctx, &types.Task{
					Name: taskName,
					Process: &api.Process{
						Command:   []string{"echo", "never"},
						Lifecycle: lifecycle,
					},
				})
				createErrCh <- createErr
			}()

			<-preStartEntered
			require.NoError(t, mgr.Delete(ctx, taskName))
			require.Error(t, <-createErrCh)
			require.NotEmpty(t, snapshotJSON, "expected store.Delete to be invoked after persisting terminal status")

			// Simulate a crash immediately BEFORE store.Delete removed task.json,
			// using an executor whose Inspect returns Pending (no PID/exit file).
			recoveredDir := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(recoveredDir, taskName), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(recoveredDir, taskName, "task.json"), snapshotJSON, 0644))

			recStore, err := store.NewFileStore(recoveredDir)
			require.NoError(t, err)
			onDiskBeforeDelete, err := recStore.Get(ctx, taskName)
			require.NoError(t, err)
			require.NotNil(t, onDiskBeforeDelete.DeletionTimestamp)
			assert.Equal(t, types.TaskStateFailed, onDiskBeforeDelete.Status.State,
				"terminal state must be persisted before store.Delete runs")
			if withPostStop {
				assert.True(t, statusHasPostStopFinished(onDiskBeforeDelete.Status),
					"PostStopHookCompleted must be persisted before store.Delete runs")
			}

			var recStops atomic.Int32
			recExec := newBarrierScriptedExecutor()
			recExec.onStop = func(_ context.Context, _ *types.Task) error {
				recStops.Add(1)
				return nil
			}
			recMgrIface, err := NewTaskManager(&config.Config{
				DataDir:           recoveredDir,
				EnableSidecarMode: false,
				ReconcileInterval: time.Hour,
			}, recStore, recExec)
			require.NoError(t, err)
			recMgr := recMgrIface.(*taskManager)

			require.NoError(t, recMgr.recoverTasks(ctx))
			recMgr.reconcileTasks(ctx)

			assert.Zero(t, recStops.Load(), "recovered task must finalize without repeating Stop/postStop")
			_, err = recMgr.Get(ctx, taskName)
			require.Error(t, err, "recovered task must be removed from manager on first reconcile")
			_, err = recStore.Get(ctx, taskName)
			require.Error(t, err, "recovered task must be removed from store on first reconcile")
		})
	}
}

func TestTaskManager_CrashDuringPreStartAfterDeleteFinalizesOnRecovery(t *testing.T) {
	for _, withPostStop := range []bool{false, true} {
		nameSuffix := "no-poststop"
		if withPostStop {
			nameSuffix = "with-poststop"
		}
		t.Run(nameSuffix, func(t *testing.T) {
			ctx := context.Background()
			recoveredDir := t.TempDir()
			recStore, err := store.NewFileStore(recoveredDir)
			require.NoError(t, err)

			now := time.Now()
			taskName := "crash-mid-prestart-" + nameSuffix
			var lifecycle *api.ProcessLifecycle
			if withPostStop {
				lifecycle = &api.ProcessLifecycle{
					PostStop: &api.LifecycleHandler{
						Exec: &api.ExecAction{Command: []string{"true"}},
					},
				}
			}

			// Simulate on-disk state if executor crashed right after Delete persisted
			// DeletionTimestamp while preStart was still running (Pending, no PID).
			require.NoError(t, recStore.Create(ctx, &types.Task{
				Name:              taskName,
				DeletionTimestamp: &now,
				Process: &api.Process{
					Command:   []string{"echo", "never"},
					Lifecycle: lifecycle,
				},
				Status: types.Status{State: types.TaskStatePending},
			}))

			var recStops atomic.Int32
			recExec := newBarrierScriptedExecutor()
			recExec.onStop = func(_ context.Context, _ *types.Task) error {
				recStops.Add(1)
				return nil
			}
			recMgrIface, err := NewTaskManager(&config.Config{
				DataDir:           recoveredDir,
				EnableSidecarMode: false,
				ReconcileInterval: time.Hour,
			}, recStore, recExec)
			require.NoError(t, err)
			recMgr := recMgrIface.(*taskManager)

			require.NoError(t, recMgr.recoverTasks(ctx))
			require.Eventually(t, func() bool {
				recMgr.reconcileTasks(ctx)
				_, getErr := recMgr.Get(ctx, taskName)
				return getErr != nil
			}, time.Second, 10*time.Millisecond, "deleting Pending task with no runtime PID must converge to deletion")

			if withPostStop {
				assert.Equal(t, int32(1), recStops.Load(), "postStop should run exactly once before finalizing")
			} else {
				assert.Zero(t, recStops.Load(), "no-postStop task with no runtime PID should finalize without calling Stop")
			}
			_, err = recStore.Get(ctx, taskName)
			require.Error(t, err, "task record should be deleted from store")
		})
	}
}

func TestTaskManager_CreateDeleteSyncTightRace(t *testing.T) {
	ctx := context.Background()
	exec := newBarrierScriptedExecutor()
	exec.onPreStart = func(hookCtx context.Context, _ *types.Task) error {
		select {
		case <-hookCtx.Done():
			return hookCtx.Err()
		default:
			return nil
		}
	}

	mgr, _ := setupBarrierTestManager(t, exec)

	const iterations = 150
	for i := range iterations {
		name := fmt.Sprintf("tight-race-%d", i)
		taskSpec := &types.Task{
			Name:    name,
			Process: &api.Process{Command: []string{"echo", "race"}},
		}

		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			_, _ = mgr.Create(ctx, taskSpec)
		}()
		go func() {
			defer wg.Done()
			_ = mgr.Delete(ctx, name)
		}()
		go func() {
			defer wg.Done()
			_, _ = mgr.Sync(ctx, []*types.Task{})
		}()
		wg.Wait()

		_ = mgr.Delete(ctx, name)
		mgr.reconcileTasks(ctx)
	}
}

func silenceBenchKlog(b *testing.B) {
	b.Helper()
	fs := flag.NewFlagSet("bench-klog", flag.ContinueOnError)
	klog.InitFlags(fs)
	_ = fs.Set("logtostderr", "false")
	_ = fs.Set("alsologtostderr", "false")
	_ = fs.Set("stderrthreshold", "FATAL")
	_ = fs.Set("one_output", "true")
	klog.SetOutput(io.Discard)
}

type benchPreStartExecutor struct {
	preStartDur time.Duration
	inPreStart  atomic.Bool
	enteredCh   chan struct{}
	mu          sync.Mutex
	states      map[string]types.TaskState
}

func newBenchPreStartExecutor(preStartDur time.Duration) *benchPreStartExecutor {
	return &benchPreStartExecutor{
		preStartDur: preStartDur,
		enteredCh:   make(chan struct{}, 1),
		states:      make(map[string]types.TaskState),
	}
}

func (e *benchPreStartExecutor) Start(ctx context.Context, task *types.Task) error {
	e.inPreStart.Store(true)
	select {
	case e.enteredCh <- struct{}{}:
	default:
	}

	timer := time.NewTimer(e.preStartDur)
	defer timer.Stop()

	select {
	case <-timer.C:
		e.inPreStart.Store(false)
		e.mu.Lock()
		e.states[task.Name] = types.TaskStateSucceeded
		e.mu.Unlock()
		return nil
	case <-ctx.Done():
		e.inPreStart.Store(false)
		return &types.StartError{
			Reason:  types.ReasonPreStartHookFailed,
			Message: fmt.Sprintf("preStart hook canceled: %v", ctx.Err()),
		}
	}
}

func (e *benchPreStartExecutor) Inspect(_ context.Context, task *types.Task) (*types.Status, error) {
	e.mu.Lock()
	state, ok := e.states[task.Name]
	e.mu.Unlock()
	if !ok {
		state = types.TaskStatePending
	}
	now := time.Now()
	sub := types.SubStatus{Reason: string(state)}
	if state == types.TaskStateSucceeded {
		sub.FinishedAt = &now
	}
	return &types.Status{
		State:       state,
		SubStatuses: []types.SubStatus{sub},
	}, nil
}

func (e *benchPreStartExecutor) Stop(_ context.Context, task *types.Task) error {
	e.mu.Lock()
	e.states[task.Name] = types.TaskStateFailed
	e.mu.Unlock()
	return nil
}

func reportP99Metric(b *testing.B, samples []time.Duration, unit string) {
	if len(samples) == 0 {
		return
	}
	slices.Sort(samples)
	idx := (len(samples)*99 - 1) / 100
	if idx < 0 {
		idx = 0
	}
	p99 := samples[idx]
	switch unit {
	case "ns":
		b.ReportMetric(float64(p99.Nanoseconds()), "p99-ns")
	case "ms":
		b.ReportMetric(float64(p99.Nanoseconds())/1e6, "p99-ms")
	}
}

func runReadBenchDuringPreStart(b *testing.B, op func(ctx context.Context, mgr TaskManager, taskName string)) {
	silenceBenchKlog(b)
	const preStartDur = 200 * time.Millisecond
	ctx := context.Background()
	cfg := &config.Config{
		DataDir:           b.TempDir(),
		ReconcileInterval: time.Hour,
	}
	taskStore, err := store.NewFileStore(cfg.DataDir)
	if err != nil {
		b.Fatalf("NewFileStore: %v", err)
	}
	exec := newBenchPreStartExecutor(preStartDur)
	mgrIface, err := NewTaskManager(cfg, taskStore, exec)
	if err != nil {
		b.Fatalf("NewTaskManager: %v", err)
	}
	mgr := mgrIface.(*taskManager)

	stopBg := make(chan struct{})
	bgDone := make(chan struct{})
	var currentSeq atomic.Int64

	go func() {
		defer close(bgDone)
		for seq := int64(1); ; seq++ {
			select {
			case <-stopBg:
				return
			default:
			}
			name := fmt.Sprintf("bench-prestart-%d", seq)
			currentSeq.Store(seq)
			_, _ = mgr.Create(ctx, &types.Task{
				Name:    name,
				Process: &api.Process{Command: []string{"true"}},
			})
			_ = mgr.Delete(ctx, name)
			mgr.reconcileTasks(ctx)
		}
	}()

	samples := make([]time.Duration, 0, b.N)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !exec.inPreStart.Load() {
			b.StopTimer()
			for !exec.inPreStart.Load() {
				<-exec.enteredCh
			}
			b.StartTimer()
		}
		name := fmt.Sprintf("bench-prestart-%d", currentSeq.Load())
		t0 := time.Now()
		op(ctx, mgr, name)
		samples = append(samples, time.Since(t0))
	}
	b.StopTimer()
	close(stopBg)
	<-bgDone
	reportP99Metric(b, samples, "ns")
}

func BenchmarkTaskManager_GetDuring200msPreStart(b *testing.B) {
	runReadBenchDuringPreStart(b, func(ctx context.Context, mgr TaskManager, taskName string) {
		_, _ = mgr.Get(ctx, taskName)
	})
}

func BenchmarkTaskManager_ListDuring200msPreStart(b *testing.B) {
	runReadBenchDuringPreStart(b, func(ctx context.Context, mgr TaskManager, _ string) {
		_, _ = mgr.List(ctx)
	})
}

func BenchmarkTaskManager_DeleteDuring200msPreStart(b *testing.B) {
	silenceBenchKlog(b)
	const preStartDur = 200 * time.Millisecond
	ctx := context.Background()
	cfg := &config.Config{
		DataDir:           b.TempDir(),
		ReconcileInterval: time.Hour,
	}
	taskStore, err := store.NewFileStore(cfg.DataDir)
	if err != nil {
		b.Fatalf("NewFileStore: %v", err)
	}
	exec := newBenchPreStartExecutor(preStartDur)
	mgrIface, err := NewTaskManager(cfg, taskStore, exec)
	if err != nil {
		b.Fatalf("NewTaskManager: %v", err)
	}
	mgr := mgrIface.(*taskManager)

	deleteSamples := make([]time.Duration, 0, b.N)
	abortSamples := make([]time.Duration, 0, b.N)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		for len(exec.enteredCh) > 0 {
			<-exec.enteredCh
		}
		name := fmt.Sprintf("bench-del-%d", i)
		createDone := make(chan struct{})
		go func(taskName string) {
			defer close(createDone)
			_, _ = mgr.Create(ctx, &types.Task{
				Name:    taskName,
				Process: &api.Process{Command: []string{"true"}},
			})
		}(name)
		<-exec.enteredCh

		b.StartTimer()
		t0 := time.Now()
		if err := mgr.Delete(ctx, name); err != nil {
			b.Fatalf("Delete(%s) failed: %v", name, err)
		}
		delElapsed := time.Since(t0)
		<-createDone
		abortElapsed := time.Since(t0)
		b.StopTimer()

		deleteSamples = append(deleteSamples, delElapsed)
		abortSamples = append(abortSamples, abortElapsed)
		mgr.reconcileTasks(ctx)
	}

	var sumDelMs, sumAbortMs float64
	for i := range deleteSamples {
		sumDelMs += float64(deleteSamples[i].Nanoseconds()) / 1e6
		sumAbortMs += float64(abortSamples[i].Nanoseconds()) / 1e6
	}
	if b.N > 0 {
		b.ReportMetric(sumDelMs/float64(b.N), "delete-ms/op")
		b.ReportMetric(sumAbortMs/float64(b.N), "abort-ms/op")
	}
	reportP99Metric(b, deleteSamples, "ms")
}

func BenchmarkTaskManager_DeleteProcessDuring200msPreStart(b *testing.B) {
	if _, err := exec.LookPath("sh"); err != nil {
		b.Skip("sh not found")
	}
	silenceBenchKlog(b)
	ctx := context.Background()
	cfg := &config.Config{
		DataDir:           b.TempDir(),
		EnableSidecarMode: false,
		ReconcileInterval: time.Hour,
	}
	taskStore, err := store.NewFileStore(cfg.DataDir)
	if err != nil {
		b.Fatalf("NewFileStore: %v", err)
	}
	procExec, err := runtime.NewProcessExecutor(cfg)
	if err != nil {
		b.Fatalf("NewProcessExecutor: %v", err)
	}
	mgrIface, err := NewTaskManager(cfg, taskStore, procExec)
	if err != nil {
		b.Fatalf("NewTaskManager: %v", err)
	}
	mgr := mgrIface.(*taskManager)

	deleteSamples := make([]time.Duration, 0, b.N)
	abortSamples := make([]time.Duration, 0, b.N)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		name := fmt.Sprintf("bench-proc-del-%d", i)
		readyMarker := filepath.Join(cfg.DataDir, fmt.Sprintf("ready-%d", i))
		createDone := make(chan struct{})
		go func(taskName, marker string) {
			defer close(createDone)
			_, _ = mgr.Create(ctx, &types.Task{
				Name: taskName,
				Process: &api.Process{
					Command: []string{"true"},
					Lifecycle: &api.ProcessLifecycle{
						PreStart: &api.LifecycleHandler{
							Exec: &api.ExecAction{
								Command: []string{"/bin/sh", "-c", fmt.Sprintf(": > %s && sleep 0.2", marker)},
							},
						},
					},
				},
			})
		}(name, readyMarker)
		for {
			if _, statErr := os.Stat(readyMarker); statErr == nil {
				break
			}
			time.Sleep(500 * time.Microsecond)
		}

		b.StartTimer()
		t0 := time.Now()
		if err := mgr.Delete(ctx, name); err != nil {
			b.Fatalf("Delete(%s) failed: %v", name, err)
		}
		delElapsed := time.Since(t0)
		<-createDone
		abortElapsed := time.Since(t0)
		b.StopTimer()

		deleteSamples = append(deleteSamples, delElapsed)
		abortSamples = append(abortSamples, abortElapsed)
		for attempt := 0; attempt < 20; attempt++ {
			mgr.reconcileTasks(ctx)
			if _, getErr := mgr.Get(ctx, name); getErr != nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	var sumDelMs, sumAbortMs float64
	for i := range deleteSamples {
		sumDelMs += float64(deleteSamples[i].Nanoseconds()) / 1e6
		sumAbortMs += float64(abortSamples[i].Nanoseconds()) / 1e6
	}
	if b.N > 0 {
		b.ReportMetric(sumDelMs/float64(b.N), "delete-ms/op")
		b.ReportMetric(sumAbortMs/float64(b.N), "abort-ms/op")
	}
	reportP99Metric(b, deleteSamples, "ms")
}
