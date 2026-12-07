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

package scheduler

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	api "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"
)

// replacementExecutors is an in-memory task-executor per Pod IP.
type replacementExecutors struct {
	mu      sync.Mutex
	tasks   map[string]*api.Task
	sets    map[string]int
	refuses map[string]bool
}

func newReplacementExecutors() *replacementExecutors {
	return &replacementExecutors{tasks: map[string]*api.Task{}, sets: map[string]int{}, refuses: map[string]bool{}}
}

type replacementExecutorClient struct {
	executors *replacementExecutors
	ip        string
}

func (c *replacementExecutorClient) Get(context.Context) (*api.Task, error) {
	c.executors.mu.Lock()
	defer c.executors.mu.Unlock()
	return c.executors.tasks[c.ip], nil
}

func (c *replacementExecutorClient) Set(_ context.Context, task *api.Task) (*api.Task, error) {
	c.executors.mu.Lock()
	defer c.executors.mu.Unlock()
	if c.executors.refuses[c.ip] {
		return nil, errors.New("executor not serving")
	}
	c.executors.sets[c.ip]++
	if task == nil {
		delete(c.executors.tasks, c.ip)
		return nil, nil
	}
	running := *task
	running.ProcessStatus = &api.ProcessStatus{Running: &api.Running{}}
	c.executors.tasks[c.ip] = &running
	return &running, nil
}

func (e *replacementExecutors) setCount(ip string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sets[ip]
}

const replacementPoolUID = types.UID("pool-uid")

func replacementPod(name, uid, ip string) *corev1.Pod {
	controller := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "default", UID: types.UID(uid),
			OwnerReferences: []metav1.OwnerReference{{Kind: "Pool", Name: "pool", UID: replacementPoolUID, Controller: &controller}},
		},
		Status: corev1.PodStatus{PodIP: ip},
	}
}

func newReplacementTestScheduler(t *testing.T, executors *replacementExecutors, cfg *PodReplacement, pods []*corev1.Pod, taskNames ...string) *defaultTaskScheduler {
	t.Helper()
	creator := func(ip string) taskClient { return &replacementExecutorClient{executors: executors, ip: ip} }
	tasks := make([]*api.Task, 0, len(taskNames))
	for _, name := range taskNames {
		tasks = append(tasks, &api.Task{Name: name, Process: &api.Process{Command: []string{"sleep", "3600"}}})
	}
	nodes, err := initTaskNodes(tasks)
	require.NoError(t, err)
	return &defaultTaskScheduler{
		allPods:                   pods,
		taskNodes:                 nodes,
		taskNodeByNameIndex:       indexByName(nodes),
		maxConcurrency:            1,
		taskClientCreator:         creator,
		taskStatusCollector:       newTaskStatusCollector(creator, testLogger),
		resPolicyWhenTaskComplete: sandboxv1alpha1.TaskResourcePolicyRetain,
		replacement:               cfg,
		logger:                    testLogger,
	}
}

func pinnedReplacement(maxAttempts int, timeout time.Duration) *PodReplacement {
	return &PodReplacement{
		PinnedPods:  map[string]string{"sbx-0": "pool-a", "sbx-1": "pool-b"},
		PoolUID:     replacementPoolUID,
		MaxAttempts: maxAttempts,
		Timeout:     timeout,
	}
}

func TestPodReplacement_RebindsTaskToSameNamePod(t *testing.T) {
	executors := newReplacementExecutors()
	podA := replacementPod("pool-a", "a-1", "10.0.0.1")
	podB := replacementPod("pool-b", "b-1", "10.0.0.2")
	sch := newReplacementTestScheduler(t, executors, pinnedReplacement(3, time.Hour), []*corev1.Pod{podA, podB}, "sbx-0", "sbx-1")
	require.NoError(t, sch.Schedule())
	task0, task1 := sch.taskNodeByNameIndex["sbx-0"], sch.taskNodeByNameIndex["sbx-1"]
	require.Equal(t, "10.0.0.1", task0.IP)
	require.Equal(t, "10.0.0.2", task1.IP)

	// Both Pods are deleted; neither task fails or releases.
	sch.UpdatePods(nil)
	require.NoError(t, sch.Schedule())
	for _, task := range []*taskNode{task0, task1} {
		assert.True(t, task.IsAwaitingPod(), task.Name)
		assert.False(t, task.IsResourceReleased(), task.Name)
		assert.NotEqual(t, FailedTaskState, task.GetState(), task.Name)
	}
	assert.Equal(t, "pool-a", task0.PodName)
	assert.Equal(t, "pool-b", task1.PodName)

	// The replacements come back in reverse order; each task gets its own Pod.
	newB := replacementPod("pool-b", "b-2", "10.0.1.2")
	newA := replacementPod("pool-a", "a-2", "10.0.1.1")
	sch.UpdatePods([]*corev1.Pod{newB, newA})
	require.NoError(t, sch.Schedule())
	assert.Equal(t, types.UID("a-2"), task0.PodUID)
	assert.Equal(t, "10.0.1.1", task0.IP)
	assert.Equal(t, types.UID("b-2"), task1.PodUID)
	assert.Equal(t, "10.0.1.2", task1.IP)
	assert.Equal(t, 1, executors.setCount("10.0.1.1"))
	assert.Equal(t, 1, executors.setCount("10.0.1.2"))
	assert.Nil(t, task0.replacementSince)
	assert.False(t, task0.IsAwaitingPod())
}

func TestPodReplacement_PinsInitialAssignment(t *testing.T) {
	executors := newReplacementExecutors()
	notReadyA := replacementPod("pool-a", "a-1", "")
	podB := replacementPod("pool-b", "b-1", "10.0.0.2")
	sch := newReplacementTestScheduler(t, executors, pinnedReplacement(3, time.Hour), []*corev1.Pod{notReadyA, podB}, "sbx-0", "sbx-1")

	require.NoError(t, sch.Schedule())

	assert.Empty(t, sch.taskNodeByNameIndex["sbx-0"].IP, "sbx-0 must wait for pool-a instead of taking pool-b")
	assert.Equal(t, "pool-b", sch.taskNodeByNameIndex["sbx-1"].PodName)
}

func TestPodReplacement_GivesUpAfterMaxAttempts(t *testing.T) {
	executors := newReplacementExecutors()
	sch := newReplacementTestScheduler(t, executors, pinnedReplacement(1, time.Hour), []*corev1.Pod{replacementPod("pool-a", "a-1", "10.0.0.1")}, "sbx-0")
	require.NoError(t, sch.Schedule())
	task := sch.taskNodeByNameIndex["sbx-0"]

	sch.UpdatePods(nil)
	require.NoError(t, sch.Schedule())
	require.True(t, task.IsAwaitingPod())
	sch.UpdatePods([]*corev1.Pod{replacementPod("pool-a", "a-2", "10.0.0.3")})
	require.NoError(t, sch.Schedule())
	require.Equal(t, types.UID("a-2"), task.PodUID)

	sch.UpdatePods(nil)
	require.NoError(t, sch.Schedule())

	assert.True(t, task.IsResourceReleased())
	assert.Equal(t, FailedTaskState, task.GetState())
	assert.Equal(t, "pool-a", task.GetPodName(), "the released Pod name is handed back to the pool")
	assert.False(t, task.IsAwaitingPod())
}

func TestPodReplacement_GivesUpWhenReplacementNeverAcceptsTask(t *testing.T) {
	now := time.Now()
	original := timeNow
	timeNow = func() time.Time { return now }
	defer func() { timeNow = original }()

	executors := newReplacementExecutors()
	sch := newReplacementTestScheduler(t, executors, pinnedReplacement(3, time.Minute), []*corev1.Pod{replacementPod("pool-a", "a-1", "10.0.0.1")}, "sbx-0")
	require.NoError(t, sch.Schedule())
	task := sch.taskNodeByNameIndex["sbx-0"]

	sch.UpdatePods(nil)
	require.NoError(t, sch.Schedule())
	// The replacement gets an IP, but its executor never accepts the task.
	executors.refuses["10.0.0.3"] = true
	sch.UpdatePods([]*corev1.Pod{replacementPod("pool-a", "a-2", "10.0.0.3")})
	now = now.Add(30 * time.Second)
	require.NoError(t, sch.Schedule())
	require.False(t, task.IsResourceReleased(), "still within the deadline")

	now = now.Add(time.Minute)
	require.NoError(t, sch.Schedule())

	assert.True(t, task.IsResourceReleased())
	assert.Equal(t, FailedTaskState, task.GetState())
}

func TestPodReplacement_DisabledWhileWaitingGivesUp(t *testing.T) {
	executors := newReplacementExecutors()
	sch := newReplacementTestScheduler(t, executors, pinnedReplacement(3, time.Hour), []*corev1.Pod{replacementPod("pool-a", "a-1", "10.0.0.1")}, "sbx-0")
	require.NoError(t, sch.Schedule())
	task := sch.taskNodeByNameIndex["sbx-0"]
	sch.UpdatePods(nil)
	require.NoError(t, sch.Schedule())
	require.True(t, task.IsAwaitingPod())

	sch.SetPodReplacement(nil)
	require.NoError(t, sch.Schedule())

	assert.True(t, task.IsResourceReleased())
	assert.Equal(t, FailedTaskState, task.GetState())
}

func TestPodReplacement_KeepsCompletedOutcome(t *testing.T) {
	executors := newReplacementExecutors()
	sch := newReplacementTestScheduler(t, executors, pinnedReplacement(3, time.Hour), []*corev1.Pod{replacementPod("pool-a", "a-1", "10.0.0.1")}, "sbx-0")
	require.NoError(t, sch.Schedule())
	task := sch.taskNodeByNameIndex["sbx-0"]
	task.transTaskState(SucceedTaskState, testLogger)

	sch.UpdatePods(nil)
	require.NoError(t, sch.Schedule())

	assert.Equal(t, SucceedTaskState, task.GetState())
	assert.True(t, task.IsResourceReleased())
	assert.False(t, task.IsAwaitingPod())
}

func TestPodReplacement_DisabledAfterRebindKeepsBoundTask(t *testing.T) {
	executors := newReplacementExecutors()
	sch := newReplacementTestScheduler(t, executors, pinnedReplacement(3, time.Hour), []*corev1.Pod{replacementPod("pool-a", "a-1", "10.0.0.1")}, "sbx-0")
	require.NoError(t, sch.Schedule())
	task := sch.taskNodeByNameIndex["sbx-0"]
	sch.UpdatePods(nil)
	require.NoError(t, sch.Schedule())
	// The replacement is bound, but its executor has not accepted the task yet.
	executors.refuses["10.0.0.3"] = true
	sch.UpdatePods([]*corev1.Pod{replacementPod("pool-a", "a-2", "10.0.0.3")})
	require.NoError(t, sch.Schedule())
	require.Equal(t, "10.0.0.3", task.IP)

	sch.SetPodReplacement(nil)
	executors.refuses["10.0.0.3"] = false
	require.NoError(t, sch.Schedule())

	assert.False(t, task.IsResourceReleased(), "a task bound to a healthy Pod keeps running")
	assert.Equal(t, 1, executors.setCount("10.0.0.3"))
}

func TestPodReplacement_SkipsPodNotControlledByPool(t *testing.T) {
	executors := newReplacementExecutors()
	foreign := replacementPod("pool-a", "x-1", "10.0.0.9")
	foreign.OwnerReferences = nil
	sch := newReplacementTestScheduler(t, executors, pinnedReplacement(3, time.Hour), []*corev1.Pod{foreign}, "sbx-0")

	require.NoError(t, sch.Schedule())

	assert.Empty(t, sch.taskNodeByNameIndex["sbx-0"].IP)
	assert.Zero(t, executors.setCount("10.0.0.9"), "the task spec never reaches a foreign Pod")
}

func TestPodReplacement_StartsBudgetForPodMissingAfterRestart(t *testing.T) {
	now := time.Now()
	original := timeNow
	timeNow = func() time.Time { return now }
	defer func() { timeNow = original }()

	// A fresh scheduler, as after a controller restart, whose pinned Pod is gone.
	sch := newReplacementTestScheduler(t, newReplacementExecutors(), pinnedReplacement(3, time.Minute), nil, "sbx-0")
	require.NoError(t, sch.Schedule())
	task := sch.taskNodeByNameIndex["sbx-0"]
	require.True(t, task.IsAwaitingPod())
	assert.Equal(t, "pool-a", task.PodName)

	now = now.Add(2 * time.Minute)
	require.NoError(t, sch.Schedule())

	assert.True(t, task.IsResourceReleased())
	assert.Equal(t, FailedTaskState, task.GetState())
}

func TestPodReplacement_StartsBudgetForForeignPodUnderPinnedName(t *testing.T) {
	now := time.Now()
	original := timeNow
	timeNow = func() time.Time { return now }
	defer func() { timeNow = original }()

	// After a restart, the pinned name is taken by a Pod the Pool does not control.
	foreign := replacementPod("pool-a", "x-1", "10.0.0.9")
	foreign.OwnerReferences = nil
	sch := newReplacementTestScheduler(t, newReplacementExecutors(), pinnedReplacement(3, time.Minute), []*corev1.Pod{foreign}, "sbx-0")
	require.NoError(t, sch.Schedule())
	task := sch.taskNodeByNameIndex["sbx-0"]
	require.True(t, task.IsAwaitingPod(), "the foreign Pod must not hold the task unbound without a deadline")

	now = now.Add(2 * time.Minute)
	require.NoError(t, sch.Schedule())

	assert.True(t, task.IsResourceReleased())
	assert.Equal(t, "pool-a", task.GetPodName())
}

func TestPodReplacement_DisabledWhileWaitingKeepsReleasedPodName(t *testing.T) {
	executors := newReplacementExecutors()
	sch := newReplacementTestScheduler(t, executors, pinnedReplacement(3, time.Hour), []*corev1.Pod{replacementPod("pool-a", "a-1", "10.0.0.1")}, "sbx-0")
	require.NoError(t, sch.Schedule())
	task := sch.taskNodeByNameIndex["sbx-0"]
	sch.UpdatePods(nil)
	require.NoError(t, sch.Schedule())
	require.True(t, task.IsAwaitingPod())

	// Rebind mode is turned off while another allocated Pod is free.
	sch.SetPodReplacement(nil)
	sch.UpdatePods([]*corev1.Pod{replacementPod("pool-c", "c-1", "10.0.0.3")})
	require.NoError(t, sch.Schedule())

	assert.True(t, task.IsResourceReleased())
	assert.Equal(t, "pool-a", task.GetPodName(), "the released task hands back its own Pod, not the free one")
	assert.Zero(t, executors.setCount("10.0.0.3"))
}

func TestPodReplacement_RecoveryRejectsForeignPod(t *testing.T) {
	foreign := replacementPod("pool-a", "x-1", "10.0.0.9")
	foreign.OwnerReferences = nil
	newScheduler := func(cfg *PodReplacement, pod *corev1.Pod) *defaultTaskScheduler {
		ctl := gomock.NewController(t)
		collector := NewMocktaskStatusCollector(ctl)
		// The executor claims to run the sandbox task.
		collector.EXPECT().Collect(gomock.Any(), []string{pod.Status.PodIP}).Return(map[string]*api.Task{
			pod.Status.PodIP: {Name: "sbx-0", ProcessStatus: &api.ProcessStatus{Running: &api.Running{}}},
		}, nil).MaxTimes(1)
		nodes, err := initTaskNodes([]*api.Task{{Name: "sbx-0"}})
		require.NoError(t, err)
		return &defaultTaskScheduler{
			allPods:             []*corev1.Pod{pod},
			taskNodes:           nodes,
			taskNodeByNameIndex: indexByName(nodes),
			taskStatusCollector: collector,
			replacement:         cfg,
			logger:              testLogger,
		}
	}

	rebind := newScheduler(pinnedReplacement(3, time.Hour), foreign)
	require.NoError(t, rebind.recover())
	assert.Empty(t, rebind.taskNodes[0].IP, "rebind mode never binds a Pod the Pool does not control")

	// sbx-0 is pinned to pool-a; a Pool Pod under another name must not take it.
	unpinned := newScheduler(pinnedReplacement(3, time.Hour), replacementPod("pool-b", "b-1", "10.0.0.2"))
	require.NoError(t, unpinned.recover())
	assert.Empty(t, unpinned.taskNodes[0].IP, "rebind mode only recovers a task from its pinned Pod")

	never := newScheduler(nil, foreign)
	require.NoError(t, never.recover())
	assert.Equal(t, "10.0.0.9", never.taskNodes[0].IP, "Never mode keeps the existing recovery")
}
