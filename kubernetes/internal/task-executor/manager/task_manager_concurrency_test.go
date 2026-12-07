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
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/config"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/runtime"
	store "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/storage"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/types"
	api "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"
)

type barrierScriptedExecutor struct {
	mu               sync.Mutex
	preStartCalls    int
	mainStartedCalls int
	stopCalls        int
	inspectStates    map[string]*types.Status
	onPreStart       func(ctx context.Context, task *types.Task) error
	onAfterStart     func(task *types.Task)
	onStop           func(ctx context.Context, task *types.Task) error
}

func newBarrierScriptedExecutor() *barrierScriptedExecutor {
	return &barrierScriptedExecutor{inspectStates: make(map[string]*types.Status)}
}

func (e *barrierScriptedExecutor) Start(ctx context.Context, task *types.Task) error {
	if err := ctx.Err(); err != nil {
		return &types.StartError{Reason: types.ReasonProcessStartFailed, Message: err.Error()}
	}
	e.mu.Lock()
	e.preStartCalls++
	preHook, afterHook := e.onPreStart, e.onAfterStart
	e.mu.Unlock()
	if preHook != nil {
		if err := preHook(ctx, task); err != nil {
			return &types.StartError{Reason: types.ReasonPreStartHookFailed, Message: err.Error()}
		}
	}
	if err := ctx.Err(); err != nil {
		return &types.StartError{Reason: types.ReasonPreStartHookFailed, Message: err.Error()}
	}
	now := time.Now()
	e.mu.Lock()
	e.mainStartedCalls++
	e.inspectStates[task.Name] = &types.Status{State: types.TaskStateRunning, SubStatuses: []types.SubStatus{{Reason: "Running", StartedAt: &now}}}
	e.mu.Unlock()
	if afterHook != nil {
		afterHook(task)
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
	return &types.Status{State: types.TaskStatePending, SubStatuses: []types.SubStatus{{Reason: "Pending"}}}, nil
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
	e.inspectStates[task.Name] = &types.Status{State: types.TaskStateFailed, SubStatuses: []types.SubStatus{{Reason: "Killed", ExitCode: 137, FinishedAt: &now}}}
	e.mu.Unlock()
	return nil
}

func (e *barrierScriptedExecutor) counts() (preStarts, mainStarts, stops int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.preStartCalls, e.mainStartedCalls, e.stopCalls
}

type hookTaskStore struct {
	store.TaskStore
	onCreate func(ctx context.Context, task *types.Task) error
	onUpdate func(ctx context.Context, task *types.Task) error
	onDelete func(ctx context.Context, name string) error
}

func (s *hookTaskStore) Create(ctx context.Context, task *types.Task) error {
	if s.onCreate != nil {
		return s.onCreate(ctx, task)
	}
	return s.TaskStore.Create(ctx, task)
}
func (s *hookTaskStore) Update(ctx context.Context, task *types.Task) error {
	if s.onUpdate != nil {
		return s.onUpdate(ctx, task)
	}
	return s.TaskStore.Update(ctx, task)
}
func (s *hookTaskStore) Delete(ctx context.Context, name string) error {
	if s.onDelete != nil {
		return s.onDelete(ctx, name)
	}
	return s.TaskStore.Delete(ctx, name)
}

func setupBarrierTestManager(t *testing.T, exec runtime.Executor) (*taskManager, store.TaskStore) {
	t.Helper()
	return setupBarrierManagerWithDir(t, t.TempDir(), nil, exec)
}

func setupBarrierManagerWithDir(t *testing.T, dataDir string, customStore store.TaskStore, exec runtime.Executor) (*taskManager, store.TaskStore) {
	t.Helper()
	cfg := &config.Config{DataDir: dataDir, ReconcileInterval: time.Hour}
	if customStore == nil {
		var err error
		customStore, err = store.NewFileStore(dataDir)
		require.NoError(t, err)
	}
	mgrIface, err := NewTaskManager(cfg, customStore, exec)
	require.NoError(t, err)
	return mgrIface.(*taskManager), customStore
}

func simpleTask(name string, withPostStop bool) *types.Task {
	var lc *api.ProcessLifecycle
	if withPostStop {
		lc = &api.ProcessLifecycle{PostStop: &api.LifecycleHandler{Exec: &api.ExecAction{Command: []string{"true"}}}}
	}
	return &types.Task{Name: name, Process: &api.Process{Command: []string{"echo", name}, Lifecycle: lc}}
}

func asyncCreate(mgr *taskManager, task *types.Task) (<-chan *types.Task, <-chan error) {
	taskCh, errCh := make(chan *types.Task, 1), make(chan error, 1)
	go func() {
		res, err := mgr.Create(context.Background(), task)
		taskCh <- res
		errCh <- err
	}()
	return taskCh, errCh
}

func holdPreStart(entered, release chan struct{}) func(context.Context, *types.Task) error {
	var once sync.Once
	return func(hookCtx context.Context, _ *types.Task) error {
		once.Do(func() { close(entered) })
		if release == nil {
			<-hookCtx.Done()
			return hookCtx.Err()
		}
		select {
		case <-release:
			return nil
		case <-hookCtx.Done():
			return hookCtx.Err()
		}
	}
}

func holdStop(entered, release chan struct{}) func(context.Context, *types.Task) error {
	return func(context.Context, *types.Task) error {
		close(entered)
		<-release
		return nil
	}
}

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
		t.Fatalf("%s blocked while startup barrier remained held", desc)
	}
}

func TestTaskManager_Schedule1And2_NonBlockingReadsAndIdempotentSyncDuringPreStart(t *testing.T) {
	ctx := context.Background()
	exec := newBarrierScriptedExecutor()
	entered, release := make(chan struct{}), make(chan struct{})
	exec.onPreStart = holdPreStart(entered, release)
	mgr, _ := setupBarrierTestManager(t, exec)
	t1 := simpleTask("task-1", false)
	taskCh, errCh := asyncCreate(mgr, t1)
	<-entered

	var got *types.Task
	var listed []*types.Task
	var err, dupErr, capErr, syncErr error
	assertCompletesBeforeBarrierRelease(t, "Get(T1)", func() { got, err = mgr.Get(ctx, "task-1") })
	require.NoError(t, err)
	assert.Equal(t, types.TaskStatePending, got.Status.State)

	assertCompletesBeforeBarrierRelease(t, "List()", func() { listed, err = mgr.List(ctx) })
	require.NoError(t, err)
	require.Len(t, listed, 1)

	assertCompletesBeforeBarrierRelease(t, "duplicate Create", func() { _, dupErr = mgr.Create(ctx, t1) })
	require.ErrorContains(t, dupErr, "already exists")
	assertCompletesBeforeBarrierRelease(t, "second active Create", func() { _, capErr = mgr.Create(ctx, simpleTask("task-2", false)) })
	require.ErrorContains(t, capErr, "maximum concurrent tasks")

	// Idempotent Sync([T1]) while preStart is held must neither block nor spawn a duplicate preStart.
	assertCompletesBeforeBarrierRelease(t, "Sync([T1])", func() { listed, syncErr = mgr.Sync(ctx, []*types.Task{t1}) })
	require.NoError(t, syncErr)
	require.Len(t, listed, 1)
	preStarts, mainStarts, _ := exec.counts()
	assert.Equal(t, 1, preStarts)
	assert.Equal(t, 0, mainStarts)

	close(release)
	require.NoError(t, <-errCh)
	assert.Equal(t, types.TaskStateRunning, (<-taskCh).Status.State)
}

func TestTaskManager_Schedule3_DeleteInterruptsInFlightPreStart(t *testing.T) {
	ctx := context.Background()
	exec := newBarrierScriptedExecutor()
	entered, canceled, allowExit := make(chan struct{}), make(chan struct{}), make(chan struct{})
	exec.onPreStart = func(hookCtx context.Context, task *types.Task) error {
		if task.Name != "task-1" {
			return nil
		}
		close(entered)
		<-hookCtx.Done()
		close(canceled)
		<-allowExit
		return hookCtx.Err()
	}
	mgr, taskStore := setupBarrierTestManager(t, exec)
	_, errCh := asyncCreate(mgr, simpleTask("task-1", false))
	<-entered

	var delErr, t2Err error
	var createdT2 *types.Task
	assertCompletesBeforeBarrierRelease(t, "Delete(T1)", func() { delErr = mgr.Delete(ctx, "task-1") })
	require.NoError(t, delErr)
	<-canceled

	assertCompletesBeforeBarrierRelease(t, "Create(T2)", func() { createdT2, t2Err = mgr.Create(ctx, simpleTask("task-2", false)) })
	require.NoError(t, t2Err)
	assert.Equal(t, types.TaskStateRunning, createdT2.Status.State)

	close(allowExit)
	require.Error(t, <-errCh)
	preStarts, mainStarts, stops := exec.counts()
	assert.Equal(t, 2, preStarts)
	assert.Equal(t, 1, mainStarts)
	assert.Equal(t, 0, stops)
	_, err := taskStore.Get(ctx, "task-1")
	require.Error(t, err)

	// Real ProcessExecutor with preStart + postStop deleted via Sync([]).
	skipIfBinaryMissing(t, "sh")
	dataDir := t.TempDir()
	procExec, err := runtime.NewProcessExecutor(&config.Config{DataDir: dataDir, ReconcileInterval: time.Hour})
	require.NoError(t, err)
	realMgr, _ := setupBarrierManagerWithDir(t, dataDir, nil, procExec)
	readyFile, mainFile, postFile := filepath.Join(dataDir, "r"), filepath.Join(dataDir, "m"), filepath.Join(dataDir, "p")
	_, realErrCh := asyncCreate(realMgr, &types.Task{
		Name: "real-t1",
		Process: &api.Process{
			Command: []string{"/bin/sh", "-c", "echo ran > " + mainFile},
			Lifecycle: &api.ProcessLifecycle{
				PreStart: &api.LifecycleHandler{Exec: &api.ExecAction{Command: []string{"/bin/sh", "-c", ": > " + readyFile + " && sleep 60"}}},
				PostStop: &api.LifecycleHandler{Exec: &api.ExecAction{Command: []string{"/bin/sh", "-c", "echo poststop > " + postFile}}},
			},
		},
	})
	require.Eventually(t, func() bool { _, e := os.Stat(readyFile); return e == nil }, 5*time.Second, 5*time.Millisecond)
	_, err = realMgr.Sync(ctx, []*types.Task{})
	require.NoError(t, err)
	require.Error(t, <-realErrCh)
	_, mainStatErr := os.Stat(mainFile)
	assert.True(t, os.IsNotExist(mainStatErr))
	postData, err := os.ReadFile(postFile)
	require.NoError(t, err)
	assert.Contains(t, string(postData), "poststop")
}

type postStartBarrierExecutor struct {
	runtime.Executor
	onPostStart func(task *types.Task)
}

func (e *postStartBarrierExecutor) Start(ctx context.Context, task *types.Task) error {
	err := e.Executor.Start(ctx, task)
	if err == nil && e.onPostStart != nil {
		e.onPostStart(task)
	}
	return err
}

func TestTaskManager_Schedule4_DeleteRacesRightAfterRuntimeStartSucceeds(t *testing.T) {
	skipIfBinaryMissing(t, "sh")
	ctx, dataDir := context.Background(), t.TempDir()
	procExec, err := runtime.NewProcessExecutor(&config.Config{DataDir: dataDir, ReconcileInterval: time.Hour})
	require.NoError(t, err)
	var once sync.Once
	reached, release := make(chan struct{}), make(chan struct{})
	postFile := filepath.Join(dataDir, "s4-post")
	mgr, taskStore := setupBarrierManagerWithDir(t, dataDir, nil, &postStartBarrierExecutor{
		Executor:    procExec,
		onPostStart: func(*types.Task) { once.Do(func() { close(reached); <-release }) },
	})
	_, errCh := asyncCreate(mgr, &types.Task{
		Name: "race-task-1",
		Process: &api.Process{
			Command:   []string{"sleep", "60"},
			Lifecycle: &api.ProcessLifecycle{PostStop: &api.LifecycleHandler{Exec: &api.ExecAction{Command: []string{"/bin/sh", "-c", "echo cleaned > " + postFile}}}},
		},
	})
	<-reached

	pidBytes, err := os.ReadFile(filepath.Join(dataDir, "race-task-1", "pid"))
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	require.NoError(t, err)
	require.NoError(t, syscall.Kill(pid, 0))

	var delErr error
	assertCompletesBeforeBarrierRelease(t, "Delete(race-task-1)", func() { delErr = mgr.Delete(ctx, "race-task-1") })
	require.NoError(t, delErr)
	close(release)
	require.ErrorContains(t, <-errCh, "deleted during startup")
	require.Eventually(t, func() bool { return syscall.Kill(pid, 0) != nil }, 2*time.Second, 10*time.Millisecond)
	postData, err := os.ReadFile(postFile)
	require.NoError(t, err)
	assert.Contains(t, string(postData), "cleaned")
	_, err = taskStore.Get(ctx, "race-task-1")
	require.Error(t, err)
}

func TestTaskManager_RollbackReplacementStopAndStopFailures(t *testing.T) {
	ctx, dataDir := context.Background(), t.TempDir()
	baseStore, err := store.NewFileStore(dataDir)
	require.NoError(t, err)
	mgr, _ := setupBarrierManagerWithDir(t, dataDir, &hookTaskStore{
		TaskStore: baseStore,
		onCreate: func(ctx context.Context, task *types.Task) error {
			if task.Name == "fail-persist" {
				return fmt.Errorf("disk write failure")
			}
			return baseStore.Create(ctx, task)
		},
	}, newBarrierScriptedExecutor())
	_, err = mgr.Create(ctx, simpleTask("fail-persist", false))
	require.ErrorContains(t, err, "failed to persist task")
	assert.Equal(t, 0, activeTaskCount(mgr))
	created, err := mgr.Create(ctx, simpleTask("succeeds-next", false))
	require.NoError(t, err)
	assert.Equal(t, types.TaskStateRunning, created.Status.State)

	// Sync replacement while T1 preStart is blocked + Stop() canceling preStart.
	exec := newBarrierScriptedExecutor()
	t1In, t1Canceled, t1Exit := make(chan struct{}), make(chan struct{}), make(chan struct{})
	exec.onPreStart = func(hookCtx context.Context, task *types.Task) error {
		if task.Name != "task-1" {
			return nil
		}
		close(t1In)
		<-hookCtx.Done()
		close(t1Canceled)
		<-t1Exit
		return hookCtx.Err()
	}
	mgr2, _ := setupBarrierTestManager(t, exec)
	t1Done := make(chan error, 1)
	go func() { _, e := mgr2.Sync(ctx, []*types.Task{simpleTask("task-1", false)}); t1Done <- e }()
	<-t1In
	var syncErr error
	assertCompletesBeforeBarrierRelease(t, "Sync([task-2])", func() { _, syncErr = mgr2.Sync(ctx, []*types.Task{simpleTask("task-2", false)}) })
	require.NoError(t, syncErr)
	<-t1Canceled
	close(t1Exit)
	require.Error(t, <-t1Done)

	for _, deletingBeforeStop := range []bool{false, true} {
		stopDir, stopBase := mustFileStore(t)
		execStop := newBarrierScriptedExecutor()
		inStop, finishIn, finishRel := make(chan struct{}), make(chan struct{}), make(chan struct{})
		execStop.onPreStart = holdPreStart(inStop, nil)
		hsStop := &hookTaskStore{TaskStore: stopBase}
		if deletingBeforeStop {
			execStop.onStop = holdStop(finishIn, finishRel)
		} else {
			var updOnce sync.Once
			hsStop.onUpdate = func(ctx context.Context, task *types.Task) error {
				updOnce.Do(func() { close(finishIn); <-finishRel })
				return stopBase.Update(ctx, task)
			}
		}
		mgrStop, _ := setupBarrierManagerWithDir(t, stopDir, hsStop, execStop)
		mgrStop.Start(ctx)
		_, stopErrCh := asyncCreate(mgrStop, simpleTask("stop-inflight", deletingBeforeStop))
		<-inStop
		if deletingBeforeStop {
			require.NoError(t, mgrStop.Delete(ctx, "stop-inflight"))
		}
		stopDone := make(chan struct{})
		go func() { defer close(stopDone); mgrStop.Stop() }()
		<-finishIn
		select {
		case <-stopDone:
			t.Fatal("Stop returned before canceled start attempt finished persistence/cleanup")
		case <-time.After(20 * time.Millisecond):
		}
		close(finishRel)
		<-stopDone
		require.Error(t, <-stopErrCh)
		if deletingBeforeStop {
			_, err := stopBase.Get(ctx, "stop-inflight")
			require.Error(t, err)
		} else {
			failedDisk, err := stopBase.Get(ctx, "stop-inflight")
			require.NoError(t, err)
			assert.Equal(t, types.TaskStateFailed, failedDisk.Status.State)
		}
		_, postStopCreateErr := mgrStop.Create(ctx, simpleTask("after-stop", false))
		require.ErrorContains(t, postStopCreateErr, "stopped")
	}

	// PostStopHookFailed retains task once and finalizes on reconcile without rerunning postStop.
	execPSFail := newBarrierScriptedExecutor()
	psIn := make(chan struct{})
	execPSFail.onPreStart = holdPreStart(psIn, nil)
	execPSFail.onStop = func(context.Context, *types.Task) error {
		return &types.StopError{Reason: types.ReasonPostStopHookFailed, Message: "upload error"}
	}
	mgrPS, storePS := setupBarrierTestManager(t, execPSFail)
	_, psErrCh := asyncCreate(mgrPS, simpleTask("cancel-ps-fail", true))
	<-psIn
	require.NoError(t, mgrPS.Delete(ctx, "cancel-ps-fail"))
	require.Error(t, <-psErrCh)
	persisted, err := storePS.Get(ctx, "cancel-ps-fail")
	require.NoError(t, err)
	assert.Equal(t, types.ReasonPostStopHookFailed, persisted.Status.SubStatuses[0].Reason)
	mgrPS.reconcileTasks(ctx)
	_, err = mgrPS.Get(ctx, "cancel-ps-fail")
	require.Error(t, err)
	_, _, stops := execPSFail.counts()
	assert.Equal(t, 1, stops)

	// ProcessStopFailed keeps Running status so reconcile retries Stop.
	execProcFail := newBarrierScriptedExecutor()
	afterIn, afterRel, retryDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	execProcFail.onAfterStart = func(*types.Task) { close(afterIn); <-afterRel }
	var stopAttempts atomic.Int32
	execProcFail.onStop = func(context.Context, *types.Task) error {
		if stopAttempts.Add(1) == 1 {
			return &types.StopError{Reason: types.ReasonProcessStopFailed, Message: "transient"}
		}
		close(retryDone)
		return nil
	}
	mgrPF, _ := setupBarrierTestManager(t, execProcFail)
	_, pfErrCh := asyncCreate(mgrPF, simpleTask("cancel-pf", false))
	<-afterIn
	require.NoError(t, mgrPF.Delete(ctx, "cancel-pf"))
	close(afterRel)
	require.Error(t, <-pfErrCh)
	gotPF, err := mgrPF.Get(ctx, "cancel-pf")
	require.NoError(t, err)
	assert.Equal(t, types.TaskStateRunning, gotPF.Status.State)
	mgrPF.reconcileTasks(ctx)
	<-retryDone
	require.Eventually(t, func() bool {
		mgrPF.reconcileTasks(ctx)
		_, e := mgrPF.Get(ctx, "cancel-pf")
		return e != nil
	}, time.Second, 10*time.Millisecond)
}

func mustFileStore(t *testing.T) (string, store.TaskStore) {
	t.Helper()
	dir := t.TempDir()
	fs, err := store.NewFileStore(dir)
	require.NoError(t, err)
	return dir, fs
}

func TestTaskManager_OverlappingDeletesWaitForPersistence(t *testing.T) {
	for _, test := range []struct {
		name     string
		firstErr error
	}{
		{name: "first write succeeds"},
		{name: "first write fails", firstErr: fmt.Errorf("transient update failure")},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				dir, base := mustFileStore(t)
				entered, release := make(chan struct{}), make(chan struct{})
				var started atomic.Bool
				hooked := &hookTaskStore{TaskStore: base, onUpdate: func(ctx context.Context, task *types.Task) error {
					if started.CompareAndSwap(false, true) {
						close(entered)
						<-release
						if test.firstErr != nil {
							return test.firstErr
						}
					}
					return base.Update(ctx, task)
				}}
				mgr, _ := setupBarrierManagerWithDir(t, dir, hooked, newBarrierScriptedExecutor())
				task := simpleTask("task", true)
				task.Status.State = types.TaskStatePending
				require.NoError(t, base.Create(ctx, task))
				mgr.tasks[task.Name] = task

				first, repeated, synced := make(chan error, 1), make(chan error, 1), make(chan error, 1)
				go func() { first <- mgr.Delete(ctx, task.Name) }()
				<-entered
				go func() { repeated <- mgr.Delete(ctx, task.Name) }()
				go func() {
					_, err := mgr.Sync(ctx, []*types.Task{})
					synced <- err
				}()
				synctest.Wait()
				assert.Empty(t, repeated, "Delete returned before the first write completed")
				assert.Empty(t, synced, "Sync returned before the first write completed")
				close(release)

				require.ErrorIs(t, <-first, test.firstErr)
				require.NoError(t, <-repeated)
				require.NoError(t, <-synced)
				persisted, err := base.Get(ctx, task.Name)
				require.NoError(t, err)
				assert.NotNil(t, persisted.DeletionTimestamp)
			})
		})
	}
}

func TestTaskManager_DeletePersistenceInitialStatusFencingAndCrashRecovery(t *testing.T) {
	ctx := context.Background()
	for _, duringCreate := range []bool{false, true} {
		dataDir, baseStore := mustFileStore(t)
		barrierIn, barrierRel, stopIn, stopRel := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
		exec := newBarrierScriptedExecutor()
		if !duringCreate {
			exec.onPreStart = holdPreStart(barrierIn, nil)
		}
		exec.onStop = holdStop(stopIn, stopRel)
		hs := &hookTaskStore{TaskStore: baseStore}
		if duringCreate {
			hs.onCreate = func(ctx context.Context, task *types.Task) error {
				require.NoError(t, baseStore.Create(ctx, task))
				close(barrierIn)
				<-barrierRel
				return nil
			}
		}
		mgr, _ := setupBarrierManagerWithDir(t, dataDir, hs, exec)
		_, errCh := asyncCreate(mgr, simpleTask("del-race", true))
		<-barrierIn
		if duringCreate {
			delDone := make(chan error, 1)
			go func() { delDone <- mgr.Delete(ctx, "del-race") }()
			require.Eventually(t, func() bool {
				got, e := mgr.Get(ctx, "del-race")
				return e == nil && got.DeletionTimestamp != nil
			}, time.Second, time.Millisecond)
			select {
			case <-delDone:
				t.Fatal("Delete acknowledged before in-flight store.Create was fenced")
			case <-time.After(20 * time.Millisecond):
			}
			close(barrierRel)
			require.NoError(t, <-delDone)
			fencedDisk, err := baseStore.Get(ctx, "del-race")
			require.NoError(t, err)
			require.NotNil(t, fencedDisk.DeletionTimestamp)
		} else {
			require.NoError(t, mgr.Delete(ctx, "del-race"))
		}
		<-stopIn
		onDisk, err := baseStore.Get(ctx, "del-race")
		require.NoError(t, err)
		require.NotNil(t, onDisk.DeletionTimestamp)
		close(stopRel)
		require.Error(t, <-errCh)
	}

	for _, failStart := range []bool{false, true} {
		dataDir, baseStore := mustFileStore(t)
		updIn, updRel, stopIn, stopRel := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
		var once sync.Once
		hs := &hookTaskStore{
			TaskStore: baseStore,
			onDelete: func(context.Context, string) error {
				return fmt.Errorf("transient delete failure")
			},
			onUpdate: func(ctx context.Context, task *types.Task) error {
				if task.DeletionTimestamp == nil {
					once.Do(func() { close(updIn); <-updRel })
				}
				return baseStore.Update(ctx, task)
			},
		}
		exec := newBarrierScriptedExecutor()
		if failStart {
			exec.onPreStart = func(context.Context, *types.Task) error { return fmt.Errorf("boom") }
		}
		exec.onStop = holdStop(stopIn, stopRel)
		mgr, _ := setupBarrierManagerWithDir(t, dataDir, hs, exec)
		_, errCh := asyncCreate(mgr, simpleTask("fence-task", true))
		<-updIn
		delDone := make(chan error, 1)
		go func() { delDone <- mgr.Delete(ctx, "fence-task") }()
		require.Eventually(t, func() bool {
			got, e := mgr.Get(ctx, "fence-task")
			return e == nil && got.DeletionTimestamp != nil
		}, time.Second, time.Millisecond)
		close(updRel)
		require.NoError(t, <-delDone)
		<-stopIn
		onDisk, err := baseStore.Get(ctx, "fence-task")
		require.NoError(t, err)
		require.NotNil(t, onDisk.DeletionTimestamp)
		if !failStart {
			require.Equal(t, types.TaskStateRunning, onDisk.Status.State)
		}
		close(stopRel)
		require.Error(t, <-errCh)

		checkTerminal := func(got *types.Task, err error) {
			t.Helper()
			require.NoError(t, err)
			require.NotNil(t, got.DeletionTimestamp)
			assert.Equal(t, types.TaskStateFailed, got.Status.State)
			require.Len(t, got.Status.SubStatuses, 2)
			primary := got.Status.SubStatuses[0]
			assert.NotNil(t, primary.FinishedAt)
			if !failStart {
				assert.NotNil(t, primary.StartedAt)
				assert.Equal(t, "StartCanceled", primary.Reason)
			}
			assert.NotZero(t, primary.ExitCode)
			assert.Equal(t, reasonPostStopHookCompleted, got.Status.SubStatuses[1].Reason)
			process := got.Status.ProcessStatus()
			assert.Nil(t, process.Running)
			assert.NotNil(t, process.Terminated)
		}
		checkTerminal(baseStore.Get(ctx, "fence-task"))
		checkTerminal(mgr.Get(ctx, "fence-task"))

		recovered, _ := setupBarrierManagerWithDir(t, dataDir, hs, newBarrierScriptedExecutor())
		require.NoError(t, recovered.recoverTasks(ctx))
		checkTerminal(recovered.Get(ctx, "fence-task"))
		recovered.reconcileTasks(ctx)
		checkTerminal(baseStore.Get(ctx, "fence-task"))
	}

	for _, withPostStop := range []bool{false, true} {
		dataDir, baseStore := mustFileStore(t)
		var failOnce atomic.Bool
		failOnce.Store(true)
		hs := &hookTaskStore{
			TaskStore: baseStore,
			onDelete: func(ctx context.Context, name string) error {
				if failOnce.CompareAndSwap(true, false) {
					return fmt.Errorf("transient delete failure")
				}
				return baseStore.Delete(ctx, name)
			},
		}
		exec := newBarrierScriptedExecutor()
		inPre := make(chan struct{})
		exec.onPreStart = holdPreStart(inPre, nil)
		mgr, _ := setupBarrierManagerWithDir(t, dataDir, hs, exec)
		name := fmt.Sprintf("pre-del-%v", withPostStop)
		_, errCh := asyncCreate(mgr, simpleTask(name, withPostStop))
		<-inPre
		require.NoError(t, mgr.Delete(ctx, name))
		require.Error(t, <-errCh)

		onDisk, err := baseStore.Get(ctx, name)
		require.NoError(t, err)
		require.NotNil(t, onDisk.DeletionTimestamp)
		assert.Equal(t, types.TaskStateFailed, onDisk.Status.State)
		if withPostStop {
			assert.True(t, statusHasPostStopFinished(onDisk.Status))
		}
		recExec := newBarrierScriptedExecutor()
		recMgr, _ := setupBarrierManagerWithDir(t, dataDir, hs, recExec)
		require.NoError(t, recMgr.recoverTasks(ctx))
		recMgr.reconcileTasks(ctx)
		_, _, recStops := recExec.counts()
		assert.Zero(t, recStops)
		_, err = baseStore.Get(ctx, name)
		require.Error(t, err)

		// Mid-preStart crash recovery with persisted Pending + DeletionTimestamp.
		midDir := t.TempDir()
		midStore, err := store.NewFileStore(midDir)
		require.NoError(t, err)
		now := time.Now()
		midTask := simpleTask("mid-crash", withPostStop)
		midTask.DeletionTimestamp = &now
		midTask.Status = types.Status{State: types.TaskStatePending}
		require.NoError(t, midStore.Create(ctx, midTask))
		midExec := newBarrierScriptedExecutor()
		midMgr, _ := setupBarrierManagerWithDir(t, midDir, midStore, midExec)
		require.NoError(t, midMgr.recoverTasks(ctx))
		require.Eventually(t, func() bool {
			midMgr.reconcileTasks(ctx)
			_, e := midMgr.Get(ctx, "mid-crash")
			return e != nil
		}, time.Second, 10*time.Millisecond)
		_, _, midStops := midExec.counts()
		assert.Equal(t, map[bool]int{true: 1, false: 0}[withPostStop], midStops)
	}
}

func TestTaskManager_CreateDeleteSyncTightRace(t *testing.T) {
	ctx := context.Background()
	exec := newBarrierScriptedExecutor()
	exec.onPreStart = func(hookCtx context.Context, _ *types.Task) error { return hookCtx.Err() }
	mgr, _ := setupBarrierTestManager(t, exec)
	for i := range 120 {
		name := fmt.Sprintf("tight-race-%d", i)
		spec := simpleTask(name, false)
		var wg sync.WaitGroup
		for _, fn := range []func(){
			func() { _, _ = mgr.Create(ctx, spec) },
			func() { _ = mgr.Delete(ctx, name) },
			func() { _, _ = mgr.Sync(ctx, []*types.Task{}) },
		} {
			wg.Add(1)
			op := fn
			go func() { defer wg.Done(); op() }()
		}
		wg.Wait()
		_ = mgr.Delete(ctx, name)
		mgr.reconcileTasks(ctx)
	}
}
