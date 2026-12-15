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
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	api "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"
)

type identityRecordingClient struct {
	gets atomic.Int32
	sets atomic.Int32
	task *api.Task
}

func (c *identityRecordingClient) Get(context.Context) (*api.Task, error) {
	c.gets.Add(1)
	return c.task, nil
}

func (c *identityRecordingClient) Set(_ context.Context, task *api.Task) (*api.Task, error) {
	c.sets.Add(1)
	return task, nil
}

func TestSchedulerDoesNotContactReusedPodIP(t *testing.T) {
	original := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-pod", Namespace: "default", UID: "original"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.1"},
	}
	tests := []struct {
		name   string
		mutate func(*corev1.Pod) []*corev1.Pod
	}{
		{"deleted", func(*corev1.Pod) []*corev1.Pod { return nil }},
		{"different pod at old IP", func(p *corev1.Pod) []*corev1.Pod { p.Name = "other-pod"; p.UID = "other"; return []*corev1.Pod{p} }},
		{"same name with new IP", func(p *corev1.Pod) []*corev1.Pod { p.Status.PodIP = "10.0.0.2"; return []*corev1.Pod{p} }},
		{"same name and IP with new UID", func(p *corev1.Pod) []*corev1.Pod { p.UID = "replacement"; return []*corev1.Pod{p} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, deleting := range []bool{false, true} {
				name := "running"
				if deleting {
					name = "releasing"
				}
				t.Run(name, func(t *testing.T) {
					node := &taskNode{ObjectMeta: metav1.ObjectMeta{Name: "stale-task"}, tState: RunningTaskState,
						Status: &api.Task{Name: "stale-task", ProcessStatus: &api.ProcessStatus{Running: &api.Running{}}}}
					assignTaskNodes([]*taskNode{node}, []*corev1.Pod{original}, testLogger)
					if deleting {
						now := metav1.Now()
						node.DeletionTimestamp = &now
					}
					// A new executor answers successfully, so a failed-query-only
					// check would accept its status and send the stale task list.
					client := &identityRecordingClient{task: &api.Task{Name: "foreign-task", ProcessStatus: &api.ProcessStatus{Running: &api.Running{}}}}
					creator := func(string) taskClient { return client }
					sch := &defaultTaskScheduler{taskNodes: []*taskNode{node}, allPods: tt.mutate(original.DeepCopy()),
						maxConcurrency: 1, taskClientCreator: creator, taskStatusCollector: newTaskStatusCollector(creator, testLogger),
						resPolicyWhenTaskComplete: sandboxv1alpha1.TaskResourcePolicyRetain, logger: testLogger}
					for i := 0; i < 2; i++ {
						if err := sch.Schedule(); err != nil {
							t.Fatal(err)
						}
					}
					if client.gets.Load() != 0 || client.sets.Load() != 0 {
						t.Fatalf("contacted stale endpoint: GET=%d SET=%d", client.gets.Load(), client.sets.Load())
					}
					if !node.IsResourceReleased() {
						t.Fatal("missing pod's task resource was not released")
					}
					if node.GetState() != FailedTaskState {
						t.Fatalf("task state = %s, want failed", node.GetState())
					}
				})
			}
		})
	}
}

func TestSchedulerKeepsContactingBoundPod(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pool-pod", UID: "original"}, Status: corev1.PodStatus{PodIP: "10.0.0.1"}}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	node := &taskNode{ObjectMeta: metav1.ObjectMeta{Name: "task"}}
	assignTaskNodes([]*taskNode{node}, []*corev1.Pod{pod}, testLogger)
	client := &identityRecordingClient{task: &api.Task{Name: "task", ProcessStatus: &api.ProcessStatus{Running: &api.Running{}}}}
	creator := func(string) taskClient { return client }
	sch := &defaultTaskScheduler{taskNodes: []*taskNode{node}, allPods: []*corev1.Pod{pod.DeepCopy()}, maxConcurrency: 1,
		taskClientCreator: creator, taskStatusCollector: newTaskStatusCollector(creator, testLogger), logger: testLogger}
	if err := sch.Schedule(); err != nil {
		t.Fatal(err)
	}
	if client.gets.Load() != 1 || client.sets.Load() != 1 || node.IsResourceReleased() {
		t.Fatalf("bound pod: GET=%d SET=%d released=%v", client.gets.Load(), client.sets.Load(), node.IsResourceReleased())
	}
}

func TestRecoveredSchedulerRejectsRecreatedPod(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pool-pod", UID: "original"}, Status: corev1.PodStatus{PodIP: "10.0.0.1"}}
	node := &taskNode{ObjectMeta: metav1.ObjectMeta{Name: "task"}}
	client := &identityRecordingClient{task: &api.Task{Name: "task", ProcessStatus: &api.ProcessStatus{Running: &api.Running{}}}}
	creator := func(string) taskClient { return client }
	sch := &defaultTaskScheduler{taskNodes: []*taskNode{node}, taskNodeByNameIndex: map[string]*taskNode{"task": node}, allPods: []*corev1.Pod{pod},
		maxConcurrency: 1, taskClientCreator: creator, taskStatusCollector: newTaskStatusCollector(creator, testLogger), logger: testLogger}
	if err := sch.recoverTaskNodesStatus(); err != nil {
		t.Fatal(err)
	}
	client.gets.Store(0)
	replacement := pod.DeepCopy()
	replacement.UID = "replacement"
	sch.UpdatePods([]*corev1.Pod{replacement})
	if err := sch.Schedule(); err != nil {
		t.Fatal(err)
	}
	if client.gets.Load() != 0 || client.sets.Load() != 0 || !node.IsResourceReleased() {
		t.Fatalf("recovered task contacted replacement: GET=%d SET=%d released=%v", client.gets.Load(), client.sets.Load(), node.IsResourceReleased())
	}
}

func TestSchedulerPreservesCompletedOutcomeAfterPodLoss(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-pod", UID: "original"},
		Status:     corev1.PodStatus{PodIP: "192.0.2.1"},
	}
	terminatingPod := pod.DeepCopy()
	now := metav1.Now()
	terminatingPod.DeletionTimestamp = &now
	const message = "original outcome"

	for _, outcome := range []struct {
		state    TaskState
		exitCode int32
	}{
		{state: SucceedTaskState, exitCode: 0},
		{state: FailedTaskState, exitCode: 1},
	} {
		for _, snapshot := range []struct {
			name string
			pods []*corev1.Pod
		}{
			{name: "removed"},
			{name: "terminating", pods: []*corev1.Pod{terminatingPod}},
		} {
			t.Run(string(outcome.state)+"/"+snapshot.name, func(t *testing.T) {
				endpoint := &bindingTestEndpoint{tasks: []*api.Task{{
					Name: "old-sandbox-task",
					ProcessStatus: &api.ProcessStatus{
						Terminated: &api.Terminated{ExitCode: outcome.exitCode, Message: message},
					},
				}}}
				sch, node := newBindingTestScheduler(t, pod, endpoint)
				if err := sch.Schedule(); err != nil {
					t.Fatalf("first Schedule: %v", err)
				}
				if node.GetState() != outcome.state || node.GetTerminatedMessage() != message || node.IsResourceReleased() {
					t.Fatalf("first round did not retain the collected result: state=%s message=%q released=%v", node.GetState(), node.GetTerminatedMessage(), node.IsResourceReleased())
				}
				status := node.Status
				endpoint.mu.Lock()
				gets, sets := endpoint.gets, endpoint.sets
				endpoint.mu.Unlock()
				if gets != 1 || sets != 0 {
					t.Fatalf("first round: GET=%d POST=%d, want one GET and zero POSTs", gets, sets)
				}

				sch.UpdatePods(snapshot.pods)
				if err := sch.Schedule(); err != nil {
					t.Fatalf("second Schedule: %v", err)
				}
				endpoint.mu.Lock()
				defer endpoint.mu.Unlock()
				if endpoint.gets != gets || endpoint.sets != sets {
					t.Errorf("second round contacted the executor: GET=%d POST=%d", endpoint.gets-gets, endpoint.sets-sets)
				}
				if node.Status != status || node.GetState() != outcome.state || node.GetTerminatedMessage() != message || !node.IsResourceReleased() {
					t.Errorf("second round did not preserve the completed result and release resources: status=%v state=%s message=%q released=%v", node.Status, node.GetState(), node.GetTerminatedMessage(), node.IsResourceReleased())
				}
			})
		}
	}
}
