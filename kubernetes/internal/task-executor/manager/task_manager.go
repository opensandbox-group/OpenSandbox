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
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"k8s.io/klog/v2"

	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/config"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/runtime"
	store "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/storage"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/types"
)

const (
	maxConcurrentTasks = 1

	reasonPostStopHookCompleted = "PostStopHookCompleted"
)

type startAttempt struct {
	id        uint64
	name      string
	task      *types.Task
	workTask  *types.Task
	startCtx  context.Context
	cancel    context.CancelFunc
	persisted bool
}

type taskManager struct {
	mu    sync.RWMutex
	tasks map[string]*types.Task // name -> task

	store    store.TaskStore
	executor runtime.Executor
	config   *config.Config

	pendingDeletes map[string]bool

	starting    map[string]*startAttempt
	stopping    map[string]bool
	persisting  map[string]int
	persistCond *sync.Cond
	inflightWG  sync.WaitGroup
	nextStart   uint64
	started     bool
	stopped     bool

	stopCh chan struct{}
	doneCh chan struct{}
}

// NewTaskManager creates a new task manager instance.
func NewTaskManager(cfg *config.Config, taskStore store.TaskStore, exec runtime.Executor) (TaskManager, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config cannot be nil")
	}
	if taskStore == nil {
		return nil, fmt.Errorf("task store cannot be nil")
	}
	if exec == nil {
		return nil, fmt.Errorf("executor cannot be nil")
	}

	mgr := &taskManager{
		tasks:      make(map[string]*types.Task),
		store:      taskStore,
		executor:   exec,
		config:     cfg,
		starting:   make(map[string]*startAttempt),
		stopping:   make(map[string]bool),
		persisting: make(map[string]int),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),

		pendingDeletes: make(map[string]bool),
	}
	mgr.persistCond = sync.NewCond(&mgr.mu)
	return mgr, nil
}

// isTaskActive checks if the task is counting towards the concurrency limit
func (m *taskManager) isTaskActive(task *types.Task) bool {
	if task == nil {
		return false
	}
	if task.DeletionTimestamp != nil {
		return false
	}
	state := task.Status.State
	return state == types.TaskStatePending || state == types.TaskStateRunning
}

// countActiveTasks counts tasks that are active
func (m *taskManager) countActiveTasks() int {
	count := 0
	for _, task := range m.tasks {
		if m.isTaskActive(task) {
			count++
		}
	}
	return count
}

func (m *taskManager) Create(ctx context.Context, task *types.Task) (*types.Task, error) {
	if task == nil {
		return nil, fmt.Errorf("task cannot be nil")
	}
	if task.Name == "" {
		return nil, fmt.Errorf("task name cannot be empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	attempt, err := m.reserveTaskLocked(ctx, task)
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}

	return m.executeStartAttempt(ctx, attempt)
}

// Sync synchronizes the current task list with the desired state
func (m *taskManager) Sync(ctx context.Context, desired []*types.Task) ([]*types.Task, error) {
	if desired == nil {
		return nil, fmt.Errorf("desired task list cannot be nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	desiredMap := make(map[string]*types.Task, len(desired))
	for _, task := range desired {
		if task != nil && task.Name != "" {
			desiredMap[task.Name] = task
		}
	}

	var (
		syncErrors     []error
		deletePersists []*types.Task
		startAttempts  []*startAttempt
	)

	m.mu.Lock()
	for name, task := range m.tasks {
		if _, ok := desiredMap[name]; !ok {
			if target, needPersist := m.markTaskDeletedLocked(name, task); needPersist {
				deletePersists = append(deletePersists, target)
			}
		}
	}

	for name, task := range desiredMap {
		if _, exists := m.tasks[name]; !exists {
			attempt, err := m.reserveTaskLocked(ctx, task)
			if err != nil {
				klog.ErrorS(err, "failed to create task during sync", "name", name)
				syncErrors = append(syncErrors, fmt.Errorf("failed to create task %s: %w", name, err))
				continue
			}
			startAttempts = append(startAttempts, attempt)
		}
	}

	if len(deletePersists) == 0 && len(startAttempts) == 0 {
		current := m.listTasksLocked()
		m.mu.Unlock()
		if len(syncErrors) > 0 {
			return current, errors.Join(syncErrors...)
		}
		return current, nil
	}
	m.mu.Unlock()

	storeCtx := context.WithoutCancel(ctx)
	for _, target := range deletePersists {
		if err := m.finishSoftDeletePersist(storeCtx, target.Name, target); err != nil {
			klog.ErrorS(err, "failed to delete task during sync", "name", target.Name)
			syncErrors = append(syncErrors, fmt.Errorf("failed to delete task %s: %w", target.Name, err))
		}
	}

	for _, attempt := range startAttempts {
		if _, err := m.executeStartAttempt(ctx, attempt); err != nil {
			klog.ErrorS(err, "failed to create task during sync", "name", attempt.name)
			syncErrors = append(syncErrors, fmt.Errorf("failed to create task %s: %w", attempt.name, err))
		}
	}

	m.mu.RLock()
	current := m.listTasksLocked()
	m.mu.RUnlock()

	if len(syncErrors) > 0 {
		return current, errors.Join(syncErrors...)
	}
	return current, nil
}

func (m *taskManager) Get(ctx context.Context, name string) (*types.Task, error) {
	if name == "" {
		return nil, fmt.Errorf("task name cannot be empty")
	}

	m.mu.RLock()
	task, exists := m.tasks[name]
	if !exists {
		m.mu.RUnlock()
		return nil, fmt.Errorf("task %s not found", name)
	}
	snapshot := cloneTask(task)
	m.mu.RUnlock()

	return snapshot, nil
}

func (m *taskManager) List(ctx context.Context) ([]*types.Task, error) {
	m.mu.RLock()
	tasks := m.listTasksLocked()
	m.mu.RUnlock()

	return tasks, nil
}

// Delete removes a task by marking it for deletion
func (m *taskManager) Delete(ctx context.Context, name string) error {
	if name == "" {
		return fmt.Errorf("task name cannot be empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	task, exists := m.tasks[name]
	if !exists {
		m.mu.Unlock()
		return nil
	}
	target, needPersist := m.markTaskDeletedLocked(name, task)
	m.mu.Unlock()

	if !needPersist {
		return nil
	}

	return m.finishSoftDeletePersist(context.WithoutCancel(ctx), name, target)
}

func (m *taskManager) acquirePersistLocked(name string) {
	for m.persisting[name] > 0 {
		m.persistCond.Wait()
	}
	m.persisting[name] = 1
}

func (m *taskManager) releasePersistLocked(name string) {
	delete(m.persisting, name)
	m.persistCond.Broadcast()
}

func (m *taskManager) markTaskDeletedLocked(name string, task *types.Task) (*types.Task, bool) {
	if task == nil {
		return nil, false
	}
	if task.DeletionTimestamp != nil {
		return task, m.pendingDeletes[name]
	}

	now := time.Now()
	task.DeletionTimestamp = &now

	if attempt, starting := m.starting[name]; starting {
		attempt.cancel()
		klog.InfoS("in-flight task start canceled for deletion", "name", name)
		if !attempt.persisted && m.persisting[name] == 0 {
			delete(m.starting, name)
			delete(m.tasks, name)
			return nil, false
		}
	}

	// Track the write before releasing the lock so overlapping requests join it.
	m.pendingDeletes[name] = true
	return task, true
}

func (m *taskManager) finishSoftDeletePersist(ctx context.Context, name string, target *types.Task) error {
	m.mu.Lock()
	m.acquirePersistLocked(name)
	if m.tasks[name] != target || !m.pendingDeletes[name] {
		m.releasePersistLocked(name)
		m.mu.Unlock()
		return nil
	}
	if attempt := m.starting[name]; attempt != nil && !attempt.persisted {
		m.releasePersistLocked(name)
		m.mu.Unlock()
		return nil
	}
	snap := cloneTask(target)
	m.mu.Unlock()

	err := m.store.Update(ctx, snap)

	m.mu.Lock()
	if err == nil {
		delete(m.pendingDeletes, name)
	}
	m.releasePersistLocked(name)
	m.mu.Unlock()

	if err != nil {
		return fmt.Errorf("failed to mark task for deletion: %w", err)
	}

	klog.InfoS("task marked for deletion", "name", name)
	return nil
}

// Start initializes the manager, loads tasks from store, and starts the reconcile loop
func (m *taskManager) Start(ctx context.Context) {
	klog.InfoS("starting task manager")

	if err := m.recoverTasks(ctx); err != nil {
		klog.ErrorS(err, "failed to recover tasks from store")
	}

	m.mu.Lock()
	m.started = true
	m.mu.Unlock()
	go m.reconcileLoop(ctx)

	klog.InfoS("task manager started")
}

func (m *taskManager) Stop() {
	klog.InfoS("stopping task manager")
	m.mu.Lock()
	if !m.stopped {
		m.stopped = true
		close(m.stopCh)
		for _, attempt := range m.starting {
			attempt.cancel()
		}
	}
	wasStarted := m.started
	m.mu.Unlock()
	if wasStarted {
		<-m.doneCh
	}
	m.inflightWG.Wait()
	klog.InfoS("task manager stopped")
}

func (m *taskManager) reserveTaskLocked(ctx context.Context, task *types.Task) (*startAttempt, error) {
	if task == nil || task.Name == "" {
		return nil, fmt.Errorf("invalid task")
	}
	if m.stopped {
		return nil, fmt.Errorf("task manager is stopped")
	}

	if _, exists := m.tasks[task.Name]; exists {
		return nil, fmt.Errorf("task %s already exists", task.Name)
	}

	if m.countActiveTasks() >= maxConcurrentTasks {
		return nil, fmt.Errorf("maximum concurrent tasks (%d) reached, cannot create new task", maxConcurrentTasks)
	}

	reserved := cloneTask(task)
	reserved.DeletionTimestamp = nil
	reserved.Status = types.Status{
		State: types.TaskStatePending,
	}
	workTask := cloneTask(reserved)

	startCtx, startCancel := context.WithCancel(ctx)
	m.nextStart++
	attempt := &startAttempt{
		id:       m.nextStart,
		name:     reserved.Name,
		task:     reserved,
		workTask: workTask,
		startCtx: startCtx,
		cancel:   startCancel,
	}
	m.tasks[reserved.Name] = reserved
	m.starting[reserved.Name] = attempt
	m.inflightWG.Add(1)
	return attempt, nil
}

func (m *taskManager) isAttemptDeleted(name string, attempt *startAttempt) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.starting[name] != attempt || attempt.task.DeletionTimestamp != nil
}

func (m *taskManager) executeStartAttempt(ctx context.Context, attempt *startAttempt) (*types.Task, error) {
	defer m.inflightWG.Done()
	defer attempt.cancel()

	name := attempt.name
	workTask := attempt.workTask
	storeCtx := context.WithoutCancel(ctx)

	m.mu.Lock()
	m.acquirePersistLocked(name)
	if m.starting[name] != attempt || attempt.task.DeletionTimestamp != nil {
		if m.starting[name] == attempt {
			delete(m.starting, name)
			delete(m.tasks, name)
			delete(m.pendingDeletes, name)
		}
		m.releasePersistLocked(name)
		m.mu.Unlock()
		return nil, fmt.Errorf("failed to start task: task %s was deleted before startup", name)
	}
	createSnap := cloneTask(workTask)
	m.mu.Unlock()

	createErr := m.store.Create(storeCtx, createSnap)

	m.mu.Lock()
	if createErr != nil {
		if m.starting[name] == attempt {
			delete(m.starting, name)
			delete(m.tasks, name)
			delete(m.pendingDeletes, name)
		}
		m.releasePersistLocked(name)
		m.mu.Unlock()
		return nil, fmt.Errorf("failed to persist task: %w", createErr)
	}
	if m.starting[name] != attempt {
		m.releasePersistLocked(name)
		m.mu.Unlock()
		return nil, fmt.Errorf("failed to start task: task %s start superseded", name)
	}
	attempt.persisted = true
	deletedDuringCreate := attempt.task.DeletionTimestamp != nil
	m.releasePersistLocked(name)
	m.mu.Unlock()

	if deletedDuringCreate {
		m.cleanupCanceledStartAttempt(storeCtx, name, attempt, workTask, false, true)
		return nil, fmt.Errorf("failed to start task: task %s was deleted before startup", name)
	}

	if err := m.executor.Start(attempt.startCtx, workTask); err != nil {
		return m.handleFailedStartAttempt(storeCtx, name, attempt, workTask, err)
	}

	if m.isAttemptDeleted(name, attempt) {
		m.cleanupCanceledStartAttempt(storeCtx, name, attempt, workTask, true, false)
		return nil, fmt.Errorf("failed to start task: task %s was deleted during startup", name)
	}

	status, inspectErr := m.executor.Inspect(storeCtx, workTask)
	if inspectErr != nil {
		klog.ErrorS(inspectErr, "failed to inspect task after start", "name", name)
	}

	m.mu.Lock()
	m.acquirePersistLocked(name)
	if m.starting[name] != attempt {
		m.releasePersistLocked(name)
		m.mu.Unlock()
		return nil, fmt.Errorf("failed to start task: task %s start superseded", name)
	}
	if attempt.task.DeletionTimestamp != nil {
		m.releasePersistLocked(name)
		m.mu.Unlock()
		m.cleanupCanceledStartAttempt(storeCtx, name, attempt, workTask, true, false)
		return nil, fmt.Errorf("failed to start task: task %s was deleted during startup", name)
	}
	if inspectErr == nil && status != nil {
		attempt.task.Status = *status
	}
	if attempt.task.Status.State == "" {
		attempt.task.Status.State = types.TaskStatePending
	}
	var persistSnap *types.Task
	if inspectErr == nil && status != nil {
		persistSnap = cloneTask(attempt.task)
	} else {
		m.releasePersistLocked(name)
	}
	m.mu.Unlock()

	if persistSnap != nil {
		if err := m.store.Update(storeCtx, persistSnap); err != nil {
			klog.ErrorS(err, "failed to persist initial task status", "name", name)
		}
		m.mu.Lock()
		m.releasePersistLocked(name)
		m.mu.Unlock()
	}

	m.mu.Lock()
	if m.starting[name] != attempt {
		m.mu.Unlock()
		return nil, fmt.Errorf("failed to start task: task %s start superseded", name)
	}
	if attempt.task.DeletionTimestamp != nil {
		m.mu.Unlock()
		m.cleanupCanceledStartAttempt(storeCtx, name, attempt, workTask, true, true)
		return nil, fmt.Errorf("failed to start task: task %s was deleted during startup", name)
	}
	delete(m.starting, name)
	result := cloneTask(attempt.task)
	m.mu.Unlock()

	klog.InfoS("task created successfully", "name", name)
	return result, nil
}

func (m *taskManager) handleFailedStartAttempt(
	storeCtx context.Context,
	name string,
	attempt *startAttempt,
	workTask *types.Task,
	startErr error,
) (*types.Task, error) {
	// Persist the task in Failed state so the scheduler can observe the failure
	// and surface it in BatchSandbox status, rather than silently discarding it.
	reason := "StartFailed"
	var typedErr *types.StartError
	if errors.As(startErr, &typedErr) {
		reason = typedErr.Reason
	}
	now := time.Now()
	failedStatus := types.Status{
		State: types.TaskStateFailed,
		SubStatuses: []types.SubStatus{{
			Reason:     reason,
			Message:    startErr.Error(),
			ExitCode:   1,
			FinishedAt: &now,
		}},
	}

	m.mu.Lock()
	m.acquirePersistLocked(name)
	if m.starting[name] != attempt {
		m.releasePersistLocked(name)
		m.mu.Unlock()
		return nil, fmt.Errorf("failed to start task: %w", startErr)
	}
	attempt.task.Status = failedStatus
	if attempt.task.DeletionTimestamp != nil {
		m.releasePersistLocked(name)
		m.mu.Unlock()
		m.cleanupCanceledStartAttempt(storeCtx, name, attempt, workTask, false, false)
		return nil, fmt.Errorf("failed to start task: %w", startErr)
	}
	persistSnap := cloneTask(attempt.task)
	m.mu.Unlock()

	if updateErr := m.store.Update(storeCtx, persistSnap); updateErr != nil {
		klog.ErrorS(updateErr, "failed to persist failed task status after Start error", "name", name)
	}

	m.mu.Lock()
	m.releasePersistLocked(name)
	if m.starting[name] == attempt {
		if attempt.task.DeletionTimestamp != nil {
			m.mu.Unlock()
			m.cleanupCanceledStartAttempt(storeCtx, name, attempt, workTask, false, true)
			return nil, fmt.Errorf("failed to start task: %w", startErr)
		}
		delete(m.starting, name)
	}
	m.mu.Unlock()

	return nil, fmt.Errorf("failed to start task: %w", startErr)
}

func (m *taskManager) cleanupCanceledStartAttempt(
	storeCtx context.Context,
	name string,
	attempt *startAttempt,
	workTask *types.Task,
	started bool,
	ensureDeletionPersisted bool,
) {
	m.mu.Lock()
	m.acquirePersistLocked(name)
	var ensureDeletedSnap *types.Task
	if ensureDeletionPersisted && m.starting[name] == attempt && attempt.persisted {
		ensureDeletedSnap = cloneTask(attempt.task)
	} else {
		m.releasePersistLocked(name)
	}
	m.mu.Unlock()

	if ensureDeletedSnap != nil {
		if err := m.store.Update(storeCtx, ensureDeletedSnap); err != nil {
			klog.ErrorS(err, "failed to persist deletion timestamp before stop cleanup", "name", name)
		}
		m.mu.Lock()
		m.releasePersistLocked(name)
		m.mu.Unlock()
	}

	var stopErr error
	ranStop := false
	if started || hasPostStopHook(workTask) {
		ranStop = true
		if err := m.executor.Stop(storeCtx, workTask); err != nil {
			stopErr = err
			klog.ErrorS(err, "failed to stop task after canceled startup", "name", name)
		}
	}

	if stopErr != nil {
		var inspectedStatus *types.Status
		if started {
			if st, err := m.executor.Inspect(storeCtx, workTask); err == nil {
				inspectedStatus = st
			}
		}
		reason := "StopFailed"
		var typedStopErr *types.StopError
		if errors.As(stopErr, &typedStopErr) {
			reason = typedStopErr.Reason
		}

		m.mu.Lock()
		m.acquirePersistLocked(name)
		if m.starting[name] != attempt {
			m.releasePersistLocked(name)
			m.mu.Unlock()
			return
		}
		delete(m.starting, name)
		attempt.persisted = false

		if started && inspectedStatus != nil && !isTerminalState(inspectedStatus.State) && !isPostStopFinishedReason(reason) {
			attempt.task.Status = *inspectedStatus
			snap := cloneTask(attempt.task)
			m.mu.Unlock()

			if err := m.store.Update(storeCtx, snap); err != nil {
				klog.ErrorS(err, "failed to persist active status after stop failure", "name", name)
			}

			m.mu.Lock()
			m.releasePersistLocked(name)
			m.mu.Unlock()
			return
		}

		if started && inspectedStatus != nil {
			attempt.task.Status = *inspectedStatus
		}
		m.persistStopFailureLocked(storeCtx, name, stopErr)
		m.releasePersistLocked(name)
		m.mu.Unlock()
		return
	}

	m.mu.Lock()
	m.acquirePersistLocked(name)
	if m.starting[name] != attempt {
		m.releasePersistLocked(name)
		m.mu.Unlock()
		return
	}
	now := time.Now()
	status := &attempt.task.Status
	if !isTerminalState(status.State) {
		status.State = types.TaskStateFailed
		if len(status.SubStatuses) == 0 {
			status.SubStatuses = make([]types.SubStatus, 1)
		}
		for i := range status.SubStatuses {
			sub := &status.SubStatuses[i]
			if sub.FinishedAt != nil || isPostStopFinishedReason(sub.Reason) {
				continue
			}
			sub.Reason = "StartCanceled"
			sub.Message = "Task deleted during startup"
			sub.ExitCode = 1
			sub.FinishedAt = &now
		}
	}
	if ranStop && hasPostStopHook(workTask) && !statusHasPostStopFinished(*status) {
		status.SubStatuses = append(status.SubStatuses, types.SubStatus{
			Reason:     reasonPostStopHookCompleted,
			FinishedAt: &now,
		})
	}
	attempt.persisted = false
	persistSnap := cloneTask(attempt.task)
	m.mu.Unlock()

	// Persist terminal cleanup state (plus postStop completion when applicable)
	// before attempting the destructive delete so a crash or delete error cannot
	// strand a deletion-marked Pending task or rerun postStop on recovery.
	if updateErr := m.store.Update(storeCtx, persistSnap); updateErr != nil {
		klog.ErrorS(updateErr, "failed to persist terminal status before store delete", "name", name)
	}

	storeDelErr := m.store.Delete(storeCtx, name)
	if storeDelErr != nil {
		klog.ErrorS(storeDelErr, "failed to delete canceled startup task from store", "name", name)
	}

	m.mu.Lock()
	m.releasePersistLocked(name)
	if m.starting[name] != attempt {
		m.mu.Unlock()
		return
	}
	delete(m.starting, name)
	if storeDelErr == nil {
		delete(m.tasks, name)
		delete(m.pendingDeletes, name)
		delete(m.stopping, name)
		m.mu.Unlock()
		klog.InfoS("task deleted after canceled startup", "name", name)
		return
	}
	m.mu.Unlock()
}

// listTasksLocked returns cloned snapshots of all tasks without acquiring the lock
func (m *taskManager) listTasksLocked() []*types.Task {
	tasks := make([]*types.Task, 0, len(m.tasks))
	for _, task := range m.tasks {
		if task != nil {
			tasks = append(tasks, cloneTask(task))
		}
	}
	return tasks
}

func cloneTask(task *types.Task) *types.Task {
	if task == nil {
		return nil
	}
	cp := *task
	if task.DeletionTimestamp != nil {
		ts := *task.DeletionTimestamp
		cp.DeletionTimestamp = &ts
	}
	if len(task.Status.SubStatuses) > 0 {
		subs := make([]types.SubStatus, len(task.Status.SubStatuses))
		for i, sub := range task.Status.SubStatuses {
			if sub.StartedAt != nil {
				startedAt := *sub.StartedAt
				sub.StartedAt = &startedAt
			}
			if sub.FinishedAt != nil {
				finishedAt := *sub.FinishedAt
				sub.FinishedAt = &finishedAt
			}
			subs[i] = sub
		}
		cp.Status.SubStatuses = subs
	}
	return &cp
}

func (m *taskManager) recoverTasks(ctx context.Context) error {
	klog.InfoS("recovering tasks from store")

	tasks, err := m.store.List(ctx)
	if err != nil {
		return fmt.Errorf("failed to list tasks from store: %w", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	for _, task := range tasks {
		if task == nil {
			continue
		}

		persistedState := task.Status.State
		status, err := m.executor.Inspect(ctx, task)
		if err != nil {
			klog.ErrorS(err, "failed to inspect task during recovery", "name", task.Name)
			continue
		}
		mergedStatus := mergePostStopFinishedStatus(task.Status, *status)
		status = &mergedStatus
		if shouldPreservePersistedStatus(task.Status, *status) {
			status = &task.Status
		} else if task.DeletionTimestamp != nil && status.State == types.TaskStatePending {
			// A deleting task whose runtime reports Pending on recovery never
			// spawned a process before the restart; normalize it to Failed so
			// reconcile runs postStop at most once and finalizes deletion.
			now := time.Now()
			normalized := types.Status{
				State: types.TaskStateFailed,
				SubStatuses: []types.SubStatus{{
					Reason:     "StartCanceled",
					Message:    "Task startup did not complete before executor restart",
					ExitCode:   1,
					FinishedAt: &now,
				}},
			}
			normalized = mergePostStopFinishedStatus(task.Status, normalized)
			status = &normalized
			task.Status = *status
			if err := m.store.Update(ctx, cloneTask(task)); err != nil {
				klog.ErrorS(err, "failed to persist normalized status for deleting task during recovery", "name", task.Name)
			}
		}

		if shouldDropRecoveredTask(task, persistedState, status.State) {
			klog.InfoS("dropping recovered task with lost active runtime state",
				"name", task.Name, "persistedState", persistedState, "recoveredState", status.State)
			if err := m.store.Delete(ctx, task.Name); err != nil {
				klog.ErrorS(err, "failed to delete stale recovered task from store", "name", task.Name)
			}
			continue
		}

		task.Status = *status

		m.tasks[task.Name] = task

		klog.InfoS("recovered task", "name", task.Name, "state", task.Status.State, "deleting", task.DeletionTimestamp != nil)
	}

	klog.InfoS("task recovery completed", "count", len(m.tasks))
	return nil
}

func shouldDropRecoveredTask(task *types.Task, persistedState, recoveredState types.TaskState) bool {
	if task == nil || task.DeletionTimestamp != nil {
		return false
	}
	if persistedState != types.TaskStatePending && persistedState != types.TaskStateRunning {
		return false
	}
	switch recoveredState {
	case types.TaskStatePending, types.TaskStateFailed, types.TaskStateNotFound:
		return true
	default:
		return false
	}
}

func (m *taskManager) reconcileLoop(ctx context.Context) {
	ticker := time.NewTicker(m.config.ReconcileInterval)
	defer ticker.Stop()
	defer close(m.doneCh)

	for {
		select {
		case <-ticker.C:
			m.reconcileTasks(ctx)
		case <-m.stopCh:
			klog.InfoS("reconcile loop stopped")
			return
		case <-ctx.Done():
			klog.InfoS("reconcile loop context canceled")
			return
		}
	}
}

func (m *taskManager) reconcileTasks(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var tasksToDelete []string

	for name, task := range m.tasks {
		if m.starting[name] != nil {
			continue
		}

		observed, ok := m.observeTaskLocked(ctx, name, task)
		if !ok {
			continue
		}

		if decision := decideTaskStop(task, observed, m.stopping[name]); decision.shouldStop {
			m.enqueueStopLocked(ctx, task, name, observed.state, decision.reason)
		}

		if shouldFinalizeTaskDeletion(task, observed, m.stopping[name]) && m.persisting[name] == 0 {
			klog.InfoS("task terminated, finalizing deletion", "name", name)
			tasksToDelete = append(tasksToDelete, name)
		}

		if m.persisting[name] == 0 {
			m.persistObservedStatusLocked(ctx, name, task, observed, m.stopping[name])
		}
	}

	m.deleteFinalizedTasksLocked(ctx, tasksToDelete)
}

type observedTaskStatus struct {
	status types.Status
	state  types.TaskState
}

type stopDecision struct {
	shouldStop bool
	reason     string
}

func (m *taskManager) observeTaskLocked(ctx context.Context, name string, task *types.Task) (observedTaskStatus, bool) {
	if task == nil {
		return observedTaskStatus{}, false
	}

	status, err := m.executor.Inspect(ctx, task)
	if err != nil {
		klog.ErrorS(err, "failed to inspect task", "name", name)
		return observedTaskStatus{}, false
	}

	mergedStatus := mergePostStopFinishedStatus(task.Status, *status)
	state := mergedStatus.State

	// Preserve terminal status that carries scheduler-visible failure details
	// or postStop completion markers. Inspect only reflects process state, so
	// blindly replacing persisted status can hide lifecycle failures or rerun
	// postStop after recovery.
	if shouldPreservePersistedStatus(task.Status, mergedStatus) {
		mergedStatus = task.Status
		state = task.Status.State
	}

	return observedTaskStatus{
		status: mergedStatus,
		state:  state,
	}, true
}

func decideTaskStop(task *types.Task, observed observedTaskStatus, alreadyStopping bool) stopDecision {
	if alreadyStopping {
		return stopDecision{}
	}

	needsPostStop := postStopRequired(task, observed.status)
	postStopDone := hasPostStopHook(task) && !needsPostStop

	if task.DeletionTimestamp != nil {
		if postStopDone {
			return stopDecision{}
		}
		if !isTerminalState(observed.state) {
			return stopDecision{
				shouldStop: true,
				reason:     "deletion requested",
			}
		}
		if needsPostStop {
			return stopDecision{
				shouldStop: true,
				reason:     "terminal task deletion requested",
			}
		}
		return stopDecision{}
	}

	if observed.state == types.TaskStateTimeout && !postStopDone {
		return stopDecision{
			shouldStop: true,
			reason:     "timeout exceeded",
		}
	}

	if isTerminalState(observed.state) && needsPostStop {
		return stopDecision{
			shouldStop: true,
			reason:     "terminal task completed",
		}
	}

	return stopDecision{}
}

func (m *taskManager) enqueueStopLocked(ctx context.Context, task *types.Task, name string, state types.TaskState, reason string) {
	if m.stopped {
		return
	}
	klog.InfoS("stopping task", "name", name, "reason", reason, "current_state", state)
	m.stopping[name] = true
	m.inflightWG.Add(1)

	go func(t *types.Task, taskName, stopReason string) {
		defer m.inflightWG.Done()
		defer func() {
			m.mu.Lock()
			delete(m.stopping, taskName)
			m.mu.Unlock()
		}()

		klog.V(1).InfoS("task stop initiated", "name", taskName, "reason", stopReason)
		if err := m.executor.Stop(ctx, t); err != nil {
			klog.ErrorS(err, "failed to stop task", "name", taskName)
			m.mu.Lock()
			m.acquirePersistLocked(taskName)
			m.persistStopFailureLocked(ctx, taskName, err)
			m.releasePersistLocked(taskName)
			m.mu.Unlock()
		} else if hasPostStopHook(t) {
			stoppedStatus := m.inspectAfterStop(ctx, t, taskName)

			m.mu.Lock()
			m.acquirePersistLocked(taskName)
			m.persistPostStopSuccessLocked(ctx, taskName, stoppedStatus)
			m.releasePersistLocked(taskName)
			m.mu.Unlock()
		}
		klog.InfoS("task stopped", "name", taskName)
	}(cloneTask(task), name, reason)
}

func (m *taskManager) inspectAfterStop(ctx context.Context, task *types.Task, name string) *types.Status {
	status, err := m.executor.Inspect(ctx, task)
	if err != nil {
		klog.ErrorS(err, "failed to inspect task after postStop", "name", name)
		return nil
	}
	if status == nil {
		return nil
	}
	return status
}

func (m *taskManager) persistStopFailureLocked(ctx context.Context, name string, err error) {
	// Extract structured reason from StopError and annotate task status.
	reason := "StopFailed"
	var stopErr *types.StopError
	if errors.As(err, &stopErr) {
		reason = stopErr.Reason
	}

	if existingTask, ok := m.tasks[name]; ok {
		now := time.Now()
		exitCode := stopFailureExitCode(existingTask.Status)
		existingTask.Status.State = types.TaskStateFailed
		existingTask.Status.SubStatuses = []types.SubStatus{{
			Reason:     reason,
			Message:    err.Error(),
			ExitCode:   exitCode,
			FinishedAt: &now,
		}}
		if updateErr := m.store.Update(ctx, existingTask); updateErr != nil {
			klog.ErrorS(updateErr, "failed to persist stop error status", "name", name)
		}
	}
}

func (m *taskManager) persistPostStopSuccessLocked(ctx context.Context, name string, stoppedStatus *types.Status) {
	existingTask, ok := m.tasks[name]
	if !ok || statusHasPostStopFinished(existingTask.Status) {
		return
	}

	now := time.Now()
	if stoppedStatus != nil {
		mergedStatus := mergePostStopFinishedStatus(existingTask.Status, *stoppedStatus)
		if shouldPreservePersistedStatus(existingTask.Status, mergedStatus) {
			mergedStatus = existingTask.Status
		}
		existingTask.Status = mergedStatus
	}
	existingTask.Status.SubStatuses = append(existingTask.Status.SubStatuses, types.SubStatus{
		Reason:     reasonPostStopHookCompleted,
		FinishedAt: &now,
	})
	if updateErr := m.store.Update(ctx, existingTask); updateErr != nil {
		klog.ErrorS(updateErr, "failed to persist postStop completion status", "name", name)
	}
}

func shouldFinalizeTaskDeletion(task *types.Task, observed observedTaskStatus, stopping bool) bool {
	return task.DeletionTimestamp != nil &&
		isTerminalState(observed.state) &&
		!stopping &&
		!postStopRequired(task, observed.status)
}

func (m *taskManager) persistObservedStatusLocked(ctx context.Context, name string, task *types.Task, observed observedTaskStatus, stopping bool) {
	if stopping || reflect.DeepEqual(task.Status, observed.status) {
		return
	}

	oldState := task.Status.State
	task.Status = observed.status
	// Log state changes only
	if oldState != observed.status.State {
		klog.InfoS("task state changed", "name", name, "oldState", oldState, "newState", observed.status.State)
	}
	if err := m.store.Update(ctx, task); err != nil {
		klog.ErrorS(err, "failed to update task status in store", "name", name)
	}
}

func (m *taskManager) deleteFinalizedTasksLocked(ctx context.Context, tasksToDelete []string) {
	for _, name := range tasksToDelete {
		if _, exists := m.tasks[name]; !exists {
			continue
		}

		if err := m.store.Delete(ctx, name); err != nil {
			klog.ErrorS(err, "failed to delete task from store", "name", name)
			continue
		}

		delete(m.tasks, name)
		delete(m.pendingDeletes, name)
		delete(m.stopping, name)
		klog.InfoS("task deleted successfully", "name", name)
	}
}

// isTerminalState returns true if the task will not transition to another state
func isTerminalState(state types.TaskState) bool {
	return state == types.TaskStateSucceeded ||
		state == types.TaskStateFailed ||
		state == types.TaskStateNotFound
}

func hasPostStopHook(task *types.Task) bool {
	return task != nil &&
		task.Process != nil &&
		task.Process.Lifecycle != nil &&
		task.Process.Lifecycle.PostStop != nil
}

func postStopRequired(task *types.Task, status types.Status) bool {
	return hasPostStopHook(task) && !statusHasPostStopFinished(status)
}

func statusHasPostStopFinished(status types.Status) bool {
	for _, subStatus := range status.SubStatuses {
		if isPostStopFinishedReason(subStatus.Reason) {
			return true
		}
	}
	return false
}

func mergePostStopFinishedStatus(persisted, recovered types.Status) types.Status {
	if statusHasPostStopFinished(recovered) || !statusHasPostStopFinished(persisted) {
		return recovered
	}

	merged := recovered
	for _, subStatus := range persisted.SubStatuses {
		if isPostStopFinishedReason(subStatus.Reason) {
			merged.SubStatuses = append(merged.SubStatuses, subStatus)
		}
	}
	return merged
}

func isPostStopFinishedReason(reason string) bool {
	switch reason {
	case reasonPostStopHookCompleted, types.ReasonPostStopHookFailed:
		return true
	default:
		return false
	}
}

func shouldPreservePersistedStatus(persisted, recovered types.Status) bool {
	if !isTerminalState(persisted.State) {
		return false
	}
	if !isTerminalState(recovered.State) {
		return true
	}
	return statusHasPostStopFinished(persisted)
}

func stopFailureExitCode(status types.Status) int {
	if status.State == types.TaskStateTimeout {
		return 137
	}
	if len(status.SubStatuses) > 0 && status.SubStatuses[0].ExitCode != 0 {
		return status.SubStatuses[0].ExitCode
	}
	return 1
}
